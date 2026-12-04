package store

import "testing"

func terminalStore(t *testing.T) *Store {
	t.Helper()
	s, err := Open(":memory:")
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func putSession(t *testing.T, s *Store, id, status, event string) {
	t.Helper()
	if err := s.UpsertSession(&Session{SessionID: id, Source: "claude", CWD: "/tmp", Status: "idle"}); err != nil {
		t.Fatalf("upsert %s: %v", id, err)
	}
	if err := s.UpdateSessionStatus(id, status, event); err != nil {
		t.Fatalf("status %s: %v", id, err)
	}
}

func TestTerminalInUse(t *testing.T) {
	s := terminalStore(t)
	putSession(t, s, "ended", "terminated", "SessionEnd")
	putSession(t, s, "cleared", "terminated", ClearedEvent)
	putSession(t, s, "old", "terminated", ClearedEvent)
	putSession(t, s, "new", "idle", "SessionStart")
	putSession(t, s, "gone-old", "terminated", ClearedEvent)
	putSession(t, s, "gone-new", "terminated", "Terminate")
	for sess, host := range map[string]string{"new": "old", "gone-new": "gone-old"} {
		if err := s.BindTerminal(sess, host); err != nil {
			t.Fatal(err)
		}
	}

	tests := []struct {
		terminal string
		want     bool
	}{
		{"ended", false},    // an agent that exited: nothing runs there
		{"cleared", true},   // /clear without a binding: the agent runs on
		{"old", true},       // a live session is bound to it
		{"gone-old", false}, // bound only to a session that has ended since
		{"missing", false},
	}
	for _, tt := range tests {
		got, err := s.TerminalInUse(tt.terminal)
		if err != nil {
			t.Fatalf("TerminalInUse(%s): %v", tt.terminal, err)
		}
		if got != tt.want {
			t.Errorf("TerminalInUse(%s) = %v, want %v", tt.terminal, got, tt.want)
		}
	}

	bindings, err := s.TerminalBindings()
	if err != nil {
		t.Fatal(err)
	}
	if len(bindings) != 1 || bindings["new"] != "old" {
		t.Errorf("bindings = %v, want only new -> old", bindings)
	}
}
