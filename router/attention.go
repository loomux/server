package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/targets"
)

// answerSettle is how long an agent's pane must stay unchanged, after an
// answer that ends its turn without a completion signal (a denied
// permission, a cancelled question), for the turn to count as over
// (LOOM-97).
const answerSettle = 3 * time.Second

// needsAttention handles an agent stopped at a prompt (LOOM-97); from is
// the task's status before the wait that found it (LOOM-262: a task whose
// status changed meanwhile is left as it is, the turn ending with
// orchestrator.ErrStatusChanged). A
// sign-in screen fails the task fast with login_required — Loomux never
// signs an agent in — keeping the pane so a human can attach and finish
// the login. A usage-limit error (LOOM-109) fails it with
// agent_rate_limited, saying when the limit resets, and an API error the
// agent stopped on (LOOM-253) with agent_api_error, quoting it. Anything
// else leaves the task needs-attention with the
// prompt recorded, and the reply shows the prompt and how to answer it;
// the conversation's next message is the answer (answerAttention).
func (r *Router) needsAttention(ctx context.Context, log *slog.Logger, task *registry.Task, from registry.TaskStatus, message string,
	a *registry.Attention) (string, error) {
	cleanupCtx := context.WithoutCancel(ctx)
	targetName := r.targetNameFor(cleanupCtx, task)
	if a.Kind == registry.AttentionLogin {
		reason := fmt.Sprintf("agent %q on %s isn't signed in", task.AgentType, targetName)
		if err := r.orch.Fail(cleanupCtx, task.ID, from, registry.TaskFailure{
			Class: registry.ErrorClassLoginRequired, Reason: reason, OutputTail: a.Detail,
		}); errors.Is(err, orchestrator.ErrStatusChanged) {
			return "", fmt.Errorf("router: dispatch: %w", err)
		} else if err != nil {
			log.Error("agent dispatch cleanup failed", "task_id", task.ID, "error", err)
		}
		log.Warn("agent needs a login", "task_id", task.ID)
		pane := targets.AttachCommand(r.tmuxSocket, task.TmuxSession)
		// The sign-in session (LOOM-316) is at the CLI's login step, where
		// the task's pane may only show an error ("Please run /login").
		if signIn, alternative := r.signInAfterScreen(cleanupCtx, task, a); signIn != "" {
			return "", &classedError{class: registry.ErrorClassLoginRequired, msg: fmt.Sprintf(
				"router: dispatch: %s (it shows %q). Loomux doesn't sign agents in, but it opened the sign-in on %s: "+
					"attach with `%s` and finish the login there (this task's pane is kept too: `%s`)%s, "+
					"then send your message again",
				reason, a.Detail, targetName, signIn, pane, alternative)}
		}
		return "", &classedError{class: registry.ErrorClassLoginRequired, msg: fmt.Sprintf(
			"router: dispatch: %s (it shows %q). Loomux doesn't sign agents in: attach on %s with "+
				"`%s` and finish the login there, or store an API key credential for %s, then send your message again",
			reason, a.Detail, targetName, pane, task.AgentType)}
	}
	if a.Kind == registry.AttentionUsageLimit {
		reason := fmt.Sprintf("agent %q on %s hit its usage limit", task.AgentType, targetName)
		if a.Resets != "" {
			reason += ", resets " + a.Resets
		}
		if err := r.orch.Fail(cleanupCtx, task.ID, from, registry.TaskFailure{
			Class: registry.ErrorClassAgentRateLimited, Reason: reason, OutputTail: a.Detail,
		}); errors.Is(err, orchestrator.ErrStatusChanged) {
			return "", fmt.Errorf("router: dispatch: %w", err)
		} else if err != nil {
			log.Error("agent dispatch cleanup failed", "task_id", task.ID, "error", err)
		}
		log.Warn("agent hit its usage limit", "task_id", task.ID, "resets", a.Resets)
		r.noteRateLimit(cleanupCtx, task, a.Resets)
		return "", &classedError{class: registry.ErrorClassAgentRateLimited, msg: fmt.Sprintf(
			"router: dispatch: %s (it shows %q). Send your message again after the reset, or "+
				"ask for a different agent", reason, a.Detail)}
	}
	if a.Kind == registry.AttentionAPIError {
		reason := fmt.Sprintf("agent %q on %s stopped on an API error", task.AgentType, targetName)
		if err := r.orch.Fail(cleanupCtx, task.ID, from, registry.TaskFailure{
			Class: registry.ErrorClassAgentAPIError, Reason: reason, OutputTail: a.Detail,
		}); errors.Is(err, orchestrator.ErrStatusChanged) {
			return "", fmt.Errorf("router: dispatch: %w", err)
		} else if err != nil {
			log.Error("agent dispatch cleanup failed", "task_id", task.ID, "error", err)
		}
		log.Warn("agent stopped on an API error", "task_id", task.ID)
		return "", &classedError{class: registry.ErrorClassAgentAPIError, msg: fmt.Sprintf(
			"router: dispatch: %s (it shows %q). Send your message again, rephrase it, or "+
				"ask for a different agent", reason, a.Detail)}
	}
	if err := r.orch.NeedAttention(ctx, task.ID, from, a); err != nil {
		return "", fmt.Errorf("router: dispatch: %w", err)
	}
	reply := describeAttention(task.AgentType, targetName, a)
	if err := r.logTurn(ctx, task.ConversationID, task.ID, message, reply); err != nil {
		return "", fmt.Errorf("router: dispatch: %w", err)
	}
	log.Info("agent needs attention", "task_id", task.ID, "attention_kind", string(a.Kind))
	return reply, nil
}

