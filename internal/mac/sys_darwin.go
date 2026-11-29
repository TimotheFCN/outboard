package mac

import "syscall"

func sysctlString(name string) string {
	s, err := syscall.Sysctl(name)
	if err != nil {
		return ""
	}
	return s
}

// memFreePct is the kernel's "System-wide memory free percentage" (what
// memory_pressure prints); low values mean real pressure.
func memFreePct() int {
	v, err := syscall.SysctlUint32("kern.memorystatus_level")
	if err != nil {
		return -1
	}
	return int(v)
}
