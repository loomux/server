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
	openCode := func(prev, next string) answerStyle {
		return answerStyle{prev: prev, next: next, labels: PromptLabels{
			Approve: []string{"yes", "allow once"}, Deny: []string{"no", "reject"}, OwnWords: []string{"type your own"}}}
	}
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
		plan, problem := planAnswerWith(perm, parseAnswer(tc.message), openCode("Left", "Right"))
		if problem != "" || !slices.Equal(plan.steps, tc.want) || plan.settle != tc.settle || plan.followUp != tc.follow {
			t.Errorf("%q: steps %v settle %v follow %q problem %q; want %v settle %v follow %q",
				tc.message, plan.steps, plan.settle, plan.followUp, problem, tc.want, tc.settle, tc.follow)
		}
	}

	q := &registry.Attention{Kind: registry.AttentionQuestion,
		Options: []registry.AttentionOption{{Label: "Red"}, {Label: "Blue"}, {Label: "Type your own answer"}}}
	plan, problem := planAnswerWith(q, parseAnswer("green please"), openCode("Up", "Down"))
	if want := []keyStep{{key: "Down"}, {key: "Down"}, {text: "green please"}, {key: "Enter"}}; problem != "" || !slices.Equal(plan.steps, want) {
		t.Errorf("own words: steps %v problem %q, want %v", plan.steps, problem, want)
	}
	if _, problem := planAnswerWith(q, parseAnswer("3"), openCode("Up", "Down")); problem == "" {
		t.Error(`picking "Type your own answer" by number: want a problem`)
	}
}

// opencode's labels are opencode's alone (review of #606): for Claude
// Code and Codex a "Reject …" or "Type your own …" option is an ordinary
// option, as before, and "deny" with no "No" option is Escape.
func TestPlanAnswer_DefaultLabelsUnchanged(t *testing.T) {
	q := &registry.Attention{Kind: registry.AttentionQuestion,
		Options: []registry.AttentionOption{{Label: "Allow once"}, {Label: "Reject the proposal"}, {Label: "Type your own idea"}}}
	if _, problem := planAnswer(q, parseAnswer("yes")); problem == "" {
		t.Error(`"yes" picked "Allow once" for a Claude Code question`)
	}
	if plan, _ := planAnswer(q, parseAnswer("deny")); !slices.Equal(plan.steps, []keyStep{{key: "Escape"}}) {
		t.Errorf("deny steps = %v, want Escape", plan.steps)
	}
	if plan, problem := planAnswer(q, parseAnswer("2")); problem != "" || plan.settle {
		t.Errorf(`option 2 ("Reject the proposal"): settle %v problem %q, want an ordinary pick`, plan.settle, problem)
	}
	if plan, problem := planAnswer(q, parseAnswer("3")); problem != "" || !slices.Equal(plan.steps, []keyStep{{key: "Down"}, {key: "Down"}, {key: "Enter"}}) {
		t.Errorf(`option 3 ("Type your own idea"): steps %v problem %q, want an ordinary pick`, plan.steps, problem)
	}
}
