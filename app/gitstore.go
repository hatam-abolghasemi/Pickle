package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-git/go-billy/v5/osfs"
	git "github.com/go-git/go-git/v5"
	gitconfig "github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/cache"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/transport"
	gitclient "github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	gitssh "github.com/go-git/go-git/v5/plumbing/transport/ssh"
	"github.com/go-git/go-git/v5/storage/filesystem"
)

// gitStore owns the local clone. Several clusters may push to one branch, each
// under its own directory, so every cycle builds the commit on top of the latest
// remote head, rewriting only the trees along this instance's changed paths.
// If another cluster pushes first, this cluster's directory is grafted onto the
// new remote head and pushed again; no merge is ever needed.
//
// The local store is shallow and sparse. Pickle only ever reads the remote
// head's root tree and this cluster's directory, so after the first download
// it keeps just those: other clusters' directories are referenced by hash in
// the root tree and never stored, read or walked. Fetches are incremental
// (only what other clusters changed since the last one), and pushes send only
// the objects along the paths this cluster changed. Objects left behind by
// earlier cycles are dropped by compact, without touching the network.
type gitStore struct {
	repo        *git.Repository
	dir         string
	url         string
	branch      string
	cluster     string
	auth        transport.AuthMethod
	authorName  string
	authorEmail string

	compactEvery int
	sinceCompact int
	loose        int // loose objects stored since the last compaction

	// pushed is this cluster's directory as last pushed, or as found at
	// startup; restore, set while someone else's change to it is being
	// undone, the directory to put back.
	pushed, restore plumbing.Hash

	// written: objects stored since their page cache was last dropped.
	written []plumbing.Hash
	packed  bool // a pack was stored since then
	drops   dropper

	// sizes: compressed size of each file in the last commit, 0 for one
	// removed or already in the store.
	sizes map[string]int64
	sent  int64 // pack bytes sent since takeSent

	// readMu guards writes to pushed, the renames of swapIn, and reader, a
	// second handle on the store for readPushed, which runs while flush
	// uses repo.
	readMu sync.Mutex
	reader *git.Repository
}

const (
	objectCacheSize     = 2 * cache.MiByte
	defaultCompactEvery = 256
	// compactLoose loose objects trigger a compaction too: each is a file,
	// and the kernel charges its inode and dentry (about 1.3 KiB) to the pod.
	compactLoose = 4096
	// packFrom changed files or more are committed as one pack.
	packFrom = 100
)

func openGitStore(cfg *config) (*gitStore, error) {
	auth, err := gitAuth(cfg)
	if err != nil {
		return nil, err
	}
	g := &gitStore{
		dir: cfg.RepoDir, url: cfg.GitURL, branch: cfg.GitBranch, cluster: cfg.Cluster, auth: auth,
		authorName: cfg.AuthorName, authorEmail: cfg.AuthorEmail, compactEvery: cfg.CompactEvery,
	}
	if g.compactEvery <= 0 {
		g.compactEvery = defaultCompactEvery
	}
	for _, leftover := range []string{gitCompactDir, gitOldDir, gitFullDir} {
		if err := os.RemoveAll(filepath.Join(g.dir, leftover)); err != nil {
			return nil, err
		}
	}
	_, gitErr := os.Stat(filepath.Join(g.dir, ".git"))
	_, markerErr := os.Stat(filepath.Join(g.dir, ".git", cloneMarker))
	switch {
	case gitErr == nil && markerErr != nil:
		if g.repo, err = git.Open(g.storage(".git"), osfs.New(g.dir)); err != nil {
			return nil, err
		}
		g.loose = compactLoose // unknown: compact after the next commit
	case gitErr == nil:
		slog.Warn("redoing an interrupted clone", "dir", g.dir)
		if err := clearDir(g.dir); err != nil {
			return nil, err
		}
		fallthrough
	default:
		if err := g.initialClone(); err != nil {
			return nil, err
		}
	}
	ref, err := g.repo.Reference(plumbing.NewRemoteReferenceName("origin", g.branch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return g, nil
	}
	if err == nil {
		g.pushed, err = g.clusterDir(ref.Hash())
	}
	return g, err
}

const (
	cloneMarker   = "pickle-clone-incomplete"
	gitCompactDir = ".git-compact"
	gitOldDir     = ".git-old"
	gitFullDir    = ".git-full"
)

// initialClone downloads the branch head (depth 1), keeps only what pickle
// reads of it (see downloadSnapshot). No file is checked out: the worktree only
// ever holds changes not pushed yet. A marker inside .git is removed only once
// the store is complete, so an interrupted clone is redone on the next start. A non-empty directory without a .git is
// refused, never deleted.
func (g *gitStore) initialClone() error {
	entries, err := os.ReadDir(g.dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("PICKLE_REPO_DIR %s is not empty and is not a pickle clone; refusing to touch it", g.dir)
	}
	if err := os.MkdirAll(filepath.Join(g.dir, ".git"), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(g.dir, ".git", cloneMarker), nil, 0o644); err != nil {
		return err
	}
	st := g.storage(gitCompactDir)
	if _, err := g.initStore(st); err != nil {
		return err
	}
	if _, err := g.downloadSnapshot(context.Background(), st, filepath.Join(g.dir, gitFullDir)); err != nil {
		os.RemoveAll(filepath.Join(g.dir, gitCompactDir))
		return fmt.Errorf("clone: %w", err)
	}
	if err := os.WriteFile(filepath.Join(g.dir, gitCompactDir, cloneMarker), nil, 0o644); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(g.dir, ".git")); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(g.dir, gitCompactDir), filepath.Join(g.dir, ".git")); err != nil {
		return err
	}
	if g.repo, err = git.Open(g.storage(".git"), osfs.New(g.dir)); err != nil {
		return err
	}
	g.drops.later(nil, []string{filepath.Join(g.dir, ".git")})
	return os.Remove(filepath.Join(g.dir, ".git", cloneMarker))
}

