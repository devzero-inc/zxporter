package redmetrics

import (
	"testing"
	"time"
)

// A TLS-covered connection is observed where the application hands its bytes to its
// TLS library rather than on the socket, so it arrives at the aggregator as a
// different pair of syscall paths carrying the same plaintext the socket path would
// have carried had the connection not been encrypted.
//
// The tests here exist because that is the entire claim: coverage changes where the
// bytes were read, and nothing else. Every measurement -- attribution, direction,
// duration, the decision to give up -- has to come out the same as it does on the
// socket path, and the only way to know that is to drive the same scenarios through
// the TLS paths and compare against the socket path's own tests.

// The session argument these helpers take is the identity a TLS-covered observation
// arrives with: the address of the library's session object, occupying the field a
// socket observation fills with its cookie (ADR 0005). Each test below uses its own
// address, because nothing here may depend on the value -- only on two observations
// of the same connection agreeing on it.

// tlsReqAt is plaintext arriving from the client, read as the TLS library hands it
// up rather than as it crossed the socket.
func tlsReqAt(session uint64, when time.Time, b []byte) SocketEvent {
	return dataAt(session, SyscallTLSRecv, when, b)
}

// tlsRespAt is plaintext leaving towards the client, read before it is encrypted.
func tlsRespAt(session uint64, when time.Time, b []byte) SocketEvent {
	return dataAt(session, SyscallTLSSend, when, b)
}

// TestSyscallPathNamesTheTLSPaths pins the names the paths carry into logs. A
// diagnostic that called a TLS observation "recv" would be actively misleading:
// where the bytes were read is the one thing an operator looking at these logs is
// trying to establish.
func TestSyscallPathNamesTheTLSPaths(t *testing.T) {
	tests := []struct {
		path SyscallPath
		want string
	}{
		{SyscallSend, "send"},
		{SyscallRecv, "recv"},
		{SyscallClose, "close"},
		{SyscallTLSRecv, "tls-recv"},
		{SyscallTLSSend, "tls-send"},
	}
	for _, tc := range tests {
		if got := tc.path.String(); got != tc.want {
			t.Errorf("path %d = %q, want %q", tc.path, got, tc.want)
		}
	}
}

// TestTLSCoveredConnectionIsMeasuredLikeTheSocketPath is the central test of this
// slice. The same request and response, over the TLS paths, has to produce the same
// measurement the socket path produces -- attributed to the same container, counted
// once, and with a duration taken between the same two instants.
func TestTLSCoveredConnectionIsMeasuredLikeTheSocketPath(t *testing.T) {
	clock := &fakeClock{now: at(t, 0)}
	agg := newTestAggregator(clock, testPods())

	agg.Observe(tlsReqAt(0x7f2c4a001a80, at(t, 0), request("POST", "/orders", "hello")))
	agg.Observe(tlsRespAt(0x7f2c4a001a80, at(t, 30*time.Millisecond), response(200, "ok")))

	item := flushOne(t, agg, clock, at(t, time.Minute+5*time.Second))

	if item.RequestCount != 1 {
		t.Fatalf("request_count = %d, want 1", item.RequestCount)
	}
	if item.ErrorCount != 0 {
		t.Fatalf("error_count = %d, want 0", item.ErrorCount)
	}
	if item.ConnCount != 0 {
		t.Fatalf("conn_count = %d, want 0: a TLS-covered connection is not an opaque connection",
			item.ConnCount)
	}
	if item.ContainerName != testAppName || item.PodName != testPodName ||
		item.PodNamespace != testPodNS || item.PodUid != testPodUID {
		t.Fatalf("attribution = %+v", item)
	}
	if got, want := item.DurationSumUs, uint64(30_000); got != want {
		t.Fatalf("duration sum = %dus, want %dus", got, want)
	}
}

