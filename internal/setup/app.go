package setup

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"html"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"outboard/app"
	"outboard/internal/mac"
	"outboard/internal/proto"
)

// ---- the signature ----

// macOS ties a permission to an app's id and certificate. Outboard.app is
// signed with a certificate of its own, made once and kept in a keychain under
// ~/.outboard-secrets, so the permissions survive every rebuild. (An unsigned
// app would lose them each time.) The certificate needs no trust, so making it
// asks nothing.
func secrets(name string) string { return filepath.Join(mac.Home(), ".outboard-secrets", name) }

const certName = "outboard local signing"

func security(args ...string) (string, error) {
	return run(30*time.Second, "/usr/bin/security", args...)
}

// signingIdentity returns the certificate's hash, making it if there is none.
func signingIdentity(create bool) (string, error) {
	keychain, passFile := secrets("signing.keychain-db"), secrets("signing.pass")
	if !mac.Exists(keychain) {
		if !create {
			return "", errors.New("no certificate yet")
		}
		if err := newIdentity(keychain, passFile); err != nil {
			os.Remove(keychain)
			return "", err
		}
	}
	pw, err := os.ReadFile(passFile)
	if err != nil {
		return "", err
	}
	if _, err := security("unlock-keychain", "-p", strings.TrimSpace(string(pw)), keychain); err != nil {
		return "", err
	}
	out, err := security("find-identity", "-p", "codesigning", keychain)
	if m := regexp.MustCompile(`([0-9A-F]{40}) "` + certName + `"`).FindStringSubmatch(out); m != nil {
		return m[1], nil
	}
	return "", fmt.Errorf("no certificate in %s: %v", keychain, err)
}

