package main

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

// retryLog records the "in" of each "resync list failed" warning.
type retryLog struct {
	slog.Handler
	mu sync.Mutex
	in []time.Duration
}

func (h *retryLog) Enabled(context.Context, slog.Level) bool { return true }

func (h *retryLog) Handle(_ context.Context, rec slog.Record) error {
	if rec.Message != "resync list failed; retrying" || rec.Level != slog.LevelWarn {
		return nil
	}
	rec.Attrs(func(a slog.Attr) bool {
		if a.Key == "in" {
			h.mu.Lock()
			h.in = append(h.in, a.Value.Duration())
			h.mu.Unlock()
		}
		return true
	})
	return nil
}

func (h *retryLog) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *retryLog) WithGroup(string) slog.Handler      { return h }

func resyncEngine(t *testing.T, list func(n int) error) (*engine, *resource) {
	t.Helper()
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{
		{Version: "v1", Resource: "configmaps"}: "ConfigMapList",
	})
	n := 0
	dyn.PrependReactor("list", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		n++
		if err := list(n); err != nil {
			return true, nil, err
		}
		l := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "ConfigMapList"}}
		l.SetResourceVersion("42")
		l.Items = []unstructured.Unstructured{*obj(t, `{apiVersion: v1, kind: ConfigMap, metadata: {name: cm, namespace: team}}`)}
		return true, l, nil
	})
	e, err := newEngine(&config{Cluster: "stg", RepoDir: t.TempDir(), PageSize: 50}, dyn, claimDisco, nil, newMetrics("stg"))
	if err != nil {
		t.Fatal(err)
	}
	return e, &resource{gvr: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, kind: "ConfigMap", namespaced: true, token: "configmap"}
}

var errListTimeout = apierrors.NewInternalError(errors.New("etcdserver: request timed out"))

func TestResyncRetriesWithBackoff(t *testing.T) {
	defer func(d, m time.Duration) { resyncRetryDelay, resyncMaxDelay = d, m }(resyncRetryDelay, resyncMaxDelay)
	resyncRetryDelay, resyncMaxDelay = time.Millisecond, 4*time.Millisecond
	h := &retryLog{}
	defer func(l *slog.Logger) { slog.SetDefault(l) }(slog.Default())
	slog.SetDefault(slog.New(h))

	e, r := resyncEngine(t, func(n int) error {
		if n <= 5 {
			return errListTimeout
		}
		return nil
	})
	if rv := e.resync(context.Background(), r); rv != "42" {
		t.Errorf("resync returned %q, want the list's resourceVersion 42", rv)
	}
	if len(e.entries) != 1 {
		t.Errorf("%d objects mirrored, want 1", len(e.entries))
	}
	want := []time.Duration{1, 2, 4, 4, 4}
	for i := range want {
		want[i] *= time.Millisecond
	}
	if !slices.Equal(h.in, want) {
		t.Errorf("retry delays %v, want %v", h.in, want)
	}
	if got := e.m.resyncs.Load(); got != 1 {
		t.Errorf("resyncs = %d, want 1", got)
	}
	if got := e.m.resyncListFailures.Load(); got != 5 {
		t.Errorf("resync list failures = %d, want 5", got)
	}
}

func TestResyncDoesNotHoldReleaseWhileWaiting(t *testing.T) {
	defer func(d time.Duration) { resyncRetryDelay = d }(resyncRetryDelay)
	resyncRetryDelay = time.Hour
	listed := make(chan int64, 1)
	e, r := resyncEngine(t, func(int) error {
		listed <- inFlight.Load()
		return errListTimeout
	})
	ctx, cancel := context.WithCancel(context.Background())
	returned := make(chan string, 1)
	go func() { returned <- e.resync(ctx, r) }()

	if n := <-listed; n < 1 {
		t.Errorf("inFlight = %d during the list, want at least 1", n)
	}
	waitFor(t, "inFlight back to 0 while resync waits to retry", func() bool { return inFlight.Load() == 0 })
	cancel()
	select {
	case rv := <-returned:
		if rv != "" {
			t.Errorf("resync returned %q after cancel, want \"\"", rv)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("resync did not stop on cancel")
	}
}