// TestTLSCoveredConnectionMeasuresEveryRequestOnAKeepAlive pins that the two halves
// of a TLS-covered connection are told apart correctly, request after request. A
// path mapped to the wrong half would still produce a plausible count on the first
// request and then desynchronise, so one request is not enough to see it.
func TestTLSCoveredConnectionMeasuresEveryRequestOnAKeepAlive(t *testing.T) {
	clock := &fakeClock{now: at(t, 0)}
	agg := newTestAggregator(clock, testPods())

	agg.Observe(tlsReqAt(0x7f2c4a002b40, at(t, 0), request("POST", "/a", "hello")))
	agg.Observe(tlsRespAt(0x7f2c4a002b40, at(t, time.Millisecond), response(200, "ok")))

	agg.Observe(tlsReqAt(0x7f2c4a002b40, at(t, 100*time.Millisecond), request("POST", "/b", "world!!")))
	agg.Observe(tlsRespAt(0x7f2c4a002b40, at(t, 130*time.Millisecond), response(500, "no")))

	agg.Observe(tlsReqAt(0x7f2c4a002b40, at(t, 200*time.Millisecond), request("GET", "/c", "")))
	agg.Observe(tlsRespAt(0x7f2c4a002b40, at(t, 700*time.Millisecond), response(200, "fine")))

	item := flushOne(t, agg, clock, at(t, time.Minute+5*time.Second))

	if item.RequestCount != 3 {
		t.Fatalf("request_count = %d, want 3: every request on the connection is measured",
			item.RequestCount)
	}
	if item.ErrorCount != 1 {
		t.Fatalf("error_count = %d, want 1", item.ErrorCount)
	}
	if got, want := item.DurationMaxUs, uint64(500_000); got != want {
		t.Fatalf("duration max = %dus, want %dus: the slowest request must be the third one",
			got, want)
	}
}

// TestTLSCoveredConnectionThatCannotBeDecodedIsOpaque pins the reading of conn_count
// that this slice settles.
//
// Being TLS-covered is not a promise that the plaintext is HTTP. A connection whose
// plaintext turns out to be some protocol this decoder cannot read is traffic the
// agent could not measure, which is exactly what conn_count reports -- so it files
// one, the same as the socket path does for bytes it cannot read. Filing zero
// because the connection was covered would make unmeasured traffic invisible, which
// is the asymmetry the decoder's binding rule exists to prevent.
func TestTLSCoveredConnectionThatCannotBeDecodedIsOpaque(t *testing.T) {
	clock := &fakeClock{now: at(t, 0)}
	agg := newTestAggregator(clock, testPods())

	agg.Observe(tlsReqAt(0x7f2c4a003c00, at(t, 0), []byte("\x00\x01binary framing nobody taught this decoder")))
	agg.Observe(tlsRespAt(0x7f2c4a003c00, at(t, time.Millisecond), response(200, "ok")))

	item := flushOne(t, agg, clock, at(t, time.Minute+5*time.Second))

	if item.ConnCount != 1 {
		t.Fatalf("conn_count = %d, want 1: plaintext this decoder cannot read is still traffic it could not measure",
			item.ConnCount)
	}
	if item.RequestCount != 0 {
		t.Fatalf("request_count = %d, want 0", item.RequestCount)
	}
}

// TestTLSCoveredSendFirstOnANonListeningPortIsOutbound pins that direction is
// decided the same way on both paths. A TLS client on this node writes plaintext
// first, and that connection is somebody else's inbound request to measure.
func TestTLSCoveredSendFirstOnANonListeningPortIsOutbound(t *testing.T) {
	clock := &fakeClock{now: at(t, 0)}
	agg := newTestAggregator(clock, testPods())

	agg.Observe(onPort(tlsRespAt(0x7f2c4a004d20, at(t, 0), request("GET", "/upstream", "")), 40000))

	clock.set(at(t, time.Minute+5*time.Second))
	if items := agg.Flush(); len(items) != 0 {
		t.Fatalf("got %+v, want an outbound TLS connection ignored", items)
	}
}

