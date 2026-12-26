package mac

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"outboard/internal/proto"
)

// A Copy mirrors one worktree of one client. Files sync into Tree, a git
// worktree at the client's commit, so tools that ask git for a version or a
// diff get real answers. Whatever builds leave in it stays for the next one.
type Copy struct {
	root Root
	Dir  string // copies/<client>/<some id>
	Meta CopyMeta
}

// CopyMeta is .meta.json; the file's mtime is when the copy was last used.
type CopyMeta struct {
	Client string `json:"client"`
	Path   string `json:"path"`
	Tree   string `json:"tree"` // the tree's name in Dir
	Repo   string `json:"repo,omitempty"`
	Whole  bool   `json:"whole,omitempty"`  // the last transfer finished
	Reused bool   `json:"reused,omitempty"` // still has files another worktree left
}

var safeClient = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
var safeCommit = regexp.MustCompile(`^[0-9a-f]{40,64}$`)

// copyOf finds the copy of a client's worktree; nil when it has none yet.
func (r Root) copyOf(from proto.Origin) (*Copy, error) {
	if !safeClient.MatchString(from.Client) || !filepath.IsAbs(from.Path) || filepath.Clean(from.Path) != from.Path || from.Path == "/" {
		return nil, proto.Errorf(proto.Usage, "bad origin %q %q", from.Client, from.Path)
	}
	for _, c := range []string{from.Repo, from.Head} {
		if c != "" && !safeCommit.MatchString(c) {
			return nil, proto.Errorf(proto.Usage, "bad commit %q", c)
		}
	}
	for _, c := range r.Copies() {
		if c.Meta.Client == from.Client && c.Meta.Path == from.Path {
			return c, nil
		}
	}
	return nil, nil
}

