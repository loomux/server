package api_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/Loomux/server/api"
)

// LOOM-175: a session ends at its absolute lifetime however recently it
// was used, for requests, the session list and an open stream alike.
// With no absolute lifetime it lives on.
//
// On the session clock: against a real 400ms lifetime, a loaded machine
// let the new session expire before its own list request was served. The
// sliding window stays far longer than the test's hours, so it is never
// what ends the session: the stream's check reads the session, then the
// clock, and may find the clock moved on from the use it read.
func TestSession_AbsoluteLifetime(t *testing.T) {
	const ttl, maxAge = 1000 * time.Hour, 3 * time.Hour
	clock := newStepClock()
	srv, _, _ := newTestServer(t, api.WithSessionTTL(ttl), api.WithSessionMaxAge(maxAge), api.WithClock(clock.Now),
		api.WithStreamPollInterval(10*time.Millisecond), api.WithStreamHeartbeat(50*time.Millisecond))
	token, _ := login(t, srv.URL, testPassword)
	ended := watchEnd(openStream(t, srv.URL, token, "c-abs"))
	status := func(url, token string) int {
		resp := authedRequest(t, http.MethodGet, url+"/api/v1/sessions", token, nil)
		resp.Body.Close()
		return resp.StatusCode
	}

	// Used at the very last moment of its lifetime.
	clock.Advance(maxAge)
	if got := status(srv.URL, token); got != http.StatusOK {
		t.Fatalf("a session at its absolute lifetime: %d, want 200", got)
	}
	select {
	case <-ended:
		t.Error("its stream ended within its lifetime")
	default:
	}

	clock.Advance(time.Millisecond)
	// Its stream ends by itself, before any request of its own finds it
	// expired and deletes it.
	if !endsWithin(ended, 5*time.Second) {
		t.Error("its stream stayed open")
	}
	// Another session's list doesn't show a session past it either.
	other, _ := login(t, srv.URL, testPassword)
	if _, sessions := listSessions(t, srv.URL, other); len(sessions) != 1 || !sessions[0].Current {
		t.Errorf("sessions = %+v, want only the new one", sessions)
	}
	if got := status(srv.URL, token); got != http.StatusUnauthorized {
		t.Fatalf("a session just used, past its absolute lifetime: %d, want 401", got)
	}

	clock = newStepClock()
	off, _, _ := newTestServer(t, api.WithSessionTTL(ttl), api.WithSessionMaxAge(0), api.WithClock(clock.Now))
	offToken, _ := login(t, off.URL, testPassword)
	clock.Advance(2 * maxAge)
	if got := status(off.URL, offToken); got != http.StatusOK {
		t.Errorf("with no absolute lifetime: %d, want 200", got)
	}
}
