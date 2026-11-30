package mac

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"outboard/internal/locks"
	"outboard/internal/proto"
)

var clientIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// WorkspaceKey derives the stable key of a (client, canonical worktree path).
func WorkspaceKey(clientID, path string) string {
	h := sha256.Sum256([]byte(clientID + "\x00" + path))
	return hex.EncodeToString(h[:8])
}

type Workspace struct {
	Root     Root
	ClientID string
	Key      string
	Dir      string // ws/<client>/<key>
}

func (r Root) Workspace(ref proto.WorkspaceRef) (*Workspace, error) {
	if !clientIDRe.MatchString(ref.ClientID) {
		return nil, proto.Errorf(proto.ErrBadRequest, "invalid client id %q", ref.ClientID)
	}
	if !filepath.IsAbs(ref.Path) {
		return nil, proto.Errorf(proto.ErrBadRequest, "worktree path must be absolute, got %q", ref.Path)
	}
	key := WorkspaceKey(ref.ClientID, ref.Path)
	return &Workspace{Root: r, ClientID: ref.ClientID, Key: key, Dir: r.Path("ws", ref.ClientID, key)}, nil
}

// WorkspaceByKey finds a workspace from its key alone.
func (r Root) WorkspaceByKey(key string) (*Workspace, error) {
	matches, _ := filepath.Glob(r.Path("ws", "*", key))
	if len(matches) != 1 || !regexp.MustCompile(`^[0-9a-f]{16}$`).MatchString(key) {
		return nil, proto.Errorf(proto.ErrNotFound, "no workspace %q", key)
	}
	return &Workspace{Root: r, ClientID: filepath.Base(filepath.Dir(matches[0])), Key: key, Dir: matches[0]}, nil
}

func (w *Workspace) Src() string { return filepath.Join(w.Dir, "src") }

// GitDir is the copy's private git dir (its index and HEAD). The copy is a
// linked worktree of a per-repository common repo, so tools that find the
// repository through git's common dir (xcslot shares warm slots per
// repository) see every copy of a repo, from any Linux client, as one repo.
func (w *Workspace) GitDir() string {
	b, err := os.ReadFile(filepath.Join(w.Src(), ".git"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(b)), "gitdir:"))
}

// RepoKey names the common repo: the root commit, or the workspace key for
// repositories without commits.
func RepoKey(repoID, wsKey string) string {
	if repoID != "" {
		return repoID
	}
	return "ws-" + wsKey
}

func (r Root) commonDir(repoKey string) string { return r.Path("repos", repoKey+".git") }
func (w *Workspace) metaPath() string          { return filepath.Join(w.Dir, "meta.json") }

func (w *Workspace) Lock() locks.Workspace {
	return locks.Workspace{Dir: w.Dir, Boot: BootSession(), Live: w.Root.jobAlive}
}

// Meta is the human/agent-readable description of a workspace.
type Meta struct {
	Key        string    `json:"key"`
	ClientID   string    `json:"client_id"`
	Path       string    `json:"path"`
	RepoID     string    `json:"repo_id,omitempty"`
	BaseTree   string    `json:"base_tree,omitempty"`
	LastUsed   time.Time `json:"last_used"`
	LastSync   time.Time `json:"last_sync"`
	Incomplete bool      `json:"incomplete,omitempty"` // last sync was interrupted
	SeededFrom string    `json:"seeded_from,omitempty"`
}

func (w *Workspace) ReadMeta() (*Meta, error) {
	b, err := os.ReadFile(w.metaPath())
	if err != nil {
		return nil, err
	}
	var m Meta
	return &m, json.Unmarshal(b, &m)
}

func (w *Workspace) WriteMeta(m *Meta) error {
	b, _ := json.MarshalIndent(m, "", "  ")
	return atomicWrite(w.metaPath(), b, 0o600)
}

// Touch bumps last-used (prune evicts by age; the Mac cannot see deleted
// Linux worktrees).
func (w *Workspace) Touch() {
	if m, err := w.ReadMeta(); err == nil {
		m.LastUsed = time.Now().UTC()
		w.WriteMeta(m)
	}
}

