package mac

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"time"
)

// Guarded are the commands that can start a build big enough to matter.
var Guarded = []string{"xcodebuild", "swift", "cargo"}

// Guard is what runs when one of them is called through ~/.outboard/shims,
// the first directory in PATH. Builds share the Mac freely; only when memory
// is nearly out does a new one wait for a while, because at that point macOS
// starts killing the builds that are already running. Then it becomes the
// real command.
func Guard(args []string) int {
	const guarded = "OUTBOARD_GUARDED" // constant, so Xcode's build plans stay valid
	name := filepath.Base(args[0])
	if os.Getenv(guarded) == "" && memoryLow() {
		pct, _ := memoryFree()
		fmt.Fprintf(os.Stderr, "outboard: the Mac is nearly out of memory (%d%% free); %s waits for up to 5 minutes\n", pct, name)
		for end := time.Now().Add(5 * time.Minute); memoryLow() && time.Now().Before(end); {
			// Not all at the same moment, once there is room again.
			time.Sleep(3*time.Second + time.Duration(rand.Int64N(int64(7*time.Second))))
		}
	}
	os.Setenv(guarded, "1")
	self, _ := os.Executable()
	me, _ := os.Stat(self)
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		p := filepath.Join(d, name)
		if st, err := os.Stat(p); err == nil && !os.SameFile(st, me) && executable(p) {
			err := syscall.Exec(p, args, os.Environ())
			fmt.Fprintf(os.Stderr, "outboard: %s: %v\n", p, err)
			return 126
		}
	}
	fmt.Fprintf(os.Stderr, "%s: command not found\n", name)
	return 127
}

func memoryLow() bool {
	pct, critical := memoryFree()
	return critical || pct < 10
}

// IsGuarded tells whether outboard was called under another command's name.
func IsGuarded(arg0 string) bool {
	return slices.Contains(Guarded, filepath.Base(arg0))
}
