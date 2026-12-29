package main

import (
	"context"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

var testConfigMaps = &resource{gvr: schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}, kind: "ConfigMap", namespaced: true, token: "configmap"}

func jarEngine(t *testing.T, remote, dir string, ignore string) (*engine, *metrics) {
	t.Helper()
	rules, err := parseIgnoreChanges(ignore)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config{Cluster: "stg", RepoDir: dir, GitURL: remote, GitBranch: "master", AuthorName: "p", AuthorEmail: "p@p", IgnoreChanges: rules}
	g, err := openGitStore(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m := newMetrics("stg")
	e, err := newEngine(cfg, nil, testDisco, g, m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.discover(); err != nil {
		t.Fatal(err)
	}
	if err := e.loadExisting(); err != nil {
		t.Fatal(err)
	}
	return e, m
}

func scrape(m *metrics) string {
	rec := httptest.NewRecorder()
	m.write(rec)
	return rec.Body.String()
}

func wantMetrics(t *testing.T, m *metrics, lines ...string) {
	t.Helper()
	got := "\n" + scrape(m)
	for _, l := range lines {
		if !strings.Contains(got, "\n"+l+"\n") {
			name, _, _ := strings.Cut(l, "{")
			t.Errorf("missing %s; have:", l)
			for _, g := range strings.Split(got, "\n") {
				if strings.HasPrefix(g, name+"{") {
					t.Log(g)
				}
			}
		}
	}
}

func configMap(t *testing.T, name, manager, meta, value string) *unstructured.Unstructured {
	t.Helper()
	return obj(t, `{apiVersion: v1, kind: ConfigMap, metadata: {name: `+name+`, namespace: payments, `+meta+`
	  managedFields: [{manager: `+manager+`, operation: Update, time: "2026-12-01T10:00:00Z"}]}, data: {k: "`+value+`"}}`)
}

func TestJarStats(t *testing.T) {
	remote, dir := newRemote(t), t.TempDir()
	e, m := jarEngine(t, remote, dir, "")
	ctx := context.Background()
	flush := func() {
		t.Helper()
		if err := e.flush(ctx); err != nil {
			t.Fatal(err)
		}
	}
	const argo = `annotations: {argocd.argoproj.io/tracking-id: "shop:/ConfigMap:payments/web"},`

	// Filling an empty jar changes nothing in the cluster.
	web := e.handle(testConfigMaps, configMap(t, "web", "argocd-controller", argo, "1"), false, false)
	e.handle(testConfigMaps, configMap(t, "chart", "helm", `labels: {app.kubernetes.io/managed-by: Helm},`, "1"), false, false)
	e.handle(testConfigMaps, configMap(t, "hotfix", "kubectl-edit", "", "1"), false, false)
	flush()
	e.finishBackfill()
	flush()
	wantMetrics(t, m,
		`pickle_objects_by_origin{cluster="stg",origin="gitops"} 1`,
		`pickle_objects_by_origin{cluster="stg",origin="helm"} 1`,
		`pickle_objects_by_origin{cluster="stg",origin="none"} 1`,
		`pickle_namespaces_tracked{cluster="stg"} 1`,
		`pickle_changes_total{cluster="stg",source="direct"} 0`,
		`pickle_capture_delay_seconds_count{cluster="stg"} 0`,
		`pickle_oldest_pending_change_seconds{cluster="stg"} 0`)
	if m.pushedBytes.Load() == 0 {
		t.Error("no pushed bytes counted")
	}

	// A hotfix on an object Argo CD manages, then a sync, then a deletion.
	e.handle(testConfigMaps, configMap(t, "web", "kubectl-edit", argo, "2"), false, true)
	d := e.dirty[web]
	d.at = d.at.Add(-90 * time.Second)
	e.dirty[web] = d
	e.handle(testConfigMaps, configMap(t, "web", "kubectl-edit", argo, "3"), false, true)
	wantMetrics(t, m, `pickle_oldest_pending_change_seconds{cluster="stg"} 90`)
	flush()
	e.handle(testConfigMaps, configMap(t, "web", "argocd-controller", argo, strings.Repeat("x", 500)), false, true)
	flush()
	e.handle(testConfigMaps, configMap(t, "chart", "helm", "", "1"), true, true)
	flush()
	// pushed is the size of web, and of every object, in Git.
	pushed := func() (size, total int) {
		for p, content := range remoteFiles(t, remote) {
			if strings.HasPrefix(p, "stg/payments/configmap-") {
				total += len(content)
			}
			if p == web {
				size = len(content)
			}
		}
		return size, total
	}
	check := func(m *metrics) {
		t.Helper()
		size, total := pushed()
		wantMetrics(t, m,
			`pickle_objects_by_origin{cluster="stg",origin="gitops"} 1`,
			`pickle_objects_by_origin{cluster="stg",origin="helm"} 0`,
			fmt.Sprintf(`pickle_jar_bytes{cluster="stg"} %d`, total),
			fmt.Sprintf(`pickle_object_bytes{cluster="stg",object="payments/configmap-web.yaml"} %d`, size))
	}
	check(m)
	wantMetrics(t, m,
		`pickle_changes_total{cluster="stg",source="direct"} 1`,
		`pickle_changes_total{cluster="stg",source="gitops"} 1`,
		`pickle_changes_total{cluster="stg",source="helm"} 0`,
		`pickle_gitops_overrides_total{cluster="stg"} 1`,
		`pickle_type_changes_total{cluster="stg",resource="core/configmaps"} 3`,
		`pickle_object_changes_total{cluster="stg",object="payments/configmap-web.yaml"} 2`,
		`pickle_object_changes_total{cluster="stg",object="payments/configmap-chart.yaml"} 1`)
	if s := scrape(m); strings.Contains(s, `pickle_object_bytes{cluster="stg",object="payments/configmap-chart`) {
		t.Error("a deleted object is still listed by size")
	}

	// The same totals come back from the files after a restart.
	_, m2 := jarEngine(t, remote, dir, "")
	check(m2)

	// Changes a restart left unpushed count once they are pushed.
	e.handle(testConfigMaps, configMap(t, "web", "helm", "", "short"), false, true)
	e.handle(testConfigMaps, configMap(t, "hotfix", "kubectl-edit", "", "1"), true, true)
	e.handle(testConfigMaps, configMap(t, "new", "helm", "", "1"), false, true)
	e3, m3 := jarEngine(t, remote, dir, "")
	wantMetrics(t, m3, `pickle_objects_by_origin{cluster="stg",origin="gitops"} 1`, `pickle_objects_by_origin{cluster="stg",origin="none"} 1`)
	// The backfill finds what was deleted.
	e3.handle(testConfigMaps, configMap(t, "web", "helm", "", "short"), false, false)
	e3.handle(testConfigMaps, configMap(t, "new", "helm", "", "1"), false, false)
	e3.backfilled["core/configmaps"] = true
	e3.finishBackfill()
	if err := e3.flush(ctx); err != nil {
		t.Fatal(err)
	}
	size, total := pushed()
	wantMetrics(t, m3,
		`pickle_objects_by_origin{cluster="stg",origin="gitops"} 0`,
		`pickle_objects_by_origin{cluster="stg",origin="none"} 2`,
		fmt.Sprintf(`pickle_jar_bytes{cluster="stg"} %d`, total),
		fmt.Sprintf(`pickle_object_bytes{cluster="stg",object="payments/configmap-web.yaml"} %d`, size))
}

// TestPendingAgeSurvivesFailedPush: the recovery point keeps aging while
// pushes fail.
func TestPendingAgeSurvivesFailedPush(t *testing.T) {
	remote := newRemote(t)
	e, m := jarEngine(t, remote, t.TempDir(), "")
	p := e.handle(testConfigMaps, configMap(t, "web", "helm", "", "1"), false, true)
	d := e.dirty[p]
	d.at = d.at.Add(-time.Hour)
	e.dirty[p] = d
	e.git.url = filepath.Join(remote, "missing")
	if e.flush(context.Background()) == nil {
		t.Fatal("push to a missing remote succeeded")
	}
	e.handle(testConfigMaps, configMap(t, "web", "helm", "", "2"), false, true)
	wantMetrics(t, m, `pickle_oldest_pending_change_seconds{cluster="stg"} 3600`)
	e.git.url = remote
	if err := e.flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantMetrics(t, m, `pickle_oldest_pending_change_seconds{cluster="stg"} 0`)
}

func TestJarStatsAreBounded(t *testing.T) {
	s := newJarStats(3)
	now := time.Now()
	for i := range 5000 {
		p := fmt.Sprintf("stg/ns/configmap-%04d.yaml", i)
		c := change{op: 'A', res: "core/configmaps", at: now, now: infoOf([]byte(strings.Repeat("x\n", i+1)))}
		s.pushed(map[string]change{p: c}, nil, false, now)
	}
	hot := "stg/ns/configmap-0001.yaml"
	for range 5 {
		s.pushed(map[string]change{hot: {op: 'M', res: "core/configmaps", at: now}}, nil, false, now)
	}
	if len(s.busy) > maxBusy || len(s.bySize.m) > 3*topSpare || len(s.byLines.m) > 3*topSpare {
		t.Fatalf("tables grew: busy=%d size=%d lines=%d", len(s.busy), len(s.bySize.m), len(s.byLines.m))
	}
	gone := change{op: 'D', at: now, was: infoOf([]byte(strings.Repeat("x\n", 5000)))}
	s.pushed(map[string]change{"stg/ns/configmap-4999.yaml": gone}, nil, false, now)
	var b strings.Builder
	s.write(&b, "stg")
	for _, want := range []string{
		`pickle_object_lines{cluster="stg",object="ns/configmap-4998.yaml"} 4999`,
		`pickle_object_lines{cluster="stg",object="ns/configmap-4996.yaml"} 4997`,
		`pickle_object_changes_total{cluster="stg",object="ns/configmap-0001.yaml"} 5`,
	} {
		if !strings.Contains(b.String(), want+"\n") {
			t.Errorf("missing %s", want)
		}
	}
	if n := strings.Count(b.String(), "\npickle_object_bytes{"); n != 3 {
		t.Errorf("%d objects listed, want 3", n)
	}

	// A day later, today's busy object outranks yesterday's.
	later := now.Add(3 * busyHalfLife)
	for range 2 {
		s.pushed(map[string]change{"stg/ns/configmap-new.yaml": {op: 'M', res: "core/configmaps", at: later}}, nil, false, later)
	}
	if old, fresh := s.busy[hot].scoreAt(later), s.busy["stg/ns/configmap-new.yaml"].scoreAt(later); old >= fresh {
		t.Errorf("score of an object busy 3 days ago is %v, of one busy now %v", old, fresh)
	}
}

func TestIgnoreChanges(t *testing.T) {
	const beat = "ConfigMap:/metadata/annotations/example.com~1beat"
	remote, dir := newRemote(t), t.TempDir()
	e, m := jarEngine(t, remote, dir, beat)
	at := func(ts, value string) *unstructured.Unstructured {
		return configMap(t, "leader", "operator", `annotations: {example.com/beat: "`+ts+`"},`, value)
	}
	ctx := context.Background()
	p := e.handle(testConfigMaps, at("t1", "a"), false, true)
	if err := e.flush(ctx); err != nil {
		t.Fatal(err)
	}
	for _, ts := range []string{"t2", "t3"} {
		e.handle(testConfigMaps, at(ts, "a"), false, true)
	}
	if len(e.dirty) != 0 || m.changesIgnored.Load() != 2 {
		t.Fatalf("dirty=%v ignored=%d", e.dirty, m.changesIgnored.Load())
	}
	// It appearing or disappearing is no change either.
	e.handle(testConfigMaps, configMap(t, "leader", "operator", "", "a"), false, true)
	if len(e.dirty) != 0 {
		t.Fatal("removing an ignored annotation counted as a change")
	}
	// A real change takes the current value with it.
	e.handle(testConfigMaps, at("t4", "b"), false, true)
	if err := e.flush(ctx); err != nil {
		t.Fatal(err)
	}
	if s := remoteFiles(t, remote)[p]; !strings.Contains(s, "example.com/beat: t4") || !strings.Contains(s, "k: b") {
		t.Errorf("not pushed whole:\n%s", s)
	}
	// Changed and changed back between commits, with only the beat moved.
	e.handle(testConfigMaps, at("t5", "c"), false, true)
	e.handle(testConfigMaps, at("t6", "b"), false, true)
	if err := e.flush(ctx); err != nil {
		t.Fatal(err)
	}
	if m.commits.Load() != 2 {
		t.Errorf("%d commits, want 2", m.commits.Load())
	}
	// A restart sees no change in it either.
	e2, _ := jarEngine(t, remote, dir, beat)
	e2.handle(testConfigMaps, at("t7", "b"), false, true)
	if len(e2.dirty) != 0 {
		t.Error("a restart made an ignored change count")
	}
}

func TestIgnoreChangesFields(t *testing.T) {
	rules, err := parseIgnoreChanges("Widget.example.com:/spec/items/*/seen, ConfigMap:/data/a~1b~0c")
	if err != nil {
		t.Fatal(err)
	}
	c := &config{IgnoreChanges: rules}
	if f := c.ignoredFields("", "configmaps", "ConfigMap"); len(f) != 1 || f[0][1] != "a/b~c" {
		t.Errorf("ConfigMap fields = %q", f)
	}
	if f := c.ignoredFields("other.com", "widgets", "Widget"); f != nil {
		t.Errorf("a Widget of another group matched: %q", f)
	}
	f := c.ignoredFields("example.com", "widgets", "Widget")
	same := func(a, b string) bool {
		x, ok1 := withoutFields([]byte(a), f)
		y, ok2 := withoutFields([]byte(b), f)
		return ok1 && ok2 && string(x) == string(y)
	}
	if !same("spec:\n  items:\n    - name: a\n      seen: 1\n", "spec:\n  items:\n    - name: a\n      seen: 2\n") {
		t.Error("an ignored list field counted")
	}
	if same("spec:\n  n: 9007199254740993\n", "spec:\n  n: 9007199254740992\n") {
		t.Error("large integers that differ hash the same")
	}
	for _, bad := range []string{"ConfigMap", "ConfigMap:data", "ConfigMap:/", ":/data/a", "ConfigMap:/data", "ConfigMap:/metadata/name", "*:/data/a"} {
		if _, err := parseIgnoreChanges(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestSourceAndOrigin(t *testing.T) {
	for manager, want := range map[string]string{
		"argocd-controller": sourceGitOps, "kustomize-controller": sourceGitOps, "helm": sourceHelm, "Helm": sourceHelm,
		"kubectl-client-side-apply": sourceDirect, "kubectl-edit": sourceDirect, "k9s": sourceDirect, "tiphys-kubeaccess": sourceDirect,
		"cert-manager-controller": sourceOther, "kube-controller-manager": sourceOther, "": sourceOther,
	} {
		if got := sourceOf(manager); got != want {
			t.Errorf("sourceOf(%q) = %s, want %s", manager, got, want)
		}
	}
	for content, want := range map[string]string{
		"# last-manager: x\n# argocd-app: shop\nkind: A\nmetadata:\n  name: a\n":                      originGitOps,
		"kind: A\nmetadata:\n  name: a\n  labels:\n    kustomize.toolkit.fluxcd.io/name: apps\n":      originGitOps,
		"kind: A\nmetadata:\n  name: a\n  labels:\n    app.kubernetes.io/managed-by: Helm\n":          originHelm,
		"kind: A\nmetadata:\n  name: a\nspec:\n  template:\n    app.kubernetes.io/managed-by: Helm\n": originNone,
		"kind: A\nmetadata:\n  name: a\ndata:\n  note: |\n    # argocd-app: shop\n":                   originNone,
	} {
		if got := infoOf([]byte(content)).origin; got != want {
			t.Errorf("origin %s, want %s, of:\n%s", got, want, content)
		}
	}
}

// The compressed size of a pushed file is known whether its blob is stored
// loose or in a pack.
func TestPushedSizes(t *testing.T) {
	for _, n := range []int{2, packFrom + 5} {
		e, m := jarEngine(t, newRemote(t), t.TempDir(), "")
		e.backfill, e.firstFill = false, false
		var p string
		for i := range n {
			p = e.handle(testConfigMaps, configMap(t, fmt.Sprintf("c%d", i), "helm", "", fmt.Sprintf("value-%d", i)), false, true)
		}
		if err := e.flush(context.Background()); err != nil {
			t.Fatal(err)
		}
		for q, size := range e.git.sizes {
			if strings.HasSuffix(q, ".yaml") && (size < 50 || size > 1000) {
				t.Fatalf("%d files: %s takes %d bytes", n, q, size)
			}
		}
		if e.git.sizes[p] == 0 || m.pushedBytes.Load() < int64(n)*50 {
			t.Fatalf("%d files: size %d, %d bytes pushed", n, e.git.sizes[p], m.pushedBytes.Load())
		}
	}
}
