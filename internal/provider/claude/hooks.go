package claude

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/kamrul1157024/helios/internal/backend"
	"github.com/kamrul1157024/helios/internal/hitl"
	"github.com/kamrul1157024/helios/internal/notifications"
	"github.com/kamrul1157024/helios/internal/provider"
	"github.com/kamrul1157024/helios/internal/store"
)

type hookInput struct {
	SessionID             string          `json:"session_id"`
	CWD                   string          `json:"cwd"`
	TranscriptPath        string          `json:"transcript_path,omitempty"`
	Model                 string          `json:"model,omitempty"`
	ToolName              string          `json:"tool_name,omitempty"`
	ToolInput             json.RawMessage `json:"tool_input,omitempty"`
	PermissionMode        string          `json:"permission_mode,omitempty"`
	PermissionSuggestions json.RawMessage `json:"permission_suggestions,omitempty"`
	HookEventName         string          `json:"hook_event_name,omitempty"`
	MCPServerName         string          `json:"mcp_server_name,omitempty"`
	Message               string          `json:"message,omitempty"`
	Mode                  string          `json:"mode,omitempty"`
	RequestedSchema       json.RawMessage `json:"requested_schema,omitempty"`
	URL                   string          `json:"url,omitempty"`
	ElicitationID         string          `json:"elicitation_id,omitempty"`
	// Reason is populated by StopFailure when the CLI reports why the turn
	// ended. It is absent in Claude Code v2.1.x, hence the transcript fallback
	// in lastAPIError.
	Reason string `json:"reason,omitempty"`
	// Subagent fields
	AgentID     string `json:"agent_id,omitempty"`
	AgentType   string `json:"agent_type,omitempty"`
	Description string `json:"description,omitempty"`
}

// ==================== Permission Hook ====================

// permResponse is the PermissionRequest hook's reply to the CLI.
type permResponse struct {
	HookSpecificOutput struct {
		HookEventName string `json:"hookEventName"`
		Decision      struct {
			Behavior           string                 `json:"behavior"`
			Message            string                 `json:"message,omitempty"`
			UpdatedInput       map[string]interface{} `json:"updatedInput,omitempty"`
			UpdatedPermissions json.RawMessage        `json:"updatedPermissions,omitempty"`
		} `json:"decision"`
	} `json:"hookSpecificOutput"`
}

func newPermResponse() permResponse {
	resp := permResponse{}
	resp.HookSpecificOutput.HookEventName = "PermissionRequest"
	return resp
}

func writePermResponse(w http.ResponseWriter, resp permResponse) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("hook: encode permission response: %v", err)
	}
}

// allowTool lets a tool run without asking anyone.
func allowTool(w http.ResponseWriter) {
	resp := newPermResponse()
	resp.HookSpecificOutput.Decision.Behavior = "allow"
	writePermResponse(w, resp)
}

// askUser leaves the decision to the CLI's own prompt.
func askUser(w http.ResponseWriter) {
	resp := newPermResponse()
	resp.HookSpecificOutput.Decision.Behavior = "ask"
	writePermResponse(w, resp)
}

func handlePermission(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// AskUserQuestion is not an approval, and it already has a surface: the
	// PreToolUse hook raises claude.question for it and answers it there.
	// Because that hook denies the tool, this one should never see the event at
	// all — but ordering between the two is the CLI's to decide, and an approval
	// box asking whether Claude may ask a question is nonsense on any surface.
	//
	// Silent, and with "ask" rather than "allow": for this tool the permission
	// prompt is the question picker itself, so allowing it skips the picker and
	// the tool returns an empty answer set. "ask" leaves a human able to answer
	// at the keyboard if this hook ever does run alone.
	if input.ToolName == askUserQuestionTool {
		askUser(w)
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "waiting_permission", "PermissionRequest")
	updateSessionTranscript(ctx, &input)
	renameSessionWindow(ctx, input.SessionID, "waiting_permission", input.CWD)

	notifID := notifications.GenerateNotificationID()
	detail := fmt.Sprintf("%s: %s", input.ToolName, summarizeToolInput(input.ToolInput))

	payload := map[string]interface{}{
		"tool_name":  input.ToolName,
		"tool_input": json.RawMessage(input.ToolInput),
	}
	if len(input.PermissionSuggestions) > 0 {
		payload["permission_suggestions"] = json.RawMessage(input.PermissionSuggestions)
	}
	payloadJSON, _ := json.Marshal(payload)
	payloadStr := string(payloadJSON)

	notif := &store.Notification{
		ID:            notifID,
		Source:        "claude",
		SourceSession: input.SessionID,
		CWD:           input.CWD,
		Type:          "claude.permission",
		Status:        "pending",
		Title:         &input.ToolName,
		Detail:        &detail,
		Payload:       &payloadStr,
	}

	if err := ctx.Mgr.CreateNotification(notif); err != nil {
		http.Error(w, "failed to create notification", http.StatusInternalServerError)
		return
	}

	// Reserve the decision slot before publishing, so a client that answers
	// immediately cannot beat this handler to WaitForDecision.
	ctx.Mgr.Register(notifID)

	ctx.Notify("notification", notif)

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "permission",
			SessionID: input.SessionID,
			CWD:       input.CWD,
			ToolName:  input.ToolName,
			ToolInput: summarizeToolInput(input.ToolInput),
		})
	}

	// Painted after the notification is published, so the phone and the terminal
	// race from the same starting line, and taken down once the decision is
	// settled no matter which of them settled it.
	defer showPermissionPrompt(ctx, &input, notifID)()

	decision := waitForDecision(ctx, notifID, r)
	if decision == nil {
		return
	}

	// Permission resolved — set session back to active
	ctx.DB.UpdateSessionStatus(input.SessionID, "active", "PermissionResolved")
	renameSessionWindow(ctx, input.SessionID, "active", input.CWD)

	resp := newPermResponse()

	if decision.Status == "approved" {
		resp.HookSpecificOutput.Decision.Behavior = "allow"
		applyApproval(&input, payloadJSON, decision, &resp)
	} else {
		resp.HookSpecificOutput.Decision.Behavior = "deny"
		resp.HookSpecificOutput.Decision.Message = denyMessage(&input, decision)
	}

	// An approved plan is not settled by this reply; see answerPlanDialog. The
	// keystroke has to follow the reply rather than accompany it, because the
	// CLI draws the dialog it lands on only once the hook has answered.
	if choice := approvedPlanChoice(&input, decision); choice != "" {
		resp.HookSpecificOutput.Decision.Behavior = "ask"
		recordPlanMode(ctx, input.SessionID, choice)
		go answerPlanDialog(ctx.Terminal, input.SessionID, choice)
	}

	writePermResponse(w, resp)
}

