package targets

import "strings"

// SessionAbsent reports whether a failed `tmux has-session` was tmux
// saying the session isn't there (LOOM-318): exit 1 with "can't find
// session", "no server running" (older tmux), "error connecting to" a
// socket that doesn't exist or refuses (newer tmux, no server), or the
// server going away as it is asked ("server exited unexpectedly", "no
// current target" once its last session ended). Any other failure (tmux
// missing, permission denied, a transport error) is not an answer, and a
// caller must not treat it as one.
func SessionAbsent(exitCode int, stderr string) bool {
	if exitCode != 1 {
		return false
	}
	s := strings.ToLower(stderr)
	for _, absent := range []string{"can't find session", "no server running", "server exited unexpectedly", "no current target"} {
		if strings.Contains(s, absent) {
			return true
		}
	}
	return strings.Contains(s, "error connecting to") &&
		(strings.Contains(s, "no such file or directory") || strings.Contains(s, "connection refused"))
}
