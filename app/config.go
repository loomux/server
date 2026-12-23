// Package app is Loomux's composition root: it wires the workspace
// registry, TargetExecutor, orchestrator, completion detection,
// credential vault, and router dispatch pipeline (design spec §2-§7)
// into a runnable App with a single Dispatch operation. The versioned
// HTTP/WS client API and login-gated auth (design spec §9, §10 axis 1,
// LOOM-9) are explicitly out of scope here — this package only proves
// the whole stack constructs and is dispatchable; a later HTTP/WS/auth
// layer is expected to wrap an *App rather than re-wire these pieces
// itself. cmd/loomuxd is the thin CLI entrypoint built on this package.
package app

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/Loomux/server/notify"
	"github.com/Loomux/server/plugins"
	"github.com/Loomux/server/plugins/attest"
	"github.com/Loomux/server/registry/sqlite"
	"github.com/Loomux/server/router"
	"github.com/Loomux/server/router/llmrouter"
	"github.com/Loomux/server/targets"
)

// Config is the process configuration, loaded from environment
// variables (this repo's established convention — see
// registry/sqlite.KeyFromEnv, router/llmrouter.ConfigFromEnv).
type Config struct {
	// DBPath is the SQLite database file path. Defaults to "loomux.db"
	// in the working directory if unset — not a secret, so (unlike the
	// fail-fast-on-malformed values below) a default is appropriate.
	DBPath string
	// MarkerDir is completion.NewDetector's marker file directory.
	// Empty uses completion's own package default.
	MarkerDir string
	// TmuxSocket is the tmux socket name every session runs on
	// (LOOMUX_TMUX_SOCKET); empty means targets.DefaultTmuxSocket. Give
	// two instances driving the same targets different ones.
	TmuxSocket string
	// LocalTargetsOff (LOOMUX_LOCAL_TARGETS=off; the container image sets
	// it) turns local targets off (LOOM-141): a local target's agents run
	// as loomuxd's own user, so they're fully trusted. The zero value
	// leaves them on. See targets.ExecutorOptions.LocalTargetsOff.
	LocalTargetsOff bool
	// MasterKey is the credential vault's AES-256 key, or nil if
	// LOOMUX_MASTER_KEY is unset. Optional at this layer: registry/sqlite
	// already fails fast on any credential operation that actually needs
	// it, rather than this process refusing to start without one.
	MasterKey []byte
	// SSHProxy is the SOCKS5 proxy (host:port) managed targets are
	// reached through unless they opt out (LOOMUX_SSH_PROXY, as
	// socks5://host:port; LOOM-138); "" for none.
	SSHProxy string
	// Router is the LLM-backed RoutingModel's own configuration.
	Router llmrouter.Config
	// ReapIdleThreshold is how long a task can go without a state change
	// (design spec's continuation model, LOOM-16 — see
	// orchestrator.Reaper's doc comment for exactly what "idle" means)
	// before its session is torn down. Zero means "unset" — build applies
	// defaultReapIdleThreshold, the same way LoadConfig does; existing
	// callers that construct Config directly (tests) get sensible
	// behavior without needing to set every field.
	ReapIdleThreshold time.Duration
	// ReapIdleOff turns idle reaping off (LOOMUX_REAP_IDLE_THRESHOLD
	// "off" or "0", LOOM-227): no session is closed for waiting, however
	// long. The sweep's other work (retention, stuck provisioning) runs.
	ReapIdleOff bool
	// ReapInterval is how often the idle reaper sweeps. Same zero-means-
	// default handling as ReapIdleThreshold.
	ReapInterval time.Duration
	// TargetProbeInterval is how often every target's health is probed
	// (LOOM-86). Same zero-means-default handling as ReapIdleThreshold.
	TargetProbeInterval time.Duration
	// MachineIdleStop stops a persistent machine a plugin created once
	// it has been idle this long (LOOMUX_MACHINE_IDLE_STOP, LOOM-177);
	// the next dispatch to it starts it again. Zero, the default, never
	// stops one.
	MachineIdleStop time.Duration
	// Logger receives the router's structured records (LOOM-63). Nil —
	// as in tests that construct Config directly — means nothing is
	// logged; LoadConfig always sets one.
	Logger *slog.Logger
	// AgentProfiles overrides agent-types' launch profiles (LOOM-78):
	// permission/sandbox args, workspace pre-trust, first prompt as an
	// argument. Keyed by agent-type name. Nil keeps every default (see
	// agents/README.md); naming an unregistered agent-type fails Build.
	AgentProfiles map[string]router.ProfileOverride
	// AgentTypes are the opt-in agent types to register beside the
	// defaults (LOOMUX_AGENT_TYPES, LOOM-301), by name: OptionalAgentTypes
	// lists them. Empty registers only the defaults.
	AgentTypes []string
	// DispatchMaxDuration bounds one dispatch job end to end (LOOM-80).
	// Zero means the dispatch package's own default.
	DispatchMaxDuration time.Duration
	// DispatchDrain is how long shutdown lets in-flight dispatch jobs
	// finish before marking them interrupted (LOOM-80). Zero means
	// defaultDispatchDrain.
	DispatchDrain time.Duration
	// Notify configures turn notifications (LOOM-102); off when
	// Notify.NtfyURL is empty.
	Notify NotifyConfig
	// TurnRetention is how long each task turn's transcript is kept
	// (LOOM-122); zero keeps them. LoadConfig defaults it to
	// defaultTurnRetention.
	TurnRetention time.Duration
	// EventRetention is how long the dispatch audit trail (LOOM-110) and
	// the record of ended waits on the user (LOOM-322) are kept; zero
	// keeps them. LoadConfig defaults it to defaultEventRetention.
	EventRetention time.Duration
	// PluginBundleDir, PluginDir and PluginSocketDir are where plugins
	// are found (LOOM-178, docs/design/target-providers.md §1.8): the
	// image's bundled plugins, the operator's, and sidecars' sockets.
	// An empty PluginDir means plugins/ beside the database; the other
	// two empty mean nothing is looked for there.
	PluginBundleDir string
	PluginDir       string
	PluginSocketDir string
	// PluginsSeed is LOOMUX_PLUGINS_SEED parsed: plugin instances the
	// deployment declares (LOOM-219, plugins/seed.go); nil for none.
	// PluginsSeedDryRun (LOOMUX_PLUGINS_SEED_DRY_RUN) only logs what it
	// would do.
	PluginsSeed       *plugins.Seed
	PluginsSeedDryRun bool
	// PluginDigests and PluginSigners vouch for plugins from the plugin
	// directory (LOOM-218, plugins/attest): executable digests the
	// operator pinned (LOOMUX_PLUGIN_DIGESTS, "sha256:<hex>"), and the
	// signing workflows whose Sigstore build provenance is trusted
	// (LOOMUX_PLUGIN_SIGNERS), verified against PluginTrustedRoot
	// (LOOMUX_PLUGIN_TRUSTED_ROOT, a Sigstore trusted_root.json; empty
	// for Sigstore's public-good root). PluginAllowUnsigned
	// (LOOMUX_PLUGIN_ALLOW_UNSIGNED) lets unverified ones be installed:
	// for local development.
	PluginDigests       []string
	PluginSigners       []string
	PluginTrustedRoot   string
	PluginAllowUnsigned bool
	// SessionRetention is how long a session row is kept after it
	// expired, DispatchRetention how long a dispatch is kept after it
	// finished, and ConfirmationRetention how long a confirmation is kept
	// after it was answered or expired (LOOM-193), which is also how
	// long an ended task hold is kept (LOOM-263); zero keeps them.
	// LoadConfig defaults them to defaultSessionRetention,
	// defaultDispatchRetention and defaultConfirmationRetention. Messages
	// are kept.
	SessionRetention      time.Duration
	DispatchRetention     time.Duration
	ConfirmationRetention time.Duration

	// reaperClock, if set, is the time the reaper judges idleness
	// against instead of time.Now: a test then decides when a task is
	// idle, however slowly it runs (LOOM-195).
	reaperClock func() time.Time

	// startupReconcile, if set, is what the background half of startup
	// task reconciliation runs through; it calls reconcile. A test's
	// seam: it holds reconciliation back while a task is launched.
	startupReconcile func(reconcile func())
}

