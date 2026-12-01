package host

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"outboard/internal/mac"
	"outboard/internal/proto"
	"outboard/manifests"
)

// An upgrade is the only way a pinned tool changes: upgrade one tool, restart
// whatever runs it, smoke-test, and pin the new version only if nothing got
// worse. doctor never upgrades, and setup never upgrades what is installed.
//
// Pins: manifests/versions.json is embedded in the binary. A successful
// upgrade on the host is recorded in state/pins.json, an overlay that applies
// only while the embedded pin is still the version it replaced; once a
// release embeds the new pin (via `outboard upgrade --manifest`), the overlay
// entry is ignored.

// UpgradeOptions are sent by the client.
type UpgradeOptions struct {
	Tool     string `json:"tool"`
	Check    bool   `json:"check,omitempty"`    // report what would happen, change nothing
	Rollback bool   `json:"rollback,omitempty"` // back to the version before the last upgrade
	// Keep leaves the new version installed when the smoke test fails (by
	// default it is rolled back), e.g. for a human about to re-grant TCC.
	Keep bool `json:"keep,omitempty"`
}

// UpgradeResult is a report plus the version change.
type UpgradeResult struct {
	Report
	Tool string `json:"tool"`
	Kind string `json:"kind,omitempty"` // brew | npm
	From string `json:"from,omitempty"` // installed before
	To   string `json:"to,omitempty"`
	// Replaces is the version manifests/versions.json pins in this binary.
	Replaces string `json:"replaces,omitempty"`
	// Pinned is true when the new version passed the smoke test and is now
	// the host's pin; the client may then update manifests/versions.json.
	Pinned bool `json:"pinned"`
}

type pinOverlay struct {
	Version  string    `json:"version"`
	Replaces string    `json:"replaces"` // the embedded pin it overrides
	Kind     string    `json:"kind"`
	At       time.Time `json:"at"`
}

func pinsPath(root mac.Root) string { return root.Path("state", "pins.json") }

func readOverlay(root mac.Root) map[string]pinOverlay {
	m := map[string]pinOverlay{}
	if b, err := os.ReadFile(pinsPath(root)); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

func writeOverlay(root mac.Root, m map[string]pinOverlay) error {
	b, _ := json.MarshalIndent(m, "", "  ")
	os.MkdirAll(filepath.Dir(pinsPath(root)), 0o755)
	tmp := pinsPath(root) + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, pinsPath(root))
}

// pins is the embedded manifest with the host's validated upgrades applied.
func pins(root mac.Root) manifests.Pinned {
	p := manifests.Versions()
	for tool, o := range readOverlay(root) {
		switch {
		case o.Kind == "brew" && p.Brew[tool] == o.Replaces:
			p.Brew[tool] = o.Version
		case o.Kind == "npm" && p.NPM[tool] == o.Replaces:
			p.NPM[tool] = o.Version
		}
	}
	return p
}

