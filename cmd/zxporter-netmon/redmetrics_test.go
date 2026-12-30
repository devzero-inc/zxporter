package main

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/devzero-inc/zxporter/internal/health"
	"github.com/devzero-inc/zxporter/internal/networkmonitor/redmetrics"
	"github.com/devzero-inc/zxporter/internal/networkmonitor/redmetrics/socketprobe"
	"github.com/devzero-inc/zxporter/internal/networkmonitor/redmetrics/tlsprobe"
)

type fakeProbe struct {
	attachErr error
	stats     socketprobe.Stats
	// synced is what SyncTLS was last given, and refuse makes it attach to none of it.
	synced []tlsprobe.Target
	refuse error
}

func (p *fakeProbe) SyncTLS(targets []tlsprobe.Target) (int, error) {
	p.synced = targets
	if p.refuse != nil {
		return 0, p.refuse
	}
	return len(targets), nil
}

func (p *fakeProbe) Attach() error { return p.attachErr }
func (p *fakeProbe) Close() error  { return nil }

func (p *fakeProbe) Stats() (socketprobe.Stats, error) { return p.stats, nil }

func (p *fakeProbe) Run(ctx context.Context, _ func(redmetrics.SocketEvent) bool) error {
	<-ctx.Done()
	return ctx.Err()
}

type fakeSink struct {
	enabled bool
}

func (s *fakeSink) EnableContainerRedMetrics(*redmetrics.Aggregator) { s.enabled = true }

func redMetricsStatus(t *testing.T, hm *health.HealthManager) health.ComponentStatus {
	t.Helper()
	status, ok := hm.GetStatus(health.ComponentContainerRedMetrics)
	require.True(t, ok, "the component must always be on the health report")
	return status
}

// Off is the default, and it is what makes every workload on the cluster show no
// request metrics, so the report has to say so and how to change it.
func TestStartContainerRedMetrics_ReportsDisabledWithTheRemediationWhenSwitchedOff(t *testing.T) {
	hm, sink := health.NewHealthManager(), &fakeSink{}

	startContainerRedMetrics(t.Context(), false, false, logr.Discard(), sink, nil, hm)()

	status := redMetricsStatus(t, hm)
	assert.Equal(t, health.HealthStatusHealthy, status.Status)
	assert.Equal(t, "disabled", status.Metadata["state"])
	assert.Contains(t, status.Metadata["remediation"], "config.containerRedMetrics")
	assert.False(t, sink.enabled)
}

func TestEnableContainerRedMetrics_ReportsTheStateTheProbeEndsUpIn(t *testing.T) {
	for _, tc := range []struct {
		name       string
		attachErr  error
		wantStatus health.HealthStatus
		wantState  string
		wantSink   bool
	}{
		{"attached when the probe attaches", nil, health.HealthStatusHealthy, "attached", true},
		{
			"unsupported but healthy when the kernel can't carry the probe",
			fmt.Errorf("%w: no BTF", socketprobe.ErrUnsupported),
			health.HealthStatusHealthy, "unsupported", false,
		},
		{"failed and unhealthy on any other attach error", errors.New("boom"), health.HealthStatusUnhealthy, "failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hm, sink := health.NewHealthManager(), &fakeSink{}

			enableContainerRedMetrics(t.Context(), logr.Discard(), sink, nil, hm, &fakeProbe{attachErr: tc.attachErr}, nil)()

			status := redMetricsStatus(t, hm)
			assert.Equal(t, tc.wantStatus, status.Status)
			assert.Equal(t, tc.wantState, status.Metadata["state"])
			assert.Equal(t, tc.wantSink, sink.enabled)
		})
	}
}