// approvedPlanChoice returns the plan row a surface picked, or "" when this
// decision is not an approved plan.
func approvedPlanChoice(input *hookInput, decision *notifications.Decision) string {
	if input.ToolName != exitPlanModeTool || decision.Status != "approved" ||
		len(decision.Response) == 0 {
		return ""
	}
	var answer permissionAnswer
	if err := json.Unmarshal(decision.Response, &answer); err != nil {
		log.Printf("hook: read plan answer for %s: %v", input.SessionID, err)
		return ""
	}
	return answer.PlanChoice
}

// permissionAnswer is what a surface sends back for an approval, whichever
// surface it was. Every field is optional: a plain "Allow once" carries none.
type permissionAnswer struct {
	// UpdatedInput replaces the tool's arguments with the ones the user edited.
	UpdatedInput map[string]interface{} `json:"updated_input,omitempty"`
	// ApplyPermission indexes the CLI's own permission_suggestions, and means
	// "don't ask again".
	ApplyPermission *int `json:"apply_permission,omitempty"`
	// PlanChoice is the way a plan was approved: which mode the session
	// continues in. Empty for every tool but ExitPlanMode.
	PlanChoice string `json:"plan_choice,omitempty"`
	// Feedback is what the user wrote when they refused. Claude reads it in
	// place of the tool's result.
	Feedback string `json:"feedback,omitempty"`
}

// empty reports whether the answer says nothing beyond yes or no. Written out
// because the struct holds a map, so == does not apply.
func (a permissionAnswer) empty() bool {
	return a.UpdatedInput == nil && a.ApplyPermission == nil &&
		a.PlanChoice == "" && a.Feedback == ""
}

// answerJSON encodes an answer helios composed itself. The value is built from
// known fields, so an error is a bug rather than bad input, and the decision
// still stands without the detail.
func answerJSON(a permissionAnswer) json.RawMessage {
	raw, err := json.Marshal(a)
	if err != nil {
		log.Printf("hook: encode permission answer: %v", err)
		return nil
	}
	return raw
}

// applyApproval folds whatever the answering surface sent into the reply the
// CLI gets: an edited input, or a rule to remember.
func applyApproval(input *hookInput, payloadJSON []byte,
	decision *notifications.Decision, resp *permResponse) {
	if len(decision.Response) == 0 {
		return
	}
	var answer permissionAnswer
	if err := json.Unmarshal(decision.Response, &answer); err != nil {
		log.Printf("hook: read permission answer for %s: %v", input.SessionID, err)
		return
	}

	if answer.UpdatedInput != nil {
		resp.HookSpecificOutput.Decision.UpdatedInput = answer.UpdatedInput
	}
	if answer.ApplyPermission != nil {
		if rule := suggestedRule(payloadJSON, *answer.ApplyPermission); rule != nil {
			resp.HookSpecificOutput.Decision.UpdatedPermissions = rule
		}
	}
}

// suggestedRule returns the rule at idx of the CLI's own suggestions, wrapped
// as the one-entry list updatedPermissions takes.
func suggestedRule(payloadJSON []byte, idx int) json.RawMessage {
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(payloadJSON, &payload); err != nil {
		return nil
	}
	raw, ok := payload["permission_suggestions"]
	if !ok {
		return nil
	}
	var suggestions []json.RawMessage
	if err := json.Unmarshal(raw, &suggestions); err != nil {
		return nil
	}
	if idx < 0 || idx >= len(suggestions) {
		return nil
	}
	return json.RawMessage("[" + string(suggestions[idx]) + "]")
}

// What Claude reads in place of the tool's result when it is refused.
//
// A denied tool call reaches the model as "Error: <message>", so a bare
// instruction there reads as something that went wrong rather than as someone
// talking. Each of these says who is speaking.
const (
	deniedReason   = "Denied via helios"
	deniedFeedback = "The user denied this in helios and said:"
	planFeedbacked = "The user reviewed this plan in helios and asked for changes:"
	// planRejected covers the plan refused without a word. A plan is how Claude
	// asks to start work, so a bare no has to say what happens next, or it
	// reads as "stop".
	planRejected = "The user rejected this plan in helios without saying why. " +
		"Stay in plan mode, ask them what to change, and call ExitPlanMode again."
)

// denyMessage renders a refusal as the text Claude receives.
func denyMessage(input *hookInput, decision *notifications.Decision) string {
	text := ""
	if len(decision.Response) > 0 {
		var answer permissionAnswer
		if err := json.Unmarshal(decision.Response, &answer); err != nil {
			log.Printf("hook: read denial for %s: %v", input.SessionID, err)
		} else {
			text = strings.TrimSpace(answer.Feedback)
		}
	}

	plan := input.ToolName == exitPlanModeTool
	switch {
	case text != "" && plan:
		return planFeedbacked + "\n" + text
	case text != "":
		return deniedFeedback + "\n" + text
	case plan:
		return planRejected
	default:
		return deniedReason
	}
}

