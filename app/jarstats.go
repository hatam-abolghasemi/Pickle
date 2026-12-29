package main

import (
	"bytes"
	"cmp"
	"fmt"
	"io"
	"math"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
)

// jarStats describes what is in the jar, as last pushed, and what makes it
// grow. Nothing in it grows with the number of objects: totals move by the
// difference between the old and new file of each pushed change, and the
// per-object tables have a fixed size.
type jarStats struct {
	top int // objects exposed per table; 0: none

	mu         sync.Mutex
	bytes      int64
	origins    map[string]int64 // see originOf
	namespaces map[string]int
	bySize     *topTable
	byLines    *topTable
	busy       map[string]*busyObject

	types     map[string]*typeChanges // by resource id
	sources   map[string]int64        // see sourceOf
	overrides int64
	captured  int64
	delay     time.Duration
}

type typeChanges struct{ changes, bytes int64 }

// busyObject counts the commits one file was part of. score is the same
// count, halved every busyHalfLife, so an object that was busy last month
// makes room for one that is busy today.
type busyObject struct {
	changes, bytes int64
	score          float64
	last           time.Time
}

const (
	defaultTopObjects = 20
	// spare entries kept per exposed one, so that deleting or shrinking a
	// large object brings up the next one.
	topSpare     = 5
	maxBusy      = 512
	busyHalfLife = 24 * time.Hour
)

const (
	originGitOps = "gitops"
	originHelm   = "helm"
	originNone   = "none"
)

func newJarStats(top int) *jarStats {
	return &jarStats{
		top:     top,
		origins: map[string]int64{originGitOps: 0, originHelm: 0, originNone: 0}, namespaces: map[string]int{},
		bySize: newTopTable(top * topSpare), byLines: newTopTable(top * topSpare), busy: map[string]*busyObject{},
		types:   map[string]*typeChanges{},
		sources: map[string]int64{sourceGitOps: 0, sourceHelm: 0, sourceDirect: 0, sourceOther: 0},
	}
}

// fileInfo is what jarStats needs to know of one version of a file; the zero
// value stands for no file.
type fileInfo struct {
	size, lines int64
	origin      string
}

// originBytes is how much of a file originOf looks at: the header and
// metadata.labels come first.
const originBytes = 4 << 10

func infoOf(content []byte) fileInfo {
	return fileInfo{
		size: int64(len(content)), lines: int64(bytes.Count(content, []byte{'\n'})),
		origin: originOf(content[:min(len(content), originBytes)]),
	}
}

// isHelper reports whether p is a file pickle generates, not an object.
func isHelper(p string) bool { return strings.HasPrefix(path.Base(p), "_") }

// originOf says where else an object is defined, from its file: in Git
// through Argo CD or Flux, in a Helm release, or nowhere pickle can tell.
func originOf(head []byte) string {
	body := stripHeader(head)
	if bytes.Contains(head[:len(head)-len(body)], []byte("# argocd-app: ")) {
		return originGitOps
	}
	_, meta, ok := bytes.Cut(body, []byte("\nmetadata:\n"))
	if !ok {
		return originNone
	}
	origin := originNone
	for line := range bytes.Lines(meta) {
		if line[0] != ' ' {
			break
		}
		switch l := string(bytes.TrimRight(line, "\n")); {
		case strings.HasPrefix(l, "    kustomize.toolkit.fluxcd.io/name:"), strings.HasPrefix(l, "    helm.toolkit.fluxcd.io/name:"):
			return originGitOps
		case l == "    app.kubernetes.io/managed-by: Helm":
			origin = originHelm
		}
	}
	return origin
}

const (
	sourceGitOps = "gitops"
	sourceHelm   = "helm"
	sourceDirect = "direct"
	sourceOther  = "other"
)

// sourceOf groups the field manager behind a change. direct is kubectl and
// the UIs that work like it, whether a person or a pipeline ran them.
func sourceOf(manager string) string {
	m := strings.ToLower(manager)
	switch {
	case strings.HasPrefix(m, "argocd"), m == "kustomize-controller", m == "helm-controller":
		return sourceGitOps
	case m == "helm":
		return sourceHelm
	case strings.HasPrefix(m, "kubectl"), strings.HasPrefix(m, "tiphys"):
		return sourceDirect
	}
	switch m {
	case "k9s", "lens", "openlens", "freelens", "node-fetch", "headlamp", "headlamp-server", "dashboard", "kubernetes-dashboard", "mozilla", "curl":
		return sourceDirect
	}
	return sourceOther
}

// load counts a file that is in the jar at startup.
func (s *jarStats) load(p string, content []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.replaceLocked(p, fileInfo{}, infoOf(content))
}

func (s *jarStats) replaceLocked(p string, was, now fileInfo) {
	if was == now || isHelper(p) {
		return
	}
	ns := pathNamespace(p)
	if was.origin != "" {
		s.origins[was.origin]--
		s.namespaces[ns]--
	}
	if now.origin != "" {
		s.origins[now.origin]++
		s.namespaces[ns]++
	}
	if s.namespaces[ns] <= 0 {
		delete(s.namespaces, ns)
	}
	s.bytes += now.size - was.size
	s.bySize.set(p, now.size)
	s.byLines.set(p, now.lines)
}

// pushed records that a commit with these changes reached the remote. sizes
// holds the compressed size of each file sent. While the backfill fills an
// empty jar, nothing in the cluster changed, so only the contents count.
func (s *jarStats) pushed(changes map[string]change, sizes map[string]int64, filling bool, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for p, c := range changes {
		s.replaceLocked(p, c.was, c.now)
		if filling {
			continue
		}
		s.markBusy(p, sizes[p], now)
		if isHelper(p) {
			continue
		}
		if c.res != "" {
			t := s.types[c.res]
			if t == nil {
				t = &typeChanges{}
				s.types[c.res] = t
			}
			t.changes++
			t.bytes += sizes[p]
		}
		s.captured++
		s.delay += now.Sub(c.at)
		if c.op == 'D' {
			continue // the last manager isn't who deleted it
		}
		src := sourceOf(c.manager)
		s.sources[src]++
		if src == sourceDirect && c.now.origin == originGitOps {
			s.overrides++
		}
	}
}

