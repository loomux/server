package sqlite

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	modernc "modernc.org/sqlite"

	"github.com/Loomux/server/registry"
)

// hooks run inside a store opened with openHooked, to put another writer
// at an exact point of one of its calls. nil ones are skipped.
type hooks struct {
	beforeBegin func()      // before a transaction asks for the write lock
	afterQuery  func(n int) // after the n-th query, from 0, was read to its end
	queries     atomic.Int32
}

var hookedDrivers atomic.Int32

// openHooked opens s's database a second time, with h's hooks.
func openHooked(t *testing.T, s *Store, h *hooks) *Store {
	t.Helper()
	var seq int
	var schema, path string
	if err := s.db.QueryRow(`PRAGMA database_list`).Scan(&seq, &schema, &path); err != nil {
		t.Fatal(err)
	}
	name := "sqlite-hooked-" + string(rune('a'+hookedDrivers.Add(1)))
	sql.Register(name, hookedDriver{h})
	db, err := sql.Open(name, dsn(path))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return &Store{db: db}
}

type hookedDriver struct{ h *hooks }

func (d hookedDriver) Open(name string) (driver.Conn, error) {
	c, err := (&modernc.Driver{}).Open(name)
	if err != nil {
		return nil, err
	}
	return &hookedConn{Conn: c, h: d.h}, nil
}

type hookedConn struct {
	driver.Conn
	h *hooks
}

func (c *hookedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.h.beforeBegin != nil {
		c.h.beforeBegin()
	}
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c *hookedConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
	if err != nil || c.h.afterQuery == nil {
		return rows, err
	}
	return &hookedRows{Rows: rows, h: c.h, n: int(c.h.queries.Add(1)) - 1}, nil
}

type hookedRows struct {
	driver.Rows
	h *hooks
	n int
}

func (r *hookedRows) Close() error {
	err := r.Rows.Close()
	r.h.afterQuery(r.n)
	return err
}

// A task whose creation had to wait for another writer is still the
// conversation's newest: the wait that writer opened is over, and what it
// opened itself is on the newest task by updated_at too.
func TestWaits_CreateTaskWaitsForWriter(t *testing.T) {
	ctx := context.Background()
	s, _ := openAtMigration(t)
	writeStatus(t, s, "prompt", registry.TaskStatusRunning)
	var prompt *registry.Task
	slow := openHooked(t, s, &hooks{beforeBegin: func() {
		prompt = writeStatus(t, s, "prompt", registry.TaskStatusNeedsAttention)
	}})
	command := &registry.Task{ID: "slow", WorkspaceID: "ws", ConversationID: "conv-prompt", Kind: registry.TaskKindCommand, Status: registry.TaskStatusRunning}
	if err := slow.CreateTask(ctx, command); err != nil {
		t.Fatal(err)
	}
	if !command.UpdatedAt.After(prompt.UpdatedAt) {
		t.Errorf("the task written last is dated %v, before the prompt at %v: clients take the prompt for the newest, and its wait is closed", command.UpdatedAt, prompt.UpdatedAt)
	}
	if at, ok := openTaskWaits(t, s)["prompt"]; ok {
		t.Errorf("the prompt still waits since %v, with a newer task in its conversation", at)
	}

	update := openHooked(t, s, &hooks{beforeBegin: func() {
		prompt = writeStatus(t, s, "prompt", registry.TaskStatusRunning)
	}})
	if err := update.UpdateTask(ctx, command); err != nil {
		t.Fatal(err)
	}
	if !command.UpdatedAt.After(prompt.UpdatedAt) {
		t.Errorf("the task updated last is dated %v, before the other at %v", command.UpdatedAt, prompt.UpdatedAt)
	}
}

// Wherever retention runs during a read, recorded_since covers what it
// deleted.
func TestWaits_RetentionDuringList(t *testing.T) {
	ctx := context.Background()
	ran := 0
	for at := 0; at == ran; at++ {
		s, began := openAtMigration(t)
		answered := writeStatus(t, s, "prompt", registry.TaskStatusRunning)
		cutoff := answered.UpdatedAt.Add(time.Second)
		reader := openHooked(t, s, &hooks{afterQuery: func(n int) {
			if n != at {
				return
			}
			ran++
			if _, err := s.DeleteWaitsEndedBefore(ctx, cutoff); err != nil {
				t.Error(err)
			}
		}})
		_, since, err := reader.ListWaits(ctx, began.Add(-time.Hour), cutoff.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		if since.Before(answered.UpdatedAt) {
			t.Errorf("retention after query %d: recorded since %v, but a wait that ended at %v isn't listed", at, since, answered.UpdatedAt)
		}
	}
	if ran < 2 {
		t.Errorf("retention ran during %d reads, want one after each query", ran)
	}
}

// An answer that can't be written leaves the offer and its wait as they
// were: it ends at its deadline.
func TestResolveConfirmation_FailureKeepsWait(t *testing.T) {
	ctx := context.Background()
	s, _ := openAtMigration(t)
	made := time.Now().UTC().Add(-time.Minute)
	offer := &registry.Confirmation{ID: "o9", ConversationID: "conv-late", Kind: registry.ConfirmationRunCommand, CreatedAt: made, ExpiresAt: made.Add(time.Minute + 200*time.Millisecond)}
	if err := s.CreateConfirmation(ctx, offer); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TRIGGER no_close BEFORE UPDATE ON waits BEGIN SELECT RAISE(ABORT, 'disk trouble'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.ResolveConfirmation(ctx, "o9", registry.ConfirmationApproved, ""); err == nil || !strings.Contains(err.Error(), "disk trouble") {
		t.Fatalf("ResolveConfirmation: %v, want the trigger's error", err)
	}
	cs, err := s.ListConfirmationsByConversation(ctx, "conv-late")
	if err != nil {
		t.Fatal(err)
	}
	if len(cs) != 1 || cs[0].Status != registry.ConfirmationPending {
		t.Fatalf("after a failed answer the offer is %+v, want it pending", cs)
	}
	time.Sleep(time.Until(offer.ExpiresAt) + 5*time.Millisecond)
	waits, _, err := s.ListWaits(ctx, made.Add(-time.Minute), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(waits) != 1 || waits[0].CloseReason != registry.WaitExpired || !waits[0].ClosedAt.Equal(offer.ExpiresAt) {
		t.Fatalf("waits %+v, want the offer expired at %v", waits, offer.ExpiresAt)
	}
}
