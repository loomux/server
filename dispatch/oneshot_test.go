package dispatch_test

import (
	"context"
	"errors"
	"testing"

	"github.com/Loomux/server/dispatch"
	"github.com/Loomux/server/registry"
)

// LOOM-351: a one-shot request is kept on the job, which runs from its row
// alone, and a retry with the same key must ask for the same.
func TestSubmitKeepsOneShot(t *testing.T) {
	store := newStore(t)
	got := make(chan bool, 1)
	svc := newService(t, store, func(ctx context.Context, d *registry.Dispatch) (string, error) {
		got <- d.OneShot
		return "ok", nil
	})
	d, err := svc.Submit(context.Background(), dispatch.Request{ConversationID: "c", Message: "review", OneShot: true, IdempotencyKey: "k"})
	if err != nil || !d.OneShot {
		t.Fatalf("Submit = %+v, %v; want a one-shot", d, err)
	}
	waitDone(t, svc, d.ID)
	if !<-got {
		t.Error("the run didn't see one_shot")
	}
	if stored, err := store.GetDispatch(context.Background(), d.ID); err != nil || !stored.OneShot {
		t.Errorf("stored dispatch = %+v, %v; want one_shot", stored, err)
	}
	again, err := svc.Submit(context.Background(), dispatch.Request{ConversationID: "c", Message: "review", OneShot: true, IdempotencyKey: "k"})
	if err != nil || again.ID != d.ID {
		t.Errorf("retry = %+v, %v; want the first dispatch", again, err)
	}
	if _, err := svc.Submit(context.Background(), dispatch.Request{ConversationID: "c", Message: "review", IdempotencyKey: "k"}); !errors.Is(err, dispatch.ErrKeyReused) {
		t.Errorf("Submit(no one_shot, same key) = %v, want ErrKeyReused", err)
	}
}