// The approval choices helios draws over the terminal. They are compared by
// value when the answer comes back, so the label and its meaning cannot drift
// apart the way an index and a list can.
const (
	allowOnce   = "Allow once"
	allowAlways = "Allow, and don't ask again"
	denyChoice  = "Deny"
)

// showPermissionPrompt paints the approval over the session's terminal so the
// person sitting at it can answer, and returns the function that takes it down.
//
// A plan gets no box. The CLI draws its own dialog for one — the mode rows, the
// feedback row and all — and painting over it cost more than it gave: the two
// boxes composite into one unreadable screen, which is also the screen helios
// reads back when it presses a row for the phone. The person at the keyboard
// answers the CLI directly; the phone still gets its card.
func showPermissionPrompt(ctx *provider.HookContext, input *hookInput, notifID string) func() {
	if input.ToolName == exitPlanModeTool {
		return func() {}
	}
	p := permissionPrompt(input)
	return showPrompt(ctx, input.SessionID, p, func(a hitl.Answer) {
		resolvePermissionFromTerminal(ctx, notifID, p.Choices, a)
	})
}

// permissionPrompt is the box a tool's approval gets.
func permissionPrompt(input *hookInput) hitl.Prompt {
	choices := []string{allowOnce, denyChoice}
	// "Don't ask again" is only offerable when the CLI told us what rule it
	// would write; there is nothing to apply otherwise.
	if len(input.PermissionSuggestions) > 0 {
		choices = []string{allowOnce, allowAlways, denyChoice}
	}
	return hitl.Prompt{
		Title:   input.ToolName,
		Body:    []string{summarizeToolInput(input.ToolInput)},
		Choices: choices,
	}
}

// showPrompt paints a helios modal over a session's terminal and returns the
// function that takes it down.
//
// A session with no terminal to paint on is not a failure: the notification is
// already on the phone, which until now was the only surface that could answer
// anything at all. Every caller defers the returned function, so it is always
// safe to call.
func showPrompt(ctx *provider.HookContext, sessionID string, p hitl.Prompt, onAnswer func(hitl.Answer)) func() {
	release, err := ctx.HITL.Ask(sessionID, p, onAnswer)
	if err != nil {
		if !errors.Is(err, hitl.ErrNoTerminal) {
			log.Printf("hook: show %q prompt for %s: %v", p.Title, sessionID, err)
		}
		return func() {}
	}
	return release
}

// resolvePermissionFromTerminal turns a terminal answer into the Decision the
// phone would have produced and resolves it through the manager, so which
// surface won is decided in exactly one place.
func resolvePermissionFromTerminal(ctx *provider.HookContext, notifID string, choices []string, a hitl.Answer) {
	decision := terminalDecision(choices, a)
	if err := ctx.Mgr.Resolve(notifID, decision, "terminal"); err != nil &&
		!errors.Is(err, store.ErrAlreadyResolved) {
		log.Printf("hook: resolve permission %s from the terminal: %v", notifID, err)
	}
}

// terminalDecision reads an answer off the overlay. Anything it does not
// recognise — escape, a row that is gone, a prompt that changed under it —
// denies, because the safe reading of an unclear answer is no.
func terminalDecision(choices []string, a hitl.Answer) notifications.Decision {
	// Text first: a typed answer carries Index -1, so indexing choices with it
	// would read off the front of the list.
	if text := strings.TrimSpace(a.Text); text != "" {
		return deniedWithFeedback(text)
	}
	if a.Cancelled() || a.Index < 0 || a.Index >= len(choices) {
		return notifications.Decision{Status: "denied"}
	}

	switch choices[a.Index] {
	case allowOnce:
		return notifications.Decision{Status: "approved"}
	case allowAlways:
		// The suggestions are a list, and the CLI puts the one it would apply
		// first. Same index the phone's "don't ask again" sends.
		return notifications.Decision{
			Status:   "approved",
			Response: json.RawMessage(`{"apply_permission":0}`),
		}
	}
	return notifications.Decision{Status: "denied"}
}

// ==================== AskUserQuestion Hook ====================

func handleQuestion(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "waiting_permission", "AskUserQuestion")
	updateSessionTranscript(ctx, &input)
	renameSessionWindow(ctx, input.SessionID, "waiting_permission", input.CWD)

	notifID := notifications.GenerateNotificationID()
	title := "Claude has a question"
	detail := "Answer required to continue"

	// input.ToolInput is already {"questions": [...]}; splice session_id into it
	// rather than wrapping, which would nest questions under itself and break
	// the mobile card's payload['questions'] accessor.
	payload := map[string]json.RawMessage{}
	if err := json.Unmarshal(input.ToolInput, &payload); err != nil {
		payload = map[string]json.RawMessage{}
	}
	sessionJSON, err := json.Marshal(input.SessionID)
	if err != nil {
		http.Error(w, "failed to encode session id", http.StatusInternalServerError)
		return
	}
	payload["session_id"] = sessionJSON
	payloadJSON, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "failed to encode question payload", http.StatusInternalServerError)
		return
	}
	payloadStr := string(payloadJSON)

	notif := &store.Notification{
		ID:            notifID,
		Source:        "claude",
		SourceSession: input.SessionID,
		CWD:           input.CWD,
		Type:          "claude.question",
		Status:        "pending",
		Title:         &title,
		Detail:        &detail,
		Payload:       &payloadStr,
	}

	if err := ctx.Mgr.CreateNotification(notif); err != nil {
		http.Error(w, "failed to create notification", http.StatusInternalServerError)
		return
	}

	// Reserve the decision slot before publishing, so a client that answers
	// immediately cannot beat this handler to WaitForDecision.
	ctx.Mgr.Register(notifID)

	ctx.Notify("notification", notif)

	if ctx.Report != nil {
		questionText := ""
		var qi map[string]interface{}
		if json.Unmarshal(input.ToolInput, &qi) == nil {
			if q, ok := qi["question"].(string); ok {
				questionText = q
			}
		}
		if questionText == "" {
			questionText = "Answer required to continue"
		}
		ctx.Report(provider.ReportEvent{
			Type:      "question",
			SessionID: input.SessionID,
			CWD:       input.CWD,
			Message:   questionText,
		})
	}

	questions := parseQuestions(input.ToolInput)
	defer showQuestionPrompt(ctx, input.SessionID, notifID, questions)()

	decision := waitForDecision(ctx, notifID, r)
	if decision == nil {
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "active", "QuestionAnswered")
	renameSessionWindow(ctx, input.SessionID, "active", input.CWD)

	writeQuestionAnswer(w, questions, decision)
}