// TestTLSCoveredConnectionIsReleasedOnClose pins that the socket's close still
// reclaims a connection whose bytes were read off the TLS library. The two probes
// observe the same connection from different places, and only one of them is told
// when it goes away.
func TestTLSCoveredConnectionIsReleasedOnClose(t *testing.T) {
	clock := &fakeClock{now: at(t, 0)}
	agg := newTestAggregator(clock, testPods())

	agg.Observe(tlsReqAt(0x7f2c4a005e40, at(t, 0), request("GET", "/orders", "")))
	if got := agg.connCount(); got != 1 {
		t.Fatalf("tracked connections = %d, want 1", got)
	}

	agg.Observe(closeAt(0x7f2c4a005e40, at(t, time.Second)))
	if got := agg.connCount(); got != 0 {
		t.Fatalf("tracked connections = %d, want the closed one released", got)
	}
}

// TestTLSCoveredConnectionFilesNoConnCountWhenItCloses pins the other half of the
// close. Releasing the connection is bookkeeping; what an operator sees is the
// number filed for the minute, and on the socket path a close is exactly where an
// opaque connection files its count. A covered connection that decoded must file
// nothing there, or every TLS connection on the node would arrive as measured
// traffic plus an equal amount of traffic the agent supposedly could not measure.
func TestTLSCoveredConnectionFilesNoConnCountWhenItCloses(t *testing.T) {
	clock := &fakeClock{now: at(t, 0)}
	agg := newTestAggregator(clock, testPods())

	agg.Observe(tlsReqAt(0x7f2c4a006f60, at(t, 0), request("GET", "/orders", "")))
	agg.Observe(tlsRespAt(0x7f2c4a006f60, at(t, 5*time.Millisecond), response(200, "ok")))
	agg.Observe(closeAt(0x7f2c4a006f60, at(t, 20*time.Millisecond)))

	item := flushOne(t, agg, clock, at(t, time.Minute+5*time.Second))

	if item.ConnCount != 0 {
		t.Fatalf("conn_count = %d, want 0: a covered connection stays covered through its close",
			item.ConnCount)
	}
	if item.RequestCount != 1 {
		t.Fatalf("request_count = %d, want 1", item.RequestCount)
	}
}

// TestTLSCoveredConnectionMeasuresHTTP2 pins that coverage carries the h2 decoder
// too, with nothing configured to say so.
//
// This is the case the feature exists for. HTTP/2 in the wild is almost always
// inside TLS, so a socket-path h2 decoder is mostly decoding connections it cannot
// see into; and h2 is where the plaintext path is most likely to break, because the
// decoder holds hpack state across reads and that state is only correct if it sees
// every byte in order. Reading at the library rather than the socket must not
// perturb that.
func TestTLSCoveredConnectionMeasuresHTTP2(t *testing.T) {
	clock := &fakeClock{now: at(t, 0)}
	agg := newTestAggregator(clock, testPods())
	client, server := newH2Encoder(), newH2Encoder()

	agg.Observe(tlsReqAt(0x7f2c4a007080, at(t, 0), concat(preface(), grpcRequest(t, client, 1, "/Shop/Get"))))
	agg.Observe(tlsReqAt(0x7f2c4a007080, at(t, time.Millisecond), grpcRequest(t, client, 3, "/Shop/List")))

	agg.Observe(tlsRespAt(0x7f2c4a007080, at(t, 11*time.Millisecond), grpcResponse(t, server, 1, "0")))
	agg.Observe(tlsRespAt(0x7f2c4a007080, at(t, 31*time.Millisecond), grpcResponse(t, server, 3, "14")))

	item := flushOne(t, agg, clock, at(t, time.Minute+5*time.Second))

	if item.RequestCount != 2 {
		t.Fatalf("request_count = %d, want 2: both streams on the covered connection",
			item.RequestCount)
	}
	if item.ErrorCount != 1 {
		t.Fatalf("error_count = %d, want 1: grpc-status 14 is an error on the TLS path too",
			item.ErrorCount)
	}
	if want := uint64((30 * time.Millisecond).Microseconds()); item.DurationMaxUs != want {
		t.Fatalf("duration_max_us = %d, want %d", item.DurationMaxUs, want)
	}
	if item.ConnCount != 0 {
		t.Fatalf("conn_count = %d, want 0: the plaintext decoded cleanly", item.ConnCount)
	}
}
