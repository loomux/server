package router_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Loomux/server/completion"
	"github.com/Loomux/server/credentials"
	"github.com/Loomux/server/orchestrator"
	"github.com/Loomux/server/registry"
	"github.com/Loomux/server/router"
	"github.com/Loomux/server/router/llmrouter"
)

// LOOM-319: routing failures through the real llmrouter, not a stubbed
// error string, so the class follows what the two-tier model returns.

// newLLMRouter wires a Router as newRouter does, but around a real
// llmrouter.Model.
func newLLMRouter(t *testing.T, store registry.Store, model router.RoutingModel) (*fakeExecutor, *router.Router) {
	t.Helper()
	exec := newFakeExecutor()
	agentTypes := shortIdleAgentTypes("claude")
	markerDir := t.TempDir()
	detector := completion.NewDetector(store, exec.factory(), agentTypes.CompletionConfig(), markerDir,
		completion.WithUnreachableGrace(100*time.Millisecond), completion.WithPollInterval(20*time.Millisecond))
	orch := orchestrator.New(store, exec.factory(), detector)
	return exec, router.New(store, orch, exec.factory(), credentials.NewResolver(store), agentTypes, model, markerDir)
}

// modelServer is a fake OpenAI-compatible provider answering with handler.
// A handler's request context also ends when the test does: the server
// may not see a client that gave up, and srv.Close waits for handlers.
func modelServer(t *testing.T, handler http.HandlerFunc) llmrouter.Tier {
	t.Helper()
	stop := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		go func() {
			select {
			case <-stop:
				cancel()
			case <-ctx.Done():
			}
		}()
		handler(w, r.WithContext(ctx))
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(stop) }) // runs first (cleanups are LIFO)
	return llmrouter.Tier{BaseURL: srv.URL, APIKey: "test-key", Model: "test-model"}
}

// hang never answers until the caller gives up, like a fenced-off egress.
func hang(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }

func fail500(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = w.Write([]byte(`{"error":{"message":"boom","type":"api_error"}}`))
}

// assertRoutingFailed checks err is a routing failure that launched
// nothing in this dispatch.
func assertRoutingFailed(t *testing.T, store registry.Store, exec *fakeExecutor, err error) {
	t.Helper()
	if err == nil {
		t.Fatal("Dispatch succeeded, want a routing failure")
	}
	if got := router.ClassifyError(err); got != registry.ErrorClassRoutingFailed {
		t.Errorf("ClassifyError = %q, want routing_failed (%v)", got, err)
	}
	var re *router.RoutingError
	if !errors.As(err, &re) || re.Err == nil {
		t.Errorf("errors.As(RoutingError) failed or lost its cause: %v", err)
	}
	if !strings.Contains(err.Error(), "routing failed") {
		t.Errorf("error = %q, want it to say routing failed", err)
	}
	if len(exec.sessions) != 0 {
		t.Errorf("launched %d sessions, want none", len(exec.sessions))
	}
	tasks, terr := store.ListTasks(context.Background())
	if terr != nil {
		t.Fatalf("ListTasks: %v", terr)
	}
	if len(tasks) != 0 {
		t.Errorf("created %d tasks, want none: %+v", len(tasks), tasks)
	}
}

// The case from the TEST incident: both tiers time out.
func TestDispatch_RoutingFailure_BothModelsTimeOut(t *testing.T) {
	model, err := llmrouter.New(llmrouter.Config{Primary: modelServer(t, hang), Escalation: ptr(modelServer(t, hang))},
		[]string{"claude"}, llmrouter.WithPrimaryTimeout(50*time.Millisecond), llmrouter.WithEscalationTimeout(50*time.Millisecond))
	if err != nil {
		t.Fatalf("llmrouter.New: %v", err)
	}
	store := newTestStore(t)
	exec, r := newLLMRouter(t, store, model)

	_, err = r.Dispatch(context.Background(), "conv-both-timeout", "hello there")
	assertRoutingFailed(t, store, exec, err)
	if !strings.Contains(err.Error(), "primary model failed") || !strings.Contains(err.Error(), "escalation model also failed") {
		t.Errorf("error = %q, want both tiers named", err)
	}
	// The per-call timeout stays reachable for logs and metrics.
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("errors.Is(err, DeadlineExceeded) = false; the cause was lost: %v", err)
	}
}

// One tier failing outright: the primary errors and the escalation
// times out.
func TestDispatch_RoutingFailure_PrimaryErrorsEscalationTimesOut(t *testing.T) {
	model, err := llmrouter.New(llmrouter.Config{Primary: modelServer(t, fail500), Escalation: ptr(modelServer(t, hang))},
		[]string{"claude"}, llmrouter.WithPrimaryTimeout(time.Second), llmrouter.WithEscalationTimeout(50*time.Millisecond))
	if err != nil {
		t.Fatalf("llmrouter.New: %v", err)
	}
	store := newTestStore(t)
	exec, r := newLLMRouter(t, store, model)

	_, err = r.Dispatch(context.Background(), "conv-one-fails", "hello there")
	assertRoutingFailed(t, store, exec, err)
}