// newCopy gives a worktree its copy. Agents make a worktree per task, so there
// is usually a copy whose worktree is gone, or was not used for days: the new
// one takes it over where it is. Builds stay incremental, in Xcode too, which
// starts over when a project's path changes.
func (r Root) newCopy(from proto.Origin, exist func([]string) ([]string, error)) (*Copy, error) {
	var paths, there []string
	for _, c := range r.Copies() {
		if from.Repo != "" && c.Meta.Repo == from.Repo && c.Meta.Client == from.Client {
			paths = append(paths, c.Meta.Path)
		}
	}
	if len(paths) > 0 {
		var err error
		if there, err = exist(paths); err != nil {
			return nil, err
		}
	}

	unlock, err := Lock(r.Path("copies", ".lock"), true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if c, err := r.copyOf(from); c != nil || err != nil { // another command was faster
		return c, err
	}
	busy := r.busyDirs()
	var gone, dormant []*Copy
	for _, c := range r.Copies() {
		switch {
		case c.Meta.Client != from.Client || c.Meta.Repo != from.Repo || !slices.Contains(paths, c.Meta.Path) || !c.Meta.Whole || within(c.Tree(), busy):
		case !slices.Contains(there, c.Meta.Path):
			gone = append(gone, c)
		case time.Since(c.used()) > dormantAge:
			dormant = append(dormant, c)
		}
	}
	for _, c := range append(gone, dormant...) {
		if free, _ := Lock(c.file("lock"), false); free != nil {
			defer free()
			c.Meta.Path, c.Meta.Whole, c.Meta.Reused = from.Path, false, true
			return c, c.saveMeta()
		}
	}
	client := r.Path("copies", from.Client)
	if err := os.MkdirAll(client, 0o700); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(client, "")
	if err != nil {
		return nil, err
	}
	// The tree has the worktree's name: SwiftPM and others name things after it.
	c := &Copy{root: r, Dir: dir, Meta: CopyMeta{Client: from.Client, Path: from.Path, Tree: filepath.Base(from.Path), Repo: from.Repo}}
	return c, c.saveMeta()
}

func (r Root) busyDirs() map[string]bool {
	busy := map[string]bool{}
	for _, j := range r.Jobs() {
		if j.Running {
			busy[j.Dir] = true
		}
	}
	return busy
}

func (r Root) openCopy(dir string) *Copy {
	c := &Copy{root: r, Dir: dir}
	b, _ := os.ReadFile(c.file("meta.json"))
	json.Unmarshal(b, &c.Meta)
	return c
}

// Copies lists every copy, most recently used first.
func (r Root) Copies() []*Copy {
	var out []*Copy
	metas, _ := filepath.Glob(r.Path("copies", "*", "*", ".meta.json"))
	for _, m := range metas {
		out = append(out, r.openCopy(filepath.Dir(m)))
	}
	sortBy(out, func(a, b *Copy) bool { return a.used().After(b.used()) })
	return out
}

func (c *Copy) file(name string) string { return filepath.Join(c.Dir, "."+name) }

func (c *Copy) Tree() string { return filepath.Join(c.Dir, c.Meta.Tree) }

func (c *Copy) used() time.Time {
	if st, err := os.Stat(c.file("meta.json")); err == nil {
		return st.ModTime()
	}
	return time.Time{}
}

func (c *Copy) touch() { os.Chtimes(c.file("meta.json"), time.Now(), time.Now()) }

func (c *Copy) saveMeta() error {
	b, _ := json.Marshal(c.Meta)
	return writeFile(c.file("meta.json"), b)
}

// errMoved: another worktree took the copy over, or it was removed, just before
// sync could lock it.
var errMoved = errors.New("the copy is gone")

// sync brings the copy to the client's state: transfer is called once
// everything is ready to receive, and moves the files and the commit.
func (c *Copy) sync(from proto.Origin, files []string, transfer func(*proto.Ready) error) error {
	for _, f := range files {
		if err := validPath(f); err != nil {
			return err
		}
	}
	unlock, err := Lock(c.file("lock"), true) // two syncs of one worktree take turns
	if errors.Is(err, os.ErrNotExist) {
		return errMoved
	}
	if err != nil {
		return err
	}
	defer unlock()
	path := c.Meta.Path
	if *c = *c.root.openCopy(c.Dir); c.Meta.Path != path {
		return errMoved
	}

	if !Exists(c.Tree()) {
		if c.Meta.Reused = c.seed(); !c.Meta.Reused {
			if err := os.MkdirAll(c.Tree(), 0o755); err != nil {
				return err
			}
		}
	}
	if c.Meta.Repo != from.Repo { // the worktree got its first commit, or another history
		os.RemoveAll(filepath.Join(c.Tree(), ".git"))
	}
	c.Meta.Repo, c.Meta.Whole = from.Repo, false
	if err := c.saveMeta(); err != nil {
		return err
	}
	ready := &proto.Ready{Dir: c.Tree()}
	if from.Head != "" {
		if err := c.ensureGit(); err != nil {
			return err
		}
		if _, err := git(c.common(), "cat-file", "-e", from.Head+"^{commit}"); err != nil {
			ready.Push, ready.Ref = c.common(), "refs/outboard/"+from.Client+"/"+filepath.Base(c.Dir)
		}
	}
	old := c.manifest()
	c.removeGone(old, files)
	// Until the transfer is confirmed, remember both lists: an interrupted
	// one must not leave files that nothing would ever delete.
	if err := c.saveManifest(append(append([]string{}, files...), old...)); err != nil {
		return err
	}
	if err := transfer(ready); err != nil {
		return err
	}
	if from.Head != "" {
		if head, _ := git(c.Tree(), "rev-parse", "HEAD"); head != from.Head || c.Meta.Reused {
			if _, err := git(c.Tree(), "reset", "-q", from.Head); err != nil {
				return err
			}
		}
	}
	if c.Meta.Reused { // keep the other worktree's build products, not what it left among the sources
		if out, err := git(c.Tree(), "ls-files", "-z", "--others", "--exclude-standard"); err == nil {
			c.removeGone(strings.Split(out, "\x00"), files)
		}
	}
	if err := c.saveManifest(files); err != nil {
		return err
	}
	c.Meta.Whole, c.Meta.Reused = true, false
	return c.saveMeta()
}

// validPath rejects anything that could leave the copy or touch git's files.
func validPath(p string) error {
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || strings.EqualFold(seg, ".git") || strings.Contains(seg, "\x00") {
			return proto.Errorf(proto.Usage, "bad path %q", p)
		}
	}
	return nil
}

// The manifest lists what was synced, so files deleted or renamed on the
// client go away here, while whatever the Mac made itself stays.
func (c *Copy) manifest() []string {
	b, _ := os.ReadFile(c.file("manifest"))
	return strings.FieldsFunc(string(b), func(r rune) bool { return r == 0 })
}

func (c *Copy) saveManifest(files []string) error {
	return writeFile(c.file("manifest"), []byte(strings.Join(files, "\x00")))
}

func (c *Copy) removeGone(old, files []string) {
	keep := make(map[string]bool, len(files))
	for _, f := range files {
		keep[f] = true
	}
	tree, err := os.OpenRoot(c.Tree()) // a symlink among the sources must not lead out of the copy
	if err != nil {
		return
	}
	defer tree.Close()
	for _, p := range old {
		if keep[p] || validPath(p) != nil {
			continue
		}
		if st, err := tree.Lstat(p); err != nil || st.IsDir() {
			continue
		}
		tree.Remove(p)
		for d := filepath.Dir(p); d != "."; d = filepath.Dir(d) {
			if tree.Remove(d) != nil {
				break // not empty
			}
		}
	}
}

