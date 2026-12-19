package router

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/targets"
)

// PersonaArgs is how an agent type's CLI is launched as a persona
// (LOOM-350): a named agent profile defined on the target, which a
// dispatch may ask for and the target allow-lists
// (registry.Target.Personas).
type PersonaArgs struct {
	// Args returns the flags that select persona name
	// (registry.ValidatePersona has accepted it), passed as one argument.
	Args func(name string) []string
	// Check, if set, returns a shell command that exits 0 only when
	// persona name is defined on the target, run in the workspace before
	// the launch. It is for a CLI that would start without a persona it
	// can't find (Codex starts on its defaults with a missing profile);
	// nil when the CLI refuses an unknown persona itself (Claude Code
	// exits 1 on an unknown --agent).
	Check func(name string) string
}

// WithPersona asks for the agent this dispatch launches to run as
// persona (LOOM-350). Set only from the dispatch API's persona field:
// it is kept out of what the routing model is given and can't come from
// its decision or from the message.
func WithPersona(persona string) DispatchOption {
	return func(o *DispatchOptions) { o.persona = persona }
}

// launchRequest is what a dispatch asks of any agent it launches,
// carried on the turn's context from Dispatch down to launchAgent, and
// kept with an offer so the turn its "yes" runs asks the same.
type launchRequest struct {
	persona string
	// oneShot runs the agent headless for this one message (LOOM-351).
	oneShot bool
	// inherited says persona wasn't asked for by this dispatch but carried
	// over from the conversation's last agent (conversationPersona), so a
	// refusal can say where it came from.
	inherited bool
}

// explain adds, to a refusal of an inherited persona, where the persona
// came from and how to drop it.
func (lr launchRequest) explain(err error) error {
	var ce *classedError
	if !lr.inherited || !errors.As(err, &ce) || ce.class != registry.ErrorClassPersonaRefused {
		return err
	}
	return personaError("%s (persona %q is this conversation's: its last agent ran as it, and a fresh agent "+
		"keeps it; start a new conversation to run without it)", strings.TrimPrefix(err.Error(), "router: dispatch: "), lr.persona)
}

// withConversationPersona returns ctx asking any agent it launches to run
// as the persona the conversation's last agent task ran as, when the
// dispatch itself named none (LOOM-350, review of #607): a follow-up
// that relaunches the agent, because its session died or its task ended,
// must not come back as the default persona. A dispatch that names one
// keeps its own. The persona is still only ever one an earlier dispatch's
// API field asked for, and the launch checks it against the target's
// allow-list again, failing closed.
func (r *Router) withConversationPersona(ctx context.Context, conversationID string) (context.Context, error) {
	if launchRequestFrom(ctx).persona != "" {
		return ctx, nil
	}
	persona, err := r.conversationPersona(ctx, conversationID)
	if err != nil || persona == "" {
		return ctx, err
	}
	// Copied, not rebuilt: the rest of the request (a one-shot,
	// LOOM-351) stands.
	lr := launchRequestFrom(ctx)
	lr.persona, lr.inherited = persona, true
	return withLaunchRequest(ctx, lr), nil
}

// conversationPersona is the persona the conversation's newest agent task
// (a pane's or a one-shot's, LOOM-351) was launched as, whatever its
// status; "" when it ran as none or there is no agent task yet.
func (r *Router) conversationPersona(ctx context.Context, conversationID string) (string, error) {
	tasks, err := r.store.ListTasksByConversation(ctx, conversationID)
	if err != nil {
		return "", fmt.Errorf("router: dispatch: conversation persona: %w", err)
	}
	var latest *registry.Task
	for _, t := range tasks {
		if t.Kind != registry.TaskKindAgent && t.Kind != registry.TaskKindOneShot {
			continue
		}
		if latest == nil || !t.CreatedAt.Before(latest.CreatedAt) {
			latest = t
		}
	}
	if latest == nil {
		return "", nil
	}
	return latest.Persona, nil
}

type launchRequestKey struct{}

func withLaunchRequest(ctx context.Context, lr launchRequest) context.Context {
	return context.WithValue(ctx, launchRequestKey{}, lr)
}

func launchRequestFrom(ctx context.Context) launchRequest {
	lr, _ := ctx.Value(launchRequestKey{}).(launchRequest)
	return lr
}

// personaError is a dispatch refused because of the persona it named
// (registry.ErrorClassPersonaRefused). Nothing ran without it.
func personaError(format string, args ...any) error {
	return &classedError{class: registry.ErrorClassPersonaRefused, msg: "router: dispatch: " + fmt.Sprintf(format, args...)}
}

// checkPersonaForTask refuses to send this turn to task, an agent that is
// already running, when the dispatch asked for another persona than the
// one task was launched with: a running agent can't change persona, and
// carrying on as another one would ignore the request. Asking for none,
// or only carrying the conversation's over, carries on with whatever
// task runs as.
func checkPersonaForTask(ctx context.Context, task *registry.Task) error {
	lr := launchRequestFrom(ctx)
	want := lr.persona
	// A persona carried over from the conversation (withConversationPersona)
	// is for a fresh agent: a live one carries on as it runs.
	if want == "" || lr.inherited || task == nil || want == task.Persona {
		return nil
	}
	have := "no persona"
	if task.Persona != "" {
		have = fmt.Sprintf("persona %q", task.Persona)
	}
	return personaError("this conversation's agent is already running with %s, not %q; "+
		"start a new conversation to use another persona", have, want)
}