// NotifyConfig configures turn notifications (LOOM-102).
type NotifyConfig struct {
	// NtfyURL is the ntfy server ("https://ntfy.sh"), NtfyTopic the topic
	// posted to and NtfyToken an optional access token. An empty NtfyURL
	// turns notifications off.
	NtfyURL, NtfyTopic, NtfyToken string
	// Events are the kinds notified ("done", "failed", "needs_you").
	Events map[notify.Kind]bool
	// MinDuration skips turns shorter than this: the user was likely
	// still watching.
	MinDuration time.Duration
	// PublicURL is where the web client is served, for each
	// notification's link to its conversation; empty means no link.
	PublicURL string
}

const (
	envDBPath              = "LOOMUX_DB_PATH"
	envMarkerDir           = "LOOMUX_MARKER_DIR"
	envTmuxSocket          = "LOOMUX_TMUX_SOCKET"
	envLocalTargets        = "LOOMUX_LOCAL_TARGETS"
	envMasterKey           = "LOOMUX_MASTER_KEY"
	envSSHProxy            = "LOOMUX_SSH_PROXY"
	envReapIdleThreshold   = "LOOMUX_REAP_IDLE_THRESHOLD"
	envReapInterval        = "LOOMUX_REAP_INTERVAL"
	envTargetProbeInterval = "LOOMUX_TARGET_PROBE_INTERVAL"
	envMachineIdleStop     = "LOOMUX_MACHINE_IDLE_STOP"
	envLogLevel            = "LOOMUX_LOG_LEVEL"
	envAgentProfiles       = "LOOMUX_AGENT_PROFILES"
	envAgentTypes          = "LOOMUX_AGENT_TYPES"
	envDispatchMaxDuration = "LOOMUX_DISPATCH_MAX_DURATION"
	envDispatchDrain       = "LOOMUX_DISPATCH_DRAIN"
	envNtfyURL             = "LOOMUX_NTFY_URL"
	envNtfyTopic           = "LOOMUX_NTFY_TOPIC"
	envNtfyToken           = "LOOMUX_NTFY_TOKEN"
	envNotifyEvents        = "LOOMUX_NOTIFY_EVENTS"
	envNotifyMinDuration   = "LOOMUX_NOTIFY_MIN_DURATION"
	envPublicURL           = "LOOMUX_PUBLIC_URL"
	envTurnRetention       = "LOOMUX_TURN_RETENTION"
	envEventRetention      = "LOOMUX_EVENT_RETENTION"
	envPluginBundleDir     = "LOOMUX_PLUGIN_BUNDLE_DIR"
	envPluginDir           = "LOOMUX_PLUGIN_DIR"
	envPluginSocketDir     = "LOOMUX_PLUGIN_SOCKET_DIR"
	envPluginsSeed         = "LOOMUX_PLUGINS_SEED"
	envPluginsSeedDryRun   = "LOOMUX_PLUGINS_SEED_DRY_RUN"
	envPluginDigests       = "LOOMUX_PLUGIN_DIGESTS"
	envPluginSigners       = "LOOMUX_PLUGIN_SIGNERS"
	envPluginTrustedRoot   = "LOOMUX_PLUGIN_TRUSTED_ROOT"
	envPluginAllowUnsigned = "LOOMUX_PLUGIN_ALLOW_UNSIGNED"
	envSessionRetention    = "LOOMUX_SESSION_RETENTION"
	envDispatchRetention   = "LOOMUX_DISPATCH_RETENTION"
	envConfirmRetention    = "LOOMUX_CONFIRMATION_RETENTION"

	defaultDBPath = "loomux.db"

	// defaultReapIdleThreshold/Interval are also build's fallback for a
	// zero Config field, not just LoadConfig's env default — see Config's
	// doc comments.
	defaultReapIdleThreshold   = 24 * time.Hour
	defaultReapInterval        = time.Hour
	defaultTargetProbeInterval = 5 * time.Minute
	// defaultDispatchDrain fits inside Kubernetes' default 30s
	// termination grace, leaving room for the HTTP server's own shutdown.
	defaultDispatchDrain = 20 * time.Second
	// defaultNotifyMinDuration: a turn quicker than this was most likely
	// watched as it happened.
	defaultNotifyMinDuration = 30 * time.Second
	// defaultTurnRetention keeps a month of per-turn transcripts: each
	// can carry a 256 KiB pane.
	defaultTurnRetention = 30 * 24 * time.Hour
	// defaultEventRetention keeps 90 days of the dispatch audit trail:
	// small rows, read after the fact.
	defaultEventRetention = 90 * 24 * time.Hour
	// defaultSessionRetention keeps an expired session's row a week, for
	// reading the database after an incident; it can't sign in anyway.
	defaultSessionRetention = 7 * 24 * time.Hour
	// defaultDispatchRetention keeps finished dispatches as long as the
	// audit trail they're the subject of; their messages stay.
	defaultDispatchRetention = 90 * 24 * time.Hour
	// defaultConfirmationRetention keeps an answered offer a month; the
	// audit trail records it for longer.
	defaultConfirmationRetention = 30 * 24 * time.Hour
)

