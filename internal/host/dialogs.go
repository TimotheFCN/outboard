package host

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"outboard/internal/mac"
)

// Dialogs left on the Mac's screen: permission prompts, password dialogs,
// Gatekeeper alerts. macOS refuses synthetic clicks on all of them, from
// automation and from remote screen sharing alike, so they can't be answered
// remotely. `outboard prompts` says what each one is and which System
// Settings switch settles it (switches do accept remote clicks), and can
// close them. See docs/architecture.md ("macOS permissions").

// Dialog is one dialog on screen, as Outboard.app sees it (it holds Screen
// Recording and Accessibility, so it can read and capture system dialogs).
type Dialog struct {
	Owner      string    `json:"owner"`
	PID        int       `json:"pid"`
	Executable string    `json:"executable"`
	Window     int       `json:"window"`
	Bounds     []float64 `json:"bounds"`
	Texts      []string  `json:"texts"`
	Buttons    []string  `json:"buttons"`
	Screenshot string    `json:"screenshot,omitempty"`
	// Derived by outboard.
	App      string `json:"app,omitempty"`      // who is asking, when the text names it
	Kind     string `json:"kind"`               // e.g. "Local Network", "password", "Gatekeeper"
	Settings string `json:"settings,omitempty"` // System Settings URL that settles it
	Fix      string `json:"fix"`
}

// PromptsOptions is `outboard prompts`.
type PromptsOptions struct {
	Shots   bool `json:"shots,omitempty"`   // capture each dialog
	Dismiss bool `json:"dismiss,omitempty"` // close them (unanswered)
	Open    bool `json:"open,omitempty"`    // open the first dialog's System Settings pane on the Mac
}

// PromptsReport is what `outboard prompts` returns.
type PromptsReport struct {
	Dialogs   []Dialog `json:"dialogs"`
	Dismissed []string `json:"dismissed,omitempty"`
	Opened    string   `json:"opened,omitempty"`
	Note      string   `json:"note,omitempty"`
}

func promptShotsDir(root mac.Root) string { return root.Path("prompts") }

// listDialogs asks Outboard.app for the dialogs on screen.
func listDialogs(root mac.Root, shots bool) ([]Dialog, error) {
	var res struct {
		Prompts         []Dialog `json:"prompts"`
		ScreenRecording bool     `json:"screen_recording"`
		Accessibility   bool     `json:"accessibility"`
	}
	args := []string{"prompts"}
	if shots {
		os.MkdirAll(promptShotsDir(root), 0o755)
		cleanShots(promptShotsDir(root), 20)
		args = append(args, promptShotsDir(root))
	}
	if err := runApp(root, &res, args...); err != nil {
		return nil, err
	}
	for i := range res.Prompts {
		classify(&res.Prompts[i])
		if !res.Accessibility && len(res.Prompts[i].Texts) == 0 {
			res.Prompts[i].Fix += " (Outboard has no Accessibility, so the dialog's text is unreadable: `outboard doctor`)"
		}
	}
	return res.Prompts, nil
}

// cleanShots keeps the newest keep captures.
func cleanShots(dir string, keep int) {
	m, _ := filepath.Glob(filepath.Join(dir, "prompt-*.png"))
	if len(m) <= keep {
		return
	}
	sort.Slice(m, func(i, j int) bool {
		a, _ := os.Stat(m[i])
		b, _ := os.Stat(m[j])
		return a != nil && b != nil && a.ModTime().After(b.ModTime())
	})
	for _, f := range m[keep:] {
		os.Remove(f)
	}
}

var quotedName = regexp.MustCompile(`[“"]([^”"]{1,80})[”"]`)

// privacyKinds maps prompt wording (English) to its pane in System Settings
// → Privacy & Security. First match wins, so narrower phrases come first.
var privacyKinds = []struct{ match, kind, anchor string }{
	{"local network", "Local Network", "Privacy_LocalNetwork"},
	{"apple music", "Media & Apple Music", "Privacy_Media"},
	{"media library", "Media & Apple Music", "Privacy_Media"},
	{"downloads folder", "Files & Folders", "Privacy_FilesAndFolders"},
	{"documents folder", "Files & Folders", "Privacy_FilesAndFolders"},
	{"desktop folder", "Files & Folders", "Privacy_FilesAndFolders"},
	{"removable volume", "Files & Folders", "Privacy_FilesAndFolders"},
	{"network volume", "Files & Folders", "Privacy_FilesAndFolders"},
	{"data from other apps", "App Data", "Privacy_AllFiles"},
	{"full disk", "Full Disk Access", "Privacy_AllFiles"},
	{"record this computer", "Screen & System Audio Recording", "Privacy_ScreenCapture"},
	{"screen and system audio", "Screen & System Audio Recording", "Privacy_ScreenCapture"},
	{"screen recording", "Screen & System Audio Recording", "Privacy_ScreenCapture"},
	{"keystrokes", "Input Monitoring", "Privacy_ListenEvent"},
	{"input monitoring", "Input Monitoring", "Privacy_ListenEvent"},
	{"accessibility", "Accessibility (Device Control and Data Access)", "Privacy_Accessibility"},
	{"control this computer", "Accessibility (Device Control and Data Access)", "Privacy_Accessibility"},
	{"device control", "Accessibility (Device Control and Data Access)", "Privacy_Accessibility"},
	{"wants access to control", "Automation", "Privacy_Automation"},
	{"camera", "Camera", "Privacy_Camera"},
	{"microphone", "Microphone", "Privacy_Microphone"},
	{"contacts", "Contacts", "Privacy_Contacts"},
	{"calendar", "Calendars", "Privacy_Calendars"},
	{"reminders", "Reminders", "Privacy_Reminders"},
	{"photos", "Photos", "Privacy_Photos"},
	{"location", "Location Services", "Privacy_LocationServices"},
	{"bluetooth", "Bluetooth", "Privacy_Bluetooth"},
}

