//go:build !darwin

package mac

// The Mac side only runs on macOS; these stubs let the single binary build
// (and its unit tests run) on Linux.
func sysctlString(string) string { return "" }
func memFreePct() int            { return -1 }
