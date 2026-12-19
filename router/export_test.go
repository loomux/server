package router

import (
	"context"
	"time"

	"github.com/Loomux/server/registry"
)

// Test-only exports: what an agent CLI probe prints, so router_test's
// fake executor can answer one without hard-coding the wire format.
const (
	AgentProbePathPrefix    = agentProbePathPrefix
	AgentProbeVersionPrefix = agentProbeVersionPrefix
	AgentProbeAbsent        = agentProbeAbsent
	AgentProbeAuthBegin     = agentProbeAuthBegin
	AgentProbeAuthEnd       = agentProbeAuthEnd
	HealthProbeTmuxPrefix   = healthProbeTmuxPrefix
	HealthProbeDiskPrefix   = healthProbeDiskPrefix
)

// SignInProblemFor is signInProblemFor (LOOM-316).
var SignInProblemFor = signInProblemFor

// ProvisioningMarker starts every provisioning recipe; tests use it to
// recognise one.
const ProvisioningMarker = provisioningMarker

// LaunchCommandForTest composes the command launchAgent would run, so an
// adapter's own tests can assert the whole argv.
func (at AgentType) LaunchCommandForTest(workspaceDir, prompt, permissionMode string) string {
	return at.launchCommand(workspaceDir, prompt, permissionMode, nil)
}

// LaunchCommandWithArgsForTest is LaunchCommandForTest with a target's
// pin for agent type name (LOOM-307).
func (at AgentType) LaunchCommandWithArgsForTest(name, workspaceDir, prompt, permissionMode string, pin registry.AgentArgs) (string, error) {
	pinned, err := at.pinnedArgs(name, pin)
	if err != nil {
		return "", err
	}
	return at.launchCommand(workspaceDir, prompt, permissionMode, pinned), nil
}

// SetBootRetry shortens startup reconciliation's retry pacing for a test.
func SetBootRetry(every, upTo time.Duration) (restore func()) {
	oldEvery, oldUpTo := bootRetry, bootRetryFor
	bootRetry, bootRetryFor = every, upTo
	return func() { bootRetry, bootRetryFor = oldEvery, oldUpTo }
}

// LockConversation holds conversationID's turn lock, as a turn in flight
// does, until the returned func is called.
func LockConversation(r *Router, conversationID string) (unlock func()) {
	unlock, _ = r.conversations.lock(context.Background(), conversationID)
	return unlock
}

// ExpireOffer makes conversationID's offer awaiting a yes expire now, as
// if pendingTTL had passed.
func ExpireOffer(r *Router, conversationID string) {
	r.pending.mu.Lock()
	defer r.pending.mu.Unlock()
	if a, ok := r.pending.byID[conversationID]; ok {
		a.expires = time.Now().Add(-time.Second)
		r.pending.byID[conversationID] = a
	}
}

// ConversationHistory is the history the routing model would be given
// on conversationID's next turn.
func ConversationHistory(ctx context.Context, r *Router, conversationID string) ([]ConversationTurn, error) {
	history, _, _, _, err := r.conversationContext(ctx, conversationID, nil)
	return history, err
}

// EarlierConversation is the note a fresh agent in workspaceID would get
// in front of message on conversationID.
func EarlierConversation(ctx context.Context, r *Router, conversationID, workspaceID, message string) (string, error) {
	return r.earlierConversation(ctx, conversationID, workspaceID, message)
}

// WithLaunchSetupForTest is withLaunchSetup (LOOM-301).
func (at AgentType) WithLaunchSetupForTest(launch string) string { return at.withLaunchSetup(launch) }
