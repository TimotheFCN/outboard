package client

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Worktree is a resolved Linux worktree.
type Worktree struct {
	Root   string // canonical absolute path (symlinks resolved)
	RepoID string // root commit, used to seed fresh copies from siblings
	Head   string // current commit, if any
}

// FindWorktree resolves the git top-level containing dir.
func FindWorktree(dir string) (*Worktree, error) {
	out, err := gitOut(dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return nil, fmt.Errorf("%s is not inside a git worktree: %w", dir, err)
	}
	root, err := filepath.EvalSymlinks(strings.TrimSpace(out))
	if err != nil {
		return nil, err
	}
	w := &Worktree{Root: root}
	if head, err := gitOut(root, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		w.Head = strings.TrimSpace(head)
	}
	if roots, err := gitOut(root, "rev-list", "--max-parents=0", "HEAD"); err == nil {
		ids := strings.Fields(roots)
		sort.Strings(ids)
		if len(ids) > 0 {
			w.RepoID = ids[0]
		}
	}
	return w, nil
}

func gitOut(dir string, args ...string) (string, error) {
	c := exec.Command("git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	c.Stderr = &stderr
	out, err := c.Output()
	if err != nil {
		return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

func gitZ(dir string, args ...string) ([]string, error) {
	out, err := gitOut(dir, args...)
	if err != nil {
		return nil, err
	}
	var res []string
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			res = append(res, p)
		}
	}
	return res, nil
}

// Listing is what gets synced.
type Listing struct {
	Files    []string `json:"-"`
	OptIn    []string `json:"opt_in,omitempty"`
	Skipped  []Skip   `json:"skipped,omitempty"`
	CaseDups []string `json:"case_collisions,omitempty"`
}

type Skip struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

// ListFiles returns tracked files plus untracked files git does not ignore
// (so .env and other ignored secrets never sync by default), recursing into
// checked-out submodules, plus explicit opt-ins, minus explicit excludes.
// Only regular files and symlinks that stay inside the worktree are kept.
func ListFiles(root string, rc *RepoConfig) (*Listing, error) {
	l := &Listing{}
	seen := map[string]bool{}
	if err := listRepo(root, "", seen, l); err != nil {
		return nil, err
	}
	if len(rc.Include) > 0 {
		ignored, err := gitZ(root, "ls-files", "-z", "--others", "--ignored", "--exclude-standard")
		if err != nil {
			return nil, err
		}
		inc := compileGlobs(rc.Include)
		for _, p := range ignored {
			if !seen[p] && matchAny(inc, p) {
				seen[p] = true
				l.OptIn = append(l.OptIn, p)
			}
		}
	}
	exc := compileGlobs(rc.Exclude)
	optIn := map[string]bool{}
	for _, p := range l.OptIn {
		optIn[p] = true
	}
	for p := range seen {
		if matchAny(exc, p) {
			continue
		}
		if reason := checkEntry(root, p); reason != "" {
			if reason != "missing" { // deleted-but-tracked files just vanish on the Mac
				l.Skipped = append(l.Skipped, Skip{p, reason})
			}
			delete(optIn, p)
			continue
		}
		l.Files = append(l.Files, p)
	}
	l.OptIn = l.OptIn[:0]
	for p := range optIn {
		l.OptIn = append(l.OptIn, p)
	}
	sort.Strings(l.Files)
	sort.Strings(l.OptIn)
	sort.Slice(l.Skipped, func(i, j int) bool { return l.Skipped[i].Path < l.Skipped[j].Path })
	l.CaseDups = caseCollisions(l.Files)
	return l, nil
}

func listRepo(root, prefix string, seen map[string]bool, l *Listing) error {
	dir := filepath.Join(root, prefix)
	staged, err := gitZ(dir, "ls-files", "-z", "--stage")
	if err != nil {
		return err
	}
	for _, e := range staged {
		// "<mode> <sha> <stage>\t<path>"
		tab := strings.IndexByte(e, '\t')
		if tab < 0 {
			continue
		}
		mode, p := strings.Fields(e[:tab])[0], prefix+e[tab+1:]
		if mode == "160000" {
			if _, err := os.Stat(filepath.Join(root, p, ".git")); err == nil {
				if err := listRepo(root, p+"/", seen, l); err != nil {
					return err
				}
			} else {
				l.Skipped = append(l.Skipped, Skip{p, "submodule not checked out"})
			}
			continue
		}
		seen[p] = true
	}
	others, err := gitZ(dir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return err
	}
	for _, p := range others {
		if strings.HasSuffix(p, "/") {
			l.Skipped = append(l.Skipped, Skip{prefix + p, "nested repository"})
			continue
		}
		seen[prefix+p] = true
	}
	return nil
}

// checkEntry returns "" when the path should be synced.
func checkEntry(root, p string) string {
	full := filepath.Join(root, p)
	st, err := os.Lstat(full)
	if err != nil {
		return "missing"
	}
	switch {
	case st.Mode().IsRegular():
		return ""
	case st.Mode()&os.ModeSymlink != 0:
		target, err := os.Readlink(full)
		if err != nil {
			return "unreadable symlink"
		}
		if filepath.IsAbs(target) {
			return "symlink escapes worktree (absolute)"
		}
		resolved := filepath.Clean(filepath.Join(filepath.Dir(full), target))
		if resolved != root && !strings.HasPrefix(resolved, root+string(filepath.Separator)) {
			return "symlink escapes worktree"
		}
		return ""
	case st.IsDir():
		return "directory"
	default:
		return "special file"
	}
}

// caseCollisions finds paths that would overwrite each other on a
// case-insensitive APFS volume.
func caseCollisions(files []string) []string {
	byLower := map[string][]string{}
	for _, f := range files {
		k := strings.ToLower(f)
		byLower[k] = append(byLower[k], f)
	}
	var out []string
	for _, v := range byLower {
		if len(v) > 1 {
			out = append(out, strings.Join(v, " <-> "))
		}
	}
	sort.Strings(out)
	return out
}

// Globs: "*" and "?" stay within a path segment, "**" crosses them. A
// pattern without "/" matches the basename anywhere (gitignore-like).
func compileGlobs(pats []string) []*regexp.Regexp {
	var out []*regexp.Regexp
	for _, p := range pats {
		anchored := strings.Contains(strings.TrimSuffix(p, "/"), "/")
		p = strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/")
		var b strings.Builder
		if !anchored {
			b.WriteString(`(^|.*/)`)
		} else {
			b.WriteString(`^`)
		}
		for i := 0; i < len(p); i++ {
			switch c := p[i]; c {
			case '*':
				if i+1 < len(p) && p[i+1] == '*' {
					b.WriteString(`.*`)
					i++
					if i+1 < len(p) && p[i+1] == '/' {
						i++
						b.WriteString(`/?`)
					}
				} else {
					b.WriteString(`[^/]*`)
				}
			case '?':
				b.WriteString(`[^/]`)
			default:
				b.WriteString(regexp.QuoteMeta(string(c)))
			}
		}
		b.WriteString(`(/.*)?$`) // a directory pattern covers its contents
		out = append(out, regexp.MustCompile(b.String()))
	}
	return out
}

func matchAny(res []*regexp.Regexp, p string) bool {
	for _, re := range res {
		if re.MatchString(p) {
			return true
		}
	}
	return false
}