// describeAttention is the chat reply for a prompt: what the agent asks,
// its options, and how to answer.
func describeAttention(agentType, targetName string, a *registry.Attention) string {
	var b strings.Builder
	switch a.Kind {
	case registry.AttentionPermission:
		fmt.Fprintf(&b, "%s on %s needs your approval", agentType, targetName)
	case registry.AttentionTrust:
		fmt.Fprintf(&b, "%s on %s asks whether to trust this folder", agentType, targetName)
	default:
		fmt.Fprintf(&b, "%s on %s is asking you something", agentType, targetName)
	}
	b.WriteString(".\n")
	if a.Title != "" {
		fmt.Fprintf(&b, "\n%s", a.Title)
	}
	if a.Detail != "" {
		for _, l := range strings.Split(a.Detail, "\n") {
			fmt.Fprintf(&b, "\n    %s", l)
		}
	}
	if a.Question != "" {
		fmt.Fprintf(&b, "\n%s", a.Question)
	}
	for i, o := range a.Options {
		fmt.Fprintf(&b, "\n  %d. %s", i+1, o.Label)
		if o.Description != "" {
			fmt.Fprintf(&b, " (%s)", o.Description)
		}
	}
	b.WriteString("\n\n")
	switch a.Kind {
	case registry.AttentionPermission:
		b.WriteString(`Reply "approve" or "deny", pick an option by its number, or say what it should do instead.`)
	case registry.AttentionTrust:
		b.WriteString(`Reply "approve" to trust it or "deny" (the agent then exits).`)
	default:
		b.WriteString("Reply with an option's number, or type your own answer.")
	}
	return b.String()
}

// attentionTask is conversationID's task stopped at a prompt, if any.
func (r *Router) attentionTask(ctx context.Context, conversationID string) (*registry.Task, error) {
	tasks, err := r.store.ListTasks(ctx)
	if err != nil {
		return nil, err
	}
	var found *registry.Task
	for _, t := range tasks {
		if t.ConversationID == conversationID && t.Status == registry.TaskStatusNeedsAttention && t.Attention != nil &&
			(found == nil || t.UpdatedAt.After(found.UpdatedAt)) {
			found = t
		}
	}
	return found, nil
}