// CheckPersona reports whether agentType is registered and can be
// launched as a persona.
func (r AgentTypeRegistry) CheckPersona(agentType string) error {
	at, err := r.Get(agentType)
	if err != nil {
		return fmt.Errorf("unknown agent type %q", agentType)
	}
	if at.Persona == nil || at.Persona.Args == nil {
		return fmt.Errorf("%s takes no persona", agentType)
	}
	return nil
}

// personaLaunchArgs are the flags launching agentType as persona on
// target, or why it can't be: persona must be well-formed, allow-listed
// for agentType on target, and something agentType's CLI takes. The empty
// persona needs no flags.
func personaLaunchArgs(target *registry.Target, entry AgentType, agentType, persona string) ([]string, error) {
	if persona == "" {
		return nil, nil
	}
	if err := registry.ValidatePersona(persona); err != nil {
		return nil, personaError("persona %s", err)
	}
	if entry.Persona == nil || entry.Persona.Args == nil {
		return nil, personaError("%s takes no persona, and this turn would run %s; persona %q was not used", agentType, agentType, persona)
	}
	if !target.AllowsPersona(agentType, persona) {
		allowed := "none"
		if list := target.Personas[agentType]; len(list) > 0 {
			allowed = strings.Join(list, ", ")
		}
		return nil, personaError("persona %q is not allowed for %s on target %q (allowed: %s)", persona, agentType, target.Name, allowed)
	}
	return entry.Persona.Args(persona), nil
}

// offerPersonaRefusal checks a confirmed offer's persona against its
// target's allow-list as it is now, before anything the offer sets up for
// the agent runs (review of #607): an install, a clone, or a plan a
// policy confirmation carries out. An offer that launches no agent, or
// whose target doesn't exist yet (a machine), has nothing to check here;
// the launch checks again either way.
func (r *Router) offerPersonaRefusal(ctx context.Context, p pendingInstall) error {
	persona := p.launch.persona
	agentType := p.agentType
	switch p.kind {
	case pendingInstallAgent, pendingCloneRemote:
	case pendingPolicyConfirm:
		if p.decision == nil || (p.decision.Action != ActionUseWorkspace && p.decision.Action != ActionProvisionWorkspace) {
			return nil
		}
		agentType = p.decision.AgentType
	default:
		return nil
	}
	if persona == "" || p.targetID == "" {
		return nil
	}
	entry, err := r.agentTypes.Get(agentType)
	if err != nil {
		return nil
	}
	// An allow-list that can't be read refuses the offer: nothing it would
	// set up runs unchecked (review of #607, round 3).
	target, err := r.store.GetTarget(ctx, p.targetID)
	if err != nil {
		return fmt.Errorf("router: dispatch: check the offer's persona: %w", err)
	}
	_, err = personaLaunchArgs(target, entry, agentType, persona)
	return p.launch.explain(err)
}

// checkPersonaBeforeProvision checks the persona a provision_workspace
// turn's agent would run as (the dispatch's, else the conversation's)
// against the target the workspace would go on, before anything is
// offered, probed or provisioned (review of #607). It returns ctx with
// that persona, so the launch asks the same. A target that doesn't exist,
// or an agent type that isn't registered, is left to the steps that
// already refuse it; a target that can't be read refuses the turn.
func (r *Router) checkPersonaBeforeProvision(ctx context.Context, conversationID string, d Decision) (context.Context, error) {
	ctx, err := r.withConversationPersona(ctx, conversationID)
	if err != nil {
		return ctx, err
	}
	lr := launchRequestFrom(ctx)
	if lr.persona == "" {
		return ctx, nil
	}
	entry, err := r.agentTypes.Get(d.AgentType)
	if err != nil {
		return ctx, nil
	}
	target, err := r.store.GetTarget(ctx, d.NewWorkspace.TargetID)
	if errors.Is(err, registry.ErrNotFound) {
		return ctx, nil // provisionWorkspace refuses it, before anything is made
	}
	if err != nil {
		// Unread, the allow-list refuses: nothing is provisioned unchecked.
		return ctx, fmt.Errorf("router: dispatch: check persona: %w", err)
	}
	_, err = personaLaunchArgs(target, entry, d.AgentType, lr.persona)
	return ctx, lr.explain(err)
}

// checkPersonaDefined runs an agent type's persona check (PersonaArgs.Check)
// on the workspace's target before the launch: a persona the CLI would
// start without, because it isn't defined there, fails the launch instead.
// An error running the check fails it too: it is never skipped.
// personaGuard is a launch-command prefix that runs check where the agent
// is about to start, after its environment is sourced, and ends the pane
// with status 1 if the persona isn't defined there: the launch fails
// rather than start the agent on its defaults.
func personaGuard(persona, check string) string {
	msg := shellQuote(fmt.Sprintf("loomux: persona %q is not defined here; not starting the agent without it", persona))
	return "{ " + check + "; } || { echo " + msg + " >&2; exit 1; }; "
}

func (r *Router) checkPersonaDefined(ctx context.Context, workspaceID string, target *registry.Target,
	agentType, persona, check string) error {
	exec, err := r.executorForWorkspace(ctx, workspaceID)
	if err != nil {
		return fmt.Errorf("router: dispatch: check persona: %w", err)
	}
	// In a subshell: check may begin by loading the agent's environment.
	if _, err := exec.RunOnce(ctx, "( "+check+" )"); err != nil {
		// A check that couldn't run says nothing about the persona: an
		// unreachable target keeps its own class, so the cause isn't
		// hidden as an undefined persona (review of #607). Either way the
		// launch fails.
		if ctx.Err() != nil || errors.Is(err, targets.ErrUnreachable) {
			return fmt.Errorf("router: dispatch: check persona: %w", err)
		}
		return personaError("persona %q is allowed for %s on target %q but isn't defined there", persona, agentType, target.Name)
	}
	return nil
}
