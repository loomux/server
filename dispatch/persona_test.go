package dispatch_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Loomux/server/dispatch"
	"github.com/Loomux/server/registry"
)

// LOOM-350: a request's persona is kept on the job, which runs from its
// row alone, and is checked for form at submit.
func TestSubmitKeepsPersona(t *testing.T) {
	store := newStore(t)
	got := make(chan string, 1)
	svc := newService(t, store, func(ctx context.Context, d *registry.Dispatch) (string, error) {
		got <- d.Persona
		return "ok", nil
	})
	d, err := svc.Submit(context.Background(), dispatch.Request{ConversationID: "c", Message: "review", Persona: "reviewer"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	if d.Persona != "reviewer" {
		t.Errorf("queued dispatch persona = %q, want reviewer", d.Persona)
	}
	waitDone(t, svc, d.ID)
	if p := <-got; p != "reviewer" {
		t.Errorf("run saw persona %q, want reviewer", p)
	}
	if stored, err := store.GetDispatch(context.Background(), d.ID); err != nil || stored.Persona != "reviewer" {
		t.Errorf("stored dispatch = %+v, %v; want persona reviewer", stored, err)
	}

	for _, bad := range []string{"-x", "../x", "a b", "a;b"} {
		if _, err := svc.Submit(context.Background(), dispatch.Request{ConversationID: "c2", Message: "m", Persona: bad}); !errors.Is(err, dispatch.ErrInvalidRequest) {
			t.Errorf("Submit(persona %q) = %v, want ErrInvalidRequest", bad, err)
		}
	}
}

// A retry with the same key must ask for the same persona: another one is
// another request, not the same one sent twice.
func TestIdempotencyKeyCoversPersona(t *testing.T) {
	svc := newService(t, newStore(t), func(context.Context, *registry.Dispatch) (string, error) { return "ok", nil })
	first, err := svc.Submit(context.Background(), dispatch.Request{ConversationID: "c", Message: "m", Persona: "reviewer", IdempotencyKey: "k"})
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	waitDone(t, svc, first.ID)
	again, err := svc.Submit(context.Background(), dispatch.Request{ConversationID: "c", Message: "m", Persona: "reviewer", IdempotencyKey: "k"})
	if err != nil || again.ID != first.ID {
		t.Fatalf("retry = %+v, %v; want the first dispatch", again, err)
	}
	for _, p := range []string{"", "builder"} {
		if _, err := svc.Submit(context.Background(), dispatch.Request{ConversationID: "c", Message: "m", Persona: p, IdempotencyKey: "k"}); !errors.Is(err, dispatch.ErrKeyReused) {
			t.Errorf("Submit(persona %q, same key) = %v, want ErrKeyReused", p, err)
		}
	}
}

// Two submits with the same key: if the other one stored the request
// while this one was being checked, that job is the answer, not this
// check's refusal (review of #607).
func TestSubmitAdmitRefusalYieldsToAConcurrentSubmit(t *testing.T) {
	svc := newService(t, newStore(t), func(context.Context, *registry.Dispatch) (string, error) { return "ok", nil })
	req := dispatch.Request{ConversationID: "c", Message: "m", Persona: "reviewer", IdempotencyKey: "k"}
	var other *registry.Dispatch
	refused := errors.New("persona not allowed any more")
	racing := req
	racing.Admit = func(ctx context.Context) error {
		var err error
		if other, err = svc.Submit(ctx, req); err != nil {
			t.Errorf("concurrent Submit: %v", err)
		}
		return refused
	}
	got, err := svc.Submit(context.Background(), racing)
	if err != nil || other == nil || got.ID != other.ID {
		t.Fatalf("Submit = %+v, %v; want the concurrent submit's job %+v", got, err, other)
	}
	// With no job under the key, the refusal stands.
	alone := dispatch.Request{ConversationID: "c2", Message: "m", Persona: "reviewer", IdempotencyKey: "k2",
		Admit: func(context.Context) error { return refused }}
	if _, err := svc.Submit(context.Background(), alone); !errors.Is(err, refused) {
		t.Errorf("Submit(refused, no job under the key) = %v, want the refusal", err)
	}
}
