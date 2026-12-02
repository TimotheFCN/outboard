package host

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"outboard/internal/mac"
	"outboard/internal/proto"
)

// Outboard.app and its agent: the one LaunchAgent, and the one identity macOS
// privacy permissions attach to. See assets/agent.m for why, and
// docs/architecture.md ("macOS permissions") for the whole design.

//go:embed assets/agent.m
var agentSrc []byte

// Labels and identities. A dev root (OUTBOARD_HOME elsewhere) gets its own
// suffixed label and bundle id, so it never touches the live one's grants.
func agentLabel(root mac.Root) string  { return "dev.outboard.agent" + labelSuffix(root) }
func appBundleID(root mac.Root) string { return agentLabel(root) }
func appPath(root mac.Root) string     { return root.Path("Outboard.app") }
func appExec(root mac.Root) string {
	return filepath.Join(appPath(root), "Contents", "MacOS", "Outboard")
}
func appStamp(root mac.Root) string      { return root.Path("libexec", "outboard-agent.src") }
func servicesPath(root mac.Root) string  { return root.Path("agent", "services.json") }
func requestedPath(root mac.Root) string { return root.Path("agent", "permissions-requested") }
func netRequestedPath(root mac.Root) string {
	return root.Path("agent", "local-network-requested")
}

func appName(root mac.Root) string {
	if labelSuffix(root) == "" {
		return "Outboard"
	}
	return "Outboard (dev " + strings.TrimPrefix(labelSuffix(root), ".") + ")"
}

// ---- signing identity ----

// A self-signed code-signing certificate, kept in its own keychain under
// ~/.outboard-secrets. Signed this way, Outboard.app's designated requirement
// is `identifier "dev.outboard.agent" and certificate leaf = H"…"`, which a
// rebuild keeps; an ad-hoc signature pins the cdhash instead, and every
// rebuild would lose the grants. The certificate needs no trust settings
// (codesign and TCC only compare hashes), so creating it shows no prompt.
func secretsDir() string { return filepath.Join(home(), ".outboard-secrets") }

// keyring is one self-signed code-signing identity in its own keychain.
type keyring struct {
	cn   string // certificate common name
	name string // file stem under secretsDir
	lost string // what losing it costs, for error messages
}

// appKeys signs Outboard.app; devKeys signs apps under development on this
// Mac (`outboard mac sign`). Separate, so nothing an agent signs can carry
// Outboard's identity, and so its grants.
var (
	appKeys = keyring{cn: "outboard local signing", name: "signing", lost: "one re-grant"}
	devKeys = keyring{cn: "outboard dev signing", name: "dev-signing", lost: "re-granting each app signed with it"}
)

func (k keyring) keychain() string { return filepath.Join(secretsDir(), k.name+".keychain-db") }
func (k keyring) passFile() string { return filepath.Join(secretsDir(), k.name+".pass") }

func signingKeychain() string                     { return appKeys.keychain() }
func signingIdentity(create bool) (string, error) { return appKeys.identity(create) }