// clearDir empties dir without removing dir itself (it may be a mount point).
func clearDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, en := range entries {
		if err := os.RemoveAll(filepath.Join(dir, en.Name())); err != nil {
			return err
		}
	}
	return nil
}

// storage opens a git object store under dir with a bounded object cache.
func (g *gitStore) storage(gitDir string) *filesystem.Storage {
	return filesystem.NewStorage(osfs.New(filepath.Join(g.dir, gitDir)), cache.NewObjectLRU(objectCacheSize))
}

// initStore initializes an empty object store with the origin remote and HEAD
// pointing at the branch.
func (g *gitStore) initStore(st *filesystem.Storage) (*git.Repository, error) {
	repo, err := git.Init(st, nil) // no worktree here: Init would write a .git pointer file into it
	if err != nil {
		return nil, err
	}
	rc, err := repo.Config()
	if err != nil {
		return nil, err
	}
	rc.Core.IsBare = false
	if err := repo.Storer.SetConfig(rc); err != nil {
		return nil, err
	}
	if _, err := repo.CreateRemote(&gitconfig.RemoteConfig{Name: "origin", URLs: []string{g.url}}); err != nil {
		return nil, err
	}
	branchRef := plumbing.NewBranchReferenceName(g.branch)
	if err := repo.Storer.SetReference(plumbing.NewSymbolicReference(plumbing.HEAD, branchRef)); err != nil {
		return nil, err
	}
	return repo, nil
}

// compact replaces the local object store with a sparse copy of itself (see
// sparseStore) once enough commits or loose objects have piled up: the packs fetched since,
// and the loose objects of earlier commits, are never needed again, and
// without this they would grow until the emptyDir limit evicts the pod. It
// reads only this cluster's directory and costs no network. On any failure
// the current store is kept.
func (g *gitStore) compact(ctx context.Context) {
	g.sinceCompact++
	if g.sinceCompact < g.compactEvery && g.loose < compactLoose {
		return
	}
	g.sinceCompact, g.loose = 0, 0
	if err := os.RemoveAll(filepath.Join(g.dir, gitCompactDir)); err != nil {
		slog.Warn("git compaction skipped", "err", err)
		return
	}
	if err := g.sparseStore(g.repo, gitCompactDir); err != nil {
		os.RemoveAll(filepath.Join(g.dir, gitCompactDir))
		slog.Warn("git compaction skipped", "err", err)
		return
	}
	if err := g.swapIn(gitCompactDir); err != nil {
		slog.Warn("git compaction skipped", "err", err)
		return
	}
	slog.Info("local git store compacted")
}

// swapIn makes the store at <dir>/<gitDir> the local store, keeping the
// current one if anything fails.
func (g *gitStore) swapIn(gitDir string) error {
	g.readMu.Lock()
	defer g.readMu.Unlock()
	g.reader = nil
	fresh, cur, old := filepath.Join(g.dir, gitDir), filepath.Join(g.dir, ".git"), filepath.Join(g.dir, gitOldDir)
	os.RemoveAll(old)
	if err := os.Rename(cur, old); err != nil {
		os.RemoveAll(fresh)
		return err
	}
	if err := os.Rename(fresh, cur); err != nil {
		os.Rename(old, cur)
		os.RemoveAll(fresh)
		return err
	}
	repo, err := git.Open(g.storage(".git"), osfs.New(g.dir))
	if err != nil {
		os.RemoveAll(cur)
		os.Rename(old, cur)
		return fmt.Errorf("rolled back: %w", err)
	}
	g.repo = repo
	g.written = nil
	os.RemoveAll(old)
	g.drops.later(nil, []string{cur})
	return nil
}

