package api_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/Loomux/server/api"
	"github.com/Loomux/server/plugins"
	"github.com/Loomux/server/plugins/protocol"
	"github.com/Loomux/server/providers"
	"github.com/Loomux/server/registry"
)

// stubMachines scripts the providers manager; it writes the target rows
// into the store like the real one, so the handlers' reads see them.
type stubMachines struct {
	store    registry.Store
	envs     map[string]*registry.Environment // by target id
	progress map[string]string                // by target id
	err      error
	lastReq  providers.CreateRequest
	lastSize string
	calls    []string
	// watchErr, if set, is ReadOnlyAttachCommands' answer for a machine.
	watchErr error
}

func (s *stubMachines) view(id string) (*providers.MachineView, error) {
	env, ok := s.envs[id]
	if !ok {
		return nil, providers.ErrNotMachine
	}
	return &providers.MachineView{Environment: *env, PluginLabel: "cluster-a", UpdateAvailable: env.Image == "old", Progress: s.progress[id],
		Warnings: []protocol.Problem{{Code: "network_policy_not_enforced", Message: "no engine", Severity: "warning"}}}, nil
}
func (s *stubMachines) View(ctx context.Context, id string) (*providers.MachineView, error) {
	return s.view(id)
}
func (s *stubMachines) Views(ctx context.Context) (map[string]*providers.MachineView, error) {
	out := map[string]*providers.MachineView{}
	for id := range s.envs {
		v, _ := s.view(id)
		out[id] = v
	}
	return out, nil
}
func (s *stubMachines) Describe(ctx context.Context, pluginID string) (protocol.TargetsInfo, error) {
	s.calls = append(s.calls, "describe:"+pluginID)
	switch {
	case s.err != nil:
		return protocol.TargetsInfo{}, s.err
	case pluginID != "p1":
		return protocol.TargetsInfo{}, registry.ErrNotFound
	}
	return protocol.TargetsInfo{
		Sizes: []protocol.Size{{Name: "small", CPU: "1", Memory: "2Gi", Disk: "10Gi"},
			{Name: "medium", CPU: "2", Memory: "4Gi", Disk: "20Gi", CPURequest: "500m", MemoryRequest: "3Gi"}},
		PersistentDefault: true, EgressOptions: []string{"internet", "none"}, Image: "ghcr.io/loomux/agent:v9",
		MaxEnvironments: 5, Environments: 2, AddressTemplate: "lx-{id}.cluster.invalid", User: "agent", Port: 2222,
	}, nil
}
func (s *stubMachines) IsMachine(ctx context.Context, id string) bool { _, ok := s.envs[id]; return ok }
func (s *stubMachines) Create(ctx context.Context, req providers.CreateRequest) (*registry.Target, *registry.Environment, error) {
	s.lastReq = req
	if s.err != nil {
		return nil, nil, s.err
	}
	t := req.Target
	t.ID, t.Kind, t.Host, t.User, t.SSHPort, t.WorkspaceRoot = uuid.NewString(), registry.TargetKindRemote, "lx-abc.fake.invalid", "agent", 2222, "/data/work"
	if err := s.store.CreateTarget(ctx, &t); err != nil {
		return nil, nil, err
	}
	env := &registry.Environment{ID: "abc", TargetID: t.ID, PluginID: req.PluginID, PluginName: "fake", PluginVersion: "0.1.0",
		Status: registry.EnvironmentCreating, Size: req.Size, Persistent: true, Egress: "internet", Image: "ghcr.io/loomux/agent:fake"}
	s.envs[t.ID] = env
	return &t, env, nil
}
func (s *stubMachines) op(name, id string) error {
	s.calls = append(s.calls, name+":"+id)
	if s.err != nil {
		return s.err
	}
	if _, ok := s.envs[id]; !ok {
		return providers.ErrNotMachine
	}
	return nil
}
func (s *stubMachines) Start(ctx context.Context, id string) error { return s.op("start", id) }
func (s *stubMachines) Stop(ctx context.Context, id string) error  { return s.op("stop", id) }
func (s *stubMachines) Recreate(ctx context.Context, id, size string) error {
	s.lastSize = size
	return s.op("recreate", id)
}
func (s *stubMachines) DeleteTarget(ctx context.Context, id string) error {
	if err := s.op("delete", id); err != nil {
		return err
	}
	delete(s.envs, id)
	return s.store.DeleteTarget(ctx, id)
}
func (s *stubMachines) AttachCommands(ctx context.Context, id, session string) ([]protocol.AttachCommand, error) {
	if _, ok := s.envs[id]; !ok {
		return nil, providers.ErrNotMachine
	}
	argv := []string{"kubectl", "exec", "-it", "lx-abc", "--", "tmux", "-L", "loomux", "attach", "-t", session}
	return []protocol.AttachCommand{
		{Via: "kubectl", Command: strings.Join(argv, " "), Argv: argv},
		// As a plugin from before LOOM-269 answers: no argv.
		{Via: "legacy", Command: "legacy attach " + session},
	}, nil
}

