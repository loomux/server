package registry

import (
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// A persona is a named agent profile on a target (LOOM-350): a Claude
// Code agent (`claude --agent <name>`) or a Codex profile
// (`codex --profile <name>`), defined on the host itself, which sets the
// agent's model, effort, tools and instructions. A dispatch may name one;
// it runs only if the target allow-lists it for the agent type the turn
// launches (Target.Personas). Only the dispatch API's persona field names
// one: the router models and prompt text never do.

// PersonaRule is the message for a persona name ValidatePersona refuses.
const PersonaRule = "must be 1-64 letters, digits, '.', '_' or '-', starting with a letter or digit"

// MaxPersonasPerAgentType bounds one agent type's allow-list on a target.
const MaxPersonasPerAgentType = 32

var personaRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

// ValidatePersona checks a persona name: a single word that can't be read
// as a flag, a path or a shell metacharacter. It is passed as one argument
// after a flag its agent type fixes, and is shell-quoted anyway; the rule
// is defence in depth, and keeps a name usable as a file name (Codex reads
// <name>.config.toml) without escaping its directory.
func ValidatePersona(name string) error {
	if len(name) > 64 || !personaRE.MatchString(name) || strings.Contains(name, "..") {
		return errors.New(PersonaRule)
	}
	return nil
}

// ValidatePersonas is Target.Validate's check of Personas: agent type
// names unpadded, each list non-empty, bounded, without duplicates, and
// each name well-formed. Whether an agent type exists and can take a
// persona is for the caller that knows the agent types (the API, and the
// launch itself).
func ValidatePersonas(personas map[string][]string) error {
	names := make([]string, 0, len(personas))
	for name := range personas {
		if strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) {
			return errors.New("personas must not contain blank or padded agent type names")
		}
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		list := personas[name]
		if len(list) == 0 {
			return fmt.Errorf("personas[%q]: list at least one persona (leave the agent type out to allow none)", name)
		}
		if len(list) > MaxPersonasPerAgentType {
			return fmt.Errorf("personas[%q]: at most %d personas", name, MaxPersonasPerAgentType)
		}
		seen := make(map[string]bool, len(list))
		for _, p := range list {
			if err := ValidatePersona(p); err != nil {
				return fmt.Errorf("personas[%q]: %q %s", name, p, PersonaRule)
			}
			if seen[p] {
				return fmt.Errorf("personas[%q]: %q is listed twice", name, p)
			}
			seen[p] = true
		}
	}
	return nil
}

// AllowsPersona reports whether t allow-lists persona for agentType. The
// empty persona (none asked for) is always allowed.
func (t *Target) AllowsPersona(agentType, persona string) bool {
	if persona == "" {
		return true
	}
	for _, p := range t.Personas[agentType] {
		if p == persona {
			return true
		}
	}
	return false
}

// ErrPersonaNotAllowed: no target allow-lists the persona a request
// names (LOOM-350).
var ErrPersonaNotAllowed = errors.New("persona not allowed")

// ErrorClassPersonaRefused: the dispatch named a persona the turn can't
// run with (LOOM-350): not allow-listed for the agent type on the target
// the turn would run on, not defined there, or different from the one the
// conversation's open task was launched with. Nothing was launched
// without it.
const ErrorClassPersonaRefused ErrorClass = "persona_refused"
