package router

import (
	"strings"
	"testing"
)

// signInURLFrom takes the login URL out of a captured sign-in pane: the
// longest https URL on one of the agent's login hosts, with trailing
// sentence punctuation dropped, and nothing else (LOOM-317).
func TestSignInURLFrom(t *testing.T) {
	hosts := []string{"claude.com", "claude.ai"}
	const oauth = "https://claude.ai/oauth/authorize?code=true&client_id=abc&state=xyz&code_challenge=S256"
	long := "https://evil.example/" + strings.Repeat("a", 600)
	cases := []struct {
		name string
		pane string
		want string
	}{
		{"only URL", "Open this URL:\n" + oauth + "\n", oauth},
		{"longest on a login host wins", "See https://claude.ai/docs.\n" + oauth + "\n", oauth},
		{"a longer link on another host never wins", long + "\n" + oauth + "\n", oauth},
		{"only another host: none", long + "\n", ""},
		{"a look-alike host: none", "https://claude.ai.evil.example/oauth/authorize?state=x\n", ""},
		{"userinfo trick: none", "https://claude.ai@evil.example/oauth/authorize?state=x\n", ""},
		{"a port: none", "https://claude.ai:8443/oauth/authorize?state=x\n", ""},
		{"plain http: none", "http://claude.ai/oauth/authorize?state=x\n", ""},
		{"over the length limit: none", "https://claude.ai/oauth/authorize?state=" + strings.Repeat("b", maxLoginURL) + "\n", ""},
		{"host case-insensitive", "https://CLAUDE.ai/oauth/authorize?state=x\n", "https://CLAUDE.ai/oauth/authorize?state=x"},
		{"an escape sequence ends the URL", "\x1b[4m" + oauth + "\x1b[0m\n", oauth},
		{"sentence punctuation dropped", "Go to " + oauth + ".\n", oauth},
		{"wrapped line from -J", "Go to\n" + oauth + "\nPaste code here if prompted > ", oauth},
		{"no URL", "Welcome to Claude Code\nPaste code here if prompted > ", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		if got := signInURLFrom(tc.pane, hosts); got != tc.want {
			t.Errorf("%s: signInURLFrom = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := signInURLFrom(oauth, nil); got != "" {
		t.Errorf("no login hosts configured: signInURLFrom = %q, want none", got)
	}
}
