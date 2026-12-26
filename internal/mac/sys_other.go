//go:build !darwin

package mac

import "os/exec"

// The Mac side runs on macOS only; these let it build, and its tests run, on
// Linux.
func memoryFree() (int, bool)     { return 100, false }
func clone(src, dst string) error { return exec.Command("cp", "-a", src, dst).Run() }

func limitProcesses() {}
