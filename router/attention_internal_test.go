package router

import (
	"slices"
	"testing"

	"github.com/Loomux/server/registry"
)

func TestPlanAnswer_Question(t *testing.T) {
	q := &registry.Attention{Kind: registry.AttentionQuestion, Question: "Red or blue?",
		Options: []registry.AttentionOption{{Label: "Red"}, {Label: "Blue"}, {Label: "Type something."}, {Label: "Chat about this"}}}
	cases := []struct {
		message string
		want    []keyStep
		problem bool
	}{
		{"2", []keyStep{{key: "Down"}, {key: "Enter"}}, false},
		{"green, actually", []keyStep{{key: "Down"}, {key: "Down"}, {text: "green, actually"}, {key: "Enter"}}, false},
		{"3", nil, true},
		{"deny", []keyStep{{key: "Escape"}}, false},
		{"yes", nil, true},
	}
	for _, tc := range cases {
		plan, problem := planAnswer(q, parseAnswer(tc.message))
		if (problem != "") != tc.problem || !slices.Equal(plan.steps, tc.want) {
			t.Errorf("%q: steps %v, problem %q; want %v (problem: %v)", tc.message, plan.steps, problem, tc.want, tc.problem)
		}
	}
}

func TestPlanAnswer_TrustAndCursor(t *testing.T) {
	trust := &registry.Attention{Kind: registry.AttentionTrust, Selected: 0,
		Options: []registry.AttentionOption{{Label: "No, exit"}, {Label: "Yes, I trust this folder"}}}
	if plan, _ := planAnswer(trust, parseAnswer("approve")); !slices.Equal(plan.steps, []keyStep{{key: "Down"}, {key: "Enter"}}) {
		t.Errorf("approve steps = %v", plan.steps)
	}
	if _, problem := planAnswer(trust, parseAnswer("why?")); problem == "" {
		t.Error("words to a trust dialog: want a problem")
	}
	// The cursor starting below the target moves up.
	perm := &registry.Attention{Kind: registry.AttentionPermission, Selected: 2,
		Options: []registry.AttentionOption{{Label: "Yes"}, {Label: "Yes, always"}, {Label: "No"}}}
	if plan, _ := planAnswer(perm, parseAnswer("ok")); !slices.Equal(plan.steps, []keyStep{{key: "Up"}, {key: "Up"}, {key: "Enter"}}) {
		t.Errorf("approve steps = %v", plan.steps)
	}
}

// LOOM-301: opencode's permission choices are a row moved through with
// Left and Right; "Allow once" approves and "Reject" denies. Its question
// takes the user's own words in "Type your own answer".
func TestPlanAnswer_OpenCode(t *testing.T) {
	perm := &registry.Attention{Kind: registry.AttentionPermission,
		Options: []registry.AttentionOption{{Label: "Allow once"}, {Label: "Always allow"}, {Label: "Reject"}}}
	cases := []struct {
		message string
		want    []keyStep
		settle  bool
		follow  string
	}{
		{"yes", []keyStep{{key: "Enter"}}, false, ""},
		{"no", []keyStep{{key: "Right"}, {key: "Right"}, {key: "Enter"}}, true, ""},
		{"2", []keyStep{{key: "Right"}, {key: "Enter"}}, false, ""},
		{"3", []keyStep{{key: "Right"}, {key: "Right"}, {key: "Enter"}}, true, ""},
		{"use printf instead", []keyStep{{key: "Right"}, {key: "Right"}, {key: "Enter"}}, true, "use printf instead"},
	}
	for _, tc := range cases {
		plan, problem := planAnswerKeys(perm, parseAnswer(tc.message), "Left", "Right")
		if problem != "" || !slices.Equal(plan.steps, tc.want) || plan.settle != tc.settle || plan.followUp != tc.follow {
			t.Errorf("%q: steps %v settle %v follow %q problem %q; want %v settle %v follow %q",
				tc.message, plan.steps, plan.settle, plan.followUp, problem, tc.want, tc.settle, tc.follow)
		}
	}

	q := &registry.Attention{Kind: registry.AttentionQuestion,
		Options: []registry.AttentionOption{{Label: "Red"}, {Label: "Blue"}, {Label: "Type your own answer"}}}
	plan, problem := planAnswerKeys(q, parseAnswer("green please"), "Up", "Down")
	if want := []keyStep{{key: "Down"}, {key: "Down"}, {text: "green please"}, {key: "Enter"}}; problem != "" || !slices.Equal(plan.steps, want) {
		t.Errorf("own words: steps %v problem %q, want %v", plan.steps, problem, want)
	}
	if _, problem := planAnswerKeys(q, parseAnswer("3"), "Up", "Down"); problem == "" {
		t.Error(`picking "Type your own answer" by number: want a problem`)
	}
}

// The labels opencode added don't change Claude Code's or Codex's
// answers: "yes"/"no" options are still found first.
func TestPlanAnswer_YesNoBeforeAllowReject(t *testing.T) {
	a := &registry.Attention{Kind: registry.AttentionPermission,
		Options: []registry.AttentionOption{{Label: "Allow once, oddly"}, {Label: "Yes"}, {Label: "Reject all"}, {Label: "No"}}}
	if plan, _ := planAnswer(a, parseAnswer("yes")); !slices.Equal(plan.steps, []keyStep{{key: "Down"}, {key: "Enter"}}) {
		t.Errorf("approve steps = %v, want the Yes option", plan.steps)
	}
	if plan, _ := planAnswer(a, parseAnswer("no")); !slices.Equal(plan.steps, []keyStep{{key: "Down"}, {key: "Down"}, {key: "Down"}, {key: "Enter"}}) {
		t.Errorf("deny steps = %v, want the No option", plan.steps)
	}
}