// seed starts a new copy from the last used one of the same repository, with
// its installed packages and build products: an instant copy-on-write clone,
// so the transfer that follows only sends what differs.
func (c *Copy) seed() bool {
	if c.Meta.Repo == "" {
		return false
	}
	busy := c.root.busyDirs()
	for _, o := range c.root.Copies() {
		if o.Meta.Repo != c.Meta.Repo || !o.Meta.Whole || o.Dir == c.Dir || within(o.Tree(), busy) {
			continue // a build writing into it would leave half-written files in ours
		}
		unlock, err := Lock(o.file("lock"), false)
		if unlock == nil || err != nil {
			continue
		}
		err = clone(o.Tree(), c.Tree())
		if err == nil {
			err = os.RemoveAll(filepath.Join(c.Tree(), ".git"))
		}
		if err == nil {
			err = c.ensureGit()
		}
		if err == nil {
			b, _ := os.ReadFile(filepath.Join(o.gitDir(), "index")) // git's cache of file states
			os.WriteFile(filepath.Join(c.gitDir(), "index"), b, 0o600)
			err = c.saveManifest(o.manifest())
		}
		unlock()
		if err == nil {
			return true
		}
		os.RemoveAll(c.Tree())
	}
	return false
}

func within(tree string, dirs map[string]bool) bool {
	for d := range dirs {
		if d == tree || strings.HasPrefix(d, tree+"/") {
			return true
		}
	}
	return false
}

func (c *Copy) common() string { return c.root.Path("git", c.Meta.Repo+".git") }

func (c *Copy) gitDir() string {
	b, _ := os.ReadFile(filepath.Join(c.Tree(), ".git"))
	return strings.TrimSpace(strings.TrimPrefix(string(b), "gitdir:"))
}

// ensureGit makes Tree a linked worktree of the repository's shared history.
func (c *Copy) ensureGit() error {
	if d := c.gitDir(); d != "" && Exists(d) {
		return nil
	}
	common := c.common()
	unlock, err := Lock(common+".lock", true)
	if err != nil {
		return err
	}
	defer unlock()
	if !Exists(filepath.Join(common, "HEAD")) {
		if _, err := git(c.root.Dir, "init", "-q", "--bare", common); err != nil {
			return err
		}
		for _, kv := range [][2]string{
			{"receive.shallowUpdate", "true"}, // clients may have shallow clones
			{"core.trustctime", "false"},      // clones and rsync change ctimes,
			{"core.checkStat", "minimal"},     // inodes and devices, not contents
		} {
			if _, err := git(common, "config", kv[0], kv[1]); err != nil {
				return err
			}
		}
	}
	// `worktree add` wants a commit and an empty directory: give it both, then
	// move the link it made into the tree.
	tree, err := git(common, "mktree")
	if err != nil {
		return err
	}
	start, err := git(common, "commit-tree", tree, "-m", "outboard")
	if err != nil {
		return err
	}
	tmp := filepath.Join(c.Dir, filepath.Base(c.Dir))
	defer os.RemoveAll(tmp)
	if _, err := git(common, "worktree", "add", "-q", "-f", "--no-checkout", "--detach", tmp, start); err != nil {
		return err
	}
	if err := os.Rename(filepath.Join(tmp, ".git"), filepath.Join(c.Tree(), ".git")); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(c.gitDir(), "gitdir"), []byte(filepath.Join(c.Tree(), ".git")+"\n"), 0o600)
}

// git runs git in dir, away from the Mac account's own configuration.
func git(dir string, args ...string) (string, error) {
	c := exec.Command(Bin("git"), args...)
	c.Dir = dir
	c.Env = []string{
		"HOME=" + Home(), "PATH=/usr/bin:/bin", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_AUTHOR_NAME=outboard", "GIT_AUTHOR_EMAIL=outboard@localhost", "GIT_AUTHOR_DATE=1700000000 +0000",
		"GIT_COMMITTER_NAME=outboard", "GIT_COMMITTER_EMAIL=outboard@localhost", "GIT_COMMITTER_DATE=1700000000 +0000",
	}
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// remove deletes the copy unless something uses it.
func (c *Copy) remove() error {
	unlock, err := Lock(c.file("lock"), false)
	if err != nil {
		return err
	}
	if unlock == nil {
		return errors.New("in use")
	}
	defer unlock()
	if err := os.Remove(c.file("meta.json")); err != nil { // first, so that nobody finds half a copy
		return err
	}
	return os.RemoveAll(c.Dir)
}
