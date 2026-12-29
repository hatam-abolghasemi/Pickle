package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"log/slog"
	"path"
	"regexp"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

const (
	clusterScopedDir = "_cluster"
	kindsFile        = "_kinds.txt"
	clusterIDFile    = "_cluster-id.txt"
	secretsIndexFile = "_secrets-referenced.txt"
	unreadableFile   = "_unreadable.txt"
)

// kindRegistry decides each kind's file prefix. The first API group to claim a
// kind keeps the short prefix ("deployment-"); any later group with the same
// kind gets "kind.group-". Claims are persisted in <cluster>/_kinds.txt, so an
// existing file is never renamed when a colliding CRD shows up later.
type kindRegistry struct {
	claims map[string]string // lowercase kind -> owning group ("core" for "")
	dirty  bool
}

func newKindRegistry() *kindRegistry { return &kindRegistry{claims: map[string]string{}} }

func groupName(g string) string {
	if g == "" {
		return "core"
	}
	return g
}

// isBuiltinGroup is used only to let built-in kinds claim names before CRDs.
func isBuiltinGroup(g string) bool {
	return g == "" || !strings.Contains(g, ".") || strings.HasSuffix(g, ".k8s.io")
}

func (k *kindRegistry) token(kind, group string) string {
	kl, g := strings.ToLower(kind), groupName(group)
	owner, ok := k.claims[kl]
	if !ok {
		k.claims[kl] = g
		k.dirty = true
		return kl
	}
	if owner == g {
		return kl
	}
	return kl + "." + g
}

// existing returns the token a kind already has, without claiming one.
func (k *kindRegistry) existing(kind, group string) (string, bool) {
	kl, g := strings.ToLower(kind), groupName(group)
	owner, ok := k.claims[kl]
	if !ok {
		return "", false
	}
	if owner == g {
		return kl, true
	}
	return kl + "." + g, true
}

func (k *kindRegistry) load(data []byte) error {
	return yaml.Unmarshal(data, &k.claims)
}

func (k *kindRegistry) render() []byte {
	keys := make([]string, 0, len(k.claims))
	for kk := range k.claims {
		keys = append(keys, kk)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("# kind -> API group owning the short file prefix. Other groups with the same kind use \"kind.group-name.yaml\".\n")
	for _, kk := range keys {
		b.WriteString(kk + ": " + k.claims[kk] + "\n")
	}
	return []byte(b.String())
}

var unsafeChars = regexp.MustCompile(`[^a-z0-9.-]`)

// safeName is name as file names hold it.
func safeName(name string) string {
	return unsafeChars.ReplaceAllString(strings.ToLower(name), "_")
}

// maxFileName is the longest file name common file systems take.
const maxFileName = 255

func fileName(token, name string) string {
	base := token + "-" + safeName(name)
	if len(base)+len(".yaml") > maxFileName {
		return hashedName(base, name)
	}
	return base + ".yaml"
}

// hashMark separates a file name from the hash of the object's name. safeName
// never leaves one in a name.
const hashMark = "~"

// hashedName is a file name only the object called name gets, cut to leave
// room for the .raw that pickle decrypt adds.
func hashedName(base, name string) string {
	sum := sha256.Sum256([]byte(name))
	suffix := hashMark + hex.EncodeToString(sum[:4])
	if room := maxFileName - len(".raw.yaml") - len(suffix); len(base) > room {
		base = base[:room]
	}
	return base + suffix + ".yaml"
}

// fileOwners tells apart objects of one type whose names look the same in a
// file name: safeName lowercases and replaces characters, so ClusterRoles
// system:view and system_view, or Admin and admin, would share a file. The
// first one keeps the plain name, any other gets a hash of its name appended.
// What a file holds decides it on the next start, so files are never renamed.
type fileOwners struct {
	// names holds the object behind a plain path, where the path doesn't
	// say it: a name safeName changes, or one whose file isn't written yet.
	// "" is a file that doesn't tell. A tracked path not in here belongs to
	// the object called exactly as the file.
	names map[string]string
	// shared: plain paths with more than one object.
	shared map[string]bool
}

func newFileOwners() *fileOwners {
	return &fileOwners{names: map[string]string{}, shared: map[string]bool{}}
}

// load records the owner of file p, found in the repo with this content.
func (o *fileOwners) load(p string, content []byte) {
	if i := strings.LastIndex(p, hashMark); i >= 0 {
		o.shared[p[:i]+".yaml"] = true
		return
	}
	if name, ok := mirroredName(content); !ok || safeName(name) != name {
		o.names[p] = name
	}
}

// path returns the file of object name, whose plain path is plain. tracked
// reports whether a path is in the repo. With claim, a free plain path
// becomes this object's.
func (o *fileOwners) path(plain, name string, tracked func(string) bool, claim bool) string {
	if strings.Contains(plain, hashMark) {
		return plain // a long name, already only this object's
	}
	own := path.Join(path.Dir(plain), hashedName(strings.TrimSuffix(path.Base(plain), ".yaml"), name))
	if o.shared[plain] && tracked(own) {
		return own
	}
	owner, known := o.names[plain]
	exact := safeName(name) == name
	switch {
	case known && owner == name:
		return plain
	case known && owner != "":
	case !known && tracked(plain):
		if exact {
			return plain
		}
	default: // free, or a file that doesn't say whose it is
		if claim {
			o.names[plain] = name
		}
		return plain
	}
	if claim && !o.shared[plain] {
		o.shared[plain] = true
		slog.Info("name too similar to another object's for one file; mirrored to its own", "name", name, "path", own)
	}
	return own
}

// wrote: p now holds object name, so a name the path spells exactly needs no
// record.
func (o *fileOwners) wrote(p, name string) {
	if o.names[p] == name && safeName(name) == name {
		delete(o.names, p)
	}
}

// mirroredName reads metadata.name from a mirrored file without decoding it.
func mirroredName(content []byte) (string, bool) {
	in := false
	for len(content) > 0 {
		line, rest, _ := bytes.Cut(content, []byte("\n"))
		content = rest
		switch {
		case !in:
			in = string(line) == "metadata:"
		case len(line) > 0 && line[0] != ' ':
			return "", false
		case bytes.HasPrefix(line, []byte("  name: ")):
			var m struct {
				Name string `json:"name"`
			}
			if yaml.Unmarshal(line, &m) != nil || m.Name == "" {
				return "", false
			}
			return m.Name, true
		}
	}
	return "", false
}

// objPath is the repo-relative path of an object's file, unless a similarly
// named object has it already (see fileOwners).
func objPath(cluster string, namespaced bool, ns, token, name string) string {
	dir := clusterScopedDir
	if namespaced {
		dir = ns
	}
	return path.Join(cluster, dir, fileName(token, name))
}

// tokenOf finds which known token a file name was written with (longest match wins,
// since a group like cert-manager.io can itself contain dashes).
func tokenOf(base string, tokens map[string]string) string {
	best := ""
	for t := range tokens {
		if strings.HasPrefix(base, t+"-") && len(t) > len(best) {
			best = t
		}
	}
	return best
}
