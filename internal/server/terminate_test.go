package server

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/kamrul1157024/helios/internal/notifications"
	"github.com/kamrul1157024/helios/internal/store"
	"github.com/kamrul1157024/helios/internal/terminal"
)

// shellBackend is a stubBackend that also runs shells, and records every host
// the server asks it to stop.
type shellBackend struct {
	*stubBackend
	killed       []string
	shellsKilled []string
}

func (b *shellBackend) Kill(sessionID string) error {
	b.killed = append(b.killed, sessionID)
	b.Forget(sessionID)
	return nil
}

func (b *shellBackend) StartShell(parent, cwd string) (terminal.Terminal, error) {
	return terminal.Terminal{ID: terminal.ShellID(parent, 1), Parent: parent, Kind: "shell"}, nil
}

func (b *shellBackend) Terminals(parent string) []terminal.Terminal { return nil }

func (b *shellBackend) KillTerminal(id string) error { return nil }

func (b *shellBackend) KillShells(parent string) {
	b.shellsKilled = append(b.shellsKilled, parent)
}

func newShellEnv(t *testing.T) (*Shared, *shellBackend) {
	t.Helper()
	db, err := store.Open(":memory:")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	be := &shellBackend{stubBackend: newStubBackend()}
	return NewShared(db, notifications.NewManager(db), be), be
}

func addSession(t *testing.T, sh *Shared, id, status string) {
	t.Helper()
	if err := sh.DB.UpsertSession(&store.Session{
		SessionID: id, Source: "claude", CWD: "/tmp", Status: status,
	}); err != nil {
		t.Fatalf("upsert session: %v", err)
	}
}

// Terminating a session puts it away, so nothing it owned may keep running:
// not its agent, and not the shells opened beside it.
func TestTerminateStopsAgentAndShells(t *testing.T) {
	sh, be := newShellEnv(t)
	addSession(t, sh, "s1", "idle")

	w := httptest.NewRecorder()
	sh.terminateSession(w, "s1")

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body)
	}
	if !slices.Contains(be.killed, "s1") {
		t.Errorf("agent not killed: killed = %v", be.killed)
	}
	if !slices.Contains(be.shellsKilled, "s1") {
		t.Errorf("shells not killed: %v", be.shellsKilled)
	}
}

// The agent's exit hook marks a session terminated without touching its
// terminal. A second terminate is still refused, but must reap what is left.
func TestTerminateAlreadyTerminatedStillReaps(t *testing.T) {
	sh, be := newShellEnv(t)
	addSession(t, sh, "s1", "terminated")

	w := httptest.NewRecorder()
	sh.terminateSession(w, "s1")

	if w.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409", w.Code)
	}
	if !slices.Contains(be.killed, "s1") || !slices.Contains(be.shellsKilled, "s1") {
		t.Errorf("terminated session not reaped: killed = %v, shells = %v", be.killed, be.shellsKilled)
	}
}

// Deleting a session used to kill only its shells, and the agent ran on for
// weeks with no record left to find it by.
func TestDeleteStopsAgentAndShells(t *testing.T) {
	sh, be := newShellEnv(t)
	addSession(t, sh, "s1", "idle")
	srv := &PublicServer{shared: sh}

	w := httptest.NewRecorder()
	srv.handleDeleteSession(w, httptest.NewRequest(http.MethodDelete, "/api/sessions/s1", nil))

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", w.Code, w.Body)
	}
	if !slices.Contains(be.killed, "s1") {
		t.Errorf("agent not killed on delete: killed = %v", be.killed)
	}
	if !slices.Contains(be.shellsKilled, "s1") {
		t.Errorf("shells not killed on delete: %v", be.shellsKilled)
	}
	if sess, err := sh.DB.GetSession("s1"); err != nil || sess != nil {
		t.Errorf("session still present after delete: %v, %v", sess, err)
	}
}

// After /clear the old session's host carries the new conversation. Asking
// to terminate the old one again must not take the new one with it.
func TestTerminateSparesAHostALiveSessionRunsIn(t *testing.T) {
	sh, be := newShellEnv(t)
	addSession(t, sh, "old", "terminated")
	addSession(t, sh, "new", "idle")
	if err := sh.DB.BindTerminal("new", "old"); err != nil {
		t.Fatal(err)
	}

	sh.terminateSession(httptest.NewRecorder(), "old")
	srv := &PublicServer{shared: sh}
	srv.handleDeleteSession(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/api/sessions/old", nil))

	if len(be.killed) != 0 || len(be.shellsKilled) != 0 {
		t.Errorf("stopped a live session's terminals: killed = %v, shells = %v", be.killed, be.shellsKilled)
	}
}
