package main

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	git "github.com/go-git/go-git/v5"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	clienttesting "k8s.io/client-go/testing"
)

var clusterRoles = &resource{gvr: schema.GroupVersionResource{Group: "rbac.authorization.k8s.io", Version: "v1", Resource: "clusterroles"}, kind: "ClusterRole", token: "clusterrole"}

func role(t *testing.T, name, verb string) *unstructured.Unstructured {
	return obj(t, `{apiVersion: rbac.authorization.k8s.io/v1, kind: ClusterRole, metadata: {name: "`+name+`"}, rules: [{verbs: [`+verb+`]}]}`)
}

func namesEngine(t *testing.T, dir string) *engine {
	t.Helper()
	e, err := newEngine(&config{Cluster: "stg", RepoDir: dir}, nil, testDisco, nil, newMetrics("stg"))
	if err != nil {
		t.Fatal(err)
	}
	e.tokens["clusterrole"] = clusterRoles.id()
	if err := e.loadExisting(); err != nil {
		t.Fatal(err)
	}
	return e
}

func holds(t *testing.T, e *engine, p, name string) {
	t.Helper()
	b, err := os.ReadFile(e.abs(p))
	if err != nil {
		t.Fatal(err)
	}
	if got, ok := mirroredName(b); !ok || got != name {
		t.Errorf("%s holds %q, want %q", p, got, name)
	}
}

// Names that differ only in case or in characters a file name can't hold must
// not share a file, whichever comes first.
func TestSimilarNamesGetTheirOwnFiles(t *testing.T) {
	for _, names := range [][]string{
		{"system:view", "system_view"}, {"system_view", "system:view"},
		{"Admin", "admin"}, {"admin", "Admin"}, {"a:b", "a/b"},
	} {
		t.Run(strings.Join(names, " "), func(t *testing.T) {
			dir := t.TempDir()
			e := namesEngine(t, dir)
			first := e.handle(clusterRoles, role(t, names[0], "get"), false, true)
			second := e.handle(clusterRoles, role(t, names[1], "list"), false, true)
			if first == second {
				t.Fatalf("both in %s", first)
			}
			if want := objPath("stg", false, "", "clusterrole", names[0]); first != want {
				t.Errorf("the first one is in %s, want the plain name %s", first, want)
			}
			holds(t, e, first, names[0])
			holds(t, e, second, names[1])

			// The next start, seeing them in the other order, keeps the files.
			e = namesEngine(t, dir)
			if p := e.handle(clusterRoles, role(t, names[1], "list"), false, false); p != second {
				t.Errorf("after a restart %s moved from %s to %s", names[1], second, p)
			}
			if p := e.handle(clusterRoles, role(t, names[0], "get"), false, false); p != first {
				t.Errorf("after a restart %s moved from %s to %s", names[0], first, p)
			}
			e.finishBackfill()
			if len(e.dirty) != 0 {
				t.Errorf("a restart without changes wants to commit %v", e.dirty)
			}

			// Deleting one leaves the other where it is.
			e.handle(clusterRoles, role(t, names[0], "get"), true, true)
			if _, err := os.Stat(e.abs(first)); err == nil {
				t.Error("the deleted one's file is still there")
			}
			if p := e.handle(clusterRoles, role(t, names[1], "watch"), false, true); p != second {
				t.Errorf("%s moved to %s when %s was deleted", names[1], p, names[0])
			}
			holds(t, e, second, names[1])
		})
	}
}

// Existing jars keep every file name.
func TestOrdinaryNamesKeepTheirFiles(t *testing.T) {
	e := namesEngine(t, t.TempDir())
	for name, want := range map[string]string{
		"admin":                     "stg/_cluster/clusterrole-admin.yaml",
		"system:aggregate-to-admin": "stg/_cluster/clusterrole-system_aggregate-to-admin.yaml",
		"Ops_Team":                  "stg/_cluster/clusterrole-ops_team.yaml",
	} {
		if p := e.handle(clusterRoles, role(t, name, "get"), false, true); p != want {
			t.Errorf("%s is in %s, want %s", name, p, want)
		}
	}
}

