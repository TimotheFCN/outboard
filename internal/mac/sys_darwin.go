package mac

import (
	"syscall"
	"unsafe"
)

// memoryFree is how much memory the kernel could still hand out, in percent
// (what `memory_pressure` prints), and whether it calls the pressure critical.
func memoryFree() (percent int, critical bool) {
	v, err := syscall.SysctlUint32("kern.memorystatus_level")
	if err != nil {
		return 100, false
	}
	p, _ := syscall.SysctlUint32("kern.memorystatus_vm_pressure_level")
	return int(v), p == 4
}

// limitProcesses keeps some of the processes macOS allows a user out of this
// job's reach: one that starts programs without end would otherwise stop every
// agent from starting any, and SSH too.
func limitProcesses() {
	const nproc = 7 // RLIMIT_NPROC
	var l syscall.Rlimit
	if syscall.Getrlimit(nproc, &l) == nil && l.Cur > 2000 {
		l.Cur -= 800
		syscall.Setrlimit(nproc, &l)
	}
}

// clone copies a file or a whole directory at once, copy-on-write: a second
// or two for a node_modules that `cp -c` takes ten to walk. dst must not exist.
func clone(src, dst string) error {
	s, err := syscall.BytePtrFromString(src)
	if err != nil {
		return err
	}
	d, err := syscall.BytePtrFromString(dst)
	if err != nil {
		return err
	}
	const clonefileat, atFdcwd = 462, -2
	fd := atFdcwd
	_, _, e := syscall.Syscall6(clonefileat, uintptr(fd), uintptr(unsafe.Pointer(s)), uintptr(fd), uintptr(unsafe.Pointer(d)), 0, 0)
	if e != 0 {
		return e
	}
	return nil
}