// LoadConfig reads Config from the environment, failing fast on
// malformed (as opposed to merely absent) values — an unset
// LOOMUX_MASTER_KEY is fine (MasterKey stays nil); an invalid one is
// not.
func LoadConfig() (Config, error) {
	dbPath := os.Getenv(envDBPath)
	if dbPath == "" {
		dbPath = defaultDBPath
	}

	var masterKey []byte
	if os.Getenv(envMasterKey) != "" {
		key, err := sqlite.KeyFromEnv(envMasterKey)
		if err != nil {
			return Config{}, fmt.Errorf("app: %w", err)
		}
		masterKey = key
	}

	routerCfg, err := llmrouter.ConfigFromEnv()
	if err != nil {
		return Config{}, fmt.Errorf("app: router config: %w", err)
	}

	reapIdleThreshold, reapIdleOff, err := parseReapIdleThreshold(os.Getenv(envReapIdleThreshold))
	if err != nil {
		return Config{}, err
	}
	reapInterval := defaultReapInterval
	if raw := os.Getenv(envReapInterval); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil {
			return Config{}, fmt.Errorf("app: %s is not a valid duration: %w", envReapInterval, err)
		}
		reapInterval = d
	}
	targetProbeInterval := defaultTargetProbeInterval
	if raw := os.Getenv(envTargetProbeInterval); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d <= 0 {
			return Config{}, fmt.Errorf("app: %s is not a valid positive duration: %q", envTargetProbeInterval, raw)
		}
		targetProbeInterval = d
	}
	var machineIdleStop time.Duration
	if raw := os.Getenv(envMachineIdleStop); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return Config{}, fmt.Errorf("app: %s is not a valid duration (0 never stops a machine): %q", envMachineIdleStop, raw)
		}
		machineIdleStop = d
	}

	var dispatchMaxDuration time.Duration
	if raw := os.Getenv(envDispatchMaxDuration); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return Config{}, fmt.Errorf("app: %s is not a valid duration (0 means the default): %q", envDispatchMaxDuration, raw)
		}
		dispatchMaxDuration = d
	}
	dispatchDrain := defaultDispatchDrain
	if raw := os.Getenv(envDispatchDrain); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return Config{}, fmt.Errorf("app: %s is not a valid duration: %q", envDispatchDrain, raw)
		}
		dispatchDrain = d
	}

	turnRetention := defaultTurnRetention
	if raw := os.Getenv(envTurnRetention); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return Config{}, fmt.Errorf("app: %s is not a valid duration (0 keeps turns): %q", envTurnRetention, raw)
		}
		turnRetention = d
	}

	eventRetention := defaultEventRetention
	if raw := os.Getenv(envEventRetention); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return Config{}, fmt.Errorf("app: %s is not a valid duration (0 keeps events): %q", envEventRetention, raw)
		}
		eventRetention = d
	}

	sessionRetention, err := retentionFromEnv(envSessionRetention, defaultSessionRetention)
	if err != nil {
		return Config{}, err
	}
	dispatchRetention, err := retentionFromEnv(envDispatchRetention, defaultDispatchRetention)
	if err != nil {
		return Config{}, err
	}
	confirmRetention, err := retentionFromEnv(envConfirmRetention, defaultConfirmationRetention)
	if err != nil {
		return Config{}, err
	}

	var logLevel slog.Level
	if raw := os.Getenv(envLogLevel); raw != "" {
		if err := logLevel.UnmarshalText([]byte(raw)); err != nil {
			return Config{}, fmt.Errorf("app: %s must be debug, info, warn or error: %w", envLogLevel, err)
		}
	}

	var agentProfiles map[string]router.ProfileOverride
	if raw := os.Getenv(envAgentProfiles); raw != "" {
		dec := json.NewDecoder(strings.NewReader(raw))
		dec.DisallowUnknownFields() // a misspelt key must not leave the default posture in force
		if err := dec.Decode(&agentProfiles); err != nil {
			return Config{}, fmt.Errorf("app: %s is not a valid profile override map: %w", envAgentProfiles, err)
		}
	}

	agentTypes, err := parseAgentTypes(os.Getenv(envAgentTypes))
	if err != nil {
		return Config{}, err
	}

	notifyCfg, err := loadNotifyConfig()
	if err != nil {
		return Config{}, err
	}

	sshProxy, err := parseSSHProxy(os.Getenv(envSSHProxy))
	if err != nil {
		return Config{}, err
	}

	tmuxSocket := os.Getenv(envTmuxSocket)
	if tmuxSocket != "" && !targets.ValidTmuxSocket(tmuxSocket) {
		return Config{}, fmt.Errorf("app: %s %q: letters, digits, '-' and '_' only", envTmuxSocket, tmuxSocket)
	}

	// A malformed seed stops the server, like any malformed setting:
	// nothing is applied from a file that isn't what the operator meant
	// (LOOM-219). What can only fail when it is applied (a plugin not in
	// the catalog yet, a secret file missing) is logged then, and the
	// server runs.
	pluginsSeed, err := plugins.ParseSeed(os.Getenv(envPluginsSeed))
	if err != nil {
		return Config{}, fmt.Errorf("app: %s: %w", envPluginsSeed, err)
	}
	pluginsSeedDryRun := false
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv(envPluginsSeedDryRun))); v {
	case "", "off", "false", "0", "no":
	case "on", "true", "1", "yes":
		pluginsSeedDryRun = true
	default:
		return Config{}, fmt.Errorf("app: %s %q: on or off", envPluginsSeedDryRun, v)
	}

	// What vouches for plugins from the plugin directory (LOOM-218):
	// checked here, so a mistyped digest or signer stops the server
	// rather than quietly refusing every plugin.
	pluginDigests, pluginSigners := listEnv(envPluginDigests), listEnv(envPluginSigners)
	if _, err := attest.New(pluginDigests, pluginSigners, "", ""); err != nil {
		return Config{}, fmt.Errorf("app: %s/%s: %w", envPluginDigests, envPluginSigners, err)
	}
	pluginAllowUnsigned := false
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv(envPluginAllowUnsigned))); v {
	case "", "off", "false", "0", "no":
	case "on", "true", "1", "yes":
		pluginAllowUnsigned = true
	default:
		return Config{}, fmt.Errorf("app: %s %q: on or off", envPluginAllowUnsigned, v)
	}

	localTargetsOff := false
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv(envLocalTargets))); v {
	case "", "on", "true", "1", "yes":
	case "off", "false", "0", "no":
		localTargetsOff = true
	default:
		return Config{}, fmt.Errorf("app: %s %q: on or off", envLocalTargets, v)
	}

	return Config{
		Notify:                notifyCfg,
		LocalTargetsOff:       localTargetsOff,
		AgentProfiles:         agentProfiles,
		AgentTypes:            agentTypes,
		DBPath:                dbPath,
		MarkerDir:             os.Getenv(envMarkerDir),
		TmuxSocket:            tmuxSocket,
		MasterKey:             masterKey,
		SSHProxy:              sshProxy,
		Router:                routerCfg,
		ReapIdleThreshold:     reapIdleThreshold,
		ReapIdleOff:           reapIdleOff,
		ReapInterval:          reapInterval,
		TargetProbeInterval:   targetProbeInterval,
		MachineIdleStop:       machineIdleStop,
		DispatchMaxDuration:   dispatchMaxDuration,
		DispatchDrain:         dispatchDrain,
		TurnRetention:         turnRetention,
		EventRetention:        eventRetention,
		SessionRetention:      sessionRetention,
		DispatchRetention:     dispatchRetention,
		ConfirmationRetention: confirmRetention,
		PluginBundleDir:       os.Getenv(envPluginBundleDir),
		PluginDir:             os.Getenv(envPluginDir),
		PluginSocketDir:       os.Getenv(envPluginSocketDir),
		PluginsSeed:           pluginsSeed,
		PluginsSeedDryRun:     pluginsSeedDryRun,
		PluginDigests:         pluginDigests,
		PluginSigners:         pluginSigners,
		PluginTrustedRoot:     os.Getenv(envPluginTrustedRoot),
		PluginAllowUnsigned:   pluginAllowUnsigned,
		// JSON on stderr: one record per line, for the container log.
		Logger: slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel})),
	}, nil
}

