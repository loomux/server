package router

import (
	"context"
	"fmt"
	"strings"

	"github.com/Loomux/server/registry"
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
// carrying on as another one would ignore the request. Asking for none
// carries on with whatever task runs as.
func checkPersonaForTask(ctx context.Context, task *registry.Task) error {
	want := launchRequestFrom(ctx).persona
	if want == "" || task == nil || want == task.Persona {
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
		if ctx.Err() != nil {
			return fmt.Errorf("router: dispatch: check persona: %w", err)
		}
		return personaError("persona %q is allowed for %s on target %q but isn't defined there", persona, agentType, target.Name)
	}
	return nil
}
