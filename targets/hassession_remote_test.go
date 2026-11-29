package targets_test

import (
	"context"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/Loomux/server/targets/sshtest"
)

// RemoteExecutor.HasSession answers false only when tmux itself said the
// session isn't there (LOOM-318 review): tmux missing, a permission error
// or any other failure is an error, never "gone", so a session it
// couldn't look at isn't archived or idled away.
func TestRemoteExecutor_HasSessionOnlyTmuxsAnswerIsAbsent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		code    int
		stderr  string
		live    bool
		wantErr bool
	}{
		{"present", 0, "", true, false},
		{"no such session", 1, "can't find session: s\n", false, false},
		{"no server", 1, "error connecting to /tmp/tmux-1000/loomux (No such file or directory)\n", false, false},
		{"tmux missing", 127, "sh: 1: tmux: not found\n", false, true},
		{"permission denied", 1, "error connecting to /tmp/tmux-1000/loomux (Permission denied)\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := sshtest.Start(t)
			// The executor sends its script to the remote /bin/sh on stdin
			// (LOOM-90), so the tmux command is read from there.
			server.Exec = func(_ string, stdin io.Reader, _, stderr io.Writer) (int, bool) {
				script, _ := io.ReadAll(stdin)
				if !strings.Contains(string(script), "has-session") {
					return 0, true
				}
				fmt.Fprint(stderr, tc.stderr)
				return tc.code, true
			}
			exec := newTestRemoteExecutor(t, server)
			live, err := exec.HasSession(context.Background(), "s")
			if live != tc.live || (err != nil) != tc.wantErr {
				t.Errorf("HasSession = %v, %v; want %v, error %v", live, err, tc.live, tc.wantErr)
			}
		})
	}
}