// Upgrade runs the explicit, smoke-tested upgrade of one pinned tool.
func Upgrade(ctx context.Context, root mac.Root, o UpgradeOptions) *UpgradeResult {
	res := &UpgradeResult{Tool: o.Tool}
	defer res.finish()
	fail := func(name, detail, fix string) *UpgradeResult {
		res.add(Check{Name: name, Status: Fail, Detail: detail, Fix: fix})
		return res
	}
	p := pins(root)
	switch {
	case p.Brew[o.Tool] != "":
		res.Kind, res.From = "brew", installedBrew(o.Tool)
	case p.NPM[o.Tool] != "":
		res.Kind, res.From = "npm", npmGlobals()[o.Tool]
	case o.Tool == "xcode":
		return fail("tool", "Xcode is not upgraded in place", "install the new version side by side (`xcodes install --path <xip>`, needs an Apple ID) and pin it per repo with \"xcode\" in .outboard.json")
	default:
		var names []string
		for n := range p.Brew {
			names = append(names, n)
		}
		for n := range p.NPM {
			names = append(names, n)
		}
		sort.Strings(names)
		return fail("tool", fmt.Sprintf("%q is not a pinned tool", o.Tool), "one of: "+strings.Join(names, ", "))
	}
	if res.From == "" {
		return fail("tool", o.Tool+" is not installed", "`outboard setup` installs it")
	}
	res.Replaces = manifestPin(res.Kind, o.Tool)

	if o.Rollback {
		return rollback(ctx, root, o, res)
	}

	// Target version.
	if res.Kind == "brew" {
		if out, err := run(5*time.Minute, "/opt/homebrew/bin/brew", "update", "--quiet"); err != nil {
			return fail("target", "brew update: "+lastLineOf(out), "")
		}
		res.To = brewStable(o.Tool)
	} else {
		out, _ := run(time.Minute, shim("npm"), "view", o.Tool, "version")
		res.To = strings.TrimSpace(out)
	}
	if res.To == "" {
		return fail("target", "could not find the latest version of "+o.Tool, "")
	}
	// Under Outboard.app, pueued holds no grant of its own; only the legacy
	// dev.outboard.pueued LaunchAgent does.
	tcc := isTCCHolder(o.Tool) && !pueuedSupervised(root)
	validateOnly := false
	if res.To == res.From {
		if pinOf(p, res.Kind, o.Tool) == res.From {
			res.add(Check{Name: "target", Status: OK, Detail: o.Tool + " " + res.From + " is the latest and pinned; nothing to do"})
			return res
		}
		// Installed but never validated (an upgrade kept with --keep, then
		// fixed by hand): smoke-test it and pin it.
		validateOnly = true
		res.add(Check{Name: "target", Status: OK, Detail: fmt.Sprintf("%s %s is installed but pinned at %s: smoke-test and pin it", o.Tool, res.From, pinOf(p, res.Kind, o.Tool))})
	} else {
		res.add(Check{Name: "target", Status: OK, Detail: fmt.Sprintf("%s %s -> %s (pinned %s)", o.Tool, res.From, res.To, pinOf(p, res.Kind, o.Tool))})
		if tcc {
			res.add(Check{Name: "tcc", Status: Warn, Detail: "upgrading " + o.Tool + " drops pueued's Screen Recording grant: TCC keys it on the keg path, which every upgrade changes (verified 2026-11-30)",
				Fix: "move pueued under Outboard.app first (" + grantFix(root) + " Then `outboard setup`.) Or run with --keep while someone can re-grant at the Mac; without --keep the failed smoke test rolls it back"})
		}
	}

	// Preflight: idle queue, healthy host.
	if busy := busyLanes(ctx, root); busy != "" {
		return fail("idle", "jobs are active: "+busy, "retry once the lanes are idle (`outboard status`); an upgrade restarts the tools jobs depend on")
	}
	res.add(Check{Name: "idle", Status: OK, Detail: "no queued or running jobs"})
	before := Doctor(ctx, root, true)
	if !before.Healthy {
		return fail("baseline", "doctor is not green before the upgrade: "+failing(before), "fix the host first, so the smoke test can tell what the upgrade broke")
	}
	res.add(Check{Name: "baseline", Status: OK, Detail: "doctor " + before.Summary})
	if o.Check {
		what := fmt.Sprintf("%s %s %s, restart its service, smoke-test, pin (roll back if anything regresses)", res.Kind, res.To, o.Tool)
		if validateOnly {
			what = "smoke-test " + o.Tool + " " + res.From + " and pin it"
		}
		res.add(Check{Name: "upgrade", Status: WouldChange, Detail: what})
		return res
	}
	if validateOnly {
		return smokeAndPin(ctx, root, o, res, before, tcc)
	}

	// Upgrade and restart.
	if err := install(res.Kind, o.Tool, res.To); err != nil {
		return fail("upgrade", err.Error(), "")
	}
	got := installedBrew(o.Tool)
	if res.Kind == "npm" {
		got = npmGlobals()[o.Tool]
	}
	if got != res.To {
		return fail("upgrade", fmt.Sprintf("%s is at %s after upgrading, expected %s", o.Tool, got, res.To), "")
	}
	recordLast(root, res) // before the smoke test: a failed upgrade must be able to roll back
	res.add(Check{Name: "upgrade", Status: Changed, Detail: fmt.Sprintf("%s %s -> %s", o.Tool, res.From, res.To)})
	if detail, err := restartFor(ctx, root, o.Tool); err != nil {
		res.add(Check{Name: "restart", Status: Fail, Detail: err.Error(), Fix: "`outboard upgrade " + o.Tool + " --rollback`"})
	} else if detail != "" {
		res.add(Check{Name: "restart", Status: Changed, Detail: detail})
	}

	return smokeAndPin(ctx, root, o, res, before, tcc)
}

