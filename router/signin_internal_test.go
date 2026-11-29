package router

import "testing"

// signInURLFrom takes the login URL out of a captured sign-in pane: the
// longest http(s) URL there, since the OAuth URL dwarfs the
// documentation links a login screen also prints, with trailing sentence
// punctuation dropped and nothing else (LOOM-317).
func TestSignInURLFrom(t *testing.T) {
	const oauth = "https://claude.ai/oauth/authorize?code=true&client_id=abc&state=xyz&code_challenge=S256"
	cases := []struct {
		name string
		pane string
		want string
	}{
		{"only URL", "Open this URL:\n" + oauth + "\n", oauth},
		{"longest wins", "See https://docs.claude.com/en/docs/claude-code.\n" + oauth + "\n", oauth},
		{"sentence punctuation dropped", "Go to " + oauth + ".\n", oauth},
		{"wrapped line from -J", "Go to\n" + oauth + "\nPaste code here if prompted > ", oauth},
		{"no URL", "Welcome to Claude Code\nPaste code here if prompted > ", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		if got := signInURLFrom(tc.pane); got != tc.want {
			t.Errorf("%s: signInURLFrom = %q, want %q", tc.name, got, tc.want)
		}
	}
}
