package main

import (
	"encoding/base64"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/yaml"
)

func TestHeaderStaysInComments(t *testing.T) {
	for _, br := range []string{"\n", "\r", "\r\n", "\u0085", "\u2028", "\u2029"} {
		evil := "sara" + br + "---" + br + "kind: ClusterRoleBinding"
		out := header{manager: evil, operation: evil, changed: "2026-01-01T00:00:00Z", argoApp: evil, argoInitiatedBy: evil}.render()
		if n := strings.Count(out, "\n"); n != 4 || strings.ContainsAny(out, "\r\u0085\u2028\u2029") {
			t.Errorf("%q: header broken out of its comments: %q", br, out)
		}
		var v any
		if err := yaml.Unmarshal([]byte(out), &v); err != nil || v != nil {
			t.Errorf("%q: header holds YAML: %v %v", br, v, err)
		}
	}
	if got := oneLine("sara (tiphys) é"); got != "sara (tiphys) é" {
		t.Errorf("ordinary value changed: %q", got)
	}
}

func TestSecretValueCopiesDropped(t *testing.T) {
	const pw = "hunter2-hunter2"
	b64 := base64.StdEncoding.EncodeToString([]byte(pw))
	secret := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1", "kind": "Secret",
			"metadata": map[string]any{"name": "db", "namespace": "x", "annotations": map[string]any{
				"kapp.k14s.io/original":           `{"data":{}}`,
				"objectset.rio.cattle.io/applied": "H4sIAAAA",
				"example.com/copy":                `{"data":{"p":"` + b64 + `"}}`,
				"example.com/plain":               `{"stringData":{"p":"` + pw + `"}}`,
				"example.com/owner":               "db",
				"example.com/short":               "a: YQ==",
			}},
			"data": map[string]any{"p": b64, "user": "ZGI=", "one": "YQ=="},
		}}
	}
	n := normalize(secret())
	maskSecret(n, nil)
	ann := n.GetAnnotations()
	if len(ann) != 2 || ann["example.com/owner"] == "" || ann["example.com/short"] == "" {
		t.Errorf("annotations = %v", ann)
	}
	u := secret()
	u.SetKind("ConfigMap")
	if got := len(normalize(u).GetAnnotations()); got != 6 {
		t.Errorf("other kinds keep their annotations, got %d", got)
	}
}

func TestDecryptDoesNotFollowSymlinks(t *testing.T) {
	dir := t.TempDir()
	victim, out := filepath.Join(dir, "victim"), filepath.Join(dir, "secret-a.raw.yaml")
	if err := os.WriteFile(victim, []byte("keep"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, out); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := writePrivate(out, []byte("plain")); err != nil {
			t.Fatal(err)
		}
		st, err := os.Lstat(out)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
			t.Fatalf("output is %v, %v", st.Mode(), err)
		}
		if err := os.Chmod(out, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Errorf("wrote through the symlink: %q", b)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*")); len(left) != 2 {
		t.Errorf("files left: %v", left)
	}
}

func TestGitURLErrorHidesPassword(t *testing.T) {
	err := checkGitURL("https://user:hunter2%zz@git.example.com/x.git")
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Errorf("err = %v", err)
	}
}

// foreignChange pushes with edits like another tool or person would: set
// writes files, del removes them.
func foreignChange(t *testing.T, remote string, set map[string]string, del ...string) {
	t.Helper()
	dir := t.TempDir()
	runGit(t, dir, "clone", "-q", remote, ".")
	for p, c := range set {
		if err := writeFile(filepath.Join(dir, p), c); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range del {
		if err := os.Remove(filepath.Join(dir, p)); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, dir, "add", "-A")
	runGit(t, dir, "-c", "user.name=x", "-c", "user.email=x@x", "commit", "-qm", "by hand")
	runGit(t, dir, "push", "-q")
}

func TestForeignChangesAreRestored(t *testing.T) {
	remote := newRemote(t)
	g := clusterStore(t, remote, "stg")
	e, err := newEngine(&config{Cluster: "stg", RepoDir: g.dir}, nil, nil, g, newMetrics("stg"))
	if err != nil {
		t.Fatal(err)
	}
	write := func(p, content string) {
		t.Helper()
		e.mu.Lock()
		defer e.mu.Unlock()
		if err := e.writeFile(p, []byte(content)); err != nil {
			t.Fatal(err)
		}
		e.markLocked(p, change{op: 'M'})
	}
	flush := func() {
		t.Helper()
		if err := e.flush(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, want map[string]string) {
		t.Helper()
		if got := remoteFiles(t, remote); !maps.Equal(got, want) {
			t.Fatalf("%s: remote holds %v, want %v", when, got, want)
		}
	}
	subject := func() string {
		t.Helper()
		out, err := exec.Command("git", "-C", remote, "log", "-1", "--format=%s", "master").Output()
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	want := map[string]string{"stg/n/a.yaml": "a\n", "stg/n/b.yaml": "b\n", "stg/m/c.yaml": "c\n"}
	for p, c := range want {
		write(p, c)
	}
	flush()
	check("first push", want)

	foreignChange(t, remote, map[string]string{"prod/x.yaml": "x\n"})
	want["prod/x.yaml"] = "x\n"
	want["stg/n/a.yaml"] = "a2\n"
	write("stg/n/a.yaml", "a2\n")
	flush()
	check("another cluster's commit", want)
	if strings.Contains(subject(), "outside pickle") {
		t.Fatalf("another cluster's commit taken for a change to undo: %s", subject())
	}

	// Edited, added and removed; the edited file changes in the cluster too,
	// to just what the edit made it.
	foreignChange(t, remote, map[string]string{"stg/n/a.yaml": "a3\n", "stg/n/b.yaml": "evil\n", "stg/n/new.yaml": "evil\n", "prod/x.yaml": "x2\n"}, "stg/m/c.yaml")
	want["prod/x.yaml"] = "x2\n"
	want["stg/n/a.yaml"] = "a3\n"
	write("stg/n/a.yaml", "a3\n")
	flush()
	check("changes by hand", want)
	if !strings.Contains(subject(), "undo changes made outside pickle") {
		t.Fatalf("subject = %s", subject())
	}

	// The pending change nets out to nothing: restored all the same.
	foreignChange(t, remote, map[string]string{"stg/n/b.yaml": "evil\n"})
	write("stg/n/a.yaml", "a3\n")
	flush()
	check("nothing else to commit", want)

	// A push that fails after the fetch must not make the change pickle's own.
	foreignChange(t, remote, map[string]string{"stg/n/b.yaml": "evil\n"})
	hook := filepath.Join(remote, "hooks", "pre-receive")
	if err := os.MkdirAll(filepath.Dir(hook), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	want["stg/n/a.yaml"] = "a4\n"
	write("stg/n/a.yaml", "a4\n")
	if e.flush(t.Context()) == nil {
		t.Fatal("the push should have failed")
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	flush()
	check("after a failed push", want)

	// History replaced by one that shares no commit, with files changed.
	rewriteRemote(t, remote, map[string]string{"stg/n/a.yaml": "evil\n"})
	want = map[string]string{"stg/n/a.yaml": "a5\n", "stg/n/b.yaml": "b\n", "stg/m/c.yaml": "c\n"}
	write("stg/n/a.yaml", "a5\n")
	flush()
	check("after a history rewrite", want)
}
