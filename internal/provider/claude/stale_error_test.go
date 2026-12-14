package claude

import (
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/kamrul1157024/helios/internal/provider"
)

func userLine(entrypoint string) string {
	line, err := json.Marshal(map[string]interface{}{
		"type":       "user",
		"entrypoint": entrypoint,
		"message":    map[string]interface{}{"role": "user", "content": "hi"},
	})
	if err != nil {
		panic(err)
	}
	return string(line)
}

const modelError = "There's an issue with the selected model (claude-sonnet-4-5). It may not exist or you may not have access to it."

func failTurn(t *testing.T, entrypoint string) hookInput {
	t.Helper()
	return hookInput{
		SessionID:      "sess-1",
		CWD:            "/tmp/proj",
		TranscriptPath: writeTranscript(t, userLine(entrypoint), apiErrorLine(modelError)),
	}
}

func TestStopFailure_HeadlessRunRaisesNoNotification(t *testing.T) {
	for _, entrypoint := range []string{"sdk-cli", "sdk-ts", "sdk-py"} {
		t.Run(entrypoint, func(t *testing.T) {
			ctx, db, events := setupCtx(t)
			seedSession(t, db, "sess-1", "/tmp/proj", "active")

			callHook(handleStopFailure, ctx, failTurn(t, entrypoint))

			notifs, err := db.ListNotifications("claude", "", "claude.error")
			if err != nil {
				t.Fatalf("list notifications: %v", err)
			}
			if len(notifs) != 0 {
				t.Errorf("got %d claude.error notifications for a headless run, want 0", len(notifs))
			}
			if slices.Contains(*events, "notification") {
				t.Error("broadcast a notification for a headless run")
			}
			assertStatus(t, db, "sess-1", "error")
		})
	}
}

func TestStopFailure_InteractiveSessionStillNotifies(t *testing.T) {
	ctx, db, _ := setupCtx(t)
	seedSession(t, db, "sess-1", "/tmp/proj", "active")

	callHook(handleStopFailure, ctx, failTurn(t, "cli"))

	if notif := onlyErrorNotif(t, db); notif.Status != "pending" {
		t.Errorf("status = %q, want pending", notif.Status)
	}
}

func TestErrorNotificationClears(t *testing.T) {
	cases := []struct {
		name    string
		handler func(*provider.HookContext, http.ResponseWriter, *http.Request, json.RawMessage)
	}{
		{"on the next prompt", handlePromptSubmit},
		{"when the session ends", handleSessionEnd},
		{"when a later turn completes", handleStop},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, db, events := setupCtx(t)
			seedSession(t, db, "sess-1", "/tmp/proj", "active")
			callHook(handleStopFailure, ctx, failTurn(t, "cli"))
			id := onlyErrorNotif(t, db).ID
			*events = nil

			callHook(tc.handler, ctx, hookInput{SessionID: "sess-1", CWD: "/tmp/proj", Message: "try again"})

			got, err := db.GetNotification(id)
			if err != nil {
				t.Fatalf("get notification: %v", err)
			}
			if got.Status != "resolved" {
				t.Errorf("status = %q, want resolved", got.Status)
			}
			if !slices.Contains(*events, "notification_resolved") {
				t.Errorf("events = %v, want notification_resolved so clients retract it", *events)
			}
		})
	}
}

func TestIsHeadless(t *testing.T) {
	cases := map[string]struct {
		path string
		want bool
	}{
		"claude -p":     {writeTranscript(t, userLine("sdk-cli")), true},
		"interactive":   {writeTranscript(t, userLine("cli")), false},
		"no entrypoint": {writeTranscript(t, assistantLine("x")), false},
		"missing file":  {"/nonexistent/transcript.jsonl", false},
		"no path":       {"", false},
	}
	for name, tc := range cases {
		if got := isHeadless(tc.path); got != tc.want {
			t.Errorf("%s: isHeadless = %v, want %v", name, got, tc.want)
		}
	}
}
