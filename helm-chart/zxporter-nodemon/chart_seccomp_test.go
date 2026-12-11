package zxporternodemon_test

import (
	"testing"

	"github.com/devzero-inc/zxporter/helm-chart/internal/charttest"
)

// RuntimeDefault does not get in nodemon's way: root + SYS_PTRACE only reads
// other processes' /proc/<pid>/{root,environ,exe}, which the kernel gates on
// capabilities, not on syscalls the profile filters. dcgm-exporter is
// privileged, so the runtime runs it Unconfined whatever the field says, but
// admission still checks the field.
func TestEveryPodRunsUnderAnAdmissibleSeccompProfile(t *testing.T) {
	charttest.AssertSeccompProfiles(t, platformSpec, []string{
		"DaemonSet/zxporter-nodemon",
		"DaemonSet/zxporter-nodemon-gpu",
		"DaemonSet/zxporter-nodemon-gpu-default-runtime",
	})
}
