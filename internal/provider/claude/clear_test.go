package claude

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kamrul1157024/helios/internal/store"
)

// /clear ends the conversation, not the agent. The reason has to survive on
// the row, or the host still carrying the agent reads as a leftover of a
// terminated session and is killed with the user's new conversation in it.
func TestSessionEnd_RecordsClear(t *testing.T) {
	ctx, db, _ := setupCtx(t)
	seedSession(t, db, "sess-1", "/tmp/proj", "idle")

	callHook(handleSessionEnd, ctx, hookInput{SessionID: "sess-1", CWD: "/tmp/proj", Reason: "clear"})

	assertStatus(t, db, "sess-1", "terminated")
	sess, err := db.GetSession("sess-1")
	if err != nil || sess == nil || sess.LastEvent == nil || *sess.LastEvent != store.ClearedEvent {
		t.Errorf("last_event = %v, want %q", sess.LastEvent, store.ClearedEvent)
	}
	if used, err := db.TerminalInUse("sess-1"); err != nil || !used {
		t.Errorf("TerminalInUse = %v, %v; the cleared agent still runs there", used, err)
	}
}

// The session /clear starts reports the host it runs in. The binding is what
// keeps that host alive after the old session is terminated.
func TestSessionStart_BindsTheTerminalItRunsIn(t *testing.T) {
	ctx, db, _ := setupCtx(t)
	seedSession(t, db, "old", "/tmp/proj", "terminated")

	raw, err := json.Marshal(hookInput{SessionID: "new", CWD: "/tmp/proj"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/hooks/test", bytes.NewReader(raw))
	req.Header.Set(TerminalHeader, "old")
	handleSessionStart(ctx, httptest.NewRecorder(), req, raw)

	bindings, err := db.TerminalBindings()
	if err != nil {
		t.Fatalf("bindings: %v", err)
	}
	if bindings["new"] != "old" {
		t.Errorf("bindings = %v, want new -> old", bindings)
	}
	if used, err := db.TerminalInUse("old"); err != nil || !used {
		t.Errorf("TerminalInUse(old) = %v, %v; the new session runs there", used, err)
	}
}

// A session in its own host binds nothing.
func TestSessionStart_OwnTerminalBindsNothing(t *testing.T) {
	ctx, db, _ := setupCtx(t)

	raw, err := json.Marshal(hookInput{SessionID: "s", CWD: "/tmp/proj"})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/hooks/test", bytes.NewReader(raw))
	req.Header.Set(TerminalHeader, "s")
	handleSessionStart(ctx, httptest.NewRecorder(), req, raw)

	bindings, err := db.TerminalBindings()
	if err != nil || len(bindings) != 0 {
		t.Errorf("bindings = %v, %v; want none", bindings, err)
	}
}