// sparseStore writes a new object store at <dir>/<gitDir> holding, for the
// local branch head and the last known remote head, only what pickle reads:
// the commit, its root tree, and this cluster's directory. Other clusters'
// directories stay referenced by hash in the root tree, the way a partial
// clone references what it hasn't fetched. Both commits are recorded as
// shallow, and the remote-tracking ref is kept so the next fetch only brings
// what changed since.
func (g *gitStore) sparseStore(src *git.Repository, gitDir string) error {
	st := g.storage(gitDir)
	if _, err := g.initStore(st); err != nil {
		return err
	}
	var refs []*plumbing.Reference
	var commits []plumbing.Hash
	for _, name := range []plumbing.ReferenceName{plumbing.NewBranchReferenceName(g.branch), plumbing.NewRemoteReferenceName("origin", g.branch)} {
		ref, err := src.Reference(name, true)
		if errors.Is(err, plumbing.ErrReferenceNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		refs = append(refs, plumbing.NewHashReference(name, ref.Hash()))
		if !slices.Contains(commits, ref.Hash()) {
			commits = append(commits, ref.Hash())
		}
	}
	if err := g.copySparse(src, st, commits); err != nil {
		return err
	}
	for _, r := range refs {
		if err := st.SetReference(r); err != nil {
			return err
		}
	}
	return st.SetShallow(commits)
}

// copySparse copies into st, for each of commits, the commit, its root tree
// and this cluster's directory.
func (g *gitStore) copySparse(src *git.Repository, st *filesystem.Storage, commits []plumbing.Hash) error {
	seen := map[plumbing.Hash]bool{}
	var keep []plumbing.Hash
	add := func(h plumbing.Hash) bool {
		if h.IsZero() || seen[h] {
			return false
		}
		seen[h] = true
		keep = append(keep, h)
		return true
	}
	var addTree func(h plumbing.Hash) error
	addTree = func(h plumbing.Hash) error {
		if !add(h) {
			return nil
		}
		t, err := object.GetTree(src.Storer, h)
		if err != nil {
			return err
		}
		for _, e := range t.Entries {
			switch {
			case e.Mode == filemode.Dir:
				if err := addTree(e.Hash); err != nil {
					return err
				}
			case e.Mode.IsFile():
				add(e.Hash)
			}
		}
		return nil
	}
	for _, h := range commits {
		c, err := object.GetCommit(src.Storer, h)
		if err != nil {
			return err
		}
		add(h)
		add(c.TreeHash)
		root, err := object.GetTree(src.Storer, c.TreeHash)
		if err != nil {
			return err
		}
		if e, err := root.FindEntry(g.cluster); err == nil && e.Mode == filemode.Dir {
			if err := addTree(e.Hash); err != nil {
				return err
			}
		}
	}
	return writePack(st, keep, func(h plumbing.Hash) (plumbing.ObjectType, []byte, error) { return readObject(src, h) }, nil)
}

// readObject reads one object whole.
func readObject(repo *git.Repository, h plumbing.Hash) (plumbing.ObjectType, []byte, error) {
	o, err := repo.Storer.EncodedObject(plumbing.AnyObject, h)
	if err != nil {
		return 0, nil, err
	}
	r, err := o.Reader()
	if err != nil {
		return 0, nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	return o.Type(), b, err
}

func gitAuth(cfg *config) (transport.AuthMethod, error) {
	u := cfg.GitURL
	switch {
	case strings.HasPrefix(u, "file://") || strings.HasPrefix(u, "/"):
		return nil, nil
	case strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://"):
		tok, err := os.ReadFile(cfg.GitTokenFile)
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil // anonymous
		}
		if err != nil {
			return nil, err
		}
		if strings.HasPrefix(u, "http://") {
			return nil, fmt.Errorf("refusing to send the git token over plain http://; use https://")
		}
		return &githttp.BasicAuth{Username: cfg.GitUsername, Password: strings.TrimSpace(string(tok))}, nil
	default: // ssh:// or git@host:path
		auth, err := gitssh.NewPublicKeysFromFile(cfg.GitSSHUser, cfg.GitSSHKeyFile, "")
		if err != nil {
			return nil, fmt.Errorf("ssh key: %w", err)
		}
		cb, err := gitssh.NewKnownHostsCallback(cfg.GitKnownHostsFile)
		if err != nil {
			return nil, fmt.Errorf("known_hosts (required, host keys are always verified): %w", err)
		}
		auth.HostKeyCallback = cb
		return auth, nil
	}
}

// fetch brings the remote branch head into the local store and returns it,
// or ZeroHash if the branch doesn't exist yet.
//
// The fetch is incremental: the server is told which commits are here and
// sends only what was committed since. A depth-limited fetch can't do that:
// without thin packs, which go-git doesn't take, the server sends the whole
// tree of the new head again, every cluster's directory included, on every
// fetch. If the server shares none of the local commits (the branch's history
// was rewritten), the head is downloaded afresh instead (see resnapshot),
// never the rewritten history.
func (g *gitStore) fetch(ctx context.Context) (plumbing.Hash, error) {
	remote, haves, err := g.fetchKnown(ctx)
	if err != nil || remote.IsZero() || haves {
		return remote, err
	}
	return g.resnapshot(ctx)
}

// clusterDir returns the tree of this cluster's directory in commit h,
// ZeroHash if there is none.
func (g *gitStore) clusterDir(h plumbing.Hash) (plumbing.Hash, error) {
	root, err := g.rootTree(h)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	entries, err := g.treeEntries(root)
	return entries[g.cluster].Hash, err
}

// noteForeignChange checks whether head holds this cluster's directory in a
// state pickle didn't push, and if so has the next commit start from
// pickle's own (see baseTree). Two tree reads per commit; files aren't
// compared.
func (g *gitStore) noteForeignChange(head plumbing.Hash) (bool, error) {
	g.restore = plumbing.ZeroHash
	if g.pushed.IsZero() || head.IsZero() {
		return false, nil
	}
	dir, err := g.clusterDir(head)
	if err != nil || dir == g.pushed {
		return false, err
	}
	ref, err := g.repo.Reference(plumbing.NewBranchReferenceName(g.branch), true)
	if err != nil {
		return false, err
	}
	local, err := g.clusterDir(ref.Hash())
	if err != nil || dir == local {
		return false, err // a push that went through, but its answer was lost
	}
	g.restore = g.pushed
	if g.repo.Storer.HasEncodedObject(g.pushed) != nil {
		// Dropped with a rewritten history after a failed push. The local
		// head has the same files plus that push's changes.
		g.restore = local
	}
	return true, nil
}

// baseTree is the root tree the next commit on head edits: head's, with this
// cluster's directory as pickle last pushed it if someone else changed it.
func (g *gitStore) baseTree(head plumbing.Hash) (plumbing.Hash, error) {
	root, err := g.rootTree(head)
	if err != nil || g.restore.IsZero() {
		return root, err
	}
	entries, err := g.treeEntries(root)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	entries[g.cluster] = object.TreeEntry{Name: g.cluster, Mode: filemode.Dir, Hash: g.restore}
	return g.storeTree(entries, false)
}

// fetchKnown fetches the remote head on top of the local commits the server
// also has. haves is false when it shares none of them: nothing was fetched.
func (g *gitStore) fetchKnown(ctx context.Context) (remote plumbing.Hash, haves bool, err error) {
	sess, ar, err := g.uploadSession(ctx)
	if err != nil || ar == nil {
		return plumbing.ZeroHash, false, err
	}
	defer sess.Close()
	refs, err := ar.AllReferences()
	if err != nil {
		return plumbing.ZeroHash, false, err
	}
	ref, err := refs.Reference(plumbing.NewBranchReferenceName(g.branch))
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return plumbing.ZeroHash, false, nil
	}
	if err != nil {
		return plumbing.ZeroHash, false, err
	}
	remote = ref.Hash()
	if g.repo.Storer.HasEncodedObject(remote) == nil {
		return remote, true, g.trackRemote(remote)
	}
	var known []plumbing.Hash
	for _, name := range []plumbing.ReferenceName{plumbing.NewRemoteReferenceName("origin", g.branch), plumbing.NewBranchReferenceName(g.branch)} {
		if r, err := g.repo.Reference(name, true); err == nil && !slices.Contains(known, r.Hash()) && g.repo.Storer.HasEncodedObject(r.Hash()) == nil {
			known = append(known, r.Hash())
		}
	}
	if len(known) == 0 {
		return remote, false, nil
	}
	req := packp.NewUploadPackRequestFromCapabilities(ar.Capabilities)
	req.Wants = []plumbing.Hash{remote}
	req.Haves = known
	if req.Shallows, err = g.repo.Storer.Shallow(); err != nil {
		return plumbing.ZeroHash, false, err
	}
	req.Depth = packp.DepthCommits(1)
	if err := req.Capabilities.Set(capability.Shallow); err != nil {
		return plumbing.ZeroHash, false, err
	}
	if ar.Capabilities.Supports(capability.NoProgress) {
		_ = req.Capabilities.Set(capability.NoProgress)
	}
	resp, err := sess.UploadPack(ctx, req)
	if err != nil {
		return plumbing.ZeroHash, false, err
	}
	defer resp.Close()
	if len(resp.ACKs) == 0 {
		slog.Warn("the remote branch shares no commit with the local clone (was its history rewritten?); downloading its head afresh")
		return remote, false, nil
	}
	err = g.storeFetched(demux(req.Capabilities, resp), remote)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		slog.Warn("the local clone lacks objects the server took for known; downloading the head afresh", "err", err)
		return remote, false, nil
	}
	if err != nil {
		return plumbing.ZeroHash, false, fmt.Errorf("fetch: %w", err)
	}
	shallows := slices.DeleteFunc(req.Shallows, func(h plumbing.Hash) bool { return slices.Contains(resp.Unshallows, h) })
	for _, h := range resp.Shallows {
		if !slices.Contains(shallows, h) {
			shallows = append(shallows, h)
		}
	}
	if err := g.repo.Storer.SetShallow(shallows); err != nil {
		return plumbing.ZeroHash, false, err
	}
	return remote, true, g.trackRemote(remote)
}

