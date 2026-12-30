package socketprobe

import "testing"

// kretprobeMaxActiveMax is KRETPROBE_MAXACTIVE_MAX in the kernel's trace_kprobe.c. A
// larger pool fails the attach with EINVAL.
const kretprobeMaxActiveMax = 4096

func TestRetprobePoolIsNotLargerThanTheKernelAccepts(t *testing.T) {
	if retprobeMaxActive > kretprobeMaxActiveMax {
		t.Fatalf("retprobeMaxActive is %d, the kernel accepts at most %d", retprobeMaxActive, kretprobeMaxActiveMax)
	}
}