const cantClick = "macOS ignores remote and automated clicks on this dialog."

func classify(d *Dialog) {
	text := strings.Join(d.Texts, " ")
	low := strings.ToLower(text)
	if m := quotedName.FindStringSubmatch(text); m != nil {
		d.App = m[1]
	}
	who := d.App
	if who == "" {
		who = "the app it names"
	}
	switch d.Owner {
	case "SecurityAgent", "coreautha":
		d.Kind = "password"
		d.Fix = "a password or Touch ID dialog waits for a human: answer it at the Mac (typing works over Screen Sharing), or close it with `outboard prompts --dismiss`. " +
			"Something asked for admin rights mid-task; find what (the text says) and prefer a sudo-able setting at setup instead."
		return
	case "CoreServicesUIAgent":
		d.Kind = "Gatekeeper"
		d.Fix = "a quarantined download was opened. Remove the quarantine before launching (`xattr -dr com.apple.quarantine <app>`), then close this with `outboard prompts --dismiss`."
		return
	case "Install Command Line Developer Tools":
		d.Kind = "command line tools"
		d.Fix = "a /usr/bin developer tool ran without a selected Xcode. Close it with `outboard prompts --dismiss`; jobs get DEVELOPER_DIR from .outboard.json (\"xcode\")."
		return
	}
	for _, k := range privacyKinds {
		if strings.Contains(low, k.match) {
			d.Kind = k.kind
			d.Settings = settingsPrivacy + k.anchor
			d.Fix = cantClick + " Settle it in System Settings → Privacy & Security → " + k.kind + ": switch " + who +
				" on (or leave it off to deny), then close the dialog with `outboard prompts --dismiss`. `outboard prompts --open` opens that pane on the Mac."
			if who == "t3" || strings.HasPrefix(d.App, "t3") {
				d.Fix += " It is T3 Code's own process asking: an agent session on this Mac touched it directly. Run GUI and device work through the gui lane, which runs as Outboard and already holds its grants."
			}
			return
		}
	}
	d.Kind = "system dialog"
	d.Fix = cantClick + " Read its text (or `outboard prompts --shots` and pull the capture), answer it at the Mac or in System Settings, or close it with `outboard prompts --dismiss`."
}

// Prompts lists the dialogs on screen and optionally closes them or opens
// the pane that settles the first one.
func Prompts(root mac.Root, o PromptsOptions) (*PromptsReport, error) {
	if !managesDisplay(root) {
		return &PromptsReport{Note: "dev root: only the live root's Outboard.app can see the screen"}, nil
	}
	ds, err := listDialogs(root, o.Shots)
	if err != nil {
		return nil, err
	}
	r := &PromptsReport{Dialogs: ds}
	if r.Dialogs == nil {
		r.Dialogs = []Dialog{}
	}
	if o.Open {
		for _, d := range ds {
			if d.Settings != "" {
				run(10*time.Second, "/usr/bin/open", d.Settings)
				r.Opened = d.Settings
				break
			}
		}
	}
	if o.Dismiss {
		// The process drawing the dialog goes; launchd starts it again on
		// demand. The request counts as unanswered (asked again next time),
		// or as denied: check the switch in System Settings either way.
		seen := map[int]bool{}
		for _, d := range ds {
			if seen[d.PID] {
				continue
			}
			seen[d.PID] = true
			if err := syscall.Kill(d.PID, syscall.SIGTERM); err != nil {
				r.Dismissed = append(r.Dismissed, fmt.Sprintf("%s (pid %d): %v", d.Owner, d.PID, err))
				continue
			}
			r.Dismissed = append(r.Dismissed, fmt.Sprintf("%s (pid %d)", d.Owner, d.PID))
		}
		if len(seen) > 0 {
			r.Note = "closed unanswered. If the app asks again, the dialog comes back: settle it with the System Settings switch instead."
		}
	}
	return r, nil
}

// dialogsCheck is doctor's view: dialogs on screen cover gui-lane captures
// and mean something is waiting on a human.
func dialogsCheck(root mac.Root) Check {
	ds, err := listDialogs(root, false)
	if err != nil {
		return Check{Name: "dialogs", Status: Warn, Detail: "can't list: " + err.Error()}
	}
	if len(ds) == 0 {
		return Check{Name: "dialogs", Status: OK, Detail: "no permission or password dialogs on screen"}
	}
	var parts []string
	for _, d := range ds {
		s := d.Kind
		if d.App != "" {
			s += " for " + d.App
		}
		parts = append(parts, s)
	}
	return Check{Name: "dialogs", Status: Warn, Detail: fmt.Sprintf("%d on screen: %s", len(ds), strings.Join(parts, "; ")),
		Fix: "`outboard prompts` says how to settle each; `outboard prompts --dismiss` closes them"}
}
