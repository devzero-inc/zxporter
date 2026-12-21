package goheap

import (
	"os"
	"path/filepath"
	"strings"
)

// InHostPIDNamespace reports whether procRoot (normally /proc) shows the
// host's initial pid namespace. The probe keys each record by the pid the
// kernel sees in that namespace, which equals the pid nodemon reads from
// /proc only when nodemon shares it. On a node that is itself a container
// (kind, k3d) hostPID gives nodemon the node container's namespace instead,
// so the probe attaches and counts GC cycles that never match a process.
//
// Kernel threads live only in the initial namespace, and kthreadd is always
// its pid 2, so /proc/2/comm reads "kthreadd" there and nowhere else.
func InHostPIDNamespace(procRoot string) bool {
	comm, err := os.ReadFile(filepath.Join(procRoot, "2", "comm"))
	return err == nil && strings.TrimSpace(string(comm)) == "kthreadd"
}