// answerAttention takes message as the answer to the prompt task is
// stopped at (LOOM-97): it types the matching keys into the pane and
// carries on with the turn from there, as awaitTurn. handled is false
// when the prompt can no longer be answered — its session is gone — and
// the message should be routed as any other; or, with an error, when the
// message was refused before it reached the pane, which leaves the task
// as it was.
func (r *Router) answerAttention(ctx context.Context, log *slog.Logger, task *registry.Task, message string,
	start time.Time) (reply string, handled bool, err error) {
	log = log.With("workspace_id", task.WorkspaceID, "task_id", task.ID, "agent_type", task.AgentType)
	failClass := registry.ErrorClassInternal
	defer func() {
		if handled {
			r.failTurnOnError(ctx, log, task.ID, failClass, err)
		}
	}()

	live, err := r.sessionIsLive(ctx, task)
	if err != nil {
		if ctx.Err() == nil {
			// Unknown is not gone (LOOM-318), and nothing was typed: the
			// task stays at its prompt, to be answered once its target is
			// back. Not when the turn itself was stopped: that ends it.
			err = fmt.Errorf("%w: %w", errSessionUnknown, err)
		}
		return "", true, fmt.Errorf("router: answer prompt: %w", err)
	}
	if !live {
		if err := r.orch.Fail(ctx, task.ID, task.Status, registry.TaskFailure{
			Class: registry.ErrorClassSessionLost, Reason: "session no longer exists",
		}); err != nil {
			return "", true, fmt.Errorf("router: answer prompt: %w", err)
		}
		log.Info("prompt's session is gone; routing the message instead")
		return "", false, nil
	}
	// Only a live agent is held to the persona it runs as (LOOM-350): a
	// dead one was failed above and the message routed, so its relaunch
	// runs as asked (review of #607). Refused, the open task is left as
	// it was: not handled, so the guard above doesn't fail it.
	if err := checkPersonaForTask(ctx, task); err != nil {
		return "", false, err
	}

	style := defaultAnswerStyle
	if entry, err := r.agentTypes.Get(task.AgentType); err == nil {
		style = entry.answerStyle(task.Attention)
	}
	plan, problem := planAnswerWith(task.Attention, parseAnswer(message), style)
	if problem != "" {
		// Not an answer this prompt takes: say so, and keep waiting.
		if err := r.logTurn(ctx, task.ConversationID, task.ID, message, problem); err != nil {
			return "", true, fmt.Errorf("router: answer prompt: %w", err)
		}
		return problem, true, nil
	}

	failClass = registry.ErrorClassSendFailed
	exec, err := r.executorFor(ctx, task)
	if err != nil {
		return "", true, fmt.Errorf("router: answer prompt: %w", err)
	}
	for _, s := range plan.steps {
		if s.text != "" {
			err = exec.SendKeys(ctx, task.TmuxSession, s.text, false)
		} else {
			err = exec.SendKey(ctx, task.TmuxSession, s.key)
		}
		if err != nil {
			return "", true, r.takenOverOr(ctx, task.ID, fmt.Errorf("router: answer prompt: send keys: %w", err))
		}
	}
	if err := r.orch.Resume(ctx, task.ID); err != nil {
		return "", true, fmt.Errorf("router: answer prompt: %w", err)
	}
	log.Info("prompt answered", "answer", plan.answer)

	turnCtx := ctx
	if plan.settle {
		turnCtx = orchestrator.WithSettle(ctx, answerSettle)
	}
	if plan.followUp != "" {
		// The answer ended the turn (a denied permission); the user's
		// words are the next one, once the agent is ready for them.
		failClass = registry.ErrorClassWaitFailed
		if err := r.orch.WaitForCompletion(turnCtx, task.ID); err != nil {
			return "", true, fmt.Errorf("router: answer prompt: wait for the agent: %w", err)
		}
		failClass = registry.ErrorClassSendFailed
		if err := r.orch.SendMessage(ctx, task.ID, plan.followUp); err != nil {
			return "", true, fmt.Errorf("router: answer prompt: send message: %w", err)
		}
		turnCtx = ctx
	}
	reply, err = r.awaitTurn(turnCtx, log, task, message, start, &failClass)
	return reply, true, err
}

