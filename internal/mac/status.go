package mac

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"outboard/internal/proto"
)

// Status is what `outboard status` shows: is the Mac fine, what runs on it,
// and does something on its screen wait for a person.
type Status struct {
	Version     string        `json:"version"`
	Problems    []string      `json:"problems"`
	MemoryFree  int           `json:"memory_free_percent"`
	DiskFreeGB  int           `json:"disk_free_gb"`
	Load        float64       `json:"load"`
	Cores       int           `json:"cores"`
	Jobs        []*proto.Info `json:"jobs"`             // running
	Screen      string        `json:"screen,omitempty"` // the job that holds it
	Simulators  []string      `json:"simulators"`       // booted
	Dialogs     []Dialog      `json:"dialogs"`          // on screen
	Permissions Permissions   `json:"permissions"`
	T3Wrapped   bool          `json:"t3_behind_outboard"`
}

// Permissions are Outboard.app's grants, as the app sees them.
type Permissions struct {
	ScreenRecording bool `json:"screen_recording"`
	Accessibility   bool `json:"accessibility"`
	FullDiskAccess  bool `json:"full_disk_access"`
}

// controlPane is what System Settings calls the permission to control apps.
var controlPane = sync.OnceValue(func() string {
	v, _ := output(5*time.Second, "/usr/bin/sw_vers", "-productVersion")
	var major, minor int
	fmt.Sscanf(v, "%d.%d", &major, &minor)
	switch {
	case major > 27 || major == 27 && minor >= 3:
		return "System & App Protection Override"
	case major == 27:
		return "Device Control and Data Access"
	}
	return "Accessibility"
})

// Missing names the switches that are off, as System Settings does.
func (p Permissions) Missing() []string {
	var off []string
	for _, x := range []struct {
		on   bool
		name string
	}{
		{p.ScreenRecording, "Screen & System Audio Recording"},
		{p.Accessibility, controlPane()},
		{p.FullDiskAccess, "Full Disk Access"},
	} {
		if !x.on {
			off = append(off, x.name)
		}
	}
	return off
}

func (r Root) Status() *Status {
	s := &Status{Version: proto.Version, Problems: []string{}, Cores: runtime.NumCPU(), Jobs: []*proto.Info{}, Simulators: []string{}, Dialogs: []Dialog{}}
	problem := func(format string, a ...any) { s.Problems = append(s.Problems, fmt.Sprintf(format, a...)) }

	var wg sync.WaitGroup
	var perr, derr error
	var locked, wrapped, hasT3 bool
	for _, f := range []func(){
		func() { perr = r.App(&s.Permissions, "status") },
		func() { s.Dialogs, derr = r.Dialogs() },
		func() { s.Simulators = append(s.Simulators, bootedSimulators()...) },
		func() { locked = ScreenLocked() },
		func() { hasT3, wrapped = Exists(T3Plist()), r.T3Wrapped() },
	} {
		wg.Add(1)
		go func() { defer wg.Done(); f() }()
	}
	for _, j := range r.Jobs() {
		if j.Running {
			s.Jobs = append(s.Jobs, j)
		}
	}
	if h, err := r.ScreenHolder(); err == nil {
		s.Screen = h.ID
	}
	s.MemoryFree, _ = memoryFree()
	s.DiskFreeGB = int(FreeGB(r.Dir))
	if out, err := output(2*time.Second, "/usr/sbin/sysctl", "-n", "vm.loadavg"); err == nil {
		if f := strings.Fields(strings.Trim(out, "{} ")); len(f) > 0 {
			s.Load, _ = strconv.ParseFloat(strings.Replace(f[0], ",", ".", 1), 64)
		}
	}
	wg.Wait()

	s.T3Wrapped = wrapped
	switch {
	case perr != nil:
		problem("%v", perr)
	case derr != nil:
		problem("cannot see the screen: %v", derr)
	}
	if off := s.Permissions.Missing(); perr == nil && len(off) > 0 {
		problem("Outboard.app lacks a permission, so what needs it fails or opens a dialog: a person must allow it in System Settings → Privacy & Security → %s", strings.Join(off, ", "))
	}
	if locked {
		problem("the Mac's screen is locked: apps cannot be seen or controlled until its user logs in (`outboard setup` turns the lock off)")
	}
	if hasT3 && !wrapped && r.Suffix() == "" {
		problem("T3 Code has not restarted since setup, so its agents here lack Outboard's permissions: until `outboard setup` restarts it, they see and control Mac apps through `outboard run --no-sync -- agent-device …`")
	}
	if memoryLow() {
		problem("memory is nearly out: new builds wait a little for running ones")
	}
	if s.DiskFreeGB < minFreeGB {
		problem("only %d GB of disk left", s.DiskFreeGB)
	}
	return s
}

// ScreenLocked reports the lock screen covering everything.
func ScreenLocked() bool {
	out, _ := output(5*time.Second, "/usr/sbin/ioreg", "-n", "Root", "-d1")
	return strings.Contains(out, `"CGSSessionScreenIsLocked"=Yes`)
}

