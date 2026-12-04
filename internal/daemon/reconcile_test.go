package daemon

import (
	"slices"
	"testing"
	"time"

	"github.com/kamrul1157024/helios/internal/store"
	"github.com/kamrul1157024/helios/internal/terminal"
)

// evictingBackend is a fakeBackend that records evictions apart from kills, so
// a test can tell which of the two reconciling chose.
type evictingBackend struct {
	*fakeBackend
	evicted []string
	killed  []string
}

func (b *evictingBackend) Kill(id string) error {
	b.killed = append(b.killed, id)
	return b.fakeBackend.Kill(id)
}

func (b *evictingBackend) Evict(id string) error {
	b.evicted = append(b.evicted, id)
	return b.fakeBackend.Kill(id)
}

func (b *evictingBackend) EvictedRecently(id string) bool { return false }

func reconcileStore(t *testing.T, sessions map[string]string) *store.Store {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	for id, status := range sessions {
		if err := db.UpsertSession(&store.Session{SessionID: id, Source: "claude", CWD: "/tmp", Status: status}); err != nil {
			t.Fatalf("upsert %s: %v", id, err)
		}
	}
	return db
}

func TestLeftover(t *testing.T) {
	idle := &store.Session{Status: "idle"}
	ended := &store.Session{Status: "terminated"}
	tests := []struct {
		name string
		id   string
		sess *store.Session
		age  time.Duration
		want bool
	}{
		{"idle agent", "a", idle, 30 * 24 * time.Hour, false},
		{"idle shell", terminal.ShellID("a", 1), idle, 30 * 24 * time.Hour, false},
		{"terminated agent", "a", ended, time.Minute, true},
		{"terminated shell", terminal.ShellID("a", 1), ended, time.Minute, true},
		{"deleted session shell", terminal.ShellID("a", 1), nil, time.Minute, true},
		{"young agent without a row", "a", nil, time.Minute, false},
		{"old agent without a row", "a", nil, orphanGrace + time.Hour, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := leftover(tt.id, tt.sess, tt.age); got != tt.want {
				t.Errorf("leftover = %v, want %v", got, tt.want)
			}
		})
	}
}

// At start every adopted host whose session is over is stopped, and the hosts
// of sessions still open — agents and shells alike — are left exactly as they
// were.
func TestReconcileHostsStopsOnlyWhatIsOver(t *testing.T) {
	db := reconcileStore(t, map[string]string{"idle": "idle", "ended": "terminated"})
	be := &evictingBackend{fakeBackend: newFakeBackend(
		"idle", terminal.ShellID("idle", 1),
		"ended", terminal.ShellID("ended", 1),
		"deleted-old", "deleted-young", terminal.ShellID("deleted-young", 1),
	)}
	now := time.Now()
	started := func(id string) time.Time {
		if id == "deleted-old" {
			return now.Add(-orphanGrace - time.Hour)
		}
		return now.Add(-time.Minute)
	}

	if n := reconcileHosts(db, be, started, now); n != 4 {
		t.Errorf("stopped %d hosts, want 4", n)
	}
	for _, id := range []string{"idle", terminal.ShellID("idle", 1), "deleted-young"} {
		if !be.Alive(id) {
			t.Errorf("%s was stopped, but its session is not over", id)
		}
	}
	// Agents go through Evict so their exit hook leaves ended_at alone.
	if !slices.Contains(be.evicted, "ended") || !slices.Contains(be.evicted, "deleted-old") {
		t.Errorf("agents not evicted: evicted = %v", be.evicted)
	}
	for _, id := range []string{terminal.ShellID("ended", 1), terminal.ShellID("deleted-young", 1)} {
		if !slices.Contains(be.killed, id) {
			t.Errorf("shell %s not killed: killed = %v", id, be.killed)
		}
	}
}

// A host whose sidecar cannot be read has an unknown age, which must count as
// young: a missing file is no evidence that anything was abandoned.
func TestReconcileHostsSparesUnknownAge(t *testing.T) {
	db := reconcileStore(t, nil)
	be := &evictingBackend{fakeBackend: newFakeBackend("no-row")}

	n := reconcileHosts(db, be, func(string) time.Time { return time.Time{} }, time.Now())
	if n != 0 || !be.Alive("no-row") {
		t.Errorf("stopped %d hosts; a host of unknown age must be spared", n)
	}
}

// Between restarts only shells with nothing left beside them are taken. A
// terminated session whose agent still runs — /clear leaves one — keeps its
// shells until the next start settles it.
func TestReapOrphanedShells(t *testing.T) {
	db := reconcileStore(t, map[string]string{
		"idle": "idle", "ended": "terminated", "cleared": "terminated",
	})
	be := &evictingBackend{fakeBackend: newFakeBackend(
		"idle", terminal.ShellID("idle", 1),
		terminal.ShellID("ended", 1),
		"cleared", terminal.ShellID("cleared", 1),
		terminal.ShellID("deleted", 1),
	)}

	reapOrphanedShells(db, be)

	for _, id := range []string{"idle", terminal.ShellID("idle", 1), "cleared", terminal.ShellID("cleared", 1)} {
		if !be.Alive(id) {
			t.Errorf("%s was stopped by the periodic reaper", id)
		}
	}
	for _, id := range []string{terminal.ShellID("ended", 1), terminal.ShellID("deleted", 1)} {
		if be.Alive(id) {
			t.Errorf("shell %s outlived its session", id)
		}
	}
}

// After /clear the old session is terminated while its host carries the new
// conversation. Neither the host nor the shells beside it may be stopped: they
// belong to the live session now.
func TestReconcileHostsSparesAHostAClearedSessionStillUses(t *testing.T) {
	db := reconcileStore(t, map[string]string{"old": "terminated", "new": "idle"})
	if err := db.BindTerminal("new", "old"); err != nil {
		t.Fatal(err)
	}
	be := &evictingBackend{fakeBackend: newFakeBackend("old", terminal.ShellID("old", 1))}

	if n := reconcileHosts(db, be, func(string) time.Time { return time.Now() }, time.Now()); n != 0 {
		t.Errorf("stopped %d hosts carrying a live session", n)
	}
	reapOrphanedShells(db, be)
	if !be.Alive("old") || !be.Alive(terminal.ShellID("old", 1)) {
		t.Error("the host or shell of a live session was stopped")
	}
}

// Hooks installed before the binding existed report only the reason on the
// old session. That alone must keep the host.
func TestReconcileHostsSparesAClearedHostWithoutBinding(t *testing.T) {
	db := reconcileStore(t, map[string]string{"old": "idle"})
	if err := db.UpdateSessionStatus("old", "terminated", store.ClearedEvent); err != nil {
		t.Fatal(err)
	}
	be := &evictingBackend{fakeBackend: newFakeBackend("old")}

	if n := reconcileHosts(db, be, func(string) time.Time { return time.Now() }, time.Now()); n != 0 || !be.Alive("old") {
		t.Errorf("stopped %d hosts; a cleared agent still runs in this one", n)
	}
}