// No escalation configured: the primary's failure alone is a routing
// failure.
func TestDispatch_RoutingFailure_PrimaryOnlyConfigured(t *testing.T) {
	model, err := llmrouter.New(llmrouter.Config{Primary: modelServer(t, fail500)}, []string{"claude"})
	if err != nil {
		t.Fatalf("llmrouter.New: %v", err)
	}
	store := newTestStore(t)
	exec, r := newLLMRouter(t, store, model)

	_, err = r.Dispatch(context.Background(), "conv-primary-only", "hello there")
	assertRoutingFailed(t, store, exec, err)
	if strings.Contains(err.Error(), "escalation") {
		t.Errorf("error = %q mentions escalation, none is configured", err)
	}
}

// The dispatch's own context ending mid-routing (a cancel, its time
// limit, a shutdown) is not the models failing: it keeps the context's
// class, not routing_failed.
func TestDispatch_RoutingCutOff_ParentContextEnded(t *testing.T) {
	for _, tc := range []struct {
		name  string
		cause error
	}{
		{"cancelled", context.Canceled},
		{"deadline", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The provider signals once the routing call reached it, so the
			// context ends during routing, not in an earlier stage.
			arrived := make(chan struct{}, 1)
			waitThenHang := func(w http.ResponseWriter, r *http.Request) {
				select {
				case arrived <- struct{}{}:
				default:
				}
				<-r.Context().Done()
			}
			model, err := llmrouter.New(llmrouter.Config{Primary: modelServer(t, waitThenHang), Escalation: ptr(modelServer(t, hang))},
				[]string{"claude"}, llmrouter.WithPrimaryTimeout(time.Minute), llmrouter.WithEscalationTimeout(time.Minute))
			if err != nil {
				t.Fatalf("llmrouter.New: %v", err)
			}
			store := newTestStore(t)
			exec, r := newLLMRouter(t, store, model)

			var ctx context.Context
			var cancel context.CancelFunc
			if tc.cause == context.Canceled {
				// The user's cancel lands while the routing call is in flight.
				ctx, cancel = context.WithCancel(context.Background())
				go func() {
					select {
					case <-arrived:
						cancel()
					case <-time.After(30 * time.Second):
					}
				}()
			} else {
				// The dispatch's time limit runs out during routing: the
				// context expires only once the routing call has arrived, so
				// a slow runner can't expire it before routing starts.
				dl := newExpiringContext()
				ctx, cancel = dl, dl.expire
				go func() {
					select {
					case <-arrived:
						dl.expire()
					case <-time.After(30 * time.Second):
					}
				}()
			}
			defer cancel()
			_, err = r.Dispatch(ctx, "conv-cut-off-"+tc.name, "hello there")
			if err == nil {
				t.Fatal("Dispatch succeeded, want it cut off")
			}
			if got := router.ClassifyError(err); got == registry.ErrorClassRoutingFailed {
				t.Errorf("ClassifyError = routing_failed for a dispatch whose own context ended (%v)", err)
			}
			if got := router.ClassifyError(err); got != registry.ErrorClassWaitFailed {
				t.Errorf("ClassifyError = %q, want wait_failed as before LOOM-319 (%v)", got, err)
			}
			var re *router.RoutingError
			if errors.As(err, &re) {
				t.Errorf("a cut-off dispatch is a RoutingError: %v", err)
			}
			if !errors.Is(err, tc.cause) {
				t.Errorf("errors.Is(err, %v) = false: %v", tc.cause, err)
			}
			if len(exec.sessions) != 0 {
				t.Errorf("launched %d sessions, want none", len(exec.sessions))
			}
		})
	}
}

// A wrapped RoutingError still classes as routing_failed, and an
// unrelated internal error is not swept into it.
func TestClassifyError_RoutingWrappedAndInternalUntouched(t *testing.T) {
	cause := errors.New("provider unreachable")
	wrapped := fmt.Errorf("dispatch job: %w", &router.RoutingError{Err: cause})
	if got := router.ClassifyError(wrapped); got != registry.ErrorClassRoutingFailed {
		t.Errorf("ClassifyError(wrapped RoutingError) = %q, want routing_failed", got)
	}
	if !errors.Is(wrapped, cause) {
		t.Error("errors.Is(wrapped, cause) = false: RoutingError lost its cause")
	}
	if got := router.ClassifyError(fmt.Errorf("router: dispatch: %w", errors.New("store: database is locked"))); got != registry.ErrorClassInternal {
		t.Errorf("ClassifyError(store error) = %q, want internal", got)
	}
}

func ptr[T any](v T) *T { return &v }

// expiringContext is a context whose deadline "passes" when expire is
// called: Err is context.DeadlineExceeded from then on, as for a real
// time limit, but the moment is the test's to choose.
type expiringContext struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newExpiringContext() *expiringContext {
	return &expiringContext{Context: context.Background(), done: make(chan struct{})}
}

func (c *expiringContext) expire()               { c.once.Do(func() { close(c.done) }) }
func (c *expiringContext) Done() <-chan struct{} { return c.done }
func (c *expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}