// retentionFromEnv reads a retention duration from the environment
// variable name (LOOM-193): unset is def, 0 keeps rows forever, and
// anything else must be a non-negative Go duration.
func retentionFromEnv(name string, def time.Duration) (time.Duration, error) {
	raw := os.Getenv(name)
	if raw == "" {
		return def, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d < 0 {
		return 0, fmt.Errorf("app: %s is not a valid duration (0 keeps rows): %q", name, raw)
	}
	return d, nil
}

// parseSSHProxy reads LOOMUX_SSH_PROXY: socks5://host:port, no
// credentials, path or query. It returns host:port, which goes into
// managed targets' ProxyCommand (targets.ManagedSSH.Validate vets it again).
func parseSSHProxy(raw string) (string, error) {
	if raw == "" {
		return "", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "socks5" || u.User != nil || u.Port() == "" || u.Hostname() == "" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("app: %s must be socks5://host:port: %q", envSSHProxy, raw)
	}
	for _, r := range u.Hostname() {
		if !(r == '.' || r == '-' || r == ':' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') {
			return "", fmt.Errorf("app: %s must be socks5://host:port: %q", envSSHProxy, raw)
		}
	}
	return u.Host, nil
}

// loadNotifyConfig reads NotifyConfig (LOOM-102) from the environment.
func loadNotifyConfig() (NotifyConfig, error) {
	cfg := NotifyConfig{
		NtfyURL:     os.Getenv(envNtfyURL),
		NtfyTopic:   os.Getenv(envNtfyTopic),
		NtfyToken:   os.Getenv(envNtfyToken),
		MinDuration: defaultNotifyMinDuration,
		PublicURL:   os.Getenv(envPublicURL),
	}
	if cfg.NtfyURL == "" && cfg.NtfyTopic == "" {
		return NotifyConfig{}, nil
	}
	if cfg.NtfyURL == "" || cfg.NtfyTopic == "" {
		return NotifyConfig{}, fmt.Errorf("app: %s and %s must be set together", envNtfyURL, envNtfyTopic)
	}
	if u, err := url.Parse(cfg.NtfyURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return NotifyConfig{}, fmt.Errorf("app: %s must be an http(s) URL: %q", envNtfyURL, cfg.NtfyURL)
	}
	events := "done,failed,needs_you"
	if raw := os.Getenv(envNotifyEvents); raw != "" {
		events = raw
	}
	kinds, err := notify.ParseKinds(events)
	if err != nil {
		return NotifyConfig{}, fmt.Errorf("app: %s: %w", envNotifyEvents, err)
	}
	cfg.Events = kinds
	if raw := os.Getenv(envNotifyMinDuration); raw != "" {
		d, err := time.ParseDuration(raw)
		if err != nil || d < 0 {
			return NotifyConfig{}, fmt.Errorf("app: %s is not a valid duration: %q", envNotifyMinDuration, raw)
		}
		cfg.MinDuration = d
	}
	return cfg, nil
}

// listEnv is the environment variable name's entries, separated by
// commas or whitespace.
func listEnv(name string) []string {
	return strings.FieldsFunc(os.Getenv(name), func(r rune) bool { return r == ',' || unicode.IsSpace(r) })
}

// parseReapIdleThreshold reads LOOMUX_REAP_IDLE_THRESHOLD (LOOM-227): a
// positive duration, "off" or "0" for no idle reaping, empty for the
// default. A negative one is refused: it would close every waiting
// session on the next sweep.
func parseReapIdleThreshold(raw string) (threshold time.Duration, off bool, err error) {
	raw = strings.TrimSpace(raw)
	switch strings.ToLower(raw) {
	case "":
		return defaultReapIdleThreshold, false, nil
	case "off", "0":
		return 0, true, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, false, fmt.Errorf("app: %s is not a valid duration (or off): %w", envReapIdleThreshold, err)
	}
	switch {
	case d < 0:
		return 0, false, fmt.Errorf("app: %s %q is negative: it would close every waiting session; use off to keep them all", envReapIdleThreshold, raw)
	case d == 0:
		return 0, true, nil
	}
	return d, false, nil
}