// failTurnOnError fails taskID when a turn on it ended in err and left it
// non-terminal (LOOM-77), so no error path leaves a task running with
// nothing recorded — unless a human has taken the task over, its status
// changed while the turn ran (LOOM-262: it is no longer the turn's), or
// the server is shutting down underneath the turn (LOOM-80: the agent may
// still finish, and startup reconciliation can pick the task back up).
func (r *Router) failTurnOnError(ctx context.Context, log *slog.Logger, taskID string, class registry.ErrorClass, err error) {
	var unavailable *AgentUnavailableError
	if err == nil || errors.As(err, &unavailable) {
		return
	}
	log.Error("agent dispatch failed", "task_id", taskID, "error", err)
	if taskID == "" || errors.Is(err, orchestrator.ErrHumanTakeover) || errors.Is(err, orchestrator.ErrStatusChanged) ||
		errors.Is(err, errSessionUnknown) {
		return
	}
	if ClassifyError(err) == registry.ErrorClassMessageTooLarge {
		// Refused before anything reached the pane (LOOM-111).
		return
	}
	if errors.Is(context.Cause(ctx), orchestrator.ErrInterrupted) {
		return
	}
	cleanupCtx := context.WithoutCancel(ctx)
	cur, gerr := r.store.GetTask(cleanupCtx, taskID)
	if gerr != nil || isTerminal(cur.Status) || cur.Status == registry.TaskStatusHumanTakeover {
		return
	}
	// Cancelled by the user (LOOM-99): that's the turn's end, and its
	// agent mustn't carry on unsupervised. The pane is kept to inspect.
	failure := taskFailure(class, err, "")
	cancelled := errors.Is(context.Cause(ctx), orchestrator.ErrCancelled)
	if cancelled {
		failure = registry.TaskFailure{Class: registry.ErrorClassCancelled, Reason: "cancelled by the user"}
	}
	ferr := r.orch.Fail(cleanupCtx, taskID, cur.Status, failure)
	if errors.Is(ferr, orchestrator.ErrStatusChanged) {
		// Changed since cur was read: left as it is, and its pane isn't
		// ours to interrupt.
		return
	}
	if ferr != nil {
		log.Error("agent dispatch cleanup failed", "task_id", taskID, "error", ferr)
	}
	if cancelled {
		r.interruptAgent(cleanupCtx, cur)
	}
}

// targetNameFor is the name of the target task's workspace is on — its
// name, never its host: what's built from it is also logged.
func (r *Router) targetNameFor(ctx context.Context, task *registry.Task) string {
	if ws, err := r.store.GetWorkspace(ctx, task.WorkspaceID); err == nil {
		if target, err := r.store.GetTarget(ctx, ws.TargetID); err == nil {
			return target.Name
		}
	}
	return "its target"
}

// answerKind is what a message says to do with a prompt.
type answerKind int

const (
	answerReply answerKind = iota
	answerApprove
	answerDeny
	answerOption
)

type attentionAnswer struct {
	kind   answerKind
	option int // 1-based, for answerOption
	text   string
}

var (
	approveWords = []string{"yes", "y", "approve", "approved", "allow", "ok", "okay", "go ahead", "proceed", "sure", "yes please", "do it"}
	denyWords    = []string{"no", "n", "deny", "denied", "reject", "don't", "do not", "stop", "cancel", "no thanks"}
)

// parseAnswer reads a message as an answer to a prompt: a yes or no
// word, an option's number, or anything else as the user's own words.
// Deterministic on purpose — the routing model plays no part in what
// keys reach an agent's prompt.
func parseAnswer(message string) attentionAnswer {
	text := strings.TrimSpace(message)
	word := strings.TrimRight(strings.ToLower(text), ".! ")
	for _, w := range approveWords {
		if word == w {
			return attentionAnswer{kind: answerApprove}
		}
	}
	for _, w := range denyWords {
		if word == w {
			return attentionAnswer{kind: answerDeny}
		}
	}
	if n, err := strconv.Atoi(word); err == nil {
		return attentionAnswer{kind: answerOption, option: n}
	}
	return attentionAnswer{kind: answerReply, text: text}
}

