package storetest

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Loomux/server/registry"
)

// waitScene drives one conversation through a waits case. Each step
// returns the time the store stamped on the change, which is what the
// wait it opens or closes must carry. Cases can share a store: ids are
// short names within the case, id makes them the store's.
type waitScene struct {
	t    *testing.T
	s    registry.Store
	ws   *registry.Workspace
	conv string
}

func newWaitScene(t *testing.T, s registry.Store) *waitScene {
	t.Helper()
	return &waitScene{t: t, s: s, ws: createTestWorkspace(t, s), conv: "conv-" + t.Name()}
}

func (c *waitScene) id(name string) string { return c.conv + "/" + name }

func (c *waitScene) create(id string, kind registry.TaskKind, status registry.TaskStatus, ws *registry.Workspace) time.Time {
	c.t.Helper()
	task := &registry.Task{ID: c.id(id), WorkspaceID: ws.ID, Kind: kind, AgentType: "claude-code", TmuxSession: "loomux-" + id,
		Status: status, ConversationID: c.conv}
	if err := c.s.CreateTask(context.Background(), task); err != nil {
		c.t.Fatalf("CreateTask(%s): %v", id, err)
	}
	return task.UpdatedAt
}

func (c *waitScene) agent(id string) time.Time {
	c.t.Helper()
	return c.create(id, registry.TaskKindAgent, registry.TaskStatusRunning, c.ws)
}

// to writes a task's status the way the orchestrator does.
func (c *waitScene) to(id string, status registry.TaskStatus) time.Time {
	c.t.Helper()
	task, err := c.s.GetTask(context.Background(), c.id(id))
	if err != nil {
		c.t.Fatalf("GetTask(%s): %v", id, err)
	}
	from := task.Status
	task.Status, task.Attention = status, nil
	if status == registry.TaskStatusNeedsAttention {
		task.Attention = &registry.Attention{Kind: registry.AttentionQuestion, Question: "which?"}
	}
	if applied, err := c.s.TransitionTask(context.Background(), task, from); err != nil || !applied {
		c.t.Fatalf("TransitionTask(%s, %s): %v, %v", id, status, applied, err)
	}
	return task.UpdatedAt
}

// fail fails a task as the router does, with why.
func (c *waitScene) fail(id string, class registry.ErrorClass) time.Time {
	c.t.Helper()
	task, err := c.s.GetTask(context.Background(), c.id(id))
	if err != nil {
		c.t.Fatalf("GetTask(%s): %v", id, err)
	}
	from := task.Status
	task.Status, task.Attention, task.ErrorClass, task.FailureReason = registry.TaskStatusFailed, nil, class, "test"
	if applied, err := c.s.TransitionTask(context.Background(), task, from); err != nil || !applied {
		c.t.Fatalf("TransitionTask(%s, failed %s): %v, %v", id, class, applied, err)
	}
	return task.UpdatedAt
}

func (c *waitScene) submit(id string) *registry.Dispatch {
	c.t.Helper()
	d := newTestDispatch(c.id(id), c.conv)
	if err := c.s.CreateDispatch(context.Background(), d, nil); err != nil {
		c.t.Fatalf("CreateDispatch(%s): %v", id, err)
	}
	return d
}

func (c *waitScene) finish(d *registry.Dispatch, status registry.DispatchStatus, class registry.ErrorClass) time.Time {
	c.t.Helper()
	from, at := d.Status, time.Now().UTC()
	d.Status, d.ErrorClass, d.FinishedAt = status, class, &at
	if err := c.s.TransitionDispatch(context.Background(), d, from); err != nil {
		c.t.Fatalf("TransitionDispatch(%s): %v", d.ID, err)
	}
	return at
}

func (c *waitScene) offer(id string, created time.Time) {
	c.t.Helper()
	if err := c.s.CreateConfirmation(context.Background(), &registry.Confirmation{ID: c.id(id), ConversationID: c.conv,
		Kind: registry.ConfirmationRunCommand, CreatedAt: created, ExpiresAt: created.Add(15 * time.Minute)}); err != nil {
		c.t.Fatalf("CreateConfirmation(%s): %v", id, err)
	}
}

