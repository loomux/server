package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Loomux/server/api"
	"github.com/Loomux/server/app"
)

// startEnv sets what app.LoadConfig reads for a start with a plugin and
// a machine to seed, a database under a temporary directory, and no
// password hash; it returns the database's path.
func startEnv(t *testing.T) string {
	t.Helper()
	t.Setenv("LOOMUX_ROUTER_PRIMARY_BASE_URL", "https://example.invalid/v1")
	t.Setenv("LOOMUX_ROUTER_PRIMARY_API_KEY", "test-key")
	t.Setenv("LOOMUX_ROUTER_PRIMARY_MODEL", "test-model")
	db := filepath.Join(t.TempDir(), "loomux.db")
	t.Setenv("LOOMUX_DB_PATH", db)
	t.Setenv("LOOMUX_PLUGINS_SEED", `{"plugins": [{"label": "docker", "plugin": "docker", "source": "bundled"}],
		"machines": [{"name": "cc", "plugin": "docker", "size": "small"}]}`)
	t.Setenv("LOOMUX_AUTH_PASSWORD_HASH", "")
	return db
}

// TestStartChecksTheAPIConfigBeforeBuilding (LOOM-349): a server start
// with a bad API config (no password hash) stops before app.Build, so
// the seeds it would run install no plugin and make no machine: the
// database isn't even opened.
func TestStartChecksTheAPIConfigBeforeBuilding(t *testing.T) {
	db := startEnv(t)
	loomux, apiCfg, err := start(true, app.Build)
	if loomux != nil {
		loomux.Close()
	}
	if err == nil || !strings.Contains(err.Error(), "LOOMUX_AUTH_PASSWORD_HASH") {
		t.Fatalf("start without a password hash = %v, want the hash's error", err)
	}
	if apiCfg != nil {
		t.Errorf("api config = %+v, want none", apiCfg)
	}
	if _, err := os.Stat(db); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the database was made (%v): app.Build ran, and with it the seeds", err)
	}

	built := false
	if _, _, err := start(true, func(app.Config) (*app.App, error) { built = true; return nil, nil }); err == nil || built {
		t.Errorf("start = %v, built %v; want an error before the build", err, built)
	}
}

// With the API config good, start builds, once, and hands the API's
// settings on; -message (serve false) doesn't need them.
func TestStartBuildsOnceTheConfigIsGood(t *testing.T) {
	startEnv(t)
	builds := 0
	build := func(cfg app.Config) (*app.App, error) {
		builds++
		if cfg.PluginsSeed == nil || len(cfg.PluginsSeed.Machines) != 1 {
			t.Errorf("the build got seed %+v", cfg.PluginsSeed)
		}
		return nil, nil
	}
	if _, apiCfg, err := start(false, build); err != nil || apiCfg != nil || builds != 1 {
		t.Errorf("-message start = %+v, %v after %d builds; want no API config and one build", apiCfg, err, builds)
	}

	hash, err := api.HashPassword("correct horse")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LOOMUX_AUTH_PASSWORD_HASH", hash)
	builds = 0
	_, apiCfg, err := start(true, build)
	if err != nil || builds != 1 {
		t.Fatalf("server start = %v after %d builds, want one build", err, builds)
	}
	if apiCfg == nil || string(apiCfg.PasswordHash) != hash {
		t.Errorf("api config = %+v, want the hash", apiCfg)
	}

	wantErr := errors.New("build failed")
	if _, _, err := start(true, func(app.Config) (*app.App, error) { return nil, wantErr }); !errors.Is(err, wantErr) {
		t.Errorf("a failed build = %v, want %v", err, wantErr)
	}
}
