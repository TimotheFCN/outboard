package setup

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"outboard/internal/mac"
	"outboard/internal/proto"
)

// prove does the real things agents will do, the way they will do them, and
// returns what failed.
func (s *onMac) prove() []string {
	if s.root.Suffix() != "" {
		return nil
	}
	s.say("Trying the Mac out:")
	type proof struct {
		name string
		do   func() (string, error)
	}
	proofs := []proof{
		{"build an iOS app and run it in a simulator", s.proveSimulator},
		{"open a page in Safari", s.proveSafari},
		{"see and control the screen", s.proveScreen},
	}
	if !mac.Exists(s.root.Path("run", "t3-proved")) { // it costs an agent's turn: once is enough
		proofs = append(proofs, proof{"a T3 Code thread sees the screen", s.proveT3})
	}
	var failed []string
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, t := range proofs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			start := time.Now()
			detail, err := t.do()
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				s.say("  ✗ %s: %v", t.name, err)
				failed = append(failed, t.name)
				return
			}
			s.say("  ✓ %s (%s%.0f s)", t.name, detail, time.Since(start).Seconds())
		}()
	}
	wg.Wait()
	return failed
}

func (s *onMac) job(argv ...string) (string, error) {
	out, code, err := s.root.RunJob(proto.Job{Argv: argv})
	if err == nil && code != 0 {
		err = fmt.Errorf("exit %d: %s", code, last(out))
	}
	return strings.TrimSpace(out), err
}

func last(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndexByte(s, '\n')+1:]
}

func (s *onMac) proveSafari() (string, error) {
	q, _ := json.Marshal(mac.SafariRequest{URL: "data:text/html,<title>outboard</title>", Width: 800, Height: 600, JS: "return 6*7"})
	out, code, err := s.root.RunJob(proto.Job{Argv: []string{mac.Self, "mac", "safari"}, Stdin: q})
	if err != nil || code != 0 {
		os.Remove(s.root.Path("run", "safari-enabled")) // the next setup allows it again
		return "", fmt.Errorf("%v %s", err, last(out))
	}
	var p mac.SafariPage
	if err := json.Unmarshal([]byte(out), &p); err != nil {
		return "", err
	}
	if p.Title != "outboard" || fmt.Sprint(p.Result) != "42" {
		return "", fmt.Errorf("unexpected page %q %v", p.Title, p.Result)
	}
	return "Safari " + p.Safari + ", ", nil
}

func (s *onMac) proveScreen() (string, error) {
	_, err := s.job(`set -e
f=$(mktemp -t outboard).png; trap 'rm -f "$f"' EXIT
screencapture -x "$f"
[ "$(sips -g pixelWidth "$f" | awk '/pixelWidth/ {print $2}')" -ge 640 ]`)
	return "", err
}

// proveT3 has an agent do something in a throwaway project of its own.
func (s *onMac) proveT3() (string, error) {
	dir, err := os.MkdirTemp("", "outboard-try-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if _, err := run(time.Minute, t3(), "project", "add", dir, "--title", "outboard setup"); err != nil {
		return "", err
	}
	defer run(time.Minute, t3(), "project", "remove", "--force", dir)
	args := append([]string{"thread", "start", "--wait"}, t3Agent()...)
	out, err := run(5*time.Minute, t3(), append(args, dir, "Run `screencapture -x screen.png && echo ready` in this folder, then reply with only what it printed.")...)
	if err != nil {
		return "", err
	}
	if !mac.Exists(dir + "/screen.png") {
		return "", fmt.Errorf("the agent took no screenshot: %s", last(out))
	}
	return "", write(s.root.Path("run", "t3-proved"), "")
}

// t3Agent names an agent that is signed in, and its default model: a new
// project has none. T3 keeps what it knows about each in a file.
func t3Agent() []string {
	caches := filepath.Join(mac.Home(), ".t3/caches")
	files, _ := filepath.Glob(caches + "/*.json")
	for _, f := range append([]string{caches + "/claudeAgent.json", caches + "/codex.json"}, files...) {
		var a struct {
			InstanceID string
			Enabled    bool
			Auth       struct{ Status string }
			Models     []struct {
				Slug      string
				IsDefault bool
			}
		}
		b, _ := os.ReadFile(f)
		if json.Unmarshal(b, &a) != nil || !a.Enabled || a.Auth.Status != "authenticated" {
			continue
		}
		for _, m := range a.Models {
			if m.IsDefault {
				return []string{"--provider", a.InstanceID, "--model", m.Slug}
			}
		}
	}
	return nil
}

// proveSimulator uses a throwaway simulator of its own.
func (s *onMac) proveSimulator() (string, error) {
	dir, err := os.MkdirTemp("", "outboard-try-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	write(dir+"/main.swift", `import SwiftUI
@main struct Try: App { var body: some Scene { WindowGroup { Text("outboard").onAppear { print("it runs"); fflush(stdout) } } } }
`)
	write(dir+"/Try.app/Info.plist", `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
<key>CFBundleIdentifier</key><string>dev.outboard.try</string><key>CFBundleExecutable</key><string>Try</string>
<key>CFBundlePackageType</key><string>APPL</string><key>CFBundleVersion</key><string>1</string><key>CFBundleShortVersionString</key><string>1</string>
</dict></plist>
`)
	_, err = s.job(`set -e
cd '` + dir + `'
xcrun -sdk iphonesimulator swiftc -parse-as-library -target arm64-apple-ios17.0-simulator main.swift -o Try.app/Try
mkdir sims; sim() { xcrun simctl --set "$PWD/sims" "$@"; }
runtime=$(xcrun simctl list runtimes available -j | jq -r '[.runtimes[] | select(.platform == "iOS")][-1]')
type=$(jq -r '[.supportedDeviceTypes[] | select(.productFamily == "iPhone")][-1].identifier' <<<"$runtime")
id=$(sim create try "$type" "$(jq -r .identifier <<<"$runtime")")
trap 'sim shutdown "$id"; sim delete "$id"' EXIT
sim bootstatus "$id" -b >/dev/null
sim install "$id" Try.app
sim launch --console-pty "$id" dev.outboard.try >said 2>&1 &
for i in $(seq 60); do grep -q "it runs" said 2>/dev/null && exit 0; sleep 0.5; done
echo "the app did not start"; exit 1`)
	return "", err
}