func (c *waitScene) takeover(id string) time.Time {
	c.t.Helper()
	task, err := c.s.GetTask(context.Background(), c.id(id))
	if err != nil {
		c.t.Fatalf("GetTask(%s): %v", id, err)
	}
	from := task.Status
	task.Status = registry.TaskStatusHumanTakeover
	if _, applied, err := c.s.AcquireDriveHold(context.Background(), driveHold(c.id("hold-"+id), c.id(id), "sess", time.Now()), task, from, ""); err != nil || !applied {
		c.t.Fatalf("AcquireDriveHold(%s): %v, %v", id, applied, err)
	}
	return task.UpdatedAt
}

func (c *waitScene) release(id string) time.Time {
	c.t.Helper()
	res, err := c.s.ReleaseTaskHold(context.Background(), c.id(id), c.id("hold-"+id), registry.HoldEndReleased, time.Now())
	if err != nil || !res.TaskReleased {
		c.t.Fatalf("ReleaseTaskHold(%s): %+v, %v", id, res, err)
	}
	return res.Task.UpdatedAt
}

// waitWant is one wait expected of a case. closed is zero for one still
// open: a task's shows in ListOpenTaskWaits, any other nowhere.
type waitWant struct {
	kind           registry.WaitKind
	ref            string
	opened, closed time.Time
	reason         registry.WaitCloseReason
}

func waitRef(w *registry.Wait) string { return w.TaskID + w.DispatchID + w.ConfirmationID }

// check compares every wait the store has with want, in order opened.
func (c *waitScene) check(want ...waitWant) {
	c.t.Helper()
	ctx := context.Background()
	ended, _, err := c.s.ListWaits(ctx, time.Now().Add(-1000*time.Hour), time.Now().Add(time.Hour))
	if err != nil {
		c.t.Fatalf("ListWaits: %v", err)
	}
	open, err := c.s.ListOpenTaskWaits(ctx)
	if err != nil {
		c.t.Fatalf("ListOpenTaskWaits: %v", err)
	}
	got := map[bool][]*registry.Wait{}
	for _, w := range append(ended, open...) {
		if w.ConversationID == c.conv {
			got[w.ClosedAt != nil] = append(got[w.ClosedAt != nil], w)
		}
	}
	for _, w := range want {
		list := got[!w.closed.IsZero()]
		if len(list) == 0 {
			c.t.Errorf("missing wait: %+v", w)
			continue
		}
		g := list[0]
		got[!w.closed.IsZero()] = list[1:]
		if g.Kind != w.kind || waitRef(g) != c.id(w.ref) || !g.OpenedAt.Equal(w.opened) || g.CloseReason != w.reason {
			c.t.Errorf("wait = %+v, want %+v", g, w)
		}
		if w.closed.IsZero() != (g.ClosedAt == nil) || (g.ClosedAt != nil && !g.ClosedAt.Equal(w.closed)) {
			c.t.Errorf("wait %s closed at %v, want %v", waitRef(g), g.ClosedAt, w.closed)
		}
	}
	for _, list := range got {
		for _, g := range list {
			c.t.Errorf("unexpected wait: %+v", g)
		}
	}
}

