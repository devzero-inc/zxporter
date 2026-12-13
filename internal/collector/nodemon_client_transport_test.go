package collector

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/go-logr/logr"
)

// blackholedNodemonURL points at TEST-NET-1 (RFC 5737), an address reserved
// for documentation that no network routes: a SYN sent there is dropped, so
// the connect hangs exactly like a nodemon pod behind a network policy that
// drops cross-node pod traffic.
const blackholedNodemonURL = "http://192.0.2.1:6061"

// testNodemonRequestTimeout is well above nodemonConnectTimeout, so a test
// can tell which of the two ended a call.
const testNodemonRequestTimeout = 10 * time.Second

func TestNewNodemonClient_UnreachablePodFailsAtTheConnectTimeoutNotTheRequestTimeout(t *testing.T) {
	t.Parallel()
	client := NewNodemonClient(nil, defaultNamespace, logr.Discard(), testNodemonRequestTimeout)

	start := time.Now()
	_, err := client.fetchContainerMetrics(t.Context(), testDirectEndpoint(client, blackholedNodemonURL))
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("fetch from blackholed address %s succeeded; expected a connect timeout", blackholedNodemonURL)
	}
	var netErr net.Error
	if !errors.As(err, &netErr) || !netErr.Timeout() {
		// Some sandboxes reject the route outright (no default route) instead
		// of dropping the SYN; that returns at once and proves nothing here.
		t.Skipf("host rejected %s without a timeout (%v); cannot simulate a dropped SYN", blackholedNodemonURL, err)
	}
	if elapsed >= testNodemonRequestTimeout/2 {
		t.Fatalf("unreachable pod took %s to fail; want about nodemonConnectTimeout (%s), well under the request timeout (%s)",
			elapsed, nodemonConnectTimeout, testNodemonRequestTimeout)
	}
	t.Logf("unreachable pod failed after %s (connect timeout %s, request timeout %s)",
		elapsed, nodemonConnectTimeout, testNodemonRequestTimeout)
}

func TestNewNodemonClient_SlowPodRespondingAfterTheConnectTimeoutStillSucceeds(t *testing.T) {
	t.Parallel()
	want := []UnifiedContainerMetric{{NodeName: "node-1", Namespace: "default", Pod: "p", Container: "c", CPUUsageNanoCores: 42}}
	// Answering later than nodemonConnectTimeout, but before the request
	// timeout: a large node whose nodemon is slow to build its response.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(nodemonConnectTimeout + 500*time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(want)
	}))
	defer srv.Close()

	client := NewNodemonClient(nil, defaultNamespace, logr.Discard(), testNodemonRequestTimeout)
	got, err := client.fetchContainerMetrics(t.Context(), testDirectEndpoint(client, srv.URL))
	if err != nil {
		t.Fatalf("slow but reachable pod failed: %v", err)
	}
	if len(got) != 1 || got[0].Pod != "p" || got[0].CPUUsageNanoCores != 42 {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
