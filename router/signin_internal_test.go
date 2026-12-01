package router

import (
	"strings"
	"testing"
)

// signInURLFrom takes the login URL out of a captured sign-in pane: the
// one https URL matching one of the agent's login URL shapes (exact host
// and path, the flow's parameters present), with trailing sentence
// punctuation dropped, and nothing else (LOOM-317).
func TestSignInURLFrom(t *testing.T) {
	params := []string{"client_id", "response_type", "code_challenge", "state"}
	shapes := []LoginURL{
		{Host: "claude.com", Path: "/cai/oauth/authorize", Params: params},
		{Host: "claude.ai", Path: "/oauth/authorize", Params: params},
		{Host: "auth.openai.com", Path: "/codex/device"},
	}
	const oauth = "https://claude.ai/oauth/authorize?code=true&client_id=abc&response_type=code&state=xyz&code_challenge=S256"
	const other = "https://claude.com/cai/oauth/authorize?client_id=abc&response_type=code&state=qqq&code_challenge=T512"
	cases := []struct {
		name string
		pane string
		want string
	}{
		{"only URL", "Open this URL:\n" + oauth + "\n", oauth},
		{"a longer docs link on the same host is not the login",
			"See https://claude.ai/docs/" + strings.Repeat("x", 600) + "\n" + oauth + "\n", oauth},
		{"the login path without its flow parameters: none", "https://claude.ai/oauth/authorize?client_id=abc&state=x\n", ""},
		{"cut off before its last parameter: none", oauth[:len(oauth)-len("&code_challenge=S256")] + "\n", ""},
		{"an empty required parameter: none", "https://claude.ai/oauth/authorize?client_id=&response_type=code&state=x&code_challenge=y\n", ""},
		{"two different login URLs: ambiguous, none", oauth + "\n" + other + "\n", ""},
		{"the same login URL twice: it", oauth + "\n" + oauth + "\n", oauth},
		{"another host: none", "https://evil.example/oauth/authorize?client_id=a&response_type=code&state=x&code_challenge=y\n", ""},
		{"a look-alike host: none", "https://claude.ai.evil.example/oauth/authorize?client_id=a&response_type=code&state=x&code_challenge=y\n", ""},
		{"userinfo trick: none", "https://claude.ai@evil.example/oauth/authorize?client_id=a&response_type=code&state=x&code_challenge=y\n", ""},
		{"a port: none", "https://claude.ai:8443/oauth/authorize?client_id=a&response_type=code&state=x&code_challenge=y\n", ""},
		{"a fragment: none", oauth + "#x\n", ""},
		{"plain http: none", "http" + strings.TrimPrefix(oauth, "https") + "\n", ""},
		{"over the length limit: none", oauth + "&pad=" + strings.Repeat("b", maxLoginURL) + "\n", ""},
		{"host case-insensitive", strings.Replace(oauth, "claude.ai", "CLAUDE.ai", 1) + "\n", strings.Replace(oauth, "claude.ai", "CLAUDE.ai", 1)},
		{"the Codex device page", "Open https://auth.openai.com/codex/device and enter WXYZ-1234\n", "https://auth.openai.com/codex/device"},
		{"an escape sequence ends the URL", "\x1b[4m" + oauth + "\x1b[0m\n", oauth},
		{"sentence punctuation dropped", "Go to " + oauth + ".\n", oauth},
		{"wrapped line from -J", "Go to\n" + oauth + "\nPaste code here if prompted > ", oauth},
		{"no URL", "Welcome to Claude Code\nPaste code here if prompted > ", ""},
		{"empty", "", ""},
	}
	for _, tc := range cases {
		if got := signInURLFrom(tc.pane, shapes); got != tc.want {
			t.Errorf("%s: signInURLFrom = %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := signInURLFrom(oauth, nil); got != "" {
		t.Errorf("no login URL shapes configured: signInURLFrom = %q, want none", got)
	}
}
