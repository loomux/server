package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/Loomux/server/registry"
)

// PersonaCheck reports whether a dispatch may name persona (LOOM-350):
// in production, whether any target allow-lists it for any agent type.
// An error wrapping registry.ErrPersonaNotAllowed is the client's (400);
// any other is the server's (500).
// The launch checks again, against the target and agent type the turn
// runs on.
type PersonaCheck func(ctx context.Context, persona string) error

// WithPersonaCheck lets POST /dispatch take a persona, checked by check.
// Without it a dispatch naming a persona is refused: there is nothing to
// check it against, and personas fail closed.
func WithPersonaCheck(check PersonaCheck) Option {
	return func(s *Server) { s.personaCheck = check }
}

// PersonaAgentCheck reports whether agentType is one this server launches
// and can launch as a persona (router.AgentTypeRegistry.CheckPersona).
type PersonaAgentCheck func(agentType string) error

// WithPersonaAgentCheck checks each target's personas against the agent
// types this server launches (LOOM-350). Without it only their form is
// checked; the launch still refuses a persona its agent type can't take.
func WithPersonaAgentCheck(check PersonaAgentCheck) Option {
	return func(s *Server) { s.personaAgentCheck = check }
}

// personaRefusal is a dispatch's persona refused at submit, with the
// text to answer with: a 400, or a 500 when the check itself failed.
type personaRefusal struct {
	checkFailed bool
	msg         string
}

func (e *personaRefusal) Error() string { return e.msg }

// admitDispatchPersona checks a new dispatch's persona against the
// allow-lists (LOOM-350). It runs as dispatch.Request.Admit, after the
// idempotency key is resolved: a retry of a request already accepted
// gets its job back even if the allow-list has changed since. Its error
// is a *personaRefusal. No persona needs no check; its form was checked
// with the request.
func (s *Server) admitDispatchPersona(persona string) func(context.Context) error {
	if persona == "" {
		return nil
	}
	return func(ctx context.Context) error {
		if s.personaCheck == nil {
			return &personaRefusal{msg: "this server takes no persona"}
		}
		if err := s.personaCheck(ctx, persona); errors.Is(err, registry.ErrPersonaNotAllowed) {
			return &personaRefusal{msg: strings.TrimPrefix(err.Error(), registry.ErrPersonaNotAllowed.Error()+": ")}
		} else if err != nil {
			return &personaRefusal{checkFailed: true, msg: "could not check persona"}
		}
		return nil
	}
}

// personasResponse is a target's allow-lists keyed by agent type; {} for
// none, never null, and each list a copy.
func personasResponse(personas map[string][]string) map[string][]string {
	out := make(map[string][]string, len(personas))
	for name, list := range personas {
		out[name] = append([]string{}, list...)
	}
	return out
}

// personasFromRequest is a request's personas as the registry stores
// them: an agent type with an empty list is left out (it allows none
// either way), and none at all is nil.
func personasFromRequest(req map[string][]string) map[string][]string {
	var out map[string][]string
	for name, list := range req {
		if len(list) == 0 {
			continue
		}
		if out == nil {
			out = map[string][]string{}
		}
		out[name] = append([]string{}, list...)
	}
	return out
}

// checkPersonas validates target's personas, form first (the registry's
// rules, also for a plugin machine, whose target skips Validate here),
// then against the agent types. It writes the 400 itself and reports
// whether the caller should continue.
func (s *Server) checkPersonas(w http.ResponseWriter, target *registry.Target) bool {
	if err := registry.ValidatePersonas(target.Personas); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return false
	}
	if s.personaAgentCheck == nil {
		return true
	}
	names := make([]string, 0, len(target.Personas))
	for name := range target.Personas {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := s.personaAgentCheck(name); err != nil {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("personas[%q]: %v", name, err))
			return false
		}
	}
	return true
}
