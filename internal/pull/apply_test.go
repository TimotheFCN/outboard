package pull

import (
	"os"
	"path/filepath"
	"testing"

	"outboard/internal/mac"
)

func setup(t *testing.T, files map[string]string) string {
	root := t.TempDir()
	for p, c := range files {
		full := filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(c), 0o644)
	}
	return root
}

func read(t *testing.T, root, p string) string {
	b, err := os.ReadFile(filepath.Join(root, p))
	if err != nil {
		return "<missing>"
	}
	return string(b)
}

func TestCleanThreeWayMerge(t *testing.T) {
	root := setup(t, map[string]string{"a.swift": "LINUX\n2\n3\n4\n5\n", "old.swift": "x\n"})
	b := &mac.PatchBundle{Files: []mac.PatchFile{
		{Path: "a.swift", Status: "M", BaseMode: "100644", NewMode: "100644", Base: []byte("1\n2\n3\n4\n5\n"), New: []byte("1\n2\n3\n4\nMAC\n")},
		{Path: "Gen/new.swift", Status: "A", NewMode: "100644", New: []byte("gen\n")},
		{Path: "old.swift", Status: "D", BaseMode: "100644", Base: []byte("x\n")},
	}}
	res, err := Apply(root, b, false)
	if err != nil || !res.Applied {
		t.Fatalf("apply: %v %+v", err, res)
	}
	if got := read(t, root, "a.swift"); got != "LINUX\n2\n3\n4\nMAC\n" {
		t.Errorf("merged = %q", got)
	}
	if read(t, root, "Gen/new.swift") != "gen\n" || read(t, root, "old.swift") != "<missing>" {
		t.Error("create/delete not applied")
	}
}

func TestConflictWritesNothing(t *testing.T) {
	root := setup(t, map[string]string{"a.txt": "linux\n", "b.txt": "base\n"})
	b := &mac.PatchBundle{Files: []mac.PatchFile{
		{Path: "b.txt", Status: "M", BaseMode: "100644", NewMode: "100644", Base: []byte("base\n"), New: []byte("mac\n")},
		{Path: "a.txt", Status: "M", BaseMode: "100644", NewMode: "100644", Base: []byte("base\n"), New: []byte("mac\n")},
	}}
	res, err := Apply(root, b, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Applied || len(res.Conflicts) != 1 || res.Conflicts[0].Path != "a.txt" {
		t.Fatalf("want refusal on a.txt, got %+v", res)
	}
	if read(t, root, "b.txt") != "base\n" {
		t.Error("nothing may be written when any file conflicts")
	}
}

func TestDeleteOfLocallyChangedFileConflicts(t *testing.T) {
	root := setup(t, map[string]string{"a.txt": "changed\n"})
	b := &mac.PatchBundle{Files: []mac.PatchFile{{Path: "a.txt", Status: "D", BaseMode: "100644", Base: []byte("base\n")}}}
	res, _ := Apply(root, b, false)
	if len(res.Conflicts) != 1 {
		t.Fatal("expected conflict")
	}
}

func TestRejectsEscapingPaths(t *testing.T) {
	root := setup(t, nil)
	b := &mac.PatchBundle{Files: []mac.PatchFile{{Path: "../evil", Status: "A", NewMode: "100644", New: []byte("x")}}}
	if _, err := Apply(root, b, false); err == nil {
		t.Fatal("escaping path must be rejected")
	}
}