// smokeAndPin runs one job per lane and doctor again; a check that got
// worse than the baseline is a regression. Without regressions the version
// is pinned on this host; with them it is rolled back unless o.Keep.
func smokeAndPin(ctx context.Context, root mac.Root, o UpgradeOptions, res *UpgradeResult, before *Report, tcc bool) *UpgradeResult {
	fail := func(name, detail, fix string) *UpgradeResult {
		res.add(Check{Name: name, Status: Fail, Detail: detail, Fix: fix})
		return res
	}
	// The tool's own drift line is expected.
	for _, lane := range []string{proto.LaneLight, proto.LaneHeavy, proto.LaneGUI} {
		if ok, out := laneJob(ctx, root, lane); !ok {
			res.add(Check{Name: "smoke:" + lane, Status: Fail, Detail: out})
		}
	}
	after := Doctor(ctx, root, true)
	prev := map[string]string{}
	for _, c := range before.Checks {
		prev[c.Name] = c.Status
	}
	regressed := 0
	for _, c := range after.Checks {
		if c.Name == "brew:"+o.Tool || c.Name == "npm:"+o.Tool {
			continue
		}
		if rank(c.Status) > rank(prev[c.Name]) {
			regressed++
			fix := c.Fix
			if tcc && c.Name == "screenshot" {
				fix = "the new " + o.Tool + " binary lost the Screen Recording grant: human step, System Settings → Privacy & Security → Screen & System Audio Recording → remove and re-add " +
					pueuedBin() + ", then `launchctl kickstart -k gui/" + uid() + "/" + pueuedLabel(root) + "`; or `outboard upgrade " + o.Tool + " --rollback`"
			}
			res.add(Check{Name: "smoke:" + c.Name, Status: Fail, Detail: prev[c.Name] + " -> " + c.Status + ": " + c.Detail, Fix: fix})
		}
	}
	if regressed > 0 || hasFail(res.Checks) {
		upgraded := res.To != res.From
		if !upgraded || o.Keep {
			res.add(Check{Name: "pin", Status: Warn, Detail: "not pinned: the smoke test failed; " + o.Tool + " " + res.To + " stays installed",
				Fix: "fix the failures above, then `outboard upgrade " + o.Tool + "` again to smoke-test and pin; or `outboard upgrade " + o.Tool + " --rollback`"})
			return res
		}
		// Leave the host as it was: back to the previous version.
		var err error
		if res.Kind == "brew" {
			err = brewRelink(o.Tool, res.From)
		} else {
			err = install("npm", o.Tool, res.From)
		}
		if err == nil {
			_, err = restartFor(ctx, root, o.Tool)
		}
		if err != nil {
			return fail("rollback", "automatic rollback to "+res.From+" failed: "+err.Error(), "`outboard doctor`, then fix by hand")
		}
		again := Doctor(ctx, root, true)
		st := Changed
		if !again.Healthy {
			st = Fail
		}
		res.add(Check{Name: "rollback", Status: st, Detail: fmt.Sprintf("rolled back to %s %s; doctor %s", o.Tool, res.From, again.Summary),
			Fix: "to keep " + res.To + " anyway (e.g. to re-grant TCC by hand): `outboard upgrade " + o.Tool + " --keep`"})
		return res
	}
	res.add(Check{Name: "smoke", Status: OK, Detail: "a job in each lane, then doctor " + after.Summary + " with no regression"})

	ov := readOverlay(root)
	ov[o.Tool] = pinOverlay{Version: res.To, Replaces: manifestPin(res.Kind, o.Tool), Kind: res.Kind, At: time.Now().UTC()}
	if err := writeOverlay(root, ov); err != nil {
		return fail("pin", err.Error(), "")
	}
	res.Pinned = true
	res.add(Check{Name: "pin", Status: Changed, Detail: fmt.Sprintf("%s pinned at %s on this host; update manifests/versions.json (`--manifest`) and commit", o.Tool, res.To)})
	return res
}