// writeQuestionAnswer hands the answer back to the CLI.
//
// PreToolUse can only allow, deny or ask — there is no "here is the tool's
// result, skip running it" — so the answer rides back as a deny whose reason is
// the answer. Claude reads it and continues in the same turn; see
// docs/specs/36-helios-owned-hitl.md for the measurement.
func writeQuestionAnswer(w http.ResponseWriter, questions []questionSpec, decision *notifications.Decision) {
	type questionResponse struct {
		HookSpecificOutput struct {
			HookEventName            string `json:"hookEventName"`
			PermissionDecision       string `json:"permissionDecision"`
			PermissionDecisionReason string `json:"permissionDecisionReason"`
		} `json:"hookSpecificOutput"`
	}

	resp := questionResponse{}
	resp.HookSpecificOutput.HookEventName = "PreToolUse"
	resp.HookSpecificOutput.PermissionDecision = "deny"
	resp.HookSpecificOutput.PermissionDecisionReason = questionReason(questions, decision)

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		log.Printf("hook: write question answer: %v", err)
	}
}

// ==================== Elicitation Hook ====================

func handleElicitation(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "waiting_permission", "Elicitation")
	updateSessionTranscript(ctx, &input)
	renameSessionWindow(ctx, input.SessionID, "waiting_permission", input.CWD)

	notifID := notifications.GenerateNotificationID()
	title := fmt.Sprintf("%s needs input", input.MCPServerName)
	detail := input.Message

	notifType := "claude.elicitation.form"
	if input.Mode == "url" {
		notifType = "claude.elicitation.url"
	}

	payload := map[string]interface{}{
		"mcp_server_name": input.MCPServerName,
		"message":         input.Message,
		"mode":            input.Mode,
	}
	if len(input.RequestedSchema) > 0 {
		payload["requested_schema"] = json.RawMessage(input.RequestedSchema)
	}
	if input.URL != "" {
		payload["url"] = input.URL
	}
	payloadJSON, _ := json.Marshal(payload)
	payloadStr := string(payloadJSON)

	notif := &store.Notification{
		ID:            notifID,
		Source:        "claude",
		SourceSession: input.SessionID,
		CWD:           input.CWD,
		Type:          notifType,
		Status:        "pending",
		Title:         &title,
		Detail:        &detail,
		Payload:       &payloadStr,
	}

	if err := ctx.Mgr.CreateNotification(notif); err != nil {
		http.Error(w, "failed to create notification", http.StatusInternalServerError)
		return
	}

	// Reserve the decision slot before publishing, so a client that answers
	// immediately cannot beat this handler to WaitForDecision.
	ctx.Mgr.Register(notifID)

	ctx.Notify("notification", notif)

	defer showElicitationPrompt(ctx, &input, notifID)()

	decision := waitForDecision(ctx, notifID, r)
	if decision == nil {
		return
	}

	type elicitationResponse struct {
		HookSpecificOutput struct {
			HookEventName string                 `json:"hookEventName"`
			Action        string                 `json:"action"`
			Content       map[string]interface{} `json:"content,omitempty"`
		} `json:"hookSpecificOutput"`
	}

	resp := elicitationResponse{}
	resp.HookSpecificOutput.HookEventName = "Elicitation"

	if len(decision.Response) > 0 {
		var respData struct {
			Action  string                 `json:"action"`
			Content map[string]interface{} `json:"content,omitempty"`
		}
		if json.Unmarshal(decision.Response, &respData) == nil {
			resp.HookSpecificOutput.Action = respData.Action
			resp.HookSpecificOutput.Content = respData.Content
		} else {
			resp.HookSpecificOutput.Action = "decline"
		}
	} else {
		resp.HookSpecificOutput.Action = "decline"
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

// The elicitation choices helios draws over the terminal.
const (
	elicitContinue = "Continue"
	elicitDecline  = "Decline"
)

// formHint is what the terminal is told about a form elicitation, which it
// cannot fill in.
const formHint = "Answer this from the helios app."

// showElicitationPrompt paints an MCP server's request over the session's
// terminal.
//
// A url elicitation is answerable there: the address is on the screen and
// accepting carries no content. A form is not — its schema is arbitrary and an
// overlay is a list of choices — so the terminal gets the one answer it can
// give, declining, and the form itself stays on the phone. Either way the
// person at the terminal can see why the agent stopped, which is new.
func showElicitationPrompt(ctx *provider.HookContext, input *hookInput, notifID string) func() {
	choices := []string{elicitDecline}
	body := []string{input.Message, formHint}
	if input.Mode == "url" {
		choices = []string{elicitContinue, elicitDecline}
		body = []string{input.Message, input.URL}
	}

	return showPrompt(ctx, input.SessionID, hitl.Prompt{
		Title:   fmt.Sprintf("%s needs input", input.MCPServerName),
		Body:    nonEmpty(body),
		Choices: choices,
	}, func(a hitl.Answer) {
		resolveElicitationFromTerminal(ctx, notifID, choices, a)
	})
}

// resolveElicitationFromTerminal turns a terminal answer into the same Decision
// the phone's accept/decline action produces, so both surfaces resolve the one
// notification and the first answer wins.
func resolveElicitationFromTerminal(ctx *provider.HookContext, notifID string, choices []string, a hitl.Answer) {
	action := "decline"
	status := "denied"
	if !a.Cancelled() && a.Index < len(choices) && choices[a.Index] == elicitContinue {
		action, status = "accept", "answered"
	}
	response, err := json.Marshal(map[string]string{"action": action})
	if err != nil {
		log.Printf("hook: encode elicitation answer for %s: %v", notifID, err)
		return
	}
	decision := notifications.Decision{Status: status, Response: response}
	if err := ctx.Mgr.Resolve(notifID, decision, "terminal"); err != nil &&
		!errors.Is(err, store.ErrAlreadyResolved) {
		log.Printf("hook: resolve elicitation %s from the terminal: %v", notifID, err)
	}
}

// nonEmpty drops blank lines, so an absent message or url does not draw an
// empty row in the box.
func nonEmpty(lines []string) []string {
	out := make([]string, 0, len(lines))
	for _, l := range lines {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	return out
}

// ==================== Status Hooks ====================

func handleStop(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "idle", "Stop")
	updateSessionTranscript(ctx, &input)
	renameSessionWindow(ctx, input.SessionID, "idle", input.CWD)

	// Resolve any pending notifications for this session (approved from CLI).
	// The manager announces each one, so clients drop them without being told
	// separately.
	if _, err := ctx.Mgr.ResolveSession(input.SessionID, "resolved", "claude"); err != nil {
		log.Printf("hook: resolve notifications for %s: %v", input.SessionID, err)
	}

	notifID := notifications.GenerateNotificationID()
	lastDetail := ctx.DB.LastSessionDetail(input.SessionID)
	sess, _ := ctx.DB.GetSession(input.SessionID)
	title := "Session completed"
	detail := sessionContext(input.CWD, sess)
	notif := &store.Notification{
		ID:            notifID,
		Source:        "claude",
		SourceSession: input.SessionID,
		CWD:           input.CWD,
		Type:          "claude.done",
		Status:        "dismissed",
		Title:         &title,
		Detail:        &detail,
	}
	ctx.Mgr.CreateNotification(notif)
	ctx.Notify("notification", notif)

	ctx.Notify("session_status", map[string]interface{}{
		"session_id": input.SessionID,
		"cwd":        input.CWD,
		"status":     "idle",
	})

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "stop",
			SessionID: input.SessionID,
			CWD:       input.CWD,
			Detail:    lastDetail,
		})
	}

	provider.TriggerAutoTitle(ctx, input.SessionID, input.CWD, input.TranscriptPath, ctx.Notify)

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