// ReadOnlyAttachCommands is the plugin's command with tmux's -r, as a
// plugin that declares targets.attach_read_only answers (LOOM-272).
func (s *stubMachines) ReadOnlyAttachCommands(ctx context.Context, id, session string) ([]protocol.AttachCommand, error) {
	if _, ok := s.envs[id]; !ok {
		return nil, providers.ErrNotMachine
	}
	if s.watchErr != nil {
		return nil, s.watchErr
	}
	argv := []string{"kubectl", "exec", "-it", "lx-abc", "--", "tmux", "-L", "loomux", "attach", "-r", "-t", session}
	return []protocol.AttachCommand{{Via: "kubectl", Command: strings.Join(argv, " "), Argv: argv}}, nil
}

func machineServer(t *testing.T) (base, token string, stub *stubMachines, store registry.Store) {
	t.Helper()
	stub = &stubMachines{envs: map[string]*registry.Environment{}}
	srv, _, st := newTestServerWith(t, func(st registry.Store) []api.Option {
		stub.store = st
		return []api.Option{api.WithMachines(stub)}
	})
	token, _ = login(t, srv.URL, testPassword)
	return srv.URL, token, stub, st
}

func TestMachines_CreateViaTargets(t *testing.T) {
	base, token, stub, _ := machineServer(t)
	status, body := doJSON(t, "POST", base+"/api/v1/targets", token, map[string]any{
		"name": "builds", "purpose": "work", "plugin": map[string]any{"id": "p1", "size": "medium", "egress": "internet"},
	})
	if status != http.StatusCreated {
		t.Fatalf("create machine: %d %s", status, body)
	}
	var resp struct {
		ID, Kind, Host, User string
		SSHPort              int `json:"ssh_port"`
		Plugin               *struct {
			ID, Label, Status, Size string
			Warnings                []map[string]string
			UpdateAvailable         bool `json:"update_available"`
		}
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Kind != "remote" || resp.Host != "lx-abc.fake.invalid" || resp.User != "agent" || resp.SSHPort != 2222 {
		t.Errorf("target = %+v", resp)
	}
	if resp.Plugin == nil || resp.Plugin.ID != "p1" || resp.Plugin.Label != "cluster-a" || resp.Plugin.Status != "creating" || resp.Plugin.Size != "medium" || len(resp.Plugin.Warnings) != 1 {
		t.Errorf("plugin = %+v", resp.Plugin)
	}
	if stub.lastReq.PluginID != "p1" || stub.lastReq.Size != "medium" || stub.lastReq.Target.Name != "builds" || stub.lastReq.Target.Policy.Purpose != "work" {
		t.Errorf("create request = %+v", stub.lastReq)
	}

	// The list and GET /targets/{id} carry the plugin object; a
	// registered host's is null.
	status, body = doJSON(t, "GET", base+"/api/v1/targets/"+resp.ID, token, nil)
	if status != http.StatusOK || !strings.Contains(body, `"plugin":{"id":"p1"`) {
		t.Errorf("get: %d %s", status, body)
	}
	if status, body := doJSON(t, "POST", base+"/api/v1/targets", token, map[string]any{"name": "laptop", "kind": "remote", "host": "laptop.example", "user": "me"}); status != http.StatusCreated || !strings.Contains(body, `"plugin":null`) {
		t.Errorf("registered host: %d %s", status, body)
	}
	status, body = doJSON(t, "GET", base+"/api/v1/targets", token, nil)
	if status != http.StatusOK || !strings.Contains(body, `"plugin":{"id":"p1"`) || !strings.Contains(body, `"plugin":null`) {
		t.Errorf("list: %d %s", status, body)
	}
	if status, _ := doJSON(t, "GET", base+"/api/v1/targets/nope", token, nil); status != http.StatusNotFound {
		t.Errorf("get unknown: %d", status)
	}
}

// next_step stays null while the machine comes up (design §5): there is
// nothing to do yet, and plugin.status says why it isn't ready.
func TestMachines_NoNextStepWhileComingUp(t *testing.T) {
	base, token, stub, _ := machineServer(t)
	status, body := doJSON(t, "POST", base+"/api/v1/targets", token, map[string]any{
		"name": "builds", "plugin": map[string]any{"id": "p1", "size": "small"},
	})
	if status != http.StatusCreated {
		t.Fatalf("create machine: %d %s", status, body)
	}
	var resp struct {
		ID       string
		Ready    bool    `json:"ready"`
		NextStep *string `json:"next_step"`
	}
	if err := json.Unmarshal([]byte(body), &resp); err != nil {
		t.Fatal(err)
	}
	if resp.Ready || resp.NextStep != nil {
		t.Errorf("created: %s, want ready false and next_step null", body)
	}
	for _, s := range []registry.EnvironmentStatus{registry.EnvironmentCreating, registry.EnvironmentStarting, registry.EnvironmentRecreating} {
		stub.envs[resp.ID].Status = s
		for _, path := range []string{"/api/v1/targets/" + resp.ID, "/api/v1/targets"} {
			if _, body := doJSON(t, "GET", base+path, token, nil); !strings.Contains(body, `"next_step":null`) {
				t.Errorf("%s while %s: %s", path, s, body)
			}
		}
	}
	// Once it runs, the usual onboarding applies: not probed yet.
	stub.envs[resp.ID].Status = registry.EnvironmentRunning
	if _, body := doJSON(t, "GET", base+"/api/v1/targets/"+resp.ID, token, nil); !strings.Contains(body, `"next_step":"test_connection"`) {
		t.Errorf("running, unprobed: %s", body)
	}
}

// LOOM-239: what the machine is doing while it comes up is a field, so
// a client needn't parse status_reason for it.
func TestMachines_ProgressShown(t *testing.T) {
	base, token, stub, _ := machineServer(t)
	status, body := doJSON(t, "POST", base+"/api/v1/targets", token, map[string]any{
		"name": "builds", "plugin": map[string]any{"id": "p1", "size": "small"},
	})
	if status != http.StatusCreated {
		t.Fatalf("create machine: %d %s", status, body)
	}
	if !strings.Contains(body, `"progress":""`) {
		t.Errorf("created, no progress reported: %s", body)
	}
	var created struct{ ID string }
	if err := json.Unmarshal([]byte(body), &created); err != nil {
		t.Fatal(err)
	}
	stub.progress = map[string]string{created.ID: protocol.ProgressImagePull}
	for _, path := range []string{"/api/v1/targets/" + created.ID, "/api/v1/targets"} {
		if _, body := doJSON(t, "GET", base+path, token, nil); !strings.Contains(body, `"progress":"image_pull"`) {
			t.Errorf("%s while pulling: %s", path, body)
		}
	}
}

func TestMachines_CreateRefusesConnectionFields(t *testing.T) {
	base, token, stub, _ := machineServer(t)
	for field, value := range map[string]any{"host": "x", "user": "u", "ssh_port": 22, "ssh_key_id": "k", "generate_ssh_key": true, "ssh_proxy": "none", "workspace_root": "/w"} {
		status, body := doJSON(t, "POST", base+"/api/v1/targets", token, map[string]any{"name": "m", "plugin": map[string]any{"id": "p1"}, field: value})
		if status != http.StatusBadRequest || !strings.Contains(body, field) {
			t.Errorf("%s with a plugin: %d %s", field, status, body)
		}
	}
	if status, body := doJSON(t, "POST", base+"/api/v1/targets", token, map[string]any{"name": "m", "kind": "local", "plugin": map[string]any{"id": "p1"}}); status != http.StatusBadRequest || !strings.Contains(body, "kind") {
		t.Errorf("kind local with a plugin: %d %s", status, body)
	}
	if status, body := doJSON(t, "POST", base+"/api/v1/targets", token, map[string]any{"name": "m", "plugin": map[string]any{}}); status != http.StatusBadRequest || !strings.Contains(body, "plugin.id") {
		t.Errorf("plugin without an id: %d %s", status, body)
	}
	cases := []struct {
		err    error
		status int
		text   string
	}{
		{providers.ErrPluginUnavailable, http.StatusConflict, "plugin"},
		{&providers.InvalidError{Field: "size", Msg: "must be one of small"}, http.StatusBadRequest, "size: must be one of small"},
		{providers.ErrQuota, http.StatusConflict, "limit"},
		{registry.ErrNoMasterKey, http.StatusServiceUnavailable, "LOOMUX_MASTER_KEY"},
		{&providers.BadAddressError{Detail: "host"}, http.StatusBadGateway, "address"},
	}
	for _, c := range cases {
		stub.err = c.err
		status, body := doJSON(t, "POST", base+"/api/v1/targets", token, map[string]any{"name": "m", "plugin": map[string]any{"id": "p1"}})
		if status != c.status || !strings.Contains(body, c.text) {
			t.Errorf("%v: %d %s", c.err, status, body)
		}
	}
}

func TestMachines_LifecycleAndDelete(t *testing.T) {
	base, token, stub, store := machineServer(t)
	status, body := doJSON(t, "POST", base+"/api/v1/targets", token, map[string]any{"name": "m", "plugin": map[string]any{"id": "p1"}})
	if status != http.StatusCreated {
		t.Fatalf("create: %d %s", status, body)
	}
	var created struct{ ID string }
	_ = json.Unmarshal([]byte(body), &created)

	for _, verb := range []string{"stop", "start"} {
		if status, body := doJSON(t, "POST", base+"/api/v1/targets/"+created.ID+"/"+verb, token, nil); status != http.StatusAccepted || !strings.Contains(body, `"plugin":{`) {
			t.Errorf("%s: %d %s", verb, status, body)
		}
	}
	if status, _ := doJSON(t, "POST", base+"/api/v1/targets/"+created.ID+"/recreate", token, map[string]any{"size": "large"}); status != http.StatusAccepted || stub.lastSize != "large" {
		t.Errorf("recreate: %d (size %q)", status, stub.lastSize)
	}
	if status, _ := doJSON(t, "POST", base+"/api/v1/targets/nope/start", token, nil); status != http.StatusNotFound {
		t.Errorf("start unknown: %d", status)
	}
	// Routes a machine's connection isn't the user's to change.
	for _, r := range [][2]string{{"POST", "/scan-host-key"}, {"POST", "/pin"}, {"DELETE", "/pin"}, {"POST", "/migrate-ssh"}} {
		status, body := doJSON(t, r[0], base+"/api/v1/targets/"+created.ID+r[1], token, map[string]any{"fingerprint": "x"})
		if status != http.StatusConflict || !strings.Contains(body, "plugin") {
			t.Errorf("%s %s on a machine: %d %s", r[0], r[1], status, body)
		}
	}
	// PUT may change the name and policy, not the connection.
	if status, body := doJSON(t, "PUT", base+"/api/v1/targets/"+created.ID, token, map[string]any{"name": "renamed", "kind": "remote", "host": "lx-abc.fake.invalid", "user": "agent", "ssh_port": 2222, "workspace_root": "/data/work"}); status != http.StatusOK {
		t.Errorf("rename: %d %s", status, body)
	}
	if status, body := doJSON(t, "PUT", base+"/api/v1/targets/"+created.ID, token, map[string]any{"name": "renamed", "kind": "remote", "host": "elsewhere", "user": "agent"}); status != http.StatusBadRequest || !strings.Contains(body, "plugin") {
		t.Errorf("host change: %d %s", status, body)
	}

	// Registered hosts aren't machines.
	plain := &registry.Target{ID: uuid.NewString(), Name: "laptop", Kind: registry.TargetKindRemote, Host: "laptop.example", User: "me"}
	if err := store.CreateTarget(context.Background(), plain); err != nil {
		t.Fatal(err)
	}
	if status, body := doJSON(t, "POST", base+"/api/v1/targets/"+plain.ID+"/stop", token, nil); status != http.StatusConflict || !strings.Contains(body, "registered host") {
		t.Errorf("stop a registered host: %d %s", status, body)
	}

	errCases := []struct {
		err    error
		status int
	}{
		{providers.ErrTaskActive, http.StatusConflict},
		{providers.ErrEphemeralStop, http.StatusConflict},
		{providers.ErrDetached, http.StatusConflict},
		{&providers.BadStateError{Op: "stop", Status: registry.EnvironmentCreating}, http.StatusConflict},
		{errors.New("boom"), http.StatusInternalServerError},
	}
	for _, c := range errCases {
		stub.err = c.err
		if status, _ := doJSON(t, "POST", base+"/api/v1/targets/"+created.ID+"/stop", token, nil); status != c.status {
			t.Errorf("stop with %v: %d", c.err, status)
		}
	}
	stub.err = providers.ErrTaskActive
	if status, _ := doJSON(t, "DELETE", base+"/api/v1/targets/"+created.ID, token, nil); status != http.StatusConflict {
		t.Errorf("delete with a task running: %d", status)
	}
	stub.err = nil
	if status, _ := doJSON(t, "DELETE", base+"/api/v1/targets/"+created.ID, token, nil); status != http.StatusNoContent {
		t.Errorf("delete machine: %d", status)
	}
	if _, err := store.GetTarget(context.Background(), created.ID); !errors.Is(err, registry.ErrNotFound) {
		t.Error("the machine's target survived")
	}
	if status, _ := doJSON(t, "DELETE", base+"/api/v1/targets/"+plain.ID, token, nil); status != http.StatusNoContent {
		t.Errorf("delete a registered host still works: %d", status)
	}
}

// LOOM-238: what an instance offers for a new machine (its
// targets.describe), for the create form; the host's own fields (the
// address template, sshd's user and port) stay out.
func TestMachines_DescribePlugin(t *testing.T) {
	base, token, stub, _ := machineServer(t)
	status, body := doJSON(t, "GET", base+"/api/v1/plugins/p1/targets", token, nil)
	if status != http.StatusOK {
		t.Fatalf("describe: %d %s", status, body)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatal(err)
	}
	want := `{"egress_options":["internet","none"],"environments":2,"image":"ghcr.io/loomux/agent:v9","max_environments":5,"persistent_default":true,"sizes":[{"cpu":"1","disk":"10Gi","memory":"2Gi","name":"small"},{"cpu":"2","cpu_request":"500m","disk":"20Gi","memory":"4Gi","memory_request":"3Gi","name":"medium"}]}`
	if normalized, _ := json.Marshal(got); string(normalized) != want {
		t.Errorf("describe = %s\nwant       %s", normalized, want)
	}
	if status, body := doJSON(t, "GET", base+"/api/v1/plugins/nope/targets", token, nil); status != http.StatusNotFound || !strings.Contains(body, "no such plugin") {
		t.Errorf("an unknown instance: %d %s", status, body)
	}
	for err, want := range map[error]int{
		providers.ErrPluginUnavailable: http.StatusConflict,
		&plugins.CapabilityMissingError{Method: protocol.MethodTargetsDescribe, Capability: protocol.CapTargetsCreate}: http.StatusConflict,
		errors.New("boom"): http.StatusInternalServerError,
	} {
		stub.err = err
		if status, body := doJSON(t, "GET", base+"/api/v1/plugins/p1/targets", token, nil); status != want {
			t.Errorf("%v: %d %s, want %d", err, status, body, want)
		}
	}
	if status, _ := doJSON(t, "GET", base+"/api/v1/plugins/p1/targets", "", nil); status != http.StatusUnauthorized {
		t.Errorf("without a session: %d", status)
	}
}

func TestMachines_NotConfigured(t *testing.T) {
	srv, _, _ := newTestServer(t)
	token, _ := login(t, srv.URL, testPassword)
	status, body := doJSON(t, "POST", srv.URL+"/api/v1/targets", token, map[string]any{"name": "m", "plugin": map[string]any{"id": "p1"}})
	if status != http.StatusNotFound || !strings.Contains(body, "not available") {
		t.Errorf("create machine without machines: %d %s", status, body)
	}
	if status, _ := doJSON(t, "POST", srv.URL+"/api/v1/targets/x/start", token, nil); status != http.StatusNotFound {
		t.Errorf("start without machines: %d", status)
	}
	if status, _ := doJSON(t, "GET", srv.URL+"/api/v1/plugins/p1/targets", token, nil); status != http.StatusNotFound {
		t.Errorf("describe without machines: %d", status)
	}
}

func TestCredentials_TargetScope(t *testing.T) {
	base, token, vault := credentialServer(t)
	ctx := context.Background()
	target := &registry.Target{ID: uuid.NewString(), Name: "machine", Kind: registry.TargetKindRemote, Host: "lx.fake.invalid", User: "agent"}
	if err := vault.CreateTarget(ctx, target); err != nil {
		t.Fatal(err)
	}
	status, body := doJSON(t, "POST", base+"/api/v1/credentials", token, map[string]string{"name": "ANTHROPIC_API_KEY", "value": "sk-SECRET", "target_id": target.ID})
	if status != http.StatusCreated || !strings.Contains(body, `"target_id":"`+target.ID+`"`) || strings.Contains(body, "SECRET") {
		t.Fatalf("create: %d %s", status, body)
	}
	if status, body := doJSON(t, "GET", base+"/api/v1/credentials", token, nil); status != http.StatusOK || !strings.Contains(body, `"target_id":"`+target.ID+`"`) {
		t.Errorf("list: %d %s", status, body)
	}
	if status, body := doJSON(t, "POST", base+"/api/v1/credentials", token, map[string]string{"name": "X", "value": "v", "target_id": "no-such-target"}); status != http.StatusBadRequest || !strings.Contains(body, "target") {
		t.Errorf("unknown target: %d %s", status, body)
	}
}

// LOOM-269: each attach command also comes as argv, the arguments to
// execute directly with no shell. A plugin's is passed through, one from
// a plugin that sends none is absent, and the ssh form's last argument is
// the whole remote command, which the line to paste quotes.
func TestAttachInfo_Argv(t *testing.T) {
	base, token, stub, store := machineServer(t)
	ctx := context.Background()
	target := &registry.Target{ID: "m1", Name: "box", Kind: registry.TargetKindRemote, Host: "10.0.0.7", User: "agent", SSHPort: 2222}
	if err := store.CreateTarget(ctx, target); err != nil {
		t.Fatal(err)
	}
	stub.envs[target.ID] = &registry.Environment{ID: "abc", TargetID: target.ID}
	plain := &registry.Target{ID: "r1", Name: "host-a", Kind: registry.TargetKindRemote, Host: "host-a.example.com", User: "orski"}
	if err := store.CreateTarget(ctx, plain); err != nil {
		t.Fatal(err)
	}
	local := &registry.Target{ID: "l1", Name: "here", Kind: registry.TargetKindLocal}
	if err := store.CreateTarget(ctx, local); err != nil {
		t.Fatal(err)
	}
	for _, tg := range []*registry.Target{target, plain, local} {
		ws := &registry.Workspace{ID: "ws-" + tg.ID, Name: "ws-" + tg.ID, Path: "/w", TargetID: tg.ID, Status: registry.WorkspaceStatusIdle}
		if err := store.CreateWorkspace(ctx, ws); err != nil {
			t.Fatal(err)
		}
		if err := store.CreateTask(ctx, &registry.Task{ID: "t-" + tg.ID, WorkspaceID: ws.ID, Kind: registry.TaskKindAgent,
			TmuxSession: "loomux-" + tg.ID, Status: registry.TaskStatusAwaitingInput}); err != nil {
			t.Fatal(err)
		}
	}
	type cmd struct {
		Via     string   `json:"via"`
		Command string   `json:"command"`
		Argv    []string `json:"argv"`
	}
	get := func(task string) []cmd {
		t.Helper()
		status, body := doJSON(t, http.MethodGet, base+"/api/v1/tasks/"+task+"/attach-info", token, nil)
		var out struct {
			AttachCommands []cmd `json:"attach_commands"`
		}
		if err := json.Unmarshal([]byte(body), &out); err != nil || status != http.StatusOK {
			t.Fatalf("attach-info %s = %d %s: %v", task, status, body, err)
		}
		return out.AttachCommands
	}

	got := get("t-m1")
	if len(got) != 3 {
		t.Fatalf("attach_commands = %+v; want the plugin's two, then ssh", got)
	}
	wantKubectl := []string{"kubectl", "exec", "-it", "lx-abc", "--", "tmux", "-L", "loomux", "attach", "-t", "loomux-m1"}
	if got[0].Via != "kubectl" || !slices.Equal(got[0].Argv, wantKubectl) || got[0].Command != strings.Join(wantKubectl, " ") {
		t.Errorf("plugin command = %+v", got[0])
	}
	if got[1].Via != "legacy" || got[1].Argv != nil || got[1].Command != "legacy attach loomux-m1" {
		t.Errorf("a command with no argv = %+v; want it passed on without one", got[1])
	}
	remote := "tmux -L loomux attach -t loomux-m1"
	if got[2].Via != "ssh" || !slices.Equal(got[2].Argv, []string{"ssh", "-p", "2222", "agent@10.0.0.7", "-t", remote}) ||
		got[2].Command != "ssh -p 2222 agent@10.0.0.7 -t '"+remote+"'" {
		t.Errorf("ssh command = %+v", got[2])
	}

	got = get("t-r1")
	if len(got) != 1 || !slices.Equal(got[0].Argv, []string{"ssh", "orski@host-a.example.com", "-t", "tmux -L loomux attach -t loomux-r1"}) ||
		got[0].Command != "ssh orski@host-a.example.com -t 'tmux -L loomux attach -t loomux-r1'" {
		t.Errorf("ssh on the default port = %+v", got)
	}
	if got := get("t-l1"); len(got) != 0 {
		t.Errorf("a local target's attach_commands = %+v; want none", got)
	}
}
