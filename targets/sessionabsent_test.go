package targets

import "testing"

// tmux's own "it isn't there" answers, as tmux 3.x prints them, are the
// only negative ones (LOOM-318 review).
func TestSessionAbsent(t *testing.T) {
	for _, tc := range []struct {
		code   int
		stderr string
		want   bool
	}{
		{1, "can't find session: loomux-x\n", true},
		{1, "no server running on /tmp/tmux-1000/loomux\n", true},
		{1, "error connecting to /tmp/tmux-1000/loomux (No such file or directory)\n", true},
		{1, "error connecting to /tmp/tmux-1000/loomux (Connection refused)\n", true},
		{1, "server exited unexpectedly\n", true},
		{1, "no current target\n", true},
		{1, "error connecting to /tmp/tmux-1000/loomux (Permission denied)\n", false},
		{127, "sh: 1: tmux: not found\n", false},
		{126, "sh: tmux: Permission denied\n", false},
		{1, "", false},
		{2, "can't find session: x", false},
	} {
		if got := SessionAbsent(tc.code, tc.stderr); got != tc.want {
			t.Errorf("SessionAbsent(%d, %q) = %v, want %v", tc.code, tc.stderr, got, tc.want)
		}
	}
}