// storeFetched keeps, of a fetched pack, only what pickle reads of commit head:
// the commit, its root tree, and whatever of this cluster's directory isn't
// here yet. The rest, other clusters' changes, is dropped. The pack goes
// through a file and packIndex, like the first download: go-git's parser
// would hold what it resolves of another cluster's changes in memory, and
// every pack kept would add its index to pickle's heap.
func (g *gitStore) storeFetched(r io.Reader, head plumbing.Hash) error {
	f, err := os.OpenFile(filepath.Join(g.dir, gitFullDir), os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := io.Copy(f, r); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	idx, err := indexPack(f)
	if err != nil {
		return err
	}
	// keep stores h from the pack unless it is already here.
	keep := func(h plumbing.Hash) error {
		if g.repo.Storer.HasEncodedObject(h) == nil {
			return nil
		}
		t, content, err := idx.object(h)
		if err != nil {
			return err
		}
		_, err = g.storeObject(t, content)
		return err
	}
	var walk func(h plumbing.Hash) error
	walk = func(h plumbing.Hash) error {
		if g.repo.Storer.HasEncodedObject(h) == nil {
			return nil // here already, with everything below it
		}
		t, err := idx.tree(h)
		if err != nil {
			return err
		}
		for _, e := range t.Entries {
			switch {
			case e.Mode == filemode.Dir:
				err = walk(e.Hash)
			case e.Mode.IsFile():
				err = keep(e.Hash)
			}
			if err != nil {
				return err
			}
		}
		return keep(h) // last, so a tree that is here is complete
	}
	_, content, err := idx.object(head)
	if err != nil {
		return err
	}
	c := &object.Commit{}
	obj := &plumbing.MemoryObject{}
	obj.SetType(plumbing.CommitObject)
	obj.Write(content)
	if err := c.Decode(obj); err != nil {
		return err
	}
	if err := keep(c.TreeHash); err != nil {
		return err
	}
	entries, err := g.treeEntries(c.TreeHash)
	if err != nil {
		return err
	}
	if e, ok := entries[g.cluster]; ok && e.Mode == filemode.Dir {
		if err := walk(e.Hash); err != nil {
			return err
		}
	}
	return keep(head)
}

// uploadSession opens a fetch session; nil AdvRefs for an empty remote.
func (g *gitStore) uploadSession(ctx context.Context) (transport.UploadPackSession, *packp.AdvRefs, error) {
	ep, err := transport.NewEndpoint(g.url)
	if err != nil {
		return nil, nil, err
	}
	cl, err := gitclient.NewClient(ep)
	if err != nil {
		return nil, nil, err
	}
	sess, err := cl.NewUploadPackSession(ep, g.auth)
	if err != nil {
		return nil, nil, err
	}
	ar, err := sess.AdvertisedReferencesContext(ctx)
	if err != nil {
		sess.Close()
		if errors.Is(err, transport.ErrEmptyRemoteRepository) {
			return nil, nil, nil
		}
		return nil, nil, err
	}
	return sess, ar, nil
}

// resnapshot replaces the local store with a sparse download of the remote
// head (see downloadSnapshot), keeping the local branch head if it differs,
// so a commit waiting to be pushed can still be rebased.
func (g *gitStore) resnapshot(ctx context.Context) (plumbing.Hash, error) {
	if err := os.RemoveAll(filepath.Join(g.dir, gitCompactDir)); err != nil {
		return plumbing.ZeroHash, err
	}
	st := g.storage(gitCompactDir)
	fail := func(err error) (plumbing.Hash, error) {
		os.RemoveAll(filepath.Join(g.dir, gitCompactDir))
		return plumbing.ZeroHash, err
	}
	if _, err := g.initStore(st); err != nil {
		return fail(err)
	}
	head, err := g.downloadSnapshot(ctx, st, filepath.Join(g.dir, gitFullDir))
	if err != nil {
		return fail(err)
	}
	branch := plumbing.NewBranchReferenceName(g.branch)
	if ref, err := g.repo.Reference(branch, true); err == nil && ref.Hash() != head {
		if err := g.copySparse(g.repo, st, []plumbing.Hash{ref.Hash()}); err != nil {
			return fail(err)
		}
		if err := st.SetReference(plumbing.NewHashReference(branch, ref.Hash())); err != nil {
			return fail(err)
		}
		if err := st.SetShallow([]plumbing.Hash{head, ref.Hash()}); err != nil {
			return fail(err)
		}
	}
	if err := g.swapIn(gitCompactDir); err != nil {
		return plumbing.ZeroHash, err
	}
	g.sinceCompact = 0
	return head, nil
}

// commit builds a commit on top of head (ZeroHash: the first commit) in which
// each path holds its file from disk, or is gone if the file is gone, and points
// the branch at it. Only the trees along the changed paths are rewritten, so the
// cost follows the size of the change, not of the repo; the index and worktree
// are never touched. Returns false if nothing changed.
func (g *gitStore) commit(head plumbing.Hash, paths []string, msg string, allowEmpty bool) (bool, error) {
	was, err := g.rootTree(head)
	if err != nil {
		return false, err
	}
	base, err := g.baseTree(head)
	if err != nil {
		return false, err
	}
	// Many blobs go into one pack: as loose objects each would be a file.
	asPack := len(paths) >= packFrom
	files := map[plumbing.Hash]string{} // blob -> path of one file holding it
	edits := make(map[string]plumbing.Hash, len(paths))
	g.sizes = make(map[string]int64, len(paths))
	for _, p := range paths {
		b, err := os.ReadFile(filepath.Join(g.dir, filepath.FromSlash(p)))
		switch {
		case err == nil && asPack:
			h := plumbing.ComputeHash(plumbing.BlobObject, b)
			if edits[p] = h; g.repo.Storer.HasEncodedObject(h) != nil {
				files[h] = p
			}
		case err == nil:
			if edits[p], err = g.storeObject(plumbing.BlobObject, b); err != nil {
				return false, err
			}
			if st, err := os.Stat(g.loosePath(edits[p])); err == nil {
				g.sizes[p] = st.Size()
			}
		case errors.Is(err, os.ErrNotExist):
			edits[p] = plumbing.ZeroHash
		default:
			return false, err
		}
	}
	if len(files) > 0 {
		if err := g.packFiles(files); err != nil {
			return false, err
		}
	}
	tree, err := g.editTree(base, edits)
	if err != nil {
		return false, err
	}
	if tree == was && !allowEmpty {
		return false, nil
	}
	now := time.Now()
	sig := object.Signature{Name: g.authorName, Email: g.authorEmail, When: now}
	if err := g.writeCommit(tree, head, msg, sig, sig); err != nil {
		return false, err
	}
	return true, nil
}

// packFiles stores the files (blob hash -> path) as one pack, and notes their
// compressed sizes.
func (g *gitStore) packFiles(files map[plumbing.Hash]string) error {
	st, ok := g.repo.Storer.(*filesystem.Storage)
	if !ok {
		return errors.New("not a filesystem store")
	}
	g.packed = true
	return writePack(st, slices.Collect(maps.Keys(files)), func(h plumbing.Hash) (plumbing.ObjectType, []byte, error) {
		b, err := os.ReadFile(filepath.Join(g.dir, filepath.FromSlash(files[h])))
		return plumbing.BlobObject, b, err
	}, func(h plumbing.Hash, size int64) { g.sizes[files[h]] = size })
}

// rootTree returns the tree of commit h, or ZeroHash for ZeroHash.
func (g *gitStore) rootTree(h plumbing.Hash) (plumbing.Hash, error) {
	if h.IsZero() {
		return plumbing.ZeroHash, nil
	}
	c, err := object.GetCommit(g.repo.Storer, h)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return c.TreeHash, nil
}

// treeOf returns the root tree of commit h, or nil for ZeroHash.
func (g *gitStore) treeOf(h plumbing.Hash) (*object.Tree, error) {
	if h.IsZero() {
		return nil, nil
	}
	c, err := object.GetCommit(g.repo.Storer, h)
	if err != nil {
		return nil, err
	}
	return c.Tree()
}

func (g *gitStore) committedFiles() (map[string]plumbing.Hash, error) {
	files := map[string]plumbing.Hash{}
	ref, err := g.repo.Reference(plumbing.NewRemoteReferenceName("origin", g.branch), true)
	if errors.Is(err, plumbing.ErrReferenceNotFound) {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	root, err := g.rootTree(ref.Hash())
	if err != nil {
		return nil, err
	}
	entries, err := g.treeEntries(root)
	if err != nil {
		return nil, err
	}
	var walk func(h plumbing.Hash, dir string) error
	walk = func(h plumbing.Hash, dir string) error {
		t, err := object.GetTree(g.repo.Storer, h)
		if err != nil {
			return err
		}
		for _, e := range t.Entries {
			p := path.Join(dir, e.Name)
			switch {
			case e.Mode == filemode.Dir:
				if err := walk(e.Hash, p); err != nil {
					return err
				}
			case e.Mode.IsFile():
				files[p] = e.Hash
			}
		}
		return nil
	}
	if e, ok := entries[g.cluster]; ok && e.Mode == filemode.Dir {
		if err := walk(e.Hash, g.cluster); err != nil {
			return nil, err
		}
	}
	return files, nil
}

// readPushed returns the file at p as pickle last pushed it, and whether it
// exists there, whatever someone else did to the branch since. Safe to call
// while a flush runs.
func (g *gitStore) readPushed(p string) ([]byte, bool, error) {
	g.readMu.Lock()
	defer g.readMu.Unlock()
	b, ok, err := g.readTracked(p)
	if err != nil && g.reader != nil {
		g.reader = nil // opened before a pack was added
		return g.readTracked(p)
	}
	return b, ok, err
}

// readTracked is readPushed with readMu held.
func (g *gitStore) readTracked(p string) ([]byte, bool, error) {
	if g.reader == nil {
		repo, err := git.Open(g.storage(".git"), osfs.New(g.dir))
		if err != nil {
			return nil, false, err
		}
		g.reader = repo
	}
	if g.pushed.IsZero() {
		return nil, false, nil
	}
	t, err := object.GetTree(g.reader.Storer, g.pushed)
	if err != nil {
		return nil, false, err
	}
	return readTreeFile(t, strings.TrimPrefix(p, g.cluster+"/"))
}

// closeReader frees what readPushed holds; the next call opens it again.
func (g *gitStore) closeReader() {
	g.readMu.Lock()
	g.reader = nil
	g.readMu.Unlock()
}

// readFile returns the file at p in commit h, and whether it exists there.
func (g *gitStore) readFile(h plumbing.Hash, p string) ([]byte, bool, error) {
	t, err := g.treeOf(h)
	if err != nil {
		return nil, false, err
	}
	return readTreeFile(t, p)
}

// readTreeFile returns the file at p in tree t, and whether it exists there.
func readTreeFile(t *object.Tree, p string) ([]byte, bool, error) {
	if t == nil {
		return nil, false, nil
	}
	f, err := t.File(p)
	if errors.Is(err, object.ErrFileNotFound) || errors.Is(err, object.ErrDirectoryNotFound) || errors.Is(err, object.ErrEntryNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	s, err := f.Contents()
	if err != nil {
		return nil, false, err
	}
	return []byte(s), true, nil
}

// storeObject writes an object unless the store already has it.
func (g *gitStore) storeObject(t plumbing.ObjectType, content []byte) (plumbing.Hash, error) {
	h := plumbing.ComputeHash(t, content)
	if g.repo.Storer.HasEncodedObject(h) == nil {
		return h, nil
	}
	obj := g.repo.Storer.NewEncodedObject()
	obj.SetType(t)
	obj.SetSize(int64(len(content)))
	w, err := obj.Writer()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	if _, err := w.Write(content); err != nil {
		w.Close()
		return plumbing.ZeroHash, err
	}
	if err := w.Close(); err != nil {
		return plumbing.ZeroHash, err
	}
	stored, err := g.repo.Storer.SetEncodedObject(obj)
	if err == nil {
		g.written = append(g.written, stored)
		g.loose++
	}
	return stored, err
}

// treeEntries loads the entries of tree h by name (none for ZeroHash).
func (g *gitStore) treeEntries(h plumbing.Hash) (map[string]object.TreeEntry, error) {
	entries := map[string]object.TreeEntry{}
	if h.IsZero() {
		return entries, nil
	}
	t, err := object.GetTree(g.repo.Storer, h)
	if err != nil {
		return nil, err
	}
	for _, e := range t.Entries {
		entries[e.Name] = e
	}
	return entries, nil
}

// storeTree writes a tree in git's entry order. An empty tree is ZeroHash
// (git drops empty directories) unless keepEmpty is set.
func (g *gitStore) storeTree(entries map[string]object.TreeEntry, keepEmpty bool) (plumbing.Hash, error) {
	if len(entries) == 0 && !keepEmpty {
		return plumbing.ZeroHash, nil
	}
	list := make([]object.TreeEntry, 0, len(entries))
	for _, e := range entries {
		list = append(list, e)
	}
	key := func(e object.TreeEntry) string {
		if e.Mode == filemode.Dir {
			return e.Name + "/"
		}
		return e.Name
	}
	sort.Slice(list, func(i, j int) bool { return key(list[i]) < key(list[j]) })
	obj := &plumbing.MemoryObject{}
	if err := (&object.Tree{Entries: list}).Encode(obj); err != nil {
		return plumbing.ZeroHash, err
	}
	r, err := obj.Reader()
	if err != nil {
		return plumbing.ZeroHash, err
	}
	defer r.Close()
	content, err := io.ReadAll(r)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	return g.storeObject(plumbing.TreeObject, content)
}

// editTree returns tree base (ZeroHash: empty) with edits applied: each path,
// relative to base, set to a blob, or removed for ZeroHash. Directories left
// empty are dropped; an empty result is ZeroHash.
func (g *gitStore) editTree(base plumbing.Hash, edits map[string]plumbing.Hash) (plumbing.Hash, error) {
	entries, err := g.treeEntries(base)
	if err != nil {
		return plumbing.ZeroHash, err
	}
	nested := map[string]map[string]plumbing.Hash{}
	for p, blob := range edits {
		name, rest, deeper := strings.Cut(p, "/")
		if deeper {
			if nested[name] == nil {
				nested[name] = map[string]plumbing.Hash{}
			}
			nested[name][rest] = blob
			continue
		}
		if blob.IsZero() {
			if e, ok := entries[name]; ok && e.Mode != filemode.Dir {
				delete(entries, name)
			}
			continue
		}
		entries[name] = object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: blob}
	}
	for name, sub := range nested {
		var subBase plumbing.Hash
		if e, ok := entries[name]; ok && e.Mode == filemode.Dir {
			subBase = e.Hash
		}
		h, err := g.editTree(subBase, sub)
		if err != nil {
			return plumbing.ZeroHash, err
		}
		switch {
		case !h.IsZero():
			entries[name] = object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: h}
		case !subBase.IsZero():
			delete(entries, name)
		}
	}
	return g.storeTree(entries, false)
}

// writeCommit stores a commit (an empty tree for ZeroHash) and points the branch at it.
func (g *gitStore) writeCommit(tree, parent plumbing.Hash, msg string, author, committer object.Signature) error {
	if tree.IsZero() {
		var err error
		if tree, err = g.storeTree(nil, true); err != nil {
			return err
		}
	}
	c := &object.Commit{Author: author, Committer: committer, Message: msg, TreeHash: tree}
	if !parent.IsZero() {
		c.ParentHashes = []plumbing.Hash{parent}
	}
	obj := g.repo.Storer.NewEncodedObject()
	if err := c.Encode(obj); err != nil {
		return err
	}
	h, err := g.repo.Storer.SetEncodedObject(obj)
	if err == nil {
		g.written = append(g.written, h)
		g.loose++
	}
	if err != nil {
		return err
	}
	return g.repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName(g.branch), h))
}

