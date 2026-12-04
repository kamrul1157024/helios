package daemon

import (
	"log"
	"time"

	"github.com/kamrul1157024/helios/internal/backend"
	"github.com/kamrul1157024/helios/internal/store"
	"github.com/kamrul1157024/helios/internal/terminal"
)

// orphanGrace is how old an agent host with no session record must be before
// it is stopped.
//
// A host exists before its row does: StartSession spawns first and records
// after, and a `helios wrap` started while the daemon is down registers nothing
// until it can reach one. A young host without a row is a session being born.
// One that has gone a day without a record is what deleting a session used to
// leave behind.
const orphanGrace = 24 * time.Hour

// sessionLookup is the part of the store that reconciling reads.
type sessionLookup interface {
	GetSession(id string) (*store.Session, error)
	TerminalInUse(terminalID string) (bool, error)
}

// inUse reports whether a live conversation still runs in the host named for
// parent, whatever became of the session of that name. After /clear the old
// session is terminated and the new one runs on in its host, and the shells
// opened beside it belong to the new one. Unreadable counts as in use: a
// lookup that failed is no licence to kill.
func inUse(db sessionLookup, parent string) bool {
	used, err := db.TerminalInUse(parent)
	if err != nil {
		log.Printf("reconcile: %v", err)
		return true
	}
	return used
}

// leftover reports whether a terminal has outlived the session that owns it.
//
// Terminated is the archival state, so a terminated session keeps no process.
// A shell is only ever opened beside an existing session, so one whose session
// has no row belongs to a deleted session, whatever its age.
func leftover(id string, sess *store.Session, age time.Duration) bool {
	if sess != nil {
		return sess.Status == "terminated"
	}
	if terminal.IsShell(id) {
		return true
	}
	return age > orphanGrace
}

// reconcileHosts stops every adopted host whose session is over, and returns
// how many it stopped.
//
// Run once at start. Hosts outlive the daemon on purpose, so anything a
// previous daemon failed to stop — before it learned to, or because it lost
// track of the host — is still running, and this is the one moment every host
// is known: Recover has just adopted them all from their sidecars.
func reconcileHosts(db sessionLookup, be backend.Backend, startedAt func(id string) time.Time, now time.Time) int {
	stopped := 0
	for id := range be.Snapshot() {
		parent, _ := terminal.SplitID(id)
		sess, err := db.GetSession(parent)
		if err != nil {
			log.Printf("reconcile: look up %s: %v", parent, err)
			continue
		}
		// An unknown start is a young host, never an old one: a missing sidecar
		// is not evidence that anything has been abandoned.
		age := time.Duration(0)
		if at := startedAt(id); !at.IsZero() {
			age = now.Sub(at)
		}
		if !leftover(id, sess, age) || inUse(db, parent) {
			continue
		}
		if err := stopLeftover(be, id); err != nil {
			log.Printf("reconcile: stop %s: %v", id, err)
			continue
		}
		log.Printf("reconcile: stopped %s, whose session is over", id)
		stopped++
	}
	return stopped
}

// reapOrphanedShells stops shells whose session was deleted, or has ended with
// no agent left beside it.
//
// The live agent is the guard. An agent that reports its end and runs on —
// `/clear` does — leaves a terminated session someone may still be working in,
// and its shells with it. Start-up reconciling settles those; between restarts
// only a shell with nothing left beside it is taken.
func reapOrphanedShells(db sessionLookup, be backend.Backend) {
	for id := range be.Snapshot() {
		parent, shell := terminal.SplitID(id)
		if !shell {
			continue
		}
		sess, err := db.GetSession(parent)
		if err != nil {
			log.Printf("reaper: look up %s: %v", parent, err)
			continue
		}
		if sess != nil && (sess.Status != "terminated" || be.Alive(parent)) {
			continue
		}
		if inUse(db, parent) {
			continue
		}
		if err := be.Kill(id); err != nil {
			log.Printf("reaper: stop shell %s: %v", id, err)
			continue
		}
		log.Printf("reaper: stopped shell %s, whose session is over", id)
	}
}

// terminalAliaser is a backend that can run a session in a host named for
// another session.
type terminalAliaser interface {
	Alias(sessionID, hostID string) error
}

// bindingLister is the part of the store that remembers those sessions.
type bindingLister interface {
	TerminalBindings() (map[string]string, error)
}

// restoreAliases tells the backend again which sessions run in another
// session's host. The registry rebuilds itself from sidecars, which name only
// the host, so without this a conversation continued after /clear would have
// no terminal after a restart.
func restoreAliases(db bindingLister, be backend.Backend) {
	aliaser, ok := be.(terminalAliaser)
	if !ok {
		return
	}
	bindings, err := db.TerminalBindings()
	if err != nil {
		log.Printf("terminal: restore bindings: %v", err)
		return
	}
	for sessionID, hostID := range bindings {
		if err := aliaser.Alias(sessionID, hostID); err != nil {
			log.Printf("terminal: restore binding: %v", err)
		}
	}
}

// stopLeftover stops one host. An agent is evicted rather than killed: the
// mark tells its exit hook that helios stopped it, so a terminated session
// keeps the ended_at it already has instead of being stamped again now.
func stopLeftover(be backend.Backend, id string) error {
	if evicter, ok := be.(backend.Evicter); ok && !terminal.IsShell(id) {
		return evicter.Evict(id)
	}
	return be.Kill(id)
}

// sidecarStartedAt reads when a host started, or the zero time when its
// sidecar cannot be read.
func sidecarStartedAt(heliosDir string) func(id string) time.Time {
	return func(id string) time.Time {
		s, err := terminal.ReadSidecar(terminal.SidecarPath(heliosDir, id))
		if err != nil {
			return time.Time{}
		}
		return s.StartedAt
	}
}