// identity returns the certificate's SHA-1, creating the keychain and
// certificate on first use when create is set. Losing them means re-grants
// (a new certificate is a new identity); setup recreates them.
func (k keyring) identity(create bool) (string, error) {
	if !create && !fileExists(k.keychain()) {
		return "", fmt.Errorf("no signing identity yet (%s)", k.keychain())
	}
	if fileExists(k.keychain()) {
		pw, err := os.ReadFile(k.passFile())
		if err != nil {
			return "", fmt.Errorf("signing keychain without its password file %s: remove %s to start over (%s)", k.passFile(), k.keychain(), k.lost)
		}
		if out, err := run(15*time.Second, "/usr/bin/security", "unlock-keychain", "-p", strings.TrimSpace(string(pw)), k.keychain()); err != nil {
			return "", fmt.Errorf("unlock signing keychain: %s", out)
		}
		out, _ := run(15*time.Second, "/usr/bin/security", "find-identity", "-p", "codesigning", k.keychain())
		if m := regexp.MustCompile(`([0-9A-F]{40}) "` + regexp.QuoteMeta(k.cn) + `"`).FindStringSubmatch(out); m != nil {
			return m[1], nil
		}
		return "", fmt.Errorf("no %q identity in %s: remove it to start over (%s)", k.cn, k.keychain(), k.lost)
	}
	if err := os.MkdirAll(secretsDir(), 0o700); err != nil {
		return "", err
	}
	pwb := make([]byte, 24)
	rand.Read(pwb)
	pw := hex.EncodeToString(pwb)
	if err := os.WriteFile(k.passFile(), []byte(pw+"\n"), 0o600); err != nil {
		return "", err
	}
	tmp, err := os.MkdirTemp(secretsDir(), k.name+"-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)
	keyPEM, certPEM, err := selfSignedCodeSigning(k.cn)
	if err != nil {
		return "", err
	}
	kf, cf := filepath.Join(tmp, "key.pem"), filepath.Join(tmp, "cert.pem")
	os.WriteFile(kf, keyPEM, 0o600)
	os.WriteFile(cf, certPEM, 0o600)
	kc := k.keychain()
	for _, args := range [][]string{
		{"create-keychain", "-p", pw, kc}, // not added to the search list
		{"set-keychain-settings", kc},     // no auto-lock
		{"unlock-keychain", "-p", pw, kc},
		{"import", kf, "-k", kc, "-T", "/usr/bin/codesign"},
		{"import", cf, "-k", kc},
		// Lets codesign use the key without a keychain prompt.
		{"set-key-partition-list", "-S", "apple-tool:,apple:,codesign:", "-s", "-k", pw, kc},
	} {
		if out, err := run(30*time.Second, "/usr/bin/security", args...); err != nil {
			os.Remove(kc)
			return "", fmt.Errorf("security %s: %s", args[0], lastLineOf(out))
		}
	}
	return k.identity(false)
}

func selfSignedCodeSigning(cn string) (keyPEM, certPEM []byte, err error) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, err
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	tpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(30, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, err
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}),
		pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), nil
}

// ---- the bundle ----