const maxPushAttempts = 8

// push sends the branch head. When another cluster pushed first, the commit is
// rebuilt on the new remote head by rebase and sent again after a short random
// pause, so clusters that collide don't collide again in lockstep. Returns how
// many times the remote had moved.
func (g *gitStore) push(ctx context.Context) (conflicts int, err error) {
	for attempt := 1; ; attempt++ {
		err := g.pushOnce(ctx)
		if err == nil || attempt == maxPushAttempts || ctx.Err() != nil {
			return conflicts, err
		}
		sleepCtx(ctx, pushPause(attempt))
		moved, rerr := g.rebase(ctx)
		if rerr != nil {
			return conflicts, fmt.Errorf("%w (rebase: %w)", err, rerr)
		}
		if !moved {
			return conflicts, err
		}
		conflicts++
		slog.Debug("remote branch moved; pushing again on top of it", "attempt", attempt)
	}
}

// pushPause is a random pause, growing with the attempt, capped at 5s.
func pushPause(attempt int) time.Duration {
	d := min(250*time.Millisecond<<attempt, 5*time.Second)
	return d/2 + rand.N(d/2)
}

// errRemoteMoved: the remote branch is no longer the parent of the local head.
var errRemoteMoved = errors.New("remote branch moved")

// pushOnce sends the local head if the remote branch is still its parent.
// The pack holds only the objects along the paths the commit changed (see
// newObjects). go-git's own push would instead walk the entire tree of the
// remote head, and of every shallow commit, to find what the server already
// has: every object of every cluster on the branch, read and held in memory
// on each push.
func (g *gitStore) pushOnce(ctx context.Context) error {
	refName := plumbing.NewBranchReferenceName(g.branch)
	ref, err := g.repo.Reference(refName, true)
	if err != nil {
		return err
	}
	local, err := object.GetCommit(g.repo.Storer, ref.Hash())
	if err != nil {
		return err
	}
	var parent plumbing.Hash
	if len(local.ParentHashes) > 0 {
		parent = local.ParentHashes[0]
	}
	ep, err := transport.NewEndpoint(g.url)
	if err != nil {
		return err
	}
	cl, err := gitclient.NewClient(ep)
	if err != nil {
		return err
	}
	sess, err := cl.NewReceivePackSession(ep, g.auth)
	if err != nil {
		return err
	}
	defer sess.Close()
	ar, err := sess.AdvertisedReferencesContext(ctx)
	if err != nil {
		return err
	}
	var remote plumbing.Hash
	if refs, err := ar.AllReferences(); err != nil {
		return err
	} else if r, err := refs.Reference(refName); err == nil {
		remote = r.Hash()
	}
	switch {
	case remote == local.Hash:
		return g.confirmPush(local)
	case remote != parent:
		return errRemoteMoved
	}
	hashes, err := g.newObjects(local, parent)
	if err != nil {
		return err
	}
	req := packp.NewReferenceUpdateRequestFromCapabilities(ar.Capabilities)
	req.Commands = []*packp.Command{{Name: refName, Old: remote, New: local.Hash}}
	if len(hashes) >= packFrom && (ep.Protocol == "http" || ep.Protocol == "https") {
		p := filepath.Join(g.dir, gitFullDir)
		defer os.Remove(p)
		if err := g.writePackFile(p, hashes); err != nil {
			return err
		}
		if fi, err := os.Stat(p); err == nil {
			g.sent += fi.Size()
		}
		return g.sendPush(withPackFile(ctx, p), sess, req, local)
	}
	rd, wr := io.Pipe()
	req.Packfile = rd
	done := make(chan error, 1)
	go func() {
		if err := g.sendPack(countWriter{wr, &g.sent}, hashes); err != nil {
			done <- wr.CloseWithError(err)
			return
		}
		done <- wr.Close()
	}()
	err = g.sendPush(ctx, sess, req, local)
	rd.Close()
	if perr := <-done; err == nil {
		err = perr
	}
	return err
}