// A delete seen during the backfill must not hide a similarly named object
// that the backfill has yet to list.
func TestDeleteDuringBackfillKeepsSimilarName(t *testing.T) {
	for _, names := range [][2]string{{"system:view", "system_view"}, {"system_view", "system:view"}} {
		e := namesEngine(t, t.TempDir())
		e.handle(clusterRoles, role(t, names[0], "get"), false, true)
		e.handle(clusterRoles, role(t, names[0], "get"), true, true)
		p := e.handle(clusterRoles, role(t, names[1], "list"), false, false)
		holds(t, e, p, names[1])
		e.finishBackfill()
		holds(t, e, p, names[1])
	}
}

func TestLongNamesFit(t *testing.T) {
	e := namesEngine(t, t.TempDir())
	a, b := strings.Repeat("a", 252)+"x", strings.Repeat("a", 252)+"y"
	pa := e.handle(clusterRoles, role(t, a, "get"), false, true)
	pb := e.handle(clusterRoles, role(t, b, "get"), false, true)
	if pa == pb {
		t.Fatal("both long names share a file")
	}
	holds(t, e, pa, a)
	holds(t, e, pb, b)
}

func TestMirroredName(t *testing.T) {
	for in, want := range map[string]string{
		"# last-manager: x\napiVersion: v1\nkind: X\nmetadata:\n  name: system:view\nspec: {}\n": "system:view",
		"apiVersion: v1\nkind: X\nmetadata:\n  name: \"yes\"\n":                                  "yes",
		"kind: X\nmetadata:\n  annotations:\n    name: no\n  name: a\nspec:\n  name: b\n":        "a",
		"kind: X\nspec:\n  name: b\n":                                                            "",
	} {
		if got, ok := mirroredName([]byte(in)); got != want || ok != (want != "") {
			t.Errorf("mirroredName(%q) = %q, %v; want %q", in, got, ok, want)
		}
	}
}