func (b *busyObject) scoreAt(now time.Time) float64 {
	return b.score * math.Exp2(-float64(now.Sub(b.last))/float64(busyHalfLife))
}

func (s *jarStats) markBusy(p string, size int64, now time.Time) {
	if s.top == 0 {
		return
	}
	b := s.busy[p]
	if b == nil {
		if len(s.busy) >= maxBusy {
			var least string
			low := 0.0
			for k, o := range s.busy {
				if sc := o.scoreAt(now); least == "" || sc < low {
					least, low = k, sc
				}
			}
			delete(s.busy, least)
		}
		b = &busyObject{last: now}
		s.busy[p] = b
	}
	b.score = b.scoreAt(now) + 1
	b.last = now
	b.changes++
	b.bytes += size
}

func (s *jarStats) write(w io.Writer, cluster string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	head := func(name, help, typ string) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, typ)
	}
	one := func(name, help, typ string, v int64) {
		head(name, help, typ)
		fmt.Fprintf(w, "%s{cluster=%q} %d\n", name, cluster, v)
	}
	by := func(name, label, key string, v int64) {
		fmt.Fprintf(w, "%s{cluster=%q,%s=%q} %d\n", name, cluster, label, key, v)
	}

	named := len(s.namespaces)
	if s.namespaces[""] > 0 {
		named-- // cluster-scoped objects
	}
	one("pickle_jar_bytes", "Size of the object files currently mirrored, uncompressed and without history.", "gauge", s.bytes)
	one("pickle_namespaces_tracked", "Namespaces with at least one mirrored object.", "gauge", int64(named))
	head("pickle_objects_by_origin", "Mirrored objects by where else they are defined: gitops (Argo CD or Flux), helm, or none.", "gauge")
	for _, k := range sortedKeys(s.origins) {
		by("pickle_objects_by_origin", "origin", k, s.origins[k])
	}
	head("pickle_changes_total", "Changes pushed, deletions left out, by what made them: gitops, helm, direct (kubectl and UIs) or other.", "counter")
	for _, k := range sortedKeys(s.sources) {
		by("pickle_changes_total", "source", k, s.sources[k])
	}
	one("pickle_gitops_overrides_total", "Direct changes pushed for objects that Argo CD or Flux manages.", "counter", s.overrides)
	head("pickle_capture_delay_seconds", "Time from a change being seen to it being pushed.", "summary")
	fmt.Fprintf(w, "pickle_capture_delay_seconds_sum{cluster=%q} %g\npickle_capture_delay_seconds_count{cluster=%q} %d\n", cluster, s.delay.Seconds(), cluster, s.captured)

	types := sortedKeys(s.types)
	head("pickle_type_changes_total", "Changes pushed per resource type.", "counter")
	for _, k := range types {
		by("pickle_type_changes_total", "resource", k, s.types[k].changes)
	}
	head("pickle_type_pushed_bytes_total", "Compressed bytes of the files pushed per resource type.", "counter")
	for _, k := range types {
		by("pickle_type_pushed_bytes_total", "resource", k, s.types[k].bytes)
	}

	if s.top == 0 {
		return
	}
	object := func(p string) string { return strings.TrimPrefix(p, cluster+"/") }
	head("pickle_object_bytes", "Size of the largest mirrored files.", "gauge")
	for _, p := range s.bySize.first(s.top) {
		by("pickle_object_bytes", "object", object(p), s.bySize.m[p])
	}
	head("pickle_object_lines", "Lines of the longest mirrored files.", "gauge")
	for _, p := range s.byLines.first(s.top) {
		by("pickle_object_lines", "object", object(p), s.byLines.m[p])
	}
	now := time.Now()
	busy := sortedKeys(s.busy)
	slices.SortStableFunc(busy, func(a, b string) int {
		return cmp.Compare(s.busy[b].scoreAt(now), s.busy[a].scoreAt(now))
	})
	busy = busy[:min(len(busy), s.top)]
	head("pickle_object_changes_total", "Commits the most often changing files were part of.", "counter")
	for _, p := range busy {
		by("pickle_object_changes_total", "object", object(p), s.busy[p].changes)
	}
	head("pickle_object_pushed_bytes_total", "Compressed bytes pushed for the most often changing files.", "counter")
	for _, p := range busy {
		by("pickle_object_pushed_bytes_total", "object", object(p), s.busy[p].bytes)
	}
}

// topTable keeps the size largest values it was given.
type topTable struct {
	size int
	m    map[string]int64
}

func newTopTable(size int) *topTable { return &topTable{size: size, m: map[string]int64{}} }

// set records v for k; 0 removes it.
func (t *topTable) set(k string, v int64) {
	_, in := t.m[k]
	switch {
	case v <= 0:
		delete(t.m, k)
	case in || len(t.m) < t.size:
		t.m[k] = v
	case t.size > 0:
		least, low := "", int64(0)
		for o, ov := range t.m {
			if least == "" || ov < low {
				least, low = o, ov
			}
		}
		if v > low {
			delete(t.m, least)
			t.m[k] = v
		}
	}
}

func (t *topTable) first(n int) []string {
	ks := sortedKeys(t.m)
	slices.SortStableFunc(ks, func(a, b string) int { return cmp.Compare(t.m[b], t.m[a]) })
	return ks[:min(len(ks), n)]
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}