// testWaits: what each way a conversation starts and stops waiting on the
// user leaves on record (LOOM-322). The cases named with dashes are the
// server cases of loomux/web's
// docs/design/today-historical-waits.vectors.json, less those about the
// migration, which each backend tests on its own.
func testWaits(t *testing.T, s registry.Store) {
	const (
		running   = registry.TaskStatusRunning
		awaiting  = registry.TaskStatusAwaitingInput
		attention = registry.TaskStatusNeedsAttention
	)
	ctx := context.Background()
	cases := []struct {
		name string
		run  func(c *waitScene)
	}{
		{"reply-wait-answered", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", awaiting)
			b := c.to("t1", running)
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitAnswered})
		}},
		{"prompt-replaced-then-answered", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", attention)
			c.to("t1", attention)
			b := c.to("t1", running)
			c.check(waitWant{registry.WaitPrompt, "t1", a, b, registry.WaitAnswered})
		}},
		{"prompt-replaced-across-midnight-stays-one-open-wait", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", attention)
			c.to("t1", attention)
			c.check(waitWant{kind: registry.WaitPrompt, ref: "t1", opened: a})
		}},
		{"takeover-ends-and-release-reopens", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", awaiting)
			b := c.takeover("t1")
			d := c.release("t1")
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitEnded},
				waitWant{kind: registry.WaitAwaiting, ref: "t1", opened: d})
		}},
		{"offer-never-answered", func(c *waitScene) {
			made := time.Now().UTC().Add(-20 * time.Minute)
			c.offer("o1", made)
			c.check(waitWant{registry.WaitOffer, "o1", made, made.Add(15 * time.Minute), registry.WaitExpired})
		}},
		{"interrupted-turn-then-retry", func(c *waitScene) {
			a := c.finish(c.submit("d1"), registry.DispatchStatusInterrupted, registry.ErrorClassInterrupted)
			d2 := c.submit("d2")
			c.check(waitWant{registry.WaitFailed, "d1", a, d2.CreatedAt, registry.WaitAnswered})
		}},
		{"cancelled-turn-is-not-a-wait", func(c *waitScene) {
			c.finish(c.submit("d1"), registry.DispatchStatusFailed, registry.ErrorClassCancelled)
			c.finish(c.submit("d2"), registry.DispatchStatusFailed, registry.ErrorClassTakenOver)
			c.finish(c.submit("d3"), registry.DispatchStatusSucceeded, "")
			c.submit("d4")
			c.check()
		}},
		{"another-task-supersedes", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", awaiting)
			b := c.agent("t2")
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitEnded})
		}},
		{"direct-answer-and-reap-change-nothing", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", awaiting)
			c.finish(c.submit("d1"), registry.DispatchStatusSucceeded, "")
			if err := c.s.SetTaskReapedAt(ctx, c.id("t1"), time.Now().UTC()); err != nil {
				c.t.Fatal(err)
			}
			c.check(waitWant{kind: registry.WaitAwaiting, ref: "t1", opened: a})
		}},
		{"turn-that-completes-the-task-leaves-no-wait", func(c *waitScene) {
			d := c.submit("d1")
			c.agent("t1")
			c.to("t1", awaiting)
			c.to("t1", registry.TaskStatusCompleted)
			c.finish(d, registry.DispatchStatusSucceeded, "")
			c.check()
		}},
		{"offer-expired-by-a-restart", func(c *waitScene) {
			made := time.Now().UTC().Add(-5 * time.Minute)
			c.offer("o1", made)
			if n, err := c.s.ExpirePendingConfirmations(ctx); err != nil || n < 1 {
				c.t.Fatalf("ExpirePendingConfirmations = %d, %v", n, err)
			}
			confs, err := c.s.ListConfirmationsByConversation(ctx, c.conv)
			if err != nil || len(confs) != 1 || confs[0].ResolvedAt == nil {
				c.t.Fatalf("confirmations = %+v, %v", confs, err)
			}
			c.check(waitWant{registry.WaitOffer, "o1", made, *confs[0].ResolvedAt, registry.WaitExpired})
		}},
		{"one-shot-supersedes", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", awaiting)
			b := c.create("t2", registry.TaskKindOneShot, running, c.ws)
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitEnded})
		}},
		{"reap-of-a-superseded-task-does-not-reopen", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", awaiting)
			b := c.create("t2", registry.TaskKindCommand, running, c.ws)
			c.to("t2", awaiting) // a command's way to completed
			c.to("t2", registry.TaskStatusCompleted)
			if err := c.s.SetTaskReapedAt(ctx, c.id("t1"), time.Now().UTC()); err != nil {
				c.t.Fatal(err)
			}
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitEnded})
		}},
		{"superseded-prompt-replaced-opens-again", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", attention)
			b := c.agent("t2")
			d := c.to("t1", attention)
			c.check(waitWant{registry.WaitPrompt, "t1", a, b, registry.WaitEnded},
				waitWant{kind: registry.WaitPrompt, ref: "t1", opened: d})
		}},
		{"deleting-the-newest-task-reopens-the-older-one", func(c *waitScene) {
			other := &registry.Workspace{ID: "ws-other", Name: "other", Path: "/srv/other", TargetID: c.ws.TargetID, Status: registry.WorkspaceStatusIdle}
			if err := c.s.CreateWorkspace(ctx, other); err != nil {
				c.t.Fatal(err)
			}
			c.agent("t1")
			a := c.to("t1", awaiting)
			b := c.create("t2", registry.TaskKindAgent, running, other)
			if err := c.s.DeleteWorkspaceAndTasks(ctx, other.ID); err != nil {
				c.t.Fatal(err)
			}
			t1, err := c.s.GetTask(ctx, c.id("t1"))
			if err != nil {
				c.t.Fatal(err)
			}
			if !t1.UpdatedAt.After(b) {
				c.t.Errorf("t1's updated_at = %v, want it moved past the deletion", t1.UpdatedAt)
			}
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitEnded},
				waitWant{kind: registry.WaitAwaiting, ref: "t1", opened: t1.UpdatedAt})
		}},
		{"offer-answer-write-fails", func(c *waitScene) {
			// All the store has is the pending offer. A failing write
			// needs the database: TestResolveConfirmation_FailureKeepsWait
			// (registry/sqlite).
			made := time.Now().UTC().Add(-16 * time.Minute)
			c.offer("o1", made)
			c.check(waitWant{registry.WaitOffer, "o1", made, made.Add(15 * time.Minute), registry.WaitExpired})
		}},

		{"offer answered after its deadline", func(c *waitScene) {
			made := time.Now().UTC().Add(-16 * time.Minute)
			for i, status := range []registry.ConfirmationStatus{registry.ConfirmationApproved, registry.ConfirmationDenied} {
				id := []string{"o1", "o2"}[i]
				c.offer(id, made)
				if err := c.s.ResolveConfirmation(ctx, c.id(id), status, ""); err != nil {
					c.t.Fatal(err)
				}
			}
			c.check(waitWant{registry.WaitOffer, "o1", made, made.Add(15 * time.Minute), registry.WaitExpired},
				waitWant{registry.WaitOffer, "o2", made, made.Add(15 * time.Minute), registry.WaitExpired})
		}},
		{"offer answered", func(c *waitScene) {
			made := time.Now().UTC().Add(-5 * time.Minute)
			c.offer("o1", made)
			c.check() // open: neither ended nor a task's
			if err := c.s.ResolveConfirmation(ctx, c.id("o1"), registry.ConfirmationDenied, ""); err != nil {
				c.t.Fatal(err)
			}
			confs, err := c.s.ListConfirmationsByConversation(ctx, c.conv)
			if err != nil || confs[0].ResolvedAt == nil {
				c.t.Fatalf("confirmations = %+v, %v", confs, err)
			}
			c.check(waitWant{registry.WaitOffer, "o1", made, *confs[0].ResolvedAt, registry.WaitAnswered})
		}},
		{"offer settled after its deadline ended at it", func(c *waitScene) {
			made := time.Now().UTC().Add(-time.Hour)
			c.offer("o1", made)
			if err := c.s.ResolveConfirmation(ctx, c.id("o1"), registry.ConfirmationExpired, ""); err != nil {
				c.t.Fatal(err)
			}
			c.check(waitWant{registry.WaitOffer, "o1", made, made.Add(15 * time.Minute), registry.WaitExpired})
		}},
		{"turn that fails the task at its end leaves only the failure", func(c *waitScene) {
			d := c.submit("d1")
			c.agent("t1")
			c.to("t1", awaiting)
			c.to("t1", registry.TaskStatusFailed)
			a := c.finish(d, registry.DispatchStatusFailed, registry.ErrorClassAgentRateLimited)
			d2 := c.submit("d2")
			c.check(waitWant{registry.WaitFailed, "d1", a, d2.CreatedAt, registry.WaitAnswered})
		}},
		{"late output completes a task that had been waiting", func(c *waitScene) {
			c.agent("t1")
			c.finish(c.submit("d1"), registry.DispatchStatusSucceeded, "")
			a := c.to("t1", awaiting)
			d := c.submit("d2") // sent since, so not the turn that left it waiting
			b := c.to("t1", registry.TaskStatusCompleted)
			c.finish(d, registry.DispatchStatusSucceeded, "")
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitEnded})
		}},
		{"reply to an agent whose session was reaped answers it", func(c *waitScene) {
			// Asked on Friday, reaped over the weekend, answered on Monday:
			// the router fails the lost task and starts a fresh agent.
			d1 := c.submit("d1")
			c.agent("t1")
			a := c.to("t1", awaiting)
			c.finish(d1, registry.DispatchStatusSucceeded, "")
			if err := c.s.SetTaskReapedAt(ctx, c.id("t1"), time.Now().UTC()); err != nil {
				c.t.Fatal(err)
			}
			c.submit("d2")
			b := c.fail("t1", registry.ErrorClassSessionLost)
			c.agent("t2")
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitAnswered})
		}},
		{"reply to a prompt whose session is gone answers it", func(c *waitScene) {
			d1 := c.submit("d1")
			c.agent("t1")
			a := c.to("t1", attention)
			c.finish(d1, registry.DispatchStatusSucceeded, "")
			c.submit("d2")
			b := c.fail("t1", registry.ErrorClassSessionLost)
			c.check(waitWant{registry.WaitPrompt, "t1", a, b, registry.WaitAnswered})
		}},
		{"reply that finds the agent exited answers it", func(c *waitScene) {
			// It was there when the router looked, and gone when the reply
			// was pasted.
			d1 := c.submit("d1")
			c.agent("t1")
			a := c.to("t1", awaiting)
			c.finish(d1, registry.DispatchStatusSucceeded, "")
			d2 := c.submit("d2")
			b := c.fail("t1", registry.ErrorClassAgentExited)
			f := c.finish(d2, registry.DispatchStatusFailed, registry.ErrorClassAgentExited)
			d3 := c.submit("d3")
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitAnswered},
				waitWant{registry.WaitFailed, "d2", f, d3.CreatedAt, registry.WaitAnswered})
		}},
		{"reply cancelled before it reached the agent ends it", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", awaiting)
			c.submit("d1")
			b := c.fail("t1", registry.ErrorClassCancelled)
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitEnded})
		}},
		{"reply sent without a dispatch to a lost session answers it", func(c *waitScene) {
			// loomuxd -message goes straight to the router.
			c.agent("t1")
			a := c.to("t1", awaiting)
			b := c.fail("t1", registry.ErrorClassSessionLost)
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitAnswered})
		}},
		{"reply that can't be sent answers it", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", awaiting)
			b := c.fail("t1", registry.ErrorClassSendFailed)
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitAnswered})
		}},
		{"reply to a prompt on an unreachable target answers it", func(c *waitScene) {
			d1 := c.submit("d1")
			c.agent("t1")
			a := c.to("t1", attention)
			c.finish(d1, registry.DispatchStatusSucceeded, "")
			c.submit("d2")
			b := c.fail("t1", registry.ErrorClassTargetUnreachable)
			c.check(waitWant{registry.WaitPrompt, "t1", a, b, registry.WaitAnswered})
		}},
		{"target lost while the turn that opened the wait is relayed ends it", func(c *waitScene) {
			// A turn without a dispatch (loomuxd -message): with one, the
			// wait is dropped.
			c.agent("t1")
			a := c.to("t1", awaiting)
			b := c.fail("t1", registry.ErrorClassTargetUnreachable)
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitEnded})
		}},
		{"retired as a duplicate under a reply to another task ends it", func(c *waitScene) {
			c.agent("t1")
			c.agent("t2")
			a := c.to("t2", awaiting)
			c.submit("d1") // goes to t1, whose session is the live one
			b := c.fail("t2", registry.ErrorClassInternal)
			c.check(waitWant{registry.WaitAwaiting, "t2", a, b, registry.WaitEnded})
		}},
		{"takeover at a prompt during its turn ends the wait", func(c *waitScene) {
			c.submit("d1")
			c.agent("t1")
			a := c.to("t1", attention)
			b := c.takeover("t1")
			c.check(waitWant{registry.WaitPrompt, "t1", a, b, registry.WaitEnded})
		}},
		{"prompt after a reply wait is a wait of its own", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", awaiting)
			b := c.to("t1", attention)
			c.check(waitWant{registry.WaitAwaiting, "t1", a, b, registry.WaitEnded},
				waitWant{kind: registry.WaitPrompt, ref: "t1", opened: b})
		}},
		{"deleting an older task leaves the newest one's wait", func(c *waitScene) {
			c.agent("t1")
			c.agent("t2")
			a := c.to("t2", awaiting)
			if err := c.s.DeleteTask(ctx, c.id("t1")); err != nil {
				c.t.Fatal(err)
			}
			c.check(waitWant{kind: registry.WaitAwaiting, ref: "t2", opened: a})
		}},
		{"deleting a task with no conversation leaves the others alone", func(c *waitScene) {
			c.conv = "" // none, not one these tasks share
			c.agent("t1")
			a := c.to("t1", awaiting)
			c.agent("t2")
			if err := c.s.DeleteTask(ctx, c.id("t2")); err != nil {
				c.t.Fatal(err)
			}
			t1, err := c.s.GetTask(ctx, c.id("t1"))
			if err != nil {
				c.t.Fatal(err)
			}
			if !t1.UpdatedAt.Equal(a) {
				c.t.Errorf("updated_at = %v, want %v as before the deletion", t1.UpdatedAt, a)
			}
			c.check()
		}},
		{"a whole-row update records like a transition", func(c *waitScene) {
			c.agent("t1")
			task, err := c.s.GetTask(ctx, c.id("t1"))
			if err != nil {
				c.t.Fatal(err)
			}
			task.Status = awaiting
			if err := c.s.UpdateTask(ctx, task); err != nil {
				c.t.Fatal(err)
			}
			a := task.UpdatedAt
			task.OutputTail = "x"
			if err := c.s.UpdateTask(ctx, task); err != nil {
				c.t.Fatal(err)
			}
			c.check(waitWant{kind: registry.WaitAwaiting, ref: "t1", opened: a})
		}},
		{"a lost transition records nothing", func(c *waitScene) {
			c.agent("t1")
			a := c.to("t1", awaiting)
			stale, err := c.s.GetTask(ctx, c.id("t1"))
			if err != nil {
				c.t.Fatal(err)
			}
			stale.Status = registry.TaskStatusCompleted
			if applied, err := c.s.TransitionTask(ctx, stale, running); err != nil || applied {
				c.t.Fatalf("TransitionTask = %v, %v, want lost", applied, err)
			}
			c.check(waitWant{kind: registry.WaitAwaiting, ref: "t1", opened: a})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.run(newWaitScene(t, s))
		})
	}
}