// sendPush sends req, which moves the branch to c, and records it once the
// server accepted it.
func (g *gitStore) sendPush(ctx context.Context, sess transport.ReceivePackSession, req *packp.ReferenceUpdateRequest, c *object.Commit) error {
	rs, err := sess.ReceivePack(ctx, req)
	if err != nil {
		return err
	}
	if rs != nil {
		if err := rs.Error(); err != nil {
			return err
		}
	}
	return g.confirmPush(c)
}

// writePackFile writes the objects hs as a pack to a new file at p.
func (g *gitStore) writePackFile(p string, hs []plumbing.Hash) error {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	err = g.sendPack(f, hs)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// sendPack writes the objects hs as a pack, one in memory at a time. go-git's
// encoder first loads all of them, uncompressed: a push of a whole cluster
// took several times the memory of everything else pickle does.
func (g *gitStore) sendPack(w io.Writer, hs []plumbing.Hash) error {
	pw := newPackWriter(w)
	if err := pw.header(uint32(len(hs))); err != nil {
		return err
	}
	for _, h := range hs {
		t, content, err := readObject(g.repo, h)
		if err != nil {
			return err
		}
		if err := pw.object(t, content); err != nil {
			return err
		}
	}
	return pw.close()
}

// loosePath is where the store keeps an object that isn't in a pack.
func (g *gitStore) loosePath(h plumbing.Hash) string {
	s := h.String()
	return filepath.Join(g.dir, ".git", "objects", s[:2], s[2:])
}

// takeSent returns the pack bytes sent since the last call.
func (g *gitStore) takeSent() int64 {
	n := g.sent
	g.sent = 0
	return n
}

type countWriter struct {
	w io.Writer
	n *int64
}

func (c countWriter) Write(b []byte) (int, error) {
	n, err := c.w.Write(b)
	*c.n += int64(n)
	return n, err
}

// confirmPush records commit c, now on the remote.
func (g *gitStore) confirmPush(c *object.Commit) error {
	dir, err := g.clusterDir(c.Hash)
	if err != nil {
		return err
	}
	g.readMu.Lock()
	g.pushed = dir
	g.readMu.Unlock()
	return g.trackRemote(c.Hash)
}

// trackRemote records h as the remote branch head.
func (g *gitStore) trackRemote(h plumbing.Hash) error {
	return g.repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewRemoteReferenceName("origin", g.branch), h))
}