// rollback returns a tool to the version recorded before its last upgrade.
// Homebrew keeps the old keg (outboard runs brew with cleanup off), so it is
// relinked rather than downloaded again; the rejected newer keg is removed.
func rollback(ctx context.Context, root mac.Root, o UpgradeOptions, res *UpgradeResult) *UpgradeResult {
	last := readLast(root)[o.Tool]
	if last.From == "" {
		res.add(Check{Name: "rollback", Status: Fail, Detail: "no recorded upgrade of " + o.Tool})
		return res
	}
	res.To = last.From
	if res.From == last.From {
		res.add(Check{Name: "rollback", Status: OK, Detail: o.Tool + " is already at " + last.From})
		return res
	}
	if busy := busyLanes(ctx, root); busy != "" {
		res.add(Check{Name: "idle", Status: Fail, Detail: "jobs are active: " + busy, Fix: "retry once the lanes are idle"})
		return res
	}
	if o.Check {
		res.add(Check{Name: "rollback", Status: WouldChange, Detail: fmt.Sprintf("%s %s -> %s", o.Tool, res.From, last.From)})
		return res
	}
	var err error
	if res.Kind == "brew" {
		err = brewRelink(o.Tool, last.From)
	} else {
		err = install("npm", o.Tool, last.From)
	}
	if err != nil {
		res.add(Check{Name: "rollback", Status: Fail, Detail: err.Error()})
		return res
	}
	if _, err := restartFor(ctx, root, o.Tool); err != nil {
		res.add(Check{Name: "restart", Status: Fail, Detail: err.Error()})
	}
	ov := readOverlay(root)
	delete(ov, o.Tool)
	writeOverlay(root, ov)
	res.add(Check{Name: "rollback", Status: Changed, Detail: fmt.Sprintf("%s %s -> %s; host pin back to the manifest", o.Tool, res.From, last.From)})
	return res
}

type lastUpgrade struct {
	From string    `json:"from"`
	To   string    `json:"to"`
	Kind string    `json:"kind"`
	At   time.Time `json:"at"`
}

func lastPath(root mac.Root) string { return root.Path("state", "upgrades.json") }