// testWaitsRange: ListWaits returns the ended waits that overlap the
// range, oldest first, with the workspace each belongs to, and a fresh
// store's record has no gap after it was made.
func testWaitsRange(t *testing.T, s registry.Store) {
	ctx := context.Background()
	c := newWaitScene(t, s)
	c.agent("t1")
	t0 := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Hour)
	// Each ends at its deadline, 15 minutes after it was made.
	for i, id := range []string{"o1", "o2", "o3"} {
		c.offer(id, t0.Add(time.Duration(i)*time.Hour))
	}
	at := func(d time.Duration) time.Time { return t0.Add(d) }
	for _, tc := range []struct {
		name     string
		from, to time.Time
		want     []string
	}{
		{"all", at(0), at(3 * time.Hour), []string{"o1", "o2", "o3"}},
		{"none after its end", at(15 * time.Minute), at(time.Hour), nil},
		{"none before it opened", at(-time.Hour), at(0), nil},
		{"one that spans the range", at(5 * time.Minute), at(6 * time.Minute), []string{"o1"}},
		{"open at the start", at(75*time.Minute - time.Nanosecond), at(2 * time.Hour), []string{"o2"}},
		{"in another zone", at(time.Hour).In(time.FixedZone("x", 5*3600)), at(2 * time.Hour).In(time.FixedZone("y", -7*3600)), []string{"o2"}},
	} {
		waits, since, err := s.ListWaits(ctx, tc.from, tc.to)
		if err != nil {
			t.Fatalf("%s: ListWaits: %v", tc.name, err)
		}
		var got []string
		for _, w := range waits {
			got = append(got, strings.TrimPrefix(w.ConfirmationID, c.id("")))
			if w.WorkspaceID != c.ws.ID {
				t.Errorf("%s: %s's workspace = %q, want the conversation's %q", tc.name, w.ConfirmationID, w.WorkspaceID, c.ws.ID)
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(tc.want) {
			t.Errorf("%s: waits = %v, want %v", tc.name, got, tc.want)
		}
		if since.IsZero() || since.After(time.Now()) || time.Since(since) > time.Hour {
			t.Errorf("%s: recorded since %v, want when the store was made", tc.name, since)
		}
	}
}

// testWaitsRetention: only waits that ended before the cutoff go, and the
// record says it is complete from the cutoff on, never earlier again.
func testWaitsRetention(t *testing.T, s registry.Store) {
	ctx := context.Background()
	c := newWaitScene(t, s)
	c.agent("t1")
	c.to("t1", registry.TaskStatusAwaitingInput)
	c.to("t1", registry.TaskStatusRunning)
	open := c.to("t1", registry.TaskStatusNeedsAttention)
	old := time.Now().UTC().Add(-48 * time.Hour)
	c.offer("o1", old) // never settled, and long past its deadline

	_, began, err := s.ListWaits(ctx, old, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteWaitsEndedBefore(ctx, old.Add(time.Hour)); err != nil || n != 1 {
		t.Fatalf("DeleteWaitsEndedBefore = %d, %v, want the lapsed offer", n, err)
	}
	waits, since, err := s.ListWaits(ctx, old, time.Now().Add(time.Hour))
	if err != nil || len(waits) != 1 || waits[0].TaskID != c.id("t1") {
		t.Fatalf("waits = %+v, %v, want t1's answered one", waits, err)
	}
	if !since.Equal(began) {
		t.Errorf("recorded since = %v, want still %v: the cutoff is before the record", since, began)
	}

	cutoff := time.Now().UTC().Add(time.Second)
	if n, err := s.DeleteWaitsEndedBefore(ctx, cutoff); err != nil || n != 1 {
		t.Fatalf("DeleteWaitsEndedBefore = %d, %v, want t1's answered one", n, err)
	}
	if _, err := s.DeleteWaitsEndedBefore(ctx, old); err != nil {
		t.Fatal(err)
	}
	if _, since, err = s.ListWaits(ctx, old, cutoff); err != nil || !since.Equal(cutoff) {
		t.Errorf("recorded since = %v, %v, want the later cutoff %v", since, err, cutoff)
	}
	c.check(waitWant{kind: registry.WaitPrompt, ref: "t1", opened: open})
}

// testWaitsConcurrent: racing writes of a conversation's tasks leave at
// most one open wait, and it is the newest task's.
func testWaitsConcurrent(t *testing.T, s registry.Store) {
	ctx := context.Background()
	c := newWaitScene(t, s)
	const tasks = 4
	for i := range tasks {
		c.agent(fmt.Sprintf("t%d", i))
	}
	var wg sync.WaitGroup
	errs := make(chan error, tasks)
	for i := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task, err := s.GetTask(ctx, c.id(fmt.Sprintf("t%d", i)))
			if err != nil {
				errs <- err
				return
			}
			for range 10 {
				from := task.Status
				task.Status = registry.TaskStatusAwaitingInput
				if from == task.Status {
					task.Status = registry.TaskStatusRunning
				}
				if applied, err := s.TransitionTask(ctx, task, from); err != nil || !applied {
					errs <- fmt.Errorf("TransitionTask(%s) = %v, %w", task.ID, applied, err)
					return
				}
			}
			task.Status = registry.TaskStatusAwaitingInput
			if _, err := s.TransitionTask(ctx, task, registry.TaskStatusRunning); err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	open, err := s.ListOpenTaskWaits(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("open waits = %+v, %v, want one", open, err)
	}
	all, err := s.ListTasksByConversation(ctx, c.conv)
	if err != nil {
		t.Fatal(err)
	}
	for _, task := range all {
		if task.UpdatedAt.After(open[0].OpenedAt) {
			t.Errorf("task %s was written at %v, after the open wait of %s began", task.ID, task.UpdatedAt, open[0].TaskID)
		}
	}
}
