package mac

import (
	"os"
	"strings"
	"testing"

	"outboard/internal/proto"
)

func TestValidatePath(t *testing.T) {
	for _, p := range []string{"a", "a/b.swift", ".env.ios", "x/.github/y"} {
		if err := ValidatePath(p); err != nil {
			t.Errorf("%q rejected: %v", p, err)
		}
	}
	for _, p := range []string{"", "/abs", "../x", "a/../b", "a/./b", ".git/config", "sub/.git", "a//b"} {
		if ValidatePath(p) == nil {
			t.Errorf("%q accepted", p)
		}
	}
}

func TestWorkspaceKeyStable(t *testing.T) {
	a := WorkspaceKey("laptop-1234", "/home/me/repo")
	if a != WorkspaceKey("laptop-1234", "/home/me/repo") || len(a) != 16 {
		t.Fatal("key must be stable 16 hex chars")
	}
	if a == WorkspaceKey("server-5678", "/home/me/repo") {
		t.Fatal("same path on another client must be a different workspace")
	}
}

func TestBuildEnvIsCurated(t *testing.T) {
	t.Setenv("SSH_CONNECTION", "1.2.3.4 5 6.7.8.9 22")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "leak")
	r := Root{Dir: t.TempDir()}
	j := &JobRecord{ID: "j000000000000abcdef", Spec: proto.JobSpec{Lane: "heavy", Env: map[string]string{"FOO": "bar"}, Meta: map[string]string{"expo-key": "k1"}}}
	env, err := r.BuildEnv(j, map[string]string{"TOKEN": "t"})
	if err != nil {
		t.Fatal(err)
	}
	s := strings.Join(env, "\n")
	for _, bad := range []string{"SSH_CONNECTION", "AWS_SECRET_ACCESS_KEY", j.ID} {
		if strings.Contains(s, bad) {
			t.Errorf("%s leaked into job env", bad)
		}
	}
	for _, want := range []string{"/opt/homebrew/bin:/opt/homebrew/sbin:", "FOO=bar", "TOKEN=t", "OUTBOARD_LANE=heavy"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s in\n%s", want, s)
		}
	}
}

func TestSecretsAreUnlinkedOnRead(t *testing.T) {
	r := Root{Dir: t.TempDir()}
	os.MkdirAll(r.Path("secrets"), 0o700)
	os.WriteFile(r.Path("secrets", "j1"), []byte(`{"K":"v"}`), 0o600)
	m, err := r.takeSecrets("j1")
	if err != nil || m["K"] != "v" {
		t.Fatalf("%v %v", m, err)
	}
	if _, err := os.Stat(r.Path("secrets", "j1")); !os.IsNotExist(err) {
		t.Fatal("secret file must be gone after read")
	}
}

func TestResolveXcode(t *testing.T) {
	dir := t.TempDir()
	for _, v := range []string{"26.0.1", "26.1", "16.4"} {
		app := dir + "/Xcode-" + v + ".app/Contents"
		os.MkdirAll(app, 0o755)
		os.WriteFile(app+"/version.plist", []byte(`<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>CFBundleShortVersionString</key><string>`+v+`</string></dict></plist>`), 0o644)
	}
	old := XcodeSearchDirs
	XcodeSearchDirs = []string{dir}
	defer func() { XcodeSearchDirs = old }()
	if _, err := os.Stat("/usr/bin/plutil"); err != nil {
		t.Skip("plutil only exists on macOS")
	}
	x, err := ResolveXcode("26")
	if err != nil || x.Version != "26.1" {
		t.Fatalf("26 -> %+v %v", x, err)
	}
	if x, _ := ResolveXcode("26.0"); x.Version != "26.0.1" {
		t.Fatalf("26.0 -> %+v", x)
	}
	if _, err := ResolveXcode("27"); err == nil {
		t.Fatal("missing version must fail")
	}
}

func TestBuildEnvIsStableAcrossJobs(t *testing.T) {
	r := Root{Dir: t.TempDir()}
	a, _ := r.BuildEnv(&JobRecord{ID: "j000000000000aaaaaa", Spec: proto.JobSpec{Lane: "heavy", Meta: map[string]string{"k": "1"}}}, nil)
	b, _ := r.BuildEnv(&JobRecord{ID: "j000000000000bbbbbb", Spec: proto.JobSpec{Lane: "heavy", Meta: map[string]string{"k": "2"}}}, nil)
	if strings.Join(a, "\n") != strings.Join(b, "\n") {
		t.Fatalf("env differs between jobs; Xcode would re-plan every warm build:\n%v\n%v", a, b)
	}
}