func handleStopFailure(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "error", "StopFailure")
	updateSessionTranscript(ctx, &input)
	renameSessionWindow(ctx, input.SessionID, "error", input.CWD)

	// A headless run (claude -p, the Agent SDK) has no person watching it, and
	// the program that started it gets the error itself.
	if isHeadless(input.TranscriptPath) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
		return
	}

	notifID := notifications.GenerateNotificationID()
	lastDetail := ctx.DB.LastSessionDetail(input.SessionID)
	sess, _ := ctx.DB.GetSession(input.SessionID)

	errText := lastAPIError(input.TranscriptPath)
	if input.Reason != "" {
		errText = input.Reason
	}
	rate := classifyAPIError(errText)

	title := "Session error"
	if rate.IsRateLimit {
		title = "Rate limit reached"
	}
	// Detail is the error itself. It used to be sessionContext(), which showed
	// the user their own last prompt back and said nothing about what broke.
	detail := errText
	if detail == "" {
		detail = sessionContext(input.CWD, sess)
	}

	payload := map[string]interface{}{
		"session_id":    input.SessionID,
		"error":         errText,
		"is_rate_limit": rate.IsRateLimit,
		"retryable":     true,
	}
	if rate.ResetAt != nil {
		payload["reset_at"] = rate.ResetAt.Format(time.RFC3339)
	}

	notif := &store.Notification{
		ID:            notifID,
		Source:        "claude",
		SourceSession: input.SessionID,
		CWD:           input.CWD,
		Type:          "claude.error",
		Status:        "pending",
		Title:         &title,
		Detail:        &detail,
	}
	if raw, err := json.Marshal(payload); err != nil {
		log.Printf("claude: marshal error payload for %s: %v", input.SessionID, err)
	} else {
		s := string(raw)
		notif.Payload = &s
	}

	if err := ctx.Mgr.CreateNotification(notif); err != nil {
		log.Printf("claude: create error notification for %s: %v", input.SessionID, err)
	} else {
		// Unlike a permission hook there is no CLI request waiting on the
		// answer — the turn is already over. Register only so Resolve has
		// somewhere to deliver, which is what lets the notification clear.
		ctx.Mgr.Register(notifID)
	}
	ctx.Notify("notification", notif)

	ctx.Notify("session_status", map[string]interface{}{
		"session_id": input.SessionID,
		"cwd":        input.CWD,
		"status":     "error",
	})

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "stop_failure",
			SessionID: input.SessionID,
			CWD:       input.CWD,
			Detail:    lastDetail,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