// newObjects lists the objects of commit c the server lacks when it has
// commit parent: c, and every tree and blob along the paths where c's tree
// differs from parent's. Unchanged directories are skipped by hash, so the
// cost follows the size of the change, not of the repo.
func (g *gitStore) newObjects(c *object.Commit, parent plumbing.Hash) ([]plumbing.Hash, error) {
	out := []plumbing.Hash{c.Hash}
	seen := map[plumbing.Hash]bool{c.Hash: true}
	base, err := g.rootTree(parent)
	if err != nil {
		return nil, err
	}
	var walk func(h, old plumbing.Hash) error
	walk = func(h, old plumbing.Hash) error {
		if h == old || seen[h] {
			return nil
		}
		seen[h] = true
		out = append(out, h)
		was, err := g.treeEntries(old)
		if err != nil {
			return err
		}
		t, err := object.GetTree(g.repo.Storer, h)
		if err != nil {
			return err
		}
		for _, e := range t.Entries {
			o, existed := was[e.Name]
			if existed && o.Hash == e.Hash {
				continue
			}
			switch {
			case e.Mode == filemode.Dir:
				var sub plumbing.Hash
				if existed && o.Mode == filemode.Dir {
					sub = o.Hash
				}
				if err := walk(e.Hash, sub); err != nil {
					return err
				}
			case e.Mode == filemode.Submodule:
			case !seen[e.Hash]:
				seen[e.Hash] = true
				out = append(out, e.Hash)
			}
		}
		return nil
	}
	if err := walk(c.TreeHash, base); err != nil {
		return nil, err
	}
	return out, nil
}