// startEngine runs an engine against a fake cluster with one ConfigMap,
// whose list calls fail as fail says.
func startEngine(t *testing.T, fail func(n int32) error) (remote string, m *metrics) {
	t.Helper()
	remote = t.TempDir()
	if _, err := git.PlainInit(remote, true); err != nil {
		t.Fatal(err)
	}
	dyn := claimCluster(t, "uid-1", obj(t, `{apiVersion: v1, kind: ConfigMap, metadata: {name: cm, namespace: kube-system}, data: {a: b}}`))
	var n atomic.Int32
	dyn.PrependReactor("list", "configmaps", func(clienttesting.Action) (bool, runtime.Object, error) {
		if err := fail(n.Add(1)); err != nil {
			return true, nil, err
		}
		return false, nil, nil
	})
	e, m := claimEngine(t, remote, dyn)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { e.run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return remote, m
}

func setRetryDelays(t *testing.T) {
	a, b, c := typeRetryDelay, backfillRetryDelay, resyncRetryDelay
	typeRetryDelay, backfillRetryDelay, resyncRetryDelay = 20*time.Millisecond, time.Millisecond, time.Millisecond
	t.Cleanup(func() { typeRetryDelay, backfillRetryDelay, resyncRetryDelay = a, b, c })
}

const cmFile = "stg/kube-system/configmap-cm.yaml"

// One failed request at startup must not leave a type out until a restart.
func TestTypeThatFailsItsFirstProbeIsMirrored(t *testing.T) {
	setRetryDelays(t)
	remote, m := startEngine(t, func(n int32) error {
		if n <= 2 {
			return errListTimeout
		}
		return nil
	})
	waitFor(t, "the ConfigMap in the repo", func() bool { return remoteFiles(t, remote)[cmFile] != "" })
	waitFor(t, "_unreadable.txt gone", func() bool {
		_, there := remoteFiles(t, remote)["stg/"+unreadableFile]
		return !there && m.resourcesForbidden.Load() == 0
	})
}

// A type whose backfill failed for good is relisted, not left out.
func TestTypeThatFailsItsBackfillIsMirrored(t *testing.T) {
	setRetryDelays(t)
	remote, m := startEngine(t, func(n int32) error {
		if n > 1 && n <= 3+backfillRetries { // the probe works, the whole backfill doesn't
			return errListTimeout
		}
		return nil
	})
	waitFor(t, "the ConfigMap in the repo", func() bool { return remoteFiles(t, remote)[cmFile] != "" })
	waitFor(t, "every type counted as backfilled", func() bool {
		return m.backfillTypesDone.Load() == m.backfillTypesTotal.Load()
	})
}

// A watch refused for a while, e.g. while an authorization webhook is down,
// goes on once it is allowed again, and is listed as unreadable meanwhile.
func TestForbiddenWatchIsRetried(t *testing.T) {
	cms := schema.GroupResource{Resource: "configmaps"}
	dyn := claimCluster(t, "uid-1")
	var n atomic.Int32
	w := watch.NewFake()
	dyn.PrependWatchReactor("configmaps", func(clienttesting.Action) (bool, watch.Interface, error) {
		if n.Add(1) == 1 {
			return true, nil, apierrors.NewForbidden(cms, "", nil)
		}
		return true, w, nil
	})
	e, err := newEngine(&config{Cluster: "stg", RepoDir: t.TempDir(), PageSize: 50}, dyn, claimDisco, nil, newMetrics("stg"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r := &resource{gvr: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, kind: "ConfigMap", namespaced: true, token: "configmap"}
	e.startWatch(ctx, r, "1", false)
	unreadable := func() string {
		b, _ := os.ReadFile(e.abs("stg/" + unreadableFile))
		return string(b)
	}
	waitFor(t, "configmaps in _unreadable.txt", func() bool { return strings.Contains(unreadable(), "core/configmaps: watch forbidden") })
	w.Add(obj(t, `{apiVersion: v1, kind: ConfigMap, metadata: {name: cm, namespace: team}}`))
	waitFor(t, "the ConfigMap mirrored", func() bool {
		_, err := os.Stat(e.abs("stg/team/configmap-cm.yaml"))
		return err == nil
	})
	if s := unreadable(); s != "" {
		t.Errorf("still listed as unreadable: %s", s)
	}
}

// An API group that fails discovery for a moment keeps its watches.
func TestBrokenGroupKeepsItsWatches(t *testing.T) {
	e, err := newEngine(&config{Cluster: "stg", RepoDir: t.TempDir(), PageSize: 50}, claimCluster(t, "uid-1"), claimDisco, nil, newMetrics("stg"))
	if err != nil {
		t.Fatal(err)
	}
	widgets := &resource{gvr: schema.GroupVersionResource{Group: "example.com", Version: "v1", Resource: "widgets"}, kind: "Widget"}
	e.active[widgets.id()] = widgets
	e.brokenAPIs = map[string]string{"example.com/v1": "discovery failed"}
	if e.activateLater(context.Background(), nil) {
		t.Error("nothing left to retry, with a group down")
	}
	if e.active[widgets.id()] == nil {
		t.Error("a group that is only down lost its watch")
	}
	e.brokenAPIs = nil
	if !e.activateLater(context.Background(), nil) || e.active[widgets.id()] != nil {
		t.Error("a type no longer served is still watched")
	}
}

// A bare Pod whose GET fails once is still mirrored.
func TestHandleMetaRetriesGet(t *testing.T) {
	defer func(d time.Duration) { getRetryDelay = d }(getRetryDelay)
	getRetryDelay = time.Millisecond
	gvr := schema.GroupVersionResource{Version: "v1", Resource: "pods"}
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{gvr: "PodList"},
		obj(t, `{apiVersion: v1, kind: Pod, metadata: {name: debug, namespace: team}, spec: {containers: [{name: c, image: busybox}]}}`))
	n := 0
	dyn.PrependReactor("get", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		n++
		return n <= 2, nil, errListTimeout
	})
	e, err := newEngine(&config{Cluster: "stg", RepoDir: t.TempDir()}, dyn, testDisco, nil, newMetrics("stg"))
	if err != nil {
		t.Fatal(err)
	}
	pods := &resource{gvr: gvr, kind: "Pod", namespaced: true, token: "pod", metaOnly: true}
	p := e.handleMeta(context.Background(), pods, &metav1.PartialObjectMetadata{ObjectMeta: metav1.ObjectMeta{Name: "debug", Namespace: "team"}}, false, true)
	if _, err := os.Stat(e.abs(p)); err != nil {
		t.Fatal(err)
	}
}
