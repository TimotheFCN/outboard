package client

import (
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
)

func git(t *testing.T, dir string, args ...string) {
	t.Helper()
	c := exec.Command("git", append([]string{"-C", dir, "-c", "user.email=t@t", "-c", "user.name=t", "-c", "protocol.file.allow=always"}, args...)...)
	if out, err := c.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func write(t *testing.T, root, p, content string) {
	t.Helper()
	full := filepath.Join(root, p)
	os.MkdirAll(filepath.Dir(full), 0o755)
	if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestListFiles(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	git(t, root, "init", "-q")
	write(t, root, ".gitignore", ".env*\nbuild/\n")
	write(t, root, "src/main.swift", "x")
	write(t, root, ".env", "SECRET")
	write(t, root, ".env.ios", "IOS_KEY")
	write(t, root, "build/out.o", "bin")
	write(t, root, "big/asset.bin", "big")
	write(t, root, "gone.txt", "x")
	os.Symlink("src/main.swift", filepath.Join(root, "ok-link"))
	os.Symlink("/etc/hosts", filepath.Join(root, "abs-link"))
	os.Symlink("../../outside", filepath.Join(root, "src/rel-escape"))
	git(t, root, "add", "-A")
	git(t, root, "commit", "-qm", "init")
	os.Remove(filepath.Join(root, "gone.txt")) // tracked but deleted in the worktree
	write(t, root, "new.txt", "untracked")

	l, err := ListFiles(root, &RepoConfig{Include: []string{".env.ios"}, Exclude: []string{"big/"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".env.ios", ".gitignore", "new.txt", "ok-link", "src/main.swift"}
	if !reflect.DeepEqual(l.Files, want) {
		t.Errorf("files = %v, want %v", l.Files, want)
	}
	if !reflect.DeepEqual(l.OptIn, []string{".env.ios"}) {
		t.Errorf("opt-in = %v", l.OptIn)
	}
	skipped := map[string]bool{}
	for _, s := range l.Skipped {
		skipped[s.Path] = true
	}
	if !skipped["abs-link"] || !skipped["src/rel-escape"] {
		t.Errorf("escaping symlinks must be skipped, got %+v", l.Skipped)
	}
}

func TestSubmodules(t *testing.T) {
	base, _ := filepath.EvalSymlinks(t.TempDir())
	sub := filepath.Join(base, "sub")
	os.MkdirAll(sub, 0o755)
	git(t, sub, "init", "-q")
	write(t, sub, "lib.swift", "lib")
	git(t, sub, "add", "-A")
	git(t, sub, "commit", "-qm", "sub")
	root := filepath.Join(base, "main")
	os.MkdirAll(root, 0o755)
	git(t, root, "init", "-q")
	write(t, root, "app.swift", "app")
	git(t, root, "submodule", "add", "-q", sub, "vendor/lib")
	git(t, root, "commit", "-qam", "init")
	l, err := ListFiles(root, &RepoConfig{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".gitmodules", "app.swift", "vendor/lib/lib.swift"}
	if !reflect.DeepEqual(l.Files, want) {
		t.Errorf("files = %v, want %v", l.Files, want)
	}
}

func TestCaseCollisions(t *testing.T) {
	got := caseCollisions([]string{"A/readme.md", "a/README.md", "b.txt"})
	if len(got) != 1 {
		t.Fatalf("got %v", got)
	}
}

func TestGlobs(t *testing.T) {
	cases := []struct {
		pat, path string
		want      bool
	}{
		{".env.ios", ".env.ios", true},
		{".env.ios", "app/.env.ios", true},
		{"/.env.ios", "app/.env.ios", false},
		{"*.p8", "keys/AuthKey.p8", true},
		{"assets/**/*.mov", "assets/a/b/c.mov", true},
		{"assets/**/*.mov", "assets/c.mov", true},
		{"big/", "big/x/y.bin", true},
		{"big/", "notbig/y.bin", false},
		{"src/*.swift", "src/a/b.swift", false},
	}
	for _, c := range cases {
		if got := matchAny(compileGlobs([]string{c.pat}), c.path); got != c.want {
			t.Errorf("%q vs %q = %v, want %v", c.pat, c.path, got, c.want)
		}
	}
}