// keyStep is one thing typed into a pane: a named key, or literal text.
type keyStep struct {
	key  string
	text string
}

type answerPlan struct {
	answer string // for the log: approve, deny, option N, reply
	steps  []keyStep
	// settle: the answer may end the turn without a completion signal.
	settle bool
	// followUp is sent as the next turn once the answer's turn is over.
	followUp string
}

// planAnswer is planAnswerWith Claude Code's and Codex's answer style.
func planAnswer(a *registry.Attention, ans attentionAnswer) (plan answerPlan, problem string) {
	return planAnswerWith(a, ans, defaultAnswerStyle)
}

// answerStyle is how an agent's prompts are answered: the keys that move
// the cursor, and the option labels (lower-cased prefixes, each list
// tried in order) that approve, deny, and take the user's own words.
type answerStyle struct {
	prev, next string
	labels     PromptLabels
}

// defaultAnswerStyle is Claude Code's and Codex's: a list moved with Up
// and Down, "Yes", "No" and "Type something".
var defaultAnswerStyle = answerStyle{prev: "Up", next: "Down", labels: defaultPromptLabels}

var defaultPromptLabels = PromptLabels{Approve: []string{"yes"}, Deny: []string{"no"}, OwnWords: []string{"type something"}}

// hasLabelPrefix reports whether label (lower-cased) starts with one of
// prefixes.
func hasLabelPrefix(label string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(label, p) {
			return true
		}
	}
	return false
}

// planAnswerWith works out the keys that answer a with ans. Prompts are
// option lists with a cursor, in Claude Code, Codex and opencode, so an
// option is chosen by moving the cursor to it with style's keys and
// pressing Enter. A non-empty problem is the reply when ans isn't an
// answer a takes.
func planAnswerWith(a *registry.Attention, ans attentionAnswer, style answerStyle) (plan answerPlan, problem string) {
	prev, next := style.prev, style.next
	approveLabels, denyLabels, ownWordsLabels := style.labels.Approve, style.labels.Deny, style.labels.OwnWords
	find := func(prefixes []string) int {
		for _, p := range prefixes {
			for i, o := range a.Options {
				if strings.HasPrefix(strings.ToLower(o.Label), p) {
					return i
				}
			}
		}
		return -1
	}
	choose := func(i int) []keyStep {
		return append(moveCursorKeys(a.Selected, i, prev, next), keyStep{key: "Enter"})
	}
	deny := func() []keyStep {
		if i := find(denyLabels); i >= 0 {
			return choose(i)
		}
		return []keyStep{{key: "Escape"}}
	}
	switch ans.kind {
	case answerApprove:
		i := find(approveLabels)
		if i < 0 {
			return plan, "That prompt has no option to approve. Pick one by its number."
		}
		return answerPlan{answer: "approve", steps: choose(i)}, ""
	case answerDeny:
		return answerPlan{answer: "deny", steps: deny(), settle: true}, ""
	case answerOption:
		if ans.option < 1 || ans.option > len(a.Options) {
			return plan, fmt.Sprintf("There's no option %d. Pick one from 1 to %d.", ans.option, len(a.Options))
		}
		label := strings.ToLower(a.Options[ans.option-1].Label)
		if hasLabelPrefix(label, ownWordsLabels) {
			return plan, "Type your answer instead of picking that option."
		}
		return answerPlan{answer: "option " + strconv.Itoa(ans.option), steps: choose(ans.option - 1),
			settle: hasLabelPrefix(label, denyLabels)}, ""
	}
	switch a.Kind {
	case registry.AttentionTrust:
		return plan, `Answer "approve" to trust the folder or "deny".`
	case registry.AttentionQuestion:
		if i := find(ownWordsLabels); i >= 0 {
			steps := append(moveCursorKeys(a.Selected, i, prev, next), keyStep{text: ans.text}, keyStep{key: "Enter"})
			return answerPlan{answer: "reply", steps: steps}, ""
		}
		return answerPlan{answer: "reply", steps: []keyStep{{key: "Escape"}}, settle: true, followUp: ans.text}, ""
	}
	// A permission answered in words: deny it, and tell the agent what
	// to do instead.
	return answerPlan{answer: "reply", steps: deny(), settle: true, followUp: ans.text}, ""
}