// rebase fetches the remote head and, if it is no longer the parent of the local
// head, rebuilds the local head on top of it: the remote tree with this cluster's
// directory replaced by the local one. Only this instance writes that directory,
// so nothing of another cluster's is ever lost. Returns false if the remote has
// not moved (the push failed for another reason).
func (g *gitStore) rebase(ctx context.Context) (bool, error) {
	remote, err := g.fetch(ctx)
	if err != nil {
		return false, err
	}
	ref, err := g.repo.Reference(plumbing.NewBranchReferenceName(g.branch), true)
	if err != nil {
		return false, err
	}
	local, err := object.GetCommit(g.repo.Storer, ref.Hash())
	if err != nil {
		return false, err
	}
	var parent plumbing.Hash
	if len(local.ParentHashes) > 0 {
		parent = local.ParentHashes[0]
	}
	if parent == remote || local.Hash == remote {
		return false, nil
	}
	own, err := g.treeEntries(local.TreeHash)
	if err != nil {
		return false, err
	}
	remoteTree, err := g.rootTree(remote)
	if err != nil {
		return false, err
	}
	entries, err := g.treeEntries(remoteTree)
	if err != nil {
		return false, err
	}
	if err := g.checkClaim(own[g.cluster], entries[g.cluster]); err != nil {
		return false, err
	}
	if e, ok := own[g.cluster]; ok {
		entries[g.cluster] = e
	} else {
		delete(entries, g.cluster)
	}
	tree, err := g.storeTree(entries, false)
	if err != nil {
		return false, err
	}
	if tree == remoteTree {
		return true, g.repo.Storer.SetReference(plumbing.NewHashReference(ref.Name(), remote))
	}
	committer := local.Committer
	committer.When = time.Now()
	return true, g.writeCommit(tree, remote, local.Message, local.Author, committer)
}

// checkClaim refuses to replace the remote's directory of this cluster when
// the remote's claim on it (see claim.go) isn't the local one: another
// cluster pushed under the same name meanwhile.
func (g *gitStore) checkClaim(local, remote object.TreeEntry) error {
	remoteClaim, err := g.claimIn(remote)
	if err != nil || remoteClaim == "" {
		return err
	}
	localClaim, err := g.claimIn(local)
	if err != nil {
		return err
	}
	if localClaim != remoteClaim {
		return &claimError{dir: g.cluster, have: remoteClaim, want: localClaim}
	}
	return nil
}

// claimIn returns the UID claimed in the directory tree dir, "" for none.
func (g *gitStore) claimIn(dir object.TreeEntry) (string, error) {
	if dir.Hash.IsZero() || dir.Mode != filemode.Dir {
		return "", nil
	}
	entries, err := g.treeEntries(dir.Hash)
	if err != nil {
		return "", err
	}
	f, ok := entries[clusterIDFile]
	if !ok {
		return "", nil
	}
	b, err := object.GetBlob(g.repo.Storer, f.Hash)
	if err != nil {
		return "", err
	}
	r, err := b.Reader()
	if err != nil {
		return "", err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, 4096))
	if err != nil {
		return "", err
	}
	return parseClaim(data), nil
}

// dropCaches hands back the page cache of the objects stored since the last
// call. See pagecache.go.
func (g *gitStore) dropCaches() {
	files := make([]string, 0, len(g.written))
	for _, h := range g.written {
		files = append(files, g.loosePath(h))
	}
	var trees []string
	if g.packed {
		trees = []string{filepath.Join(g.dir, ".git", "objects", "pack")}
	}
	g.written, g.packed = nil, false
	g.drops.later(files, trees)
}
