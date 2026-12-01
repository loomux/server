package targets

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// The pane size is pinned in new-session's own arguments: the default
// 220x50 (LOOM-91) and whatever NewSessionSize asks for (LOOM-317).
func TestNewSessionArgsSize(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want []string
	}{
		{"default", newSessionArgs("s", "", ""),
			[]string{"-x", "220", "-y", "50"}},
		{"sized", newSessionArgsSize("s", "", "", 80, 24),
			[]string{"-x", "80", "-y", "24"}},
	} {
		i := slices.Index(tc.args, "-x")
		if i < 0 || i+3 >= len(tc.args) {
			t.Errorf("%s: no size in %q", tc.name, tc.args)
			continue
		}
		if got := tc.args[i : i+4]; !slices.Equal(got, tc.want) {
			t.Errorf("%s: size args = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// tmux stops its server when the last session closes; a new-session
// racing that shutdown fails with "server exited unexpectedly". That's
// not a real failure: one retry starts a fresh server.
func TestNewSessionRetriesAServerShuttingDown(t *testing.T) {
	calls := 0
	run := func(ctx context.Context, args ...string) (string, error) {
		calls++
		if calls == 1 {
			return "", errors.New(`exec: "tmux new-session": server exited unexpectedly`)
		}
		return "", nil
	}
	if err := newSession(context.Background(), run, "s", "/tmp", "sh"); err != nil || calls != 2 {
		t.Fatalf("newSession = %v after %d calls, want success on the retry", err, calls)
	}

	// Any other error, or the same one twice, is returned.
	for _, errs := range [][]error{
		{errors.New("duplicate session: s")},
		{errors.New("server exited unexpectedly"), errors.New("server exited unexpectedly")},
	} {
		calls = 0
		run := func(ctx context.Context, args ...string) (string, error) {
			calls++
			if calls <= len(errs) {
				return "", errs[calls-1]
			}
			return "", nil
		}
		if err := newSession(context.Background(), run, "s", "/tmp", "sh"); err == nil {
			t.Errorf("errors %v: newSession succeeded after %d calls", errs, calls)
		}
	}
}