// moveCursorKeys is the keys, prev and next, that move a prompt's
// cursor from option from to option to.
func moveCursorKeys(from, to int, prev, next string) []keyStep {
	var steps []keyStep
	for ; from < to; from++ {
		steps = append(steps, keyStep{key: next})
	}
	for ; from > to; from-- {
		steps = append(steps, keyStep{key: prev})
	}
	return steps
}

// CancelTask cancels a running task that no dispatch is driving (LOOM-99)
// — one a restart left behind: it is failed with class cancelled and its
// agent interrupted, the pane kept to inspect. A task under a running
// dispatch is cancelled through the dispatch instead, which ends the turn
// the same way. orchestrator.ErrTaskInactive if it has already ended;
// orchestrator.ErrHumanTakeover if a person has taken it over, as nothing
// may be typed into a pane they are driving (spec §4).
func (r *Router) CancelTask(ctx context.Context, taskID string) error {
	task, err := r.store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if isTerminal(task.Status) {
		return orchestrator.ErrTaskInactive
	}
	if task.Status == registry.TaskStatusHumanTakeover {
		return orchestrator.ErrHumanTakeover
	}
	if err := r.orch.Fail(ctx, task.ID, task.Status, registry.TaskFailure{Class: registry.ErrorClassCancelled, Reason: "cancelled by the user"}); err != nil {
		return err
	}
	r.interruptAgent(ctx, task)
	r.logger.Info("task cancelled", "task_id", task.ID)
	return nil
}

// cliFinalLimitMessage is what Claude Code reports as the turn's last
// message when its account hits the limit: the old "Claude AI usage limit
// reached|<epoch>" or "Claude usage limit reached. …". Nothing looser: a
// one-line answer that merely starts with "5-hour limit reached …" is an
// answer (#222 review).
var cliFinalLimitMessage = regexp.MustCompile(`^(?:Claude AI usage limit reached\|\d{10}|Claude usage limit reached\.[^\n]*)$`)

// usageLimitAtEnd is the usage-limit error a finished turn ended on, if
// any (LOOM-109). With no reply from the agent, that's read off the final
// screen. A reply is checked only when it's one line and nothing else,
// the shape of the CLI reporting the error itself as its last message
// (marked here as the CLI's own error line, which the pattern requires),
// so an answer that quotes a limit message among other text is never
// failed for it. Only this kind: the login markers are plain words a
// reply could contain.
func usageLimitAtEnd(detect func(string) *registry.Attention, screen, agentMessage string) *registry.Attention {
	if msg := strings.TrimSpace(agentMessage); msg != "" {
		if !cliFinalLimitMessage.MatchString(msg) {
			return nil
		}
		screen = "⎿ " + msg
	}
	if a := detect(screen); a != nil && a.Kind == registry.AttentionUsageLimit {
		return a
	}
	return nil
}

// takenOverOr is err, or, when task taskID has been taken over by a
// person meanwhile (LOOM-266), err as taken over: a step that failed while
// someone took the pane (a prompt's answer whose keys didn't go in) ends
// its turn as taken_over, and every caller leaves the task as it is.
func (r *Router) takenOverOr(ctx context.Context, taskID string, err error) error {
	cur, gerr := r.store.GetTask(context.WithoutCancel(ctx), taskID)
	if gerr != nil || cur.Status != registry.TaskStatusHumanTakeover {
		return err
	}
	return fmt.Errorf("%w: %w: %w", orchestrator.ErrTakenOver, orchestrator.ErrStatusChanged, err)
}
