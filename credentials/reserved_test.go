package credentials

import "testing"

func TestReservedName(t *testing.T) {
	for name, want := range map[string]bool{
		"PATH": true, "path": true, "IFS": true, "LD_PRELOAD": true, "TMUX": true,
		"LOOMUX_ONESHOT_DIR": true, "loomux_task_id": true,
		"GITHUB_TOKEN": false, "OPENAI_API_KEY": false, "PATHS": false, "MY_LOOMUX_KEY": false,
	} {
		if got := ReservedName(name); got != want {
			t.Errorf("ReservedName(%q) = %v, want %v", name, got, want)
		}
	}
}