func handleNotification(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	updateSessionTranscript(ctx, &input)

	// idle_prompt fires when Claude returns to its input prompt (e.g. after
	// the user interrupts with Escape/Ctrl+C). Claude does not fire a Stop
	// hook for interrupts, so we transition to idle here.
	if input.HookEventName == "idle_prompt" {
		ctx.DB.UpdateSessionStatus(input.SessionID, "idle", "IdlePrompt")
		renameSessionWindow(ctx, input.SessionID, "idle", input.CWD)
		ctx.Notify("session_status", map[string]interface{}{
			"session_id": input.SessionID,
			"status":     "idle",
		})
		// Escaping out of a question returns Claude to its prompt without a
		// PostToolUse, so this is the only signal that the question is gone.
		// The phone must stop offering to answer it.
		resolveSessionQuestions(ctx, input.SessionID)
	}

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "notification",
			SessionID: input.SessionID,
			CWD:       input.CWD,
			Message:   input.HookEventName,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

func handleSessionStart(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	var transcriptPath *string
	if input.TranscriptPath != "" {
		transcriptPath = &input.TranscriptPath
	}
	var model *string
	if input.Model != "" {
		model = &input.Model
	}

	bindTerminal(ctx, input.SessionID, r.Header.Get(TerminalHeader))
	handle := ""
	if ctx.Terminal != nil {
		handle, _ = ctx.Terminal.Handle(input.SessionID)
	}
	// The agent has reported in, so the trust-dialog watcher can stop.
	if ctx.SessionStarted != nil {
		ctx.SessionStarted(input.SessionID)
	}

	sess := &store.Session{
		SessionID:      input.SessionID,
		Source:         "claude",
		CWD:            input.CWD,
		TranscriptPath: transcriptPath,
		Model:          model,
		Status:         "idle",
		LastEvent:      strPtr("SessionStart"),
	}
	ctx.DB.UpsertSession(sess)
	if host := r.Header.Get(TerminalHeader); host != "" && host != input.SessionID {
		if err := ctx.DB.BindTerminal(input.SessionID, host); err != nil {
			log.Printf("hook: %v", err)
		}
	}
	updateSessionPermissionMode(ctx, &input)

	// Relabel the terminal now that the session is registered.
	renameSessionWindow(ctx, input.SessionID, "idle", input.CWD)

	sseData := map[string]interface{}{
		"session_id": input.SessionID,
		"cwd":        input.CWD,
		"status":     "idle",
		"model":      input.Model,
	}
	if handle != "" {
		sseData["terminal"] = handle
	}
	ctx.Notify("session_status", sseData)

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "session_start",
			SessionID: input.SessionID,
			CWD:       input.CWD,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

func handleSessionEnd(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// SessionEnd fires on process exit AND on /clear. Drop the terminal
	// mapping and mark terminated — the reaper is the safety net for crashes.
	// For /clear, SessionStart fires immediately after and re-registers.
	if ctx.Terminal != nil {
		ctx.Terminal.Forget(input.SessionID)
	}

	// Unless helios stopped the agent itself to reclaim memory. The exit is
	// then ours, not the user's, and the session is cold rather than over:
	// leaving the status alone is what lets the next prompt wake it as itself.
	// Terminated stamps ended_at and reads as archived. See
	// docs/specs/42-cold-sessions.md.
	if evicter, ok := ctx.Terminal.(backend.Evicter); ok && evicter.EvictedRecently(input.SessionID) {
		ctx.Notify("session_updated", map[string]interface{}{"session_id": input.SessionID})
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
		return
	}

	// /clear ends the conversation, not the agent: it carries on in the same
	// terminal under a new id. Saying so is what keeps the host from being
	// taken for a leftover of a terminated session.
	event := "SessionEnd"
	if input.Reason == "clear" {
		event = store.ClearedEvent
	}
	if err := ctx.DB.UpdateSessionStatus(input.SessionID, "terminated", event); err != nil {
		log.Printf("hook: mark %s terminated: %v", input.SessionID, err)
	}
	// Nobody can retry a turn in a session that is over.
	resolveSessionErrors(ctx, input.SessionID)
	ctx.Notify("session_status", map[string]interface{}{
		"session_id": input.SessionID,
		"status":     "terminated",
	})

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "session_end",
			SessionID: input.SessionID,
			CWD:       input.CWD,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

// ==================== Helpers ====================

// terminalAliaser is a backend that can run a session in a host named for
// another session.
type terminalAliaser interface {
	Alias(sessionID, hostID string) error
}

// bindTerminal tells the backend that a session runs in the host named host,
// when that is not the session's own. /clear is how that happens: the agent
// keeps its terminal and reports in under a new id.
func bindTerminal(ctx *provider.HookContext, sessionID, host string) {
	if host == "" || host == sessionID {
		return
	}
	aliaser, ok := ctx.Terminal.(terminalAliaser)
	if !ok {
		return
	}
	if err := aliaser.Alias(sessionID, host); err != nil {
		log.Printf("hook: bind %s to terminal %s: %v", sessionID, host, err)
	}
}

// decisionTimeout is how long a blocking hook waits for a human to answer on
// some surface. Every blocking hook uses it, and the CLI's own hook timeout is
// derived from it below.
const decisionTimeout = 5 * time.Minute

// HookTimeoutSeconds is what the CLI is told to wait for a blocking hook. It
// clears decisionTimeout by a margin on purpose: helios has to be the one that
// gives up first, or the CLI abandons a hook that is still holding a prompt on
// screen and the two race to decide what happened.
const HookTimeoutSeconds = int((decisionTimeout + 30*time.Second) / time.Second)

func waitForDecision(ctx *provider.HookContext, notifID string, r *http.Request) *notifications.Decision {
	timer := time.NewTimer(decisionTimeout)
	defer timer.Stop()

	decisionCh := make(chan notifications.Decision, 1)
	go func() {
		decision, err := ctx.Mgr.WaitForDecision(notifID)
		if err != nil {
			decisionCh <- notifications.Decision{Status: "denied"}
			return
		}
		decisionCh <- decision
	}()

	select {
	case decision := <-decisionCh:
		return &decision
	case <-timer.C:
		ctx.Mgr.CancelPending(notifID)
		denied := notifications.Decision{Status: "denied"}
		return &denied
	case <-r.Context().Done():
		ctx.Mgr.CancelPendingFromClaude(notifID)
		return nil
	}
}

// ==================== Activity Hooks ====================

func handlePromptSubmit(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "active", "UserPromptSubmit")
	updateSessionTranscript(ctx, &input)
	updateSessionPermissionMode(ctx, &input)
	renameSessionWindow(ctx, input.SessionID, "active", input.CWD)
	// A new prompt is the user moving on from the turn that failed.
	resolveSessionErrors(ctx, input.SessionID)

	if input.Message != "" {
		ctx.DB.UpdateSessionLastUserMessage(input.SessionID, input.Message)
	}

	ctx.Notify("session_status", map[string]interface{}{
		"session_id":        input.SessionID,
		"status":            "active",
		"last_user_message": input.Message,
	})

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "prompt_submit",
			SessionID: input.SessionID,
			CWD:       input.CWD,
			Message:   input.Message,
		})
	}

	// Last, so a caller woken by this has the status and the message already
	// written rather than racing them.
	if ctx.PromptSubmitted != nil {
		ctx.PromptSubmitted(input.SessionID)
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

// askUserQuestionTool is the tool whose PreToolUse has a dedicated handler.
const askUserQuestionTool = "AskUserQuestion"

// resolveSessionQuestions clears a session's pending claude.question
// notifications, whichever surface answered. The manager tells clients.
//
// Narrowed to the one type rather than resolving the whole session, which
// would also clear a permission request the session is still waiting on.
func resolveSessionQuestions(ctx *provider.HookContext, sessionID string) {
	if _, err := ctx.Mgr.ResolveSessionByType(sessionID, "claude.question", "resolved", "claude"); err != nil {
		log.Printf("hook: resolve questions for %s: %v", sessionID, err)
	}
}

// resolveSessionErrors retracts the session's error notification once it no
// longer describes the session. Left pending, it is offered again to every
// client that reconnects, so a phone shows it as new days later.
func resolveSessionErrors(ctx *provider.HookContext, sessionID string) {
	if _, err := ctx.Mgr.ResolveSessionByType(sessionID, "claude.error", "resolved", "claude"); err != nil {
		log.Printf("hook: resolve errors for %s: %v", sessionID, err)
	}
}

// resolveToolPermissions retracts the pending permission card for a tool call
// that has finished, whichever surface answered it.
//
// Answering in the CLI leaves no trace the daemon can see: the permission hook
// stays blocked on a request Claude has stopped waiting for, so the card
// outlived the decision by as long as the turn had left to run — minutes of a
// phone and a desktop offering to approve something already approved. A
// PostToolUse for the tool is the missing evidence: the tool ran, so the
// question is settled.
//
// Matched by tool name because a turn can have several calls in flight, and
// clearing the session's cards wholesale would retract one still being waited
// on.
func resolveToolPermissions(ctx *provider.HookContext, sessionID, toolName string) {
	if toolName == "" {
		return
	}
	pending, err := ctx.Mgr.ListNotifications("claude", "pending", "claude.permission")
	if err != nil {
		log.Printf("hook: list pending permissions for %s: %v", sessionID, err)
		return
	}
	for i := range pending {
		notif := &pending[i]
		if notif.SourceSession != sessionID || permissionToolName(notif) != toolName {
			continue
		}
		// The same call the blocked handler makes when Claude drops the
		// request, so a decision that arrives late still finds the slot gone.
		ctx.Mgr.CancelPendingFromClaude(notif.ID)
	}
}

func permissionToolName(notif *store.Notification) string {
	if notif.Payload == nil {
		return ""
	}
	var payload struct {
		ToolName string `json:"tool_name"`
	}
	if err := json.Unmarshal([]byte(*notif.Payload), &payload); err != nil {
		return ""
	}
	return payload.ToolName
}

func handleToolPre(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	// AskUserQuestion has a dedicated hook that sets waiting_permission. The
	// "*" PreToolUse matcher fires for it too, and writing "active" here is
	// what used to erase that status a millisecond after it was set.
	if input.ToolName == askUserQuestionTool {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{}`)
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "active", "PreToolUse:"+input.ToolName)
	updateSessionTranscript(ctx, &input)

	ctx.Notify("session_status", map[string]interface{}{
		"session_id": input.SessionID,
		"status":     "active",
		"last_event": "PreToolUse:" + input.ToolName,
	})

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "tool_pre",
			SessionID: input.SessionID,
			CWD:       input.CWD,
			ToolName:  input.ToolName,
			ToolInput: summarizeToolInput(input.ToolInput),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

func handleToolPost(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "active", "PostToolUse:"+input.ToolName)
	updateSessionTranscript(ctx, &input)
	pokeFiles(ctx)

	// The tool finished, so the question is answered. Retract the notification
	// on every other surface. Which side answered does not matter.
	if input.ToolName == askUserQuestionTool {
		resolveSessionQuestions(ctx, input.SessionID)
	}
	resolveToolPermissions(ctx, input.SessionID, input.ToolName)

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "tool_post",
			SessionID: input.SessionID,
			CWD:       input.CWD,
			ToolName:  input.ToolName,
			ToolInput: summarizeToolInput(input.ToolInput),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

func handleToolPostFailure(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "active", "PostToolUseFailure:"+input.ToolName)
	updateSessionTranscript(ctx, &input)
	// A command that failed at step nine still wrote at steps one to eight, and
	// the watcher decides for itself whether anything actually moved.
	pokeFiles(ctx)
	// A tool that ran and failed was still permitted by somebody.
	resolveToolPermissions(ctx, input.SessionID, input.ToolName)

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "tool_post_failure",
			SessionID: input.SessionID,
			CWD:       input.CWD,
			ToolName:  input.ToolName,
			ToolInput: summarizeToolInput(input.ToolInput),
		})
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

// ==================== Compaction Hooks ====================

func handlePreCompact(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "compacting", "PreCompact")
	updateSessionTranscript(ctx, &input)
	renameSessionWindow(ctx, input.SessionID, "compacting", input.CWD)

	ctx.Notify("session_status", map[string]interface{}{
		"session_id": input.SessionID,
		"status":     "compacting",
	})

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "compact_pre",
			SessionID: input.SessionID,
			CWD:       input.CWD,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

func handlePostCompact(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ctx.DB.UpdateSessionStatus(input.SessionID, "active", "PostCompact")
	updateSessionTranscript(ctx, &input)
	renameSessionWindow(ctx, input.SessionID, "active", input.CWD)

	ctx.Notify("session_status", map[string]interface{}{
		"session_id": input.SessionID,
		"status":     "active",
	})

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "compact_post",
			SessionID: input.SessionID,
			CWD:       input.CWD,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

// ==================== Subagent Hooks ====================

func handleSubagentStart(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	sub := &store.Subagent{
		AgentID:         input.AgentID,
		ParentSessionID: input.SessionID,
		Status:          "active",
	}
	if input.AgentType != "" {
		sub.AgentType = &input.AgentType
	}
	if input.Description != "" {
		sub.Description = &input.Description
	}
	ctx.DB.CreateSubagent(sub)

	ctx.Notify("subagent_status", map[string]interface{}{
		"agent_id":          input.AgentID,
		"parent_session_id": input.SessionID,
		"agent_type":        input.AgentType,
		"description":       input.Description,
		"status":            "active",
	})

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "subagent_start",
			SessionID: input.SessionID,
			CWD:       input.CWD,
			AgentType: input.AgentType,
			Detail:    input.Description,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

func handleSubagentStop(ctx *provider.HookContext, w http.ResponseWriter, r *http.Request, raw json.RawMessage) {
	var input hookInput
	if err := json.Unmarshal(raw, &input); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}

	ctx.DB.UpdateSubagentStatus(input.AgentID, "completed")

	ctx.Notify("subagent_status", map[string]interface{}{
		"agent_id":          input.AgentID,
		"parent_session_id": input.SessionID,
		"status":            "completed",
	})

	if ctx.Report != nil {
		ctx.Report(provider.ReportEvent{
			Type:      "subagent_stop",
			SessionID: input.SessionID,
			CWD:       input.CWD,
		})
	}

	w.Header().Set("Content-Type", "application/json")
	fmt.Fprint(w, `{}`)
}

// ==================== Helpers ====================

// updateSessionTranscript updates the transcript_path if provided in the hook input.
func updateSessionTranscript(ctx *provider.HookContext, input *hookInput) {
	if input.TranscriptPath != "" {
		ctx.DB.UpdateSessionTranscriptPath(input.SessionID, input.TranscriptPath)
	}
}

// updateSessionPermissionMode records the mode the agent says it is in.
//
// This is the only authoritative source: the user can change the mode with
// Shift+Tab in the terminal at any time, and nothing else tells us. Waking a
// cold session replays the stored mode, so a stale value here would silently
// undo a switch the user made by hand.
func updateSessionPermissionMode(ctx *provider.HookContext, input *hookInput) {
	if !ValidPermissionMode(input.PermissionMode) {
		return
	}
	if err := ctx.DB.UpdateSessionPermissionMode(input.SessionID, input.PermissionMode); err != nil {
		log.Printf("claude: record permission mode for %s: %v", input.SessionID, err)
	}
}

// renameSessionWindow relabels a session's terminal to match its status.
func renameSessionWindow(ctx *provider.HookContext, sessionID, status, cwd string) {
	if ctx.Terminal == nil || !ctx.Terminal.Alive(sessionID) {
		return
	}
	sess, _ := ctx.DB.GetSession(sessionID)
	label := ""
	if sess != nil {
		label = sess.Label(30)
	}
	if err := ctx.Terminal.Rename(sessionID, backend.DisplayName(status, cwd, label)); err != nil {
		log.Printf("hook: rename terminal for %s: %v", sessionID, err)
	}
}

// killSessionWindow terminates a session's terminal.
func killSessionWindow(ctx *provider.HookContext, sessionID string) {
	if ctx.Terminal == nil {
		return
	}
	if err := ctx.Terminal.Kill(sessionID); err != nil {
		log.Printf("hook: kill terminal for %s: %v", sessionID, err)
	}
}

func strPtr(s string) *string {
	return &s
}

// pokeFiles tells the daemon a tool just ran, so now is a good time to check
// the paths clients are watching. No path is passed and no tool input is read:
// working out which tools write, in which provider, is exactly the coupling the
// digest exists to avoid. See docs/specs/54-file-change-events.md.
func pokeFiles(ctx *provider.HookContext) {
	if ctx.FilesTouched != nil {
		ctx.FilesTouched()
	}
}

func summarizeToolInput(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return string(raw)
	}
	if cmd, ok := m["command"].(string); ok {
		if len(cmd) > 100 {
			return cmd[:100] + "..."
		}
		return cmd
	}
	// A plan is markdown, and its first heading is the title someone reading a
	// push notification needs. Raw JSON cut at 100 characters is not.
	if plan, ok := m["plan"].(string); ok {
		return planHeadline(plan)
	}
	if len(raw) > 100 {
		return string(raw[:100]) + "..."
	}
	return string(raw)
}

// sessionContext builds the notification body from cwd and session info.
// Format: "opal-app: Fix auth bug" (title) or "opal-app: can you fix login" (last user message)
func sessionContext(cwd string, sess *store.Session) string {
	project := filepath.Base(cwd)
	if sess != nil {
		if label := sess.Label(80); label != "" {
			return fmt.Sprintf("%s: %s", project, label)
		}
	}
	return project
}