func atomicWrite(path string, b []byte, mode os.FileMode) error {
	tmp := fmt.Sprintf("%s.tmp%d", path, os.Getpid())
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ValidatePath rejects anything that could escape the copy or touch git
// metadata. Paths come from the client's git listing.
func ValidatePath(p string) error {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\x00") {
		return fmt.Errorf("bad path %q", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == ".git" {
			return fmt.Errorf("bad path %q", p)
		}
	}
	return nil
}

func (w *Workspace) readManifest() (map[string]bool, error) {
	f, err := os.Open(filepath.Join(w.Dir, "manifest"))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]bool{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	m := map[string]bool{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	sc.Split(splitNUL)
	for sc.Scan() {
		m[sc.Text()] = true
	}
	return m, sc.Err()
}

func (w *Workspace) writeManifest(files []string) error {
	return atomicWrite(filepath.Join(w.Dir, "manifest"), []byte(strings.Join(files, "\x00")), 0o600)
}

func splitNUL(data []byte, atEOF bool) (int, []byte, error) {
	if i := bytes.IndexByte(data, 0); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// applyDeletions removes files that were synced before but are no longer in
// the client's listing (tracked deletions, renames). Files the Mac created
// itself (build outputs) are never in a manifest and are left alone.
func (w *Workspace) applyDeletions(old map[string]bool, files []string) ([]string, error) {
	keep := make(map[string]bool, len(files))
	for _, f := range files {
		keep[f] = true
	}
	var removed []string
	for p := range old {
		if keep[p] || ValidatePath(p) != nil {
			continue
		}
		full := filepath.Join(w.Src(), p)
		if err := os.Remove(full); err != nil && !errors.Is(err, os.ErrNotExist) {
			// A directory now stands where a file was (e.g. path became a
			// submodule); leave it for rsync to sort out.
			continue
		}
		removed = append(removed, p)
		for d := filepath.Dir(full); d != w.Src() && strings.HasPrefix(d, w.Src()); d = filepath.Dir(d) {
			if os.Remove(d) != nil {
				break // not empty
			}
		}
	}
	sort.Strings(removed)
	return removed, nil
}

// seed fills a fresh copy from the most recently used idle copy of the same
// repository using APFS copy-on-write clones (and its index, so git's stat
// cache stays warm). The rsync that follows only transfers the delta.
func (w *Workspace) seed(repoID string) string {
	if repoID == "" {
		return ""
	}
	metas, _ := filepath.Glob(w.Root.Path("ws", "*", "*", "meta.json"))
	var best *Meta
	var bestDir string
	for _, mp := range metas {
		dir := filepath.Dir(mp)
		if dir == w.Dir {
			continue
		}
		b, err := os.ReadFile(mp)
		if err != nil {
			continue
		}
		var m Meta
		if json.Unmarshal(b, &m) != nil || m.RepoID != repoID || m.Incomplete || m.BaseTree == "" {
			continue
		}
		other := Workspace{Root: w.Root, Dir: dir}
		if h, err := other.Lock().Current(); err != nil || h != nil {
			continue // never clone a copy something is writing to
		}
		if best == nil || m.LastUsed.After(best.LastUsed) {
			best, bestDir = &m, dir
		}
	}
	if best == nil {
		return ""
	}
	other := Workspace{Root: w.Root, Dir: bestDir}
	entries, err := os.ReadDir(other.Src())
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if e.Name() == ".git" {
			continue
		}
		// -c: clonefile(2) on APFS; -p keeps mtimes so the copied index
		// still matches.
		if err := exec.Command("/bin/cp", "-c", "-R", "-p", filepath.Join(other.Src(), e.Name()), w.Src()+"/").Run(); err != nil {
			return ""
		}
	}
	copyFile(filepath.Join(other.Dir, "manifest"), filepath.Join(w.Dir, "manifest"))
	if gd, ogd := w.GitDir(), other.GitDir(); gd != "" && ogd != "" {
		copyFile(filepath.Join(ogd, "index"), filepath.Join(gd, "index"))
	}
	return best.Key
}

// snapshotDates pins commit dates for snapshot commits (see snapshot).
var snapshotDates = []string{"GIT_AUTHOR_DATE=1700000000 +0000", "GIT_COMMITTER_DATE=1700000000 +0000"}

func gitEnv(extra ...string) []string {
	return append([]string{
		"HOME=" + os.Getenv("HOME"),
		"PATH=/usr/bin:/bin",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_LITERAL_PATHSPECS=1",
		"GIT_AUTHOR_NAME=outboard", "GIT_AUTHOR_EMAIL=outboard@localhost",
		"GIT_COMMITTER_NAME=outboard", "GIT_COMMITTER_EMAIL=outboard@localhost",
	}, extra...)
}

func runGit(ctx context.Context, env []string, stdin []byte, args ...string) ([]byte, error) {
	c := exec.CommandContext(ctx, findBin("git"), args...)
	c.Env = env
	if stdin != nil {
		c.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return out, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// git runs git for this copy with workTree as the work tree (the copy itself,
// or a directory a build ran in), with user/system config disabled so the
// Mac account's settings never leak in.
func (w *Workspace) git(ctx context.Context, workTree string, env []string, stdin []byte, args ...string) ([]byte, error) {
	return runGit(ctx, gitEnv(env...), stdin, append([]string{"--git-dir=" + w.GitDir(), "--work-tree=" + workTree}, args...)...)
}

// ensureWorktree makes src a linked worktree of the repository's common
// repo, creating both if needed. src must not exist yet or be a worktree.
func (w *Workspace) ensureWorktree(ctx context.Context, repoKey string) error {
	if w.GitDir() != "" {
		return nil
	}
	common := w.Root.commonDir(repoKey)
	if err := os.MkdirAll(filepath.Dir(common), 0o700); err != nil {
		return err
	}
	unlock, err := flockPath(common + ".lock")
	if err != nil {
		return err
	}
	defer unlock()
	g := func(args ...string) ([]byte, error) {
		return runGit(ctx, gitEnv(), nil, append([]string{"--git-dir=" + common}, args...)...)
	}
	if _, err := os.Stat(filepath.Join(common, "HEAD")); err != nil {
		if _, err := runGit(ctx, gitEnv(), nil, "init", "--quiet", "--bare", common); err != nil {
			return err
		}
		for _, kv := range [][2]string{
			{"core.trustctime", "false"}, // rsync rewrites ctimes
			{"core.checkStat", "minimal"},
			{"core.autocrlf", "false"},
			{"core.fsmonitor", "false"},
			{"core.untrackedCache", "false"},
			{"gc.auto", "0"}, // prune decides when to gc
		} {
			if _, err := g("config", kv[0], kv[1]); err != nil {
				return err
			}
		}
		os.MkdirAll(filepath.Join(common, "info"), 0o700)
		if err := os.WriteFile(filepath.Join(common, "info", "exclude"), []byte(snapExcludes), 0o600); err != nil {
			return err
		}
	}
	// Worktrees need a commit to start from; an empty root commit does.
	tree, err := g("mktree")
	if err != nil {
		return err
	}
	anchor, err := g("commit-tree", strings.TrimSpace(string(tree)), "-m", "outboard anchor")
	if err != nil {
		return err
	}
	_, err = g("worktree", "add", "--quiet", "--no-checkout", "--detach", w.Src(), strings.TrimSpace(string(anchor)))
	return err
}

func flockPath(p string) (func(), error) {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		f.Close()
		return nil, err
	}
	return func() { syscall.Flock(int(f.Fd()), syscall.LOCK_UN); f.Close() }, nil
}

// Snapshot records the synced state as the copy's HEAD commit: the base for
// later patches, and the commit xcslot mirrors into its slot. Opt-in ignored
// files (secrets) are synced but never snapshotted, so they can never travel
// back in a patch. The worktree index is git's stat cache, so this stays
// incremental.
func (w *Workspace) Snapshot(ctx context.Context, files, optIn, removed []string, linuxHead string) (string, error) {
	skip := map[string]bool{}
	for _, p := range optIn {
		skip[p] = true
	}
	var add bytes.Buffer
	for _, f := range files {
		if !skip[f] {
			add.WriteString(f)
			add.WriteByte(0)
		}
	}
	// Opt-ins may have been snapshotted under an older config; drop them too.
	var rm bytes.Buffer
	for _, f := range append(append([]string{}, removed...), optIn...) {
		rm.WriteString(f)
		rm.WriteByte(0)
	}
	if rm.Len() > 0 {
		if _, err := w.git(ctx, w.Src(), nil, rm.Bytes(), "rm", "--cached", "--quiet", "--ignore-unmatch",
			"-r", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return "", err
		}
	}
	if add.Len() > 0 {
		// -f: tracked files may match .gitignore; the client already
		// filtered the listing with git's own rules.
		if _, err := w.git(ctx, w.Src(), nil, add.Bytes(), "add", "-f", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return "", err
		}
	}
	out, err := w.git(ctx, w.Src(), nil, nil, "write-tree")
	if err != nil {
		return "", err
	}
	tree := strings.TrimSpace(string(out))
	msg := "outboard snapshot"
	if linuxHead != "" {
		msg += "\n\nlinux-head: " + linuxHead
	}
	// Fixed dates make the snapshot a pure function of tree and Linux HEAD,
	// so a sync that changes nothing leaves HEAD (and its mtime) alone.
	// Build scripts that watch .git/HEAD (vergen) would otherwise re-run
	// on every sync: about 5 s per build on a GPUI app (docs/phase0.md).
	commit, err := w.git(ctx, w.Src(), snapshotDates, nil, "commit-tree", tree, "-m", msg)
	if err != nil {
		return "", err
	}
	c := strings.TrimSpace(string(commit))
	if cur, err := w.git(ctx, w.Src(), nil, nil, "rev-parse", "--verify", "-q", "HEAD"); err == nil && strings.TrimSpace(string(cur)) == c {
		return tree, nil
	}
	// HEAD is per worktree; it also keeps the snapshot safe from gc.
	if _, err := w.git(ctx, w.Src(), nil, nil, "update-ref", "--no-deref", "HEAD", c); err != nil {
		return "", err
	}
	return tree, nil
}
