package mac

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"

	"outboard/internal/proto"
)

// Default excludes for *untracked* files when computing patches. Tracked
// files are always diffed regardless; these only keep build outputs from
// being hashed or proposed as new sources.
const snapExcludes = `DerivedData/
.build/
build/
node_modules/
target/
.expo/
.DS_Store
*.xcresult/
`

// PatchFile carries full base and new contents so the client can run a real
// three-way merge without needing the base blobs in its own object store.
type PatchFile struct {
	Path     string `json:"path"`
	Status   string `json:"status"` // A, M, D, T (type change)
	BaseMode string `json:"base_mode,omitempty"`
	NewMode  string `json:"new_mode,omitempty"`
	Base     []byte `json:"base,omitempty"`
	New      []byte `json:"new,omitempty"`
}

type PatchBundle struct {
	Workspace string      `json:"workspace"`
	From      string      `json:"from"`
	BaseTree  string      `json:"base_tree"`
	NewTree   string      `json:"new_tree"`
	Files     []PatchFile `json:"files"`
	Diff      string      `json:"diff,omitempty"` // unified, for review; omitted when huge
}

const (
	maxPatchFiles = 2000
	maxPatchBytes = 64 << 20
	maxDiffBytes  = 1 << 20
)

// Patch diffs `from` (the directory where the build actually ran: the copy
// itself or an xcslot slot) against the synced base snapshot.
func (w *Workspace) Patch(ctx context.Context, from string) (*PatchBundle, error) {
	meta, err := w.ReadMeta()
	if err != nil || meta.BaseTree == "" {
		return nil, proto.Errorf(proto.ErrNotFound, "workspace %s has no base snapshot; sync first", w.Key)
	}
	if from == "" {
		from = w.Src()
	}
	if !filepath.IsAbs(from) {
		from = filepath.Join(w.Src(), from)
	}
	if st, err := os.Stat(from); err != nil || !st.IsDir() {
		return nil, proto.Errorf(proto.ErrNotFound, "patch source %s is not a directory", from)
	}
	if w.GitDir() == "" {
		return nil, proto.Errorf(proto.ErrNotFound, "workspace %s is not a git worktree; sync again", w.Key)
	}

	idx, err := os.CreateTemp(w.Dir, "patch-index-")
	if err != nil {
		return nil, err
	}
	idx.Close()
	defer os.Remove(idx.Name())
	env := []string{"GIT_INDEX_FILE=" + idx.Name()}
	if from == w.Src() {
		// Reuse the stat cache: only files touched since sync get hashed.
		if err := copyFile(filepath.Join(w.GitDir(), "index"), idx.Name()); err != nil {
			return nil, err
		}
	} else if _, err := w.git(ctx, from, env, nil, "read-tree", meta.BaseTree); err != nil {
		return nil, err
	}
	if _, err := w.git(ctx, from, env, nil, "add", "-A"); err != nil {
		return nil, err
	}
	out, err := w.git(ctx, from, env, nil, "write-tree")
	if err != nil {
		return nil, err
	}
	newTree := strings.TrimSpace(string(out))
	b := &PatchBundle{Workspace: w.Key, From: from, BaseTree: meta.BaseTree, NewTree: newTree}
	if newTree == meta.BaseTree {
		return b, nil
	}

	raw, err := w.git(ctx, from, nil, nil, "diff-tree", "-r", "-z", "--raw", "--no-renames", meta.BaseTree, newTree)
	if err != nil {
		return nil, err
	}
	total := 0
	for _, e := range parseRaw(raw) {
		if len(b.Files) >= maxPatchFiles {
			return nil, proto.Errorf(proto.ErrBadRequest, "patch touches more than %d files; is a build output missing from .gitignore?", maxPatchFiles)
		}
		f := PatchFile{Path: e.path, Status: e.status}
		if e.status != "A" {
			f.BaseMode = e.srcMode
			if f.Base, err = w.git(ctx, from, nil, nil, "cat-file", "blob", e.srcSHA); err != nil {
				return nil, err
			}
		}
		if e.status != "D" {
			f.NewMode = e.dstMode
			if f.New, err = w.git(ctx, from, nil, nil, "cat-file", "blob", e.dstSHA); err != nil {
				return nil, err
			}
		}
		total += len(f.Base) + len(f.New)
		if total > maxPatchBytes {
			return nil, proto.Errorf(proto.ErrBadRequest, "patch exceeds %d MiB; fetch build outputs with `outboard pull <path>` instead", maxPatchBytes>>20)
		}
		b.Files = append(b.Files, f)
	}
	if d, err := w.git(ctx, from, nil, nil, "diff-tree", "-p", "--binary", "--no-renames", meta.BaseTree, newTree); err == nil && len(d) <= maxDiffBytes {
		b.Diff = string(d)
	}
	return b, nil
}

type rawEntry struct {
	srcMode, dstMode, srcSHA, dstSHA, status, path string
}

// parseRaw parses `git diff-tree -r -z --raw` output:
// ":100644 100644 <sha> <sha> M\0path\0"
func parseRaw(b []byte) []rawEntry {
	var out []rawEntry
	parts := bytes.Split(b, []byte{0})
	for i := 0; i+1 < len(parts); i += 2 {
		hdr := strings.Fields(strings.TrimPrefix(string(parts[i]), ":"))
		if len(hdr) < 5 {
			continue
		}
		out = append(out, rawEntry{hdr[0], hdr[1], hdr[2], hdr[3], hdr[4][:1], string(parts[i+1])})
	}
	return out
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_WRONLY|os.O_TRUNC|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
