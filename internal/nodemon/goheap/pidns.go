package goheap

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
)

// pfKthread is PF_KTHREAD (include/linux/sched.h), set in a task's flags
// for kernel threads only.
const pfKthread = 0x00200000

// InHostPIDNamespace reports whether procRoot (normally /proc) shows the
// host's initial pid namespace. The probe keys each record by the pid the
// kernel sees in that namespace, which equals the pid nodemon reads from
// /proc only when nodemon shares it. On a node that is itself a container
// (kind, k3d) hostPID gives nodemon the node container's namespace instead,
// so the probe attaches and counts GC cycles that never match a process.
//
// Kernel threads live only in the initial namespace, and kthreadd is always
// its pid 2. So pid 2 must be named kthreadd and carry PF_KTHREAD, which no
// user process can set: a process merely named kthreadd does not pass.
func InHostPIDNamespace(procRoot string) bool {
	b, err := os.ReadFile(filepath.Join(procRoot, "2", "stat"))
	if err != nil {
		return false
	}
	// "2 (kthreadd) S 0 0 0 0 -1 <flags> ...": flags is field 9.
	open, closing := bytes.IndexByte(b, '('), bytes.LastIndexByte(b, ')')
	if open < 0 || closing < open || string(b[open+1:closing]) != "kthreadd" {
		return false
	}
	fields := bytes.Fields(b[closing+1:])
	const flagsField = 9 - 3 // fields[0] is field 3, state
	if len(fields) <= flagsField {
		return false
	}
	flags, err := strconv.ParseUint(string(fields[flagsField]), 10, 64)
	return err == nil && flags&pfKthread != 0
}