func newIdentity(keychain, passFile string) error {
	if err := os.MkdirAll(filepath.Dir(keychain), 0o700); err != nil {
		return err
	}
	b := make([]byte, 24)
	rand.Read(b)
	pw := hex.EncodeToString(b)
	if err := os.WriteFile(passFile, []byte(pw+"\n"), 0o600); err != nil {
		return err
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return err
	}
	serial, _ := rand.Int(rand.Reader, big.NewInt(1<<62))
	c := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: certName},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(30, 0, 0),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageCodeSigning},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, c, c, &key.PublicKey, key)
	if err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(filepath.Dir(keychain), "new-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	kf, cf := filepath.Join(tmp, "key.pem"), filepath.Join(tmp, "cert.pem")
	os.WriteFile(kf, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600)
	os.WriteFile(cf, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	for _, args := range [][]string{
		{"create-keychain", "-p", pw, keychain},
		{"set-keychain-settings", keychain}, // never lock by itself
		{"unlock-keychain", "-p", pw, keychain},
		{"import", kf, "-k", keychain, "-T", "/usr/bin/codesign"},
		{"import", cf, "-k", keychain},
		{"set-key-partition-list", "-S", "apple-tool:,apple:,codesign:", "-s", "-k", pw, keychain}, // no prompt when signing
	} {
		if _, err := security(args...); err != nil {
			return fmt.Errorf("security %s: %w", args[0], err)
		}
	}
	return nil
}

// ---- the app ----

func bundleID(r mac.Root) string { return "dev.outboard.agent" + r.Suffix() }

func infoPlist(r mac.Root) string {
	name := "Outboard"
	if r.Suffix() != "" {
		name += " (" + r.Suffix()[1:] + ")"
	}
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>CFBundleIdentifier</key><string>` + bundleID(r) + `</string>
  <key>CFBundleName</key><string>` + name + `</string>
  <key>CFBundleDisplayName</key><string>` + name + `</string>
  <key>CFBundleExecutable</key><string>Outboard</string>
  <key>CFBundlePackageType</key><string>APPL</string>
  <key>CFBundleVersion</key><string>2</string>
  <key>CFBundleShortVersionString</key><string>2</string>
  <key>LSMinimumSystemVersion</key><string>14.0</string>
  <key>LSUIElement</key><true/>
  <key>NSLocalNetworkUsageDescription</key><string>Agents test apps and servers on your network.</string>
  <key>NSBonjourServices</key><array><string>_outboard-probe._tcp</string></array>
  <key>NSAppleEventsUsageDescription</key><string>Agents control the apps they test.</string>
  <key>NSCameraUsageDescription</key><string>Agents test apps that use the camera.</string>
  <key>NSMicrophoneUsageDescription</key><string>Agents test apps that use the microphone.</string>
</dict>
</plist>
`
}

func hash(parts ...[]byte) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write(p)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func appDir(r mac.Root) string  { return r.Path("Outboard.app") }
func display(r mac.Root) string { return r.Path("libexec", "outboard-display") }

// built compares what something was built from with what this version has.
func built(product, want string) bool {
	b, _ := os.ReadFile(product + ".built-from")
	return string(b) == want && mac.Exists(product)
}

func clang(src []byte, out string, frameworks ...string) error {
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "outboard-build-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	m := filepath.Join(tmp, "main.m")
	if err := os.WriteFile(m, src, 0o644); err != nil {
		return err
	}
	args := []string{"clang", "-fobjc-arc", "-O2", "-o", out + ".new", m}
	for _, f := range frameworks {
		args = append(args, "-framework", f)
	}
	if _, err := run(3*time.Minute, "/usr/bin/xcrun", args...); err != nil {
		return err
	}
	return os.Rename(out+".new", out)
}

func appWant(r mac.Root, cert string) string {
	return hash(app.Agent, []byte(infoPlist(r)), []byte(cert))
}

func appBuilt(r mac.Root) bool {
	cert, err := signingIdentity(false)
	return err == nil && built(appDir(r), appWant(r, cert)) && ok("/usr/bin/codesign", "--verify", "--strict", appDir(r))
}

func buildApp(r mac.Root) error {
	cert, err := signingIdentity(true)
	if err != nil {
		return err
	}
	stage := appDir(r) + ".new"
	os.RemoveAll(stage)
	defer os.RemoveAll(stage)
	if err := clang(app.Agent, filepath.Join(stage, "Contents/MacOS/Outboard"), "Foundation", "CoreGraphics", "ApplicationServices", "Network"); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(stage, "Contents/Info.plist"), []byte(infoPlist(r)), 0o644); err != nil {
		return err
	}
	if _, err := run(time.Minute, "/usr/bin/codesign", "--force", "--sign", cert, "--keychain", secrets("signing.keychain-db"), stage); err != nil {
		return err
	}
	// The old one stays: T3 Code may still run behind it, and would lose its
	// permissions if it were gone.
	old := appDir(r) + ".old"
	os.RemoveAll(old)
	if mac.Exists(appDir(r)) {
		if err := os.Rename(appDir(r), old); err != nil {
			return err
		}
	}
	if err := os.Rename(stage, appDir(r)); err != nil {
		return err
	}
	return os.WriteFile(appDir(r)+".built-from", []byte(appWant(r, cert)), 0o644)
}

// ---- what it runs ----

func displayRev() string { return hash(app.Display) }

func buildDisplay(r mac.Root) error {
	if err := clang(app.Display, display(r), "Foundation", "CoreGraphics", "IOKit"); err != nil {
		return err
	}
	return os.WriteFile(display(r)+".built-from", []byte(displayRev()), 0o644)
}

type service struct {
	Name string            `json:"name"`
	Argv []string          `json:"argv"`
	Log  string            `json:"log"`
	Env  map[string]string `json:"env,omitempty"`
	Rev  string            `json:"rev,omitempty"` // a new one restarts the service
}

func servicesJSON(r mac.Root) string {
	s := []service{{
		Name: "outboard", Argv: []string{binary(r), "mac", "service"}, Log: r.Path("service.log"),
		Env: map[string]string{"OUTBOARD_HOME": r.Dir},
	}}
	if r.Suffix() == "" { // the Mac has one screen
		s = append(s, service{Name: "display", Argv: []string{display(r)}, Log: r.Path("display.log"), Rev: displayRev()})
	}
	b, _ := json.MarshalIndent(map[string]any{"services": s}, "", "  ")
	return string(b) + "\n"
}

func agentPlistPath(r mac.Root) string {
	return filepath.Join(mac.Home(), "Library/LaunchAgents", bundleID(r)+".plist")
}

// agentPlist never changes between versions: macOS announces a changed one as
// a new background item.
func agentPlist(r mac.Root) string {
	s := func(v string) string { return "<string>" + html.EscapeString(v) + "</string>" }
	return `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>` + s(bundleID(r)) + `
  <key>ProgramArguments</key>
  <array>
    ` + s(r.AppExec()) + `
  </array>
  <key>RunAtLoad</key><true/>
  <key>StandardOutPath</key>` + s(r.Path("agent.log")) + `
  <key>StandardErrorPath</key>` + s(r.Path("agent.log")) + `
  <key>AssociatedBundleIdentifiers</key>` + s(bundleID(r)) + `
  <key>EnvironmentVariables</key>
  <dict>
    <key>OUTBOARD_HOME</key>` + s(r.Dir) + `
  </dict>
  <key>ExitTimeOut</key><integer>30</integer>
  <key>KeepAlive</key><true/>
  <key>LimitLoadToSessionType</key><string>Aqua</string>
  <key>ProcessType</key><string>Interactive</string>
</dict>
</plist>
`
}

func domain(label string) string { return fmt.Sprintf("gui/%d/%s", os.Getuid(), label) }

func launchctl(args ...string) (string, error) { return run(20*time.Second, "/bin/launchctl", args...) }

// load (re)starts a LaunchAgent from its file.
func load(label, plist string) error {
	launchctl("bootout", domain(label))
	var err error
	for i := 0; i < 40; i++ { // bootout returns before the old one has left
		if _, err = launchctl("bootstrap", fmt.Sprintf("gui/%d", os.Getuid()), plist); err == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return fmt.Errorf("%w (is %s logged in on the Mac's screen?)", err, os.Getenv("USER"))
}

func agentRight(r mac.Root) bool {
	p, _ := os.ReadFile(agentPlistPath(r))
	s, _ := os.ReadFile(r.Path("agent", "services.json"))
	return string(p) == agentPlist(r) && string(s) == servicesJSON(r) && serving(r)
}

// serving asks the service for something only a working one can do.
func serving(r mac.Root) bool {
	var p mac.Permissions
	return r.App(&p, "status") == nil
}

func startAgent(r mac.Root, restart bool) error {
	if err := write(r.Path("agent", "services.json"), servicesJSON(r)); err != nil {
		return err
	}
	p, _ := os.ReadFile(agentPlistPath(r))
	_, err := launchctl("print", domain(bundleID(r)))
	if restart || err != nil || string(p) != agentPlist(r) {
		if err := write(agentPlistPath(r), agentPlist(r)); err != nil {
			return err
		}
		if err := load(bundleID(r), agentPlistPath(r)); err != nil {
			return err
		}
	} else if _, err := launchctl("kill", "HUP", domain(bundleID(r))); err != nil {
		return err
	}
	for i := 0; i < 100; i++ {
		time.Sleep(200 * time.Millisecond)
		if serving(r) {
			return nil
		}
	}
	return errors.New("Outboard's service did not start; see " + r.Path("agent.log") + " and service.log")
}

// ---- this version on the Mac ----

func binary(r mac.Root) string { return r.Path("bin", proto.Version, "outboard") }

func link() string { return filepath.Join(mac.Home(), ".local/bin/outboard") }

func linked(r mac.Root) bool {
	t, _ := os.Readlink(link())
	if t != binary(r) || !mac.Exists(t) {
		return false
	}
	for _, g := range mac.Guarded {
		if t, _ := os.Readlink(r.Path("shims", g)); t != link() {
			return false
		}
	}
	return true
}

func linkBinary(r mac.Root) error {
	if err := copySelf(r); err != nil {
		return err
	}
	if r.Suffix() != "" {
		return nil
	}
	if err := symlink(binary(r), link()); err != nil {
		return err
	}
	for _, g := range mac.Guarded {
		if err := symlink(link(), r.Path("shims", g)); err != nil {
			return err
		}
	}
	return nil
}

func copySelf(r mac.Root) error {
	self, err := os.Executable()
	if err != nil || self == binary(r) {
		return err
	}
	b, err := os.ReadFile(self)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(binary(r)), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(binary(r)+".new", b, 0o755); err != nil {
		return err
	}
	return os.Rename(binary(r)+".new", binary(r))
}