func bootedSimulators() []string {
	var names []string
	for _, set := range []string{"", filepath.Join(Home(), ".simlock/devices/ios")} {
		args := []string{"simctl"}
		if set != "" {
			if !Exists(set) {
				continue
			}
			args = append(args, "--set", set)
		}
		out, _ := output(20*time.Second, "/usr/bin/xcrun", append(args, "list", "devices", "booted", "-j")...)
		var v struct {
			Devices map[string][]struct{ UDID, Name string }
		}
		json.Unmarshal([]byte(out), &v)
		for runtime, ds := range v.Devices {
			_, runtime, _ = strings.Cut(runtime, "SimRuntime.")
			for _, d := range ds {
				n := fmt.Sprintf("%s (%s) %s", d.Name, runtime, d.UDID)
				if set == "" {
					n += ", booted without Simlock"
				}
				names = append(names, n)
			}
		}
	}
	return names
}

// ---- dialogs ----

// Dialog is a system dialog on the Mac's screen: a permission request, a
// password, a warning about a download. macOS ignores automated and remote
// clicks on them, so they stay until a person acts.
type Dialog struct {
	Owner   string   `json:"owner"`
	PID     int      `json:"pid"`
	Texts   []string `json:"texts"`
	Buttons []string `json:"buttons"`
	Fix     string   `json:"fix"`
}

func (r Root) Dialogs() ([]Dialog, error) {
	var v struct{ Prompts []Dialog }
	if err := r.App(&v, "prompts"); err != nil {
		return nil, err
	}
	for i := range v.Prompts {
		v.Prompts[i].Fix = dialogFix(v.Prompts[i])
	}
	return append([]Dialog{}, v.Prompts...), nil
}

var quoted = regexp.MustCompile(`[“"]([^”"]{1,80})[”"]`)

// panes maps the wording of a permission request to its switch in System
// Settings, which does accept remote clicks. Narrower phrases come first.
var panes = [][2]string{
	{"local network", "Local Network"},
	{"apple music", "Media & Apple Music"}, {"media library", "Media & Apple Music"},
	{"downloads folder", "Files & Folders"}, {"documents folder", "Files & Folders"}, {"desktop folder", "Files & Folders"},
	{"removable volume", "Files & Folders"}, {"network volume", "Files & Folders"},
	{"data from other apps", "Full Disk Access"}, {"full disk", "Full Disk Access"},
	{"record this computer", "Screen & System Audio Recording"}, {"screen and system audio", "Screen & System Audio Recording"}, {"screen recording", "Screen & System Audio Recording"},
	{"keystrokes", "Input Monitoring"}, {"input monitoring", "Input Monitoring"},
	{"accessibility", ""}, {"control this computer", ""}, {"device control", ""}, {"protection override", ""}, // controlPane
	{"wants access to control", "Automation"},
	{"camera", "Camera"}, {"microphone", "Microphone"}, {"contacts", "Contacts"}, {"calendar", "Calendars"},
	{"reminders", "Reminders"}, {"photos", "Photos"}, {"location", "Location Services"}, {"bluetooth", "Bluetooth"},
}

func dialogFix(d Dialog) string {
	text := strings.Join(d.Texts, " ")
	switch d.Owner {
	case "SecurityAgent", "coreautha":
		return "a person must type the password (Screen Sharing works for that), or the command that asks should use sudo instead"
	case "CoreServicesUIAgent":
		return "the app was downloaded: run `xattr -dr com.apple.quarantine` on it before opening it"
	}
	who := "the app"
	if m := quoted.FindStringSubmatch(text); m != nil {
		who = m[1]
	}
	low := strings.ToLower(text)
	for _, p := range panes {
		if strings.Contains(low, p[0]) {
			if p[1] == "" {
				p[1] = controlPane()
			}
			return "a person must switch " + who + " on in System Settings → Privacy & Security → " + p[1] + " (this works over Screen Sharing; the dialog itself doesn't)"
		}
	}
	return "a person must answer it at the Mac"
}

// ---- text ----

func (s *Status) String() string {
	var b strings.Builder
	line := func(format string, a ...any) { fmt.Fprintf(&b, format+"\n", a...) }
	if len(s.Problems) == 0 && len(s.Dialogs) == 0 {
		line("Ready.")
	}
	for _, p := range s.Problems {
		line("! %s", p)
	}
	for _, d := range s.Dialogs {
		text := strings.TrimSpace(strings.Join(d.Texts, " "))
		if text == "" {
			text = "(from " + d.Owner + ", its text cannot be read)"
		}
		line("! A dialog is open on the Mac: %s", text)
		line("    %s", d.Fix)
		line("    `sudo kill -9 %d` on the Mac closes it unanswered; it closes by itself after an hour", d.PID)
	}
	line("Memory %d%% free, disk %d GB free, load %.1f on %d cores", s.MemoryFree, s.DiskFreeGB, s.Load, s.Cores)
	if len(s.Jobs) > 0 {
		line("Jobs:")
	}
	for _, j := range s.Jobs {
		extra := ""
		if j.ID == s.Screen {
			extra = ", has the screen"
		}
		line("  %s  %s, from %s:%s%s", j.ID, firstLine(j.Command), j.Client, j.Path, extra)
		line("          for %s", time.Since(j.Started).Round(time.Second))
	}
	if len(s.Simulators) > 0 {
		line("Simulators:")
	}
	for _, n := range s.Simulators {
		line("  %s", n)
	}
	return strings.TrimRight(b.String(), "\n")
}