func appInfoPlist(root mac.Root) string {
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleIdentifier</key><string>` + appBundleID(root) + `</string>
  <key>CFBundleName</key><string>` + xmlEsc(appName(root)) + `</string>
  <key>CFBundleDisplayName</key><string>` + xmlEsc(appName(root)) + `</string>
  <key>CFBundleExecutable</key><string>Outboard</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleVersion</key><string>1</string>
  <key>CFBundleShortVersionString</key><string>1</string>
  <key>LSMinimumSystemVersion</key><string>14.0</string>
  <key>LSUIElement</key><true/>
  <key>NSLocalNetworkUsageDescription</key><string>outboard jobs reach dev servers and devices on your network.</string>
  <key>NSBonjourServices</key><array><string>_outboard-probe._tcp</string></array>
  <key>NSAppleEventsUsageDescription</key><string>outboard jobs drive the apps they test.</string>
</dict>
</plist>
`
}

func appWantStamp(root mac.Root, cert string) string {
	h := sha256.New()
	h.Write(agentSrc)
	h.Write([]byte(appInfoPlist(root)))
	h.Write([]byte(cert))
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func appStep(ctx context.Context, root mac.Root) step {
	return step{
		name: "outboard-app",
		check: func() (bool, string) {
			cert, err := signingIdentity(false)
			if err != nil {
				return false, err.Error()
			}
			stamp, _ := os.ReadFile(appStamp(root))
			if string(stamp) != appWantStamp(root, cert) || !fileExists(appExec(root)) {
				return false, appPath(root) + " not built"
			}
			if out, err := run(30*time.Second, "/usr/bin/codesign", "--verify", "--strict", appPath(root)); err != nil {
				return false, "signature: " + lastLineOf(out)
			}
			return true, appPath(root) + " (" + appBundleID(root) + "), signed by the local certificate " + cert[:8]
		},
		apply: func() (string, error) {
			cert, err := signingIdentity(true)
			if err != nil {
				return "", err
			}
			// A new binary takes effect when the agent restarts, which
			// restarts pueued and kills running jobs.
			loaded := agentLoaded(root)
			if loaded {
				if busy := busyLanes(ctx, root); busy != "" {
					return "", fmt.Errorf("jobs are active (%s); rerun setup once the lanes are idle: rebuilding Outboard.app restarts the queue", busy)
				}
			}
			if err := buildApp(root, cert); err != nil {
				return "", err
			}
			if loaded {
				if out, err := run(30*time.Second, "/bin/launchctl", "kickstart", "-k", "gui/"+uid()+"/"+agentLabel(root)); err != nil {
					return "", fmt.Errorf("restart %s: %s", agentLabel(root), out)
				}
			}
			return "built and signed; the code requirement survives rebuilds", nil
		},
	}
}

func buildApp(root mac.Root, cert string) error {
	stage := appPath(root) + ".new"
	os.RemoveAll(stage)
	macos := filepath.Join(stage, "Contents", "MacOS")
	if err := os.MkdirAll(macos, 0o755); err != nil {
		return err
	}
	src := root.Path("libexec", "outboard-agent.m")
	os.MkdirAll(filepath.Dir(src), 0o755)
	if err := os.WriteFile(src, agentSrc, 0o644); err != nil {
		return err
	}
	if out, err := run(3*time.Minute, "/usr/bin/xcrun", "clang", "-fobjc-arc", "-O2", "-o", filepath.Join(macos, "Outboard"), src,
		"-framework", "Foundation", "-framework", "CoreGraphics", "-framework", "ApplicationServices", "-framework", "Network"); err != nil {
		return fmt.Errorf("building outboard-agent (needs Xcode): %s", out)
	}
	if err := os.WriteFile(filepath.Join(stage, "Contents", "Info.plist"), []byte(appInfoPlist(root)), 0o644); err != nil {
		return err
	}
	if out, err := run(time.Minute, "/usr/bin/codesign", "--force", "--sign", cert, "--keychain", signingKeychain(), stage); err != nil {
		return fmt.Errorf("codesign: %s", out)
	}
	// Swap whole bundles: the running agent keeps its open binary.
	old := appPath(root) + ".old"
	os.RemoveAll(old)
	if fileExists(appPath(root)) {
		if err := os.Rename(appPath(root), old); err != nil {
			return err
		}
	}
	if err := os.Rename(stage, appPath(root)); err != nil {
		return err
	}
	os.RemoveAll(old)
	return os.WriteFile(appStamp(root), []byte(appWantStamp(root, cert)), 0o644)
}

// ---- permissions ----

type appStatus struct {
	ScreenRecording bool   `json:"screen_recording"`
	Accessibility   bool   `json:"accessibility"`
	LocalNetwork    string `json:"local_network,omitempty"` // allowed, denied (or not answered), unknown…; "" when not checked
	Bundle          string `json:"bundle"`
}

func (s appStatus) localNetworkOn() bool { return s.LocalNetwork == "allowed" }

// queryApp runs Outboard.app through LaunchServices, so macOS checks the
// app's own grants (run from a shell, it would check the shell's).
func queryApp(root mac.Root, verb string) (appStatus, error) {
	var st appStatus
	return st, runApp(root, &st, verb)
}

// runApp runs one Outboard.app verb through LaunchServices and decodes the
// JSON it prints.
func runApp(root mac.Root, v any, args ...string) error {
	if !fileExists(appExec(root)) {
		return fmt.Errorf("%s not built", appPath(root))
	}
	os.MkdirAll(root.Path("tmp"), 0o755)
	out := root.Path("tmp", fmt.Sprintf("app-%s-%d.json", args[0], time.Now().UnixNano()))
	defer os.Remove(out)
	// `open -W` complains ("Unable to block on applications") when the app
	// exits before it starts watching; the output file is what counts.
	oargs := append([]string{"-W", "-n", "-g", "-a", appPath(root), "--stdout", out, "--stderr", "/dev/null", "--args"}, args...)
	o, oerr := run(60*time.Second, "/usr/bin/open", oargs...)
	b, _ := os.ReadFile(out)
	if err := json.Unmarshal(b, v); err != nil {
		if oerr != nil {
			return fmt.Errorf("open %s: %s (is %s logged in at the Mac?)", appPath(root), o, os.Getenv("USER"))
		}
		return fmt.Errorf("%s %s: unreadable output %q", appPath(root), args[0], b)
	}
	return nil
}

// appGrants is status plus Local Network, which is only probed once it has
// been asked for: the first probe ever would show macOS's prompt.
func appGrants(root mac.Root) (appStatus, error) {
	if !fileExists(netRequestedPath(root)) {
		return queryApp(root, "status")
	}
	var st appStatus
	return st, runApp(root, &st, "netstatus", defaultGateway())
}

// defaultGateway is the IPv4 router Outboard probes for Local Network access.
func defaultGateway() string {
	out, _ := run(5*time.Second, "/sbin/route", "-n", "get", "default")
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) == 2 && f[0] == "gateway:" {
			return f[1]
		}
	}
	return ""
}

func (s appStatus) detail() string {
	on := map[bool]string{true: "on", false: "off"}
	d := "Outboard: Screen Recording " + on[s.ScreenRecording] + ", Accessibility " + on[s.Accessibility]
	switch s.LocalNetwork {
	case "":
		return d + ", Local Network not asked yet"
	case "allowed":
		return d + ", Local Network on"
	case "denied":
		return d + ", Local Network off"
	}
	return d + ", Local Network " + s.LocalNetwork
}

func (s appStatus) complete() bool {
	return s.ScreenRecording && s.Accessibility && s.localNetworkOn()
}

const (
	settingsPrivacy = "x-apple.systempreferences:com.apple.settings.PrivacySecurity.extension?"
	settingsScreen  = settingsPrivacy + "Privacy_ScreenCapture"
	settingsAX      = settingsPrivacy + "Privacy_Accessibility"
	settingsLAN     = settingsPrivacy + "Privacy_LocalNetwork"
)

func grantFix(root mac.Root) string { return grantFixFor(root, appStatus{}) }

// grantFixFor names only the switches still off in st.
func grantFixFor(root mac.Root, st appStatus) string {
	var panes []string
	if !st.ScreenRecording {
		panes = append(panes, "Screen & System Audio Recording")
	}
	if !st.Accessibility {
		panes = append(panes, "Accessibility (\"Device Control and Data Access\" on macOS 27)")
	}
	if !st.localNetworkOn() {
		panes = append(panes, "Local Network")
	}
	where := strings.Join(panes, ", ")
	if len(panes) > 1 {
		where = strings.Join(panes[:len(panes)-1], ", ") + " and " + panes[len(panes)-1]
	}
	return "human step, at the Mac or over Screen Sharing (System Settings accepts remote clicks; the dialogs don't): System Settings → Privacy & Security → switch on " +
		appName(root) + " under " + where + "; it is already listed. " +
		"`outboard setup --permissions` opens each pane and waits for you. Apps that jobs launch inherit these grants, and they survive upgrades."
}

// requestOnce shows macOS's prompts and lists Outboard in System Settings.
// macOS prompts on the first request only; later ones are silent, so it
// runs again only when forced (setup --permissions).
func requestOnce(root mac.Root, force bool) {
	stamp := []byte(time.Now().UTC().Format(time.RFC3339) + "\n")
	if !fileExists(requestedPath(root)) || force {
		queryApp(root, "request")
		os.MkdirAll(filepath.Dir(requestedPath(root)), 0o755)
		os.WriteFile(requestedPath(root), stamp, 0o644)
	}
	if !fileExists(netRequestedPath(root)) || force {
		var st appStatus
		runApp(root, &st, "request-net", defaultGateway())
		os.MkdirAll(filepath.Dir(netRequestedPath(root)), 0o755)
		os.WriteFile(netRequestedPath(root), stamp, 0o644)
	}
}

// permissionsStep asks macOS for everything outboard's jobs need, once:
// Screen Recording (captures), Accessibility (driving UIs) and Local Network
// (apps under test that talk to devices on the LAN). The request adds
// Outboard to all three lists, so the human only flips switches. Jobs run
// under Outboard, and so does any app a job starts by its executable.
func permissionsStep(root mac.Root, o Options) step {
	return step{
		name: "permissions",
		check: func() (bool, string) {
			if !managesDisplay(root) {
				return true, "dev root: uses no grants"
			}
			st, err := appGrants(root)
			if err != nil {
				return false, err.Error()
			}
			return st.complete(), st.detail()
		},
		manual: func() string {
			if o.DryRun || !managesDisplay(root) || !fileExists(appExec(root)) {
				return grantFix(root)
			}
			requestOnce(root, o.Permissions)
			if !o.Permissions {
				st, _ := appGrants(root)
				return grantFixFor(root, st)
			}
			var opened string
			for deadline := time.Now().Add(10 * time.Minute); time.Now().Before(deadline); time.Sleep(2 * time.Second) {
				st, err := appGrants(root)
				if err != nil {
					continue
				}
				if st.complete() {
					return "granted: " + st.detail() + "; rerun `outboard setup` to finish"
				}
				next := settingsLAN
				switch {
				case !st.ScreenRecording:
					next = settingsScreen
				case !st.Accessibility:
					next = settingsAX
				}
				if next != opened {
					run(10*time.Second, "/usr/bin/open", next)
					opened = next
				}
			}
			return "timed out after 10 min waiting for the switches. " + grantFix(root)
		},
	}
}

// ---- the agent and its services ----

type service struct {
	Name string            `json:"name"`
	Argv []string          `json:"argv"`
	Log  string            `json:"log"`
	Env  map[string]string `json:"env,omitempty"`
	Rev  string            `json:"rev,omitempty"` // a change restarts the service
}

func wantServices(root mac.Root, withPueued bool) []service {
	var s []service
	if withPueued {
		s = append(s, service{Name: "pueued", Argv: []string{pueuedBin(), "--config", root.Path("pueue", "pueue.yml")}, Log: root.Path("pueue", "pueued.log")})
	}
	if managesDisplay(root) {
		s = append(s, service{Name: "display", Argv: []string{displayBin(root)}, Log: root.Path("display.log"), Rev: displaySrcHash()})
	}
	s = append(s, service{Name: "prune", Argv: []string{installedBin(root), "mac", "prune-loop"}, Log: root.Path("prune.log"),
		Env: map[string]string{"OUTBOARD_HOME": root.Dir}})
	return s
}

func servicesJSON(svcs []service) []byte {
	b, _ := json.MarshalIndent(map[string]any{"services": svcs}, "", "  ")
	return append(b, '\n')
}

func agentPlist(root mac.Root) string {
	return launchAgentPlist(agentLabel(root), []string{appExec(root)}, root.Path("agent.log"), map[string]any{
		"KeepAlive":                   true,
		"LimitLoadToSessionType":      "Aqua", // the GUI session: what gives jobs a display and TCC
		"ProcessType":                 "Interactive",
		"ExitTimeOut":                 30, // the agent gives each service 15 s to stop
		"AssociatedBundleIdentifiers": appBundleID(root),
		"EnvironmentVariables":        map[string]string{"OUTBOARD_HOME": root.Dir},
	})
}

func agentLoaded(root mac.Root) bool {
	_, err := run(5*time.Second, "/bin/launchctl", "print", "gui/"+uid()+"/"+agentLabel(root))
	return err == nil
}

func agentRunning(root mac.Root) bool {
	out, err := run(5*time.Second, "/bin/launchctl", "print", "gui/"+uid()+"/"+agentLabel(root))
	return err == nil && strings.Contains(out, "state = running")
}

// servicePID is the live pid of a supervised service, or 0.
func servicePID(root mac.Root, name string) int {
	b, err := os.ReadFile(root.Path("agent", name+".pid"))
	if err != nil {
		return 0
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return 0
	}
	return pid
}

// pueuedSupervised reports pueued runs under the agent (not the legacy
// dev.outboard.pueued LaunchAgent).
func pueuedSupervised(root mac.Root) bool {
	b, _ := os.ReadFile(servicesPath(root))
	return strings.Contains(string(b), `"name": "pueued"`) && !fileExists(launchAgentPath(pueuedLabel(root)))
}

// restartService stops a service; the agent starts it again at once.
func restartService(root mac.Root, name string) error {
	old := servicePID(root, name)
	if old == 0 {
		return fmt.Errorf("%s is not running under %s", name, agentLabel(root))
	}
	syscall.Kill(old, syscall.SIGTERM)
	for i := 0; i < 150; i++ {
		if p := servicePID(root, name); p != 0 && p != old {
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	return fmt.Errorf("%s did not come back after a restart (see %s)", name, root.Path("agent.log"))
}

// Legacy LaunchAgents, from before Outboard.app. Each was its own background
// item, and its own TCC identity.
func legacyLabels(root mac.Root) []string {
	l := []string{pruneLabel(root)}
	if managesDisplay(root) {
		l = append(l, displayLabel)
	}
	return l
}

func removeAgent(label string) {
	run(15*time.Second, "/bin/launchctl", "bootout", "gui/"+uid()+"/"+label)
	os.Remove(launchAgentPath(label))
}

// agentStep installs dev.outboard.agent and moves outboard's services under
// it. pueued moves last, and only once Outboard holds Screen Recording (so
// captures keep working) and the queue is idle (moving it restarts it).
func agentStep(ctx context.Context, root mac.Root) step {
	legacyPueued := func() bool { return fileExists(launchAgentPath(pueuedLabel(root))) }
	granted := func() bool {
		if !managesDisplay(root) {
			return true
		}
		st, err := queryApp(root, "status")
		return err == nil && st.ScreenRecording
	}
	return step{
		name: "agent",
		check: func() (bool, string) {
			for _, l := range legacyLabels(root) {
				if fileExists(launchAgentPath(l)) {
					return false, "legacy LaunchAgent " + l
				}
			}
			waiting := ""
			if legacyPueued() && granted() {
				busy := busyLanes(ctx, root)
				if busy == "" {
					return false, "pueued can move under " + agentLabel(root) + " (Outboard is granted)"
				}
				// Moving it restarts it; doctor keeps warning until it moves.
				waiting = "; pueued moves under it at the next setup with idle lanes (now: " + busy + ")"
			}
			b, _ := os.ReadFile(servicesPath(root))
			if string(b) != string(servicesJSON(wantServices(root, !legacyPueued()))) {
				return false, "services out of date"
			}
			p, _ := os.ReadFile(launchAgentPath(agentLabel(root)))
			if string(p) != agentPlist(root) || !agentRunning(root) {
				return false, agentLabel(root) + " not running"
			}
			var names []string
			for _, s := range wantServices(root, !legacyPueued()) {
				if servicePID(root, s.Name) == 0 {
					return false, s.Name + " not running (see " + root.Path("agent.log") + ")"
				}
				names = append(names, s.Name)
			}
			d := agentLabel(root) + " (" + appName(root) + ") runs " + strings.Join(names, ", ")
			if waiting != "" {
				d += waiting
			} else if legacyPueued() {
				d += "; pueued stays on " + pueuedLabel(root) + " until Outboard has Screen Recording"
			}
			return true, d
		},
		apply: func() (string, error) {
			if !fileExists(appExec(root)) {
				return "", fmt.Errorf("%s not built (see outboard-app)", appPath(root))
			}
			if _, err := installSelf(root); err != nil {
				return "", err
			}
			if managesDisplay(root) && !displayBuilt(root) {
				return "", fmt.Errorf("outboard-display not built (see virtual-display)")
			}
			if err := root.WritePueueConfig(); err != nil {
				return "", err
			}
			var notes []string
			// The legacy display must be gone before the agent starts its own:
			// two would add two virtual displays.
			for _, l := range legacyLabels(root) {
				if fileExists(launchAgentPath(l)) {
					removeAgent(l)
					notes = append(notes, "removed "+l)
				}
			}
			withPueued := !legacyPueued()
			if !withPueued && granted() {
				if busy := busyLanes(ctx, root); busy != "" {
					notes = append(notes, "pueued stays on "+pueuedLabel(root)+" for now: jobs are active ("+busy+")")
				} else {
					removeAgent(pueuedLabel(root))
					// bootout returns before pueued has exited; a new one
					// started now would fail on its pid lock.
					for i := 0; i < 50; i++ {
						if _, err := root.Pueue().Status(ctx); err != nil {
							break
						}
						time.Sleep(200 * time.Millisecond)
					}
					withPueued = true
					notes = append(notes, "moved pueued under "+agentLabel(root))
				}
			}
			b := servicesJSON(wantServices(root, withPueued))
			cur, _ := os.ReadFile(servicesPath(root))
			os.MkdirAll(filepath.Dir(servicesPath(root)), 0o755)
			if string(cur) != string(b) {
				if err := os.WriteFile(servicesPath(root), b, 0o644); err != nil {
					return "", err
				}
			}
			p, _ := os.ReadFile(launchAgentPath(agentLabel(root)))
			switch {
			case string(p) != agentPlist(root) || !agentLoaded(root):
				// The only time macOS shows "Background Items Added": first
				// install, or a changed plist (which outboard avoids).
				if err := installAgent(agentLabel(root), agentPlist(root)); err != nil {
					return "", err
				}
				notes = append(notes, "installed "+agentLabel(root))
			case string(cur) != string(b):
				run(10*time.Second, "/bin/launchctl", "kill", "HUP", "gui/"+uid()+"/"+agentLabel(root))
			}
			for i := 0; i < 50; i++ {
				time.Sleep(200 * time.Millisecond)
				if allServicesUp(root, withPueued) {
					break
				}
			}
			if withPueued {
				for i := 0; i < 50; i++ {
					if _, err := root.Pueue().Status(ctx); err == nil {
						break
					}
					time.Sleep(200 * time.Millisecond)
				}
				if err := root.EnsureLanes(ctx, proto.DefaultLaneCapacity); err != nil {
					return "", err
				}
			}
			return strings.Join(notes, "; "), nil
		},
	}
}

func allServicesUp(root mac.Root, withPueued bool) bool {
	for _, s := range wantServices(root, withPueued) {
		if servicePID(root, s.Name) == 0 {
			return false
		}
	}
	return true
}

// agentChecks are doctor's view: the agent, its services, and the grants.
func agentChecks(root mac.Root) []Check {
	var out []Check
	legacy := fileExists(launchAgentPath(pueuedLabel(root)))
	switch {
	case !agentRunning(root):
		out = append(out, Check{Name: "agent", Status: Fail, Detail: agentLabel(root) + " not running", Fix: "`outboard setup`"})
	default:
		var down, up []string
		for _, s := range wantServices(root, !legacy) {
			if servicePID(root, s.Name) == 0 {
				down = append(down, s.Name)
			} else {
				up = append(up, s.Name)
			}
		}
		if len(down) > 0 {
			out = append(out, Check{Name: "agent", Status: Fail, Detail: "not running: " + strings.Join(down, ", "),
				Fix: "see " + root.Path("agent.log") + " and the service's log; `outboard setup`"})
		} else {
			out = append(out, Check{Name: "agent", Status: OK, Detail: agentLabel(root) + " runs " + strings.Join(up, ", ")})
		}
	}
	if !managesDisplay(root) {
		return out
	}
	st, err := appGrants(root)
	switch {
	case err != nil:
		out = append(out, Check{Name: "permissions", Status: Fail, Detail: err.Error(), Fix: "`outboard setup`"})
	case legacy && st.ScreenRecording:
		out = append(out, Check{Name: "permissions", Status: Warn, Detail: st.detail() + "; pueued still runs from the legacy " + pueuedLabel(root),
			Fix: "`outboard setup` moves it under Outboard (when the queue is idle)"})
	case legacy:
		out = append(out, Check{Name: "permissions", Status: Warn, Detail: st.detail() + "; captures still use the legacy grant on pueued's keg path, which the next pueue upgrade drops",
			Fix: grantFix(root)})
	case !st.ScreenRecording:
		out = append(out, Check{Name: "permissions", Status: Fail, Detail: st.detail() + ": GUI captures come back blank", Fix: grantFixFor(root, st)})
	case !st.Accessibility:
		out = append(out, Check{Name: "permissions", Status: Warn, Detail: st.detail() + ": jobs can't drive UIs", Fix: grantFixFor(root, st)})
	case !st.localNetworkOn():
		out = append(out, Check{Name: "permissions", Status: Warn, Detail: st.detail() + ": apps under test can't reach devices on the LAN", Fix: grantFixFor(root, st)})
	default:
		out = append(out, Check{Name: "permissions", Status: OK, Detail: st.detail()})
	}
	return out
}