// The counts are totals since the probe attached, so each case is a second reading
// after one of 1000 read and 500 lost: only what the last minute added may count.
func TestCheckRedMetrics_DegradesOnlyWhenTheLastMinuteLostMoreThanOnePercent(t *testing.T) {
	first := socketprobe.Stats{Read: 1000, Lost: 500}
	for _, tc := range []struct {
		name       string
		now        socketprobe.Stats
		wantStatus health.HealthStatus
		wantLost   string
	}{
		{
			"healthy when nothing was lost since",
			socketprobe.Stats{Read: 2000, Lost: 500}, health.HealthStatusHealthy, "0",
		},
		{
			"healthy at exactly one percent",
			socketprobe.Stats{Read: 1990, Lost: 510}, health.HealthStatusHealthy, "10",
		},
		{
			"degraded above one percent",
			socketprobe.Stats{Read: 1980, Lost: 520}, health.HealthStatusDegraded, "20",
		},
		{
			"healthy on a node with no traffic",
			first, health.HealthStatusHealthy, "0",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hm := health.NewHealthManager()
			reportContainerRedMetrics(hm, health.HealthStatusHealthy, redMetricsAttached, "attached", "")

			got := checkRedMetrics(hm, &fakeProbe{stats: tc.now}, nil, first, "node-a", logr.Discard())

			assert.Equal(t, tc.now, got)
			status := redMetricsStatus(t, hm)
			assert.Equal(t, tc.wantStatus, status.Status)
			assert.Equal(t, tc.wantLost, status.Metadata["events_lost"])
			if tc.wantStatus == health.HealthStatusDegraded {
				assert.Contains(t, status.Message, "node-a lost 2.0%")
				assert.Contains(t, status.Metadata["remediation"], "limits.cpu")
			}
		})
	}
}

// A tick is already waiting when the probe stops. Whichever is handled first, the
// failure has to be what the report ends on.
func TestWatchContainerRedMetrics_EndsUnhealthyWhenTheProbeStopsWithAnError(t *testing.T) {
	for range 50 {
		hm := health.NewHealthManager()
		reportContainerRedMetrics(hm, health.HealthStatusHealthy, redMetricsAttached, "attached", "")
		stopped, tick := make(chan error, 1), make(chan time.Time, 1)
		stopped <- errors.New("ring buffer gone")
		tick <- time.Now()

		watchContainerRedMetrics(hm, &fakeProbe{}, nil, stopped, tick, "node-a", logr.Discard())

		status := redMetricsStatus(t, hm)
		require.Equal(t, health.HealthStatusUnhealthy, status.Status)
		require.Equal(t, redMetricsFailed, status.Metadata["state"])
		require.Contains(t, status.Message, "ring buffer gone")
	}
}

type fakeScanner struct {
	found tlsprobe.Discovery
	err   error
}

func (s fakeScanner) Scan() (tlsprobe.Discovery, error) { return s.found, s.err }

func TestCheckRedMetrics_ReportsWhetherHTTPSIsMeasured(t *testing.T) {
	target := tlsprobe.Target{LibraryPath: "/usr/lib/libssl.so.3"}
	found := tlsprobe.Discovery{Targets: []tlsprobe.Target{target}, Skipped: []tlsprobe.Skip{{Reason: "stripped"}}}

	for _, tc := range []struct {
		name          string
		scanner       tlsScanner
		refuse        error
		wantStatus    health.HealthStatus
		wantTLS       string
		wantLibraries string
		wantSynced    []tlsprobe.Target
	}{
		{"disabled when coverage is off", nil, nil, health.HealthStatusHealthy, "disabled", "", nil},
		{
			"attached when a library was found", fakeScanner{found: found}, nil,
			health.HealthStatusHealthy, "attached", "1", found.Targets,
		},
		{
			"attached on a node with no TLS library", fakeScanner{}, nil,
			health.HealthStatusHealthy, "attached", "0", nil,
		},
		{
			"degraded when nothing could be attached to", fakeScanner{found: found}, errors.New("no uprobes"),
			health.HealthStatusDegraded, "failed", "0", found.Targets,
		},
		{
			"degraded when the node can't be scanned", fakeScanner{err: errors.New("no /proc")}, nil,
			health.HealthStatusDegraded, "failed", "", nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hm, probe := health.NewHealthManager(), &fakeProbe{refuse: tc.refuse}
			reportContainerRedMetrics(hm, health.HealthStatusHealthy, redMetricsAttached, "attached", "")
			var tls *tlsCoverageSync
			if tc.scanner != nil {
				tls = &tlsCoverageSync{scanner: tc.scanner, logger: logr.Discard()}
			}

			checkRedMetrics(hm, probe, tls, socketprobe.Stats{}, "node-a", logr.Discard())

			status := redMetricsStatus(t, hm)
			assert.Equal(t, tc.wantStatus, status.Status)
			assert.Equal(t, redMetricsAttached, status.Metadata["state"])
			assert.Equal(t, tc.wantTLS, status.Metadata["tls"])
			assert.Equal(t, tc.wantLibraries, status.Metadata["tls_libraries"])
			assert.Equal(t, tc.wantSynced, probe.synced)
		})
	}
}
