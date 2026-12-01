// Package pull applies Mac-generated source changes to a Linux worktree.
//
// Every changed file arrives with its full base and new contents, so the
// merge is a true three-way merge against the snapshot taken at sync time:
//
//	ours   = the Linux file now (it may have moved on since the sync)
//	base   = the file as synced
//	theirs = the file as the Mac job left it
//
// Nothing is written unless every file merges cleanly.
package pull

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"outboard/internal/mac"
)

type Conflict struct {
	Path   string `json:"path"`
	Reason string `json:"reason"`
}

type Change struct {
	Path   string `json:"path"`
	Action string `json:"action"` // create, update, merge, delete, noop
}

type Result struct {
	Applied   bool       `json:"applied"`
	Changes   []Change   `json:"changes"`
	Conflicts []Conflict `json:"conflicts"`
}

type plan struct {
	path    string
	action  string
	content []byte
	mode    string
}

// Apply merges b into root. With dryRun it only reports.
func Apply(root string, b *mac.PatchBundle, dryRun bool) (*Result, error) {
	res := &Result{Changes: []Change{}, Conflicts: []Conflict{}}
	var plans []plan
	for _, f := range b.Files {
		if err := mac.ValidatePath(f.Path); err != nil {
			return nil, err
		}
		p, conflict, err := planFile(root, f)
		if err != nil {
			return nil, err
		}
		if conflict != "" {
			res.Conflicts = append(res.Conflicts, Conflict{f.Path, conflict})
			continue
		}
		plans = append(plans, p)
		res.Changes = append(res.Changes, Change{f.Path, p.action})
	}
	sort.Slice(res.Changes, func(i, j int) bool { return res.Changes[i].Path < res.Changes[j].Path })
	if len(res.Conflicts) > 0 || dryRun {
		return res, nil
	}
	for _, p := range plans {
		if err := write(root, p); err != nil {
			return res, fmt.Errorf("%s: %w (earlier files were already written)", p.path, err)
		}
	}
	res.Applied = true
	return res, nil
}

// current reads the Linux side of a path: content, git-style mode, exists.
func current(full string) ([]byte, string, bool, error) {
	st, err := os.Lstat(full)
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", false, nil
	}
	if err != nil {
		return nil, "", false, err
	}
	if st.Mode()&os.ModeSymlink != 0 {
		t, err := os.Readlink(full)
		return []byte(t), "120000", true, err
	}
	if !st.Mode().IsRegular() {
		return nil, "", true, fmt.Errorf("not a regular file")
	}
	b, err := os.ReadFile(full)
	mode := "100644"
	if st.Mode()&0o111 != 0 {
		mode = "100755"
	}
	return b, mode, true, err
}

func planFile(root string, f mac.PatchFile) (plan, string, error) {
	full := filepath.Join(root, f.Path)
	ours, oursMode, exists, err := current(full)
	if err != nil {
		return plan{}, "unreadable: " + err.Error(), nil
	}
	p := plan{path: f.Path, mode: f.NewMode}
	same := func(content []byte, mode string) bool {
		return exists && bytes.Equal(ours, content) && oursMode == mode
	}
	switch f.Status {
	case "A":
		switch {
		case !exists:
			p.action, p.content = "create", f.New
		case same(f.New, f.NewMode):
			p.action = "noop"
		default:
			return p, "added on the Mac but a different file exists on Linux", nil
		}
	case "D":
		switch {
		case !exists:
			p.action = "noop"
		case same(f.Base, f.BaseMode):
			p.action = "delete"
		default:
			return p, "deleted on the Mac but changed on Linux since sync", nil
		}
	default: // M, T
		switch {
		case !exists:
			return p, "changed on the Mac but deleted on Linux since sync", nil
		case same(f.New, f.NewMode):
			p.action = "noop"
		case same(f.Base, f.BaseMode):
			p.action, p.content = "update", f.New
		case f.BaseMode == "120000" || f.NewMode == "120000" || oursMode == "120000" || isBinary(ours) || isBinary(f.Base) || isBinary(f.New):
			return p, "changed on both sides (binary or symlink, cannot merge)", nil
		default:
			merged, clean, err := mergeFile(ours, f.Base, f.New)
			if err != nil {
				return p, "", err
			}
			if !clean {
				return p, "changed on both sides with overlapping edits", nil
			}
			p.action, p.content = "merge", merged
			if oursMode != f.BaseMode {
				p.mode = oursMode // Linux changed the mode; Mac did not
			}
		}
	}
	return p, "", nil
}

func isBinary(b []byte) bool {
	n := len(b)
	if n > 8000 {
		n = 8000
	}
	return bytes.IndexByte(b[:n], 0) >= 0
}

// mergeFile runs `git merge-file`, which exits with the number of
// conflicts. No repository is needed.
func mergeFile(ours, base, theirs []byte) ([]byte, bool, error) {
	dir, err := os.MkdirTemp("", "outboard-merge-")
	if err != nil {
		return nil, false, err
	}
	defer os.RemoveAll(dir)
	names := []string{"ours", "base", "theirs"}
	for i, c := range [][]byte{ours, base, theirs} {
		if err := os.WriteFile(filepath.Join(dir, names[i]), c, 0o600); err != nil {
			return nil, false, err
		}
	}
	cmd := exec.Command("git", "merge-file", "-p", "--quiet",
		filepath.Join(dir, "ours"), filepath.Join(dir, "base"), filepath.Join(dir, "theirs"))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return out, true, nil
	case errors.As(err, &ee) && ee.ExitCode() > 0 && ee.ExitCode() < 128:
		return nil, false, nil
	default:
		return nil, false, fmt.Errorf("git merge-file: %v: %s", err, strings.TrimSpace(stderr.String()))
	}
}

func write(root string, p plan) error {
	full := filepath.Join(root, p.path)
	switch p.action {
	case "noop":
		return nil
	case "delete":
		return os.Remove(full)
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	tmp := full + ".outboard-tmp"
	os.Remove(tmp)
	if p.mode == "120000" {
		if err := os.Symlink(string(p.content), tmp); err != nil {
			return err
		}
	} else {
		perm := os.FileMode(0o644)
		if p.mode == "100755" {
			perm = 0o755
		}
		if err := os.WriteFile(tmp, p.content, perm); err != nil {
			return err
		}
		os.Chmod(tmp, perm)
	}
	return os.Rename(tmp, full)
}