func readLast(root mac.Root) map[string]lastUpgrade {
	m := map[string]lastUpgrade{}
	if b, err := os.ReadFile(lastPath(root)); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

func recordLast(root mac.Root, res *UpgradeResult) {
	m := readLast(root)
	m[res.Tool] = lastUpgrade{From: res.From, To: res.To, Kind: res.Kind, At: time.Now().UTC()}
	b, _ := json.MarshalIndent(m, "", "  ")
	os.WriteFile(lastPath(root), append(b, '\n'), 0o644)
}

func install(kind, tool, version string) error {
	if kind == "brew" {
		// Cleanup stays off (env()), so the old keg remains for --rollback.
		if out, err := run(30*time.Minute, "/opt/homebrew/bin/brew", "upgrade", "--formula", tool); err != nil {
			return fmt.Errorf("brew upgrade %s: %s", tool, lastLineOf(out))
		}
		return nil
	}
	if out, err := run(10*time.Minute, shim("npm"), "i", "-g", tool+"@"+version); err != nil {
		return fmt.Errorf("npm i -g %s@%s: %s", tool, version, lastLineOf(out))
	}
	run(time.Minute, "/opt/homebrew/bin/mise", "reshim")
	return nil
}

// brewRelink returns a formula to an older keg that is still installed.
// `brew link` always links the newest keg, so the rejected newer kegs are
// removed first; the kept one is then the only candidate.
func brewRelink(tool, version string) error {
	cellar := filepath.Join("/opt/homebrew/Cellar", tool)
	keep := ""
	kegs, _ := os.ReadDir(cellar)
	for _, k := range kegs {
		if v := strings.SplitN(k.Name(), "_", 2)[0]; v == version {
			keep = k.Name()
		}
	}
	if keep == "" {
		return fmt.Errorf("the %s %s keg is gone from %s (brew cleanup ran); reinstall it by hand", tool, version, cellar)
	}
	if out, err := run(time.Minute, "/opt/homebrew/bin/brew", "unlink", tool); err != nil {
		return fmt.Errorf("brew unlink %s: %s", tool, lastLineOf(out))
	}
	for _, k := range kegs {
		if k.IsDir() && k.Name() != keep {
			if err := os.RemoveAll(filepath.Join(cellar, k.Name())); err != nil {
				return err
			}
		}
	}
	if out, err := run(time.Minute, "/opt/homebrew/bin/brew", "link", "--overwrite", tool); err != nil {
		return fmt.Errorf("brew link %s: %s", tool, lastLineOf(out))
	}
	if got := installedBrew(tool); got != version {
		return fmt.Errorf("%s is at %s after relinking, expected %s", tool, got, version)
	}
	return nil
}

// restartFor restarts what runs the tool's binary, so the smoke test sees
// the new version.
func restartFor(ctx context.Context, root mac.Root, tool string) (string, error) {
	switch tool {
	case "pueue":
		if pueuedSupervised(root) {
			if err := restartService(root, "pueued"); err != nil {
				return "", err
			}
			for i := 0; i < 50; i++ {
				if _, err := root.Pueue().Status(ctx); err == nil {
					return "restarted pueued under " + agentLabel(root), nil
				}
				time.Sleep(200 * time.Millisecond)
			}
			return "", fmt.Errorf("pueued did not come back after the restart (see %s and %s)", root.Path("agent.log"), root.Path("pueue", "pueued.log"))
		}
		// Legacy LaunchAgent. launchd throttles respawns after a failed start (about 10 s), so
		// try a few times. A pueued that never comes back is what a binary
		// macOS refuses to launch looks like (see docs/phase0.md, TCC).
		label := pueuedLabel(root)
		for try := 0; try < 4; try++ {
			if out, err := run(30*time.Second, "/bin/launchctl", "kickstart", "-k", "gui/"+uid()+"/"+label); err != nil {
				return "", fmt.Errorf("kickstart %s: %s", label, out)
			}
			for i := 0; i < 25; i++ {
				if _, err := root.Pueue().Status(ctx); err == nil {
					return "restarted " + label, nil
				}
				time.Sleep(200 * time.Millisecond)
			}
			time.Sleep(5 * time.Second)
		}
		return "", fmt.Errorf("pueued did not come back after the restart (`log show --last 5m --predicate 'process == \"kernel\"' | grep pueued` shows launch refusals)")
	case "simlock", "agent-device":
		if out, err := run(30*time.Second, "/bin/launchctl", "kickstart", "-k", "gui/"+uid()+"/"+simlockLabel); err != nil {
			return "", fmt.Errorf("kickstart %s: %s", simlockLabel, out)
		}
		time.Sleep(3 * time.Second)
		return "restarted " + simlockLabel + " (open leases are lost)", nil
	case "batt":
		if out, err := sudo(time.Minute, "/opt/homebrew/bin/brew", "services", "restart", "batt"); err != nil {
			return "", fmt.Errorf("restart batt (needs sudo): %s", lastLineOf(out))
		}
		return "restarted the batt service", nil
	}
	return "", nil
}

func laneJob(ctx context.Context, root mac.Root, lane string) (bool, string) {
	j, err := root.Submit(ctx, proto.JobSpec{Lane: lane, Argv: []string{"/usr/bin/true"}, Label: "upgrade smoke", NoWorkspace: true}, nil, nil)
	if err != nil {
		return false, err.Error()
	}
	info, err := root.Wait(ctx, j.ID, time.Minute)
	if err != nil || info.State != proto.StateSucceeded {
		return false, fmt.Sprintf("job %s in %s ended %s", j.ID, lane, info.State)
	}
	return true, ""
}

func busyLanes(ctx context.Context, root mac.Root) string {
	st, err := root.Status(ctx)
	if err != nil || st.Lanes == nil {
		return "queue unreachable"
	}
	var busy []string
	for name, l := range st.Lanes {
		if l.Running+l.Queued > 0 {
			busy = append(busy, fmt.Sprintf("%s %d running, %d queued", name, l.Running, l.Queued))
		}
	}
	sort.Strings(busy)
	return strings.Join(busy, "; ")
}

func installedBrew(tool string) string {
	return strings.SplitN(brewVersions()[tool], "_", 2)[0]
}

func brewStable(tool string) string {
	out, _ := run(time.Minute, "/opt/homebrew/bin/brew", "info", "--json=v2", tool)
	var v struct {
		Formulae []struct {
			Versions struct {
				Stable string `json:"stable"`
			} `json:"versions"`
		} `json:"formulae"`
	}
	if json.Unmarshal([]byte(out), &v) != nil || len(v.Formulae) == 0 {
		return ""
	}
	return v.Formulae[0].Versions.Stable
}

func isTCCHolder(tool string) bool {
	for _, t := range manifests.Versions().TCCHolders {
		// tcc_holders names binaries; pueued ships in the pueue formula.
		if t == tool || strings.HasPrefix(t, tool) {
			return true
		}
	}
	return false
}

func pinOf(p manifests.Pinned, kind, tool string) string {
	if kind == "brew" {
		return p.Brew[tool]
	}
	return p.NPM[tool]
}

func manifestPin(kind, tool string) string { return pinOf(manifests.Versions(), kind, tool) }

func rank(status string) int {
	switch status {
	case Fail:
		return 2
	case Warn, Manual:
		return 1
	}
	return 0
}

func hasFail(cs []Check) bool {
	for _, c := range cs {
		if c.Status == Fail {
			return true
		}
	}
	return false
}

func failing(r *Report) string {
	var out []string
	for _, c := range r.Checks {
		if c.Status == Fail {
			out = append(out, c.Name)
		}
	}
	return strings.Join(out, ", ")
}
