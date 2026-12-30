package redmetrics

import (
	"net/netip"
	"time"
)

// PayloadCap is the most bytes a single socket observation carries into
// userspace. The probe copies at most this much per call and always reports the
// call's true length separately, so a decoder can advance its stream position
// through a body it never saw.
//
// It is the reason a truncated message boundary costs a connection its
// decodability while a truncated body does not: a body is walked past by count,
// but a header block has to be read, and 2KB is the budget for reading one.
const PayloadCap = 2048

// SyscallPath says which call the event came from. Direction falls out of the ones
// that carry bytes: the first bytes seen on a connection arriving on a receive path
// mean this node is answering a request, and on a send path mean it is making one.
//
// The TLS paths are a second place the same connection's bytes can be read. They
// exist because bytes on the socket of an encrypted connection are ciphertext and
// say nothing about the requests inside it, while the same bytes at the boundary
// between the application and its TLS library are the plaintext the socket path
// would have seen had the connection not been encrypted. Which path an observation
// arrived on is therefore a statement about where it was read, not about what it
// contains: everything downstream treats the two the same.
type SyscallPath uint8

// The calls the probes attach to.
const (
	// SyscallSend is tcp_sendmsg: bytes leaving this node.
	SyscallSend SyscallPath = iota
	// SyscallRecv is tcp_recvmsg: bytes arriving at this node.
	SyscallRecv
	// SyscallClose is the socket going away, from either tcp_close or tcp_done. It
	// carries no bytes -- TrueLen is zero and Payload is nil -- and says only that this
	// connection will never be seen again, so its state can be released there instead
	// of waiting for an idle timer.
	//
	// A connection reset by the kernel produces one from each probe, and the second
	// finds nothing left to release. That is expected; see c/socketprobe.c.
	//
	// It ends a TLS-covered connection as well. Its events carry the identity of the
	// socket under the session, so there is no separate close for the session.
	SyscallClose
	// SyscallTLSRecv is plaintext the TLS library handed up to the application, on a
	// connection whose socket carries ciphertext. It is a receive.
	SyscallTLSRecv
	// SyscallTLSSend is plaintext the application handed down to its TLS library,
	// before it was encrypted. It is a send.
	SyscallTLSSend
)

// String renders the syscall path for logs. The TLS paths are named distinctly
// because where a byte was read is the question an operator reading these logs is
// usually trying to answer.
func (p SyscallPath) String() string {
	switch p {
	case SyscallSend:
		return "send"
	case SyscallRecv:
		return "recv"
	case SyscallClose:
		return "close"
	case SyscallTLSRecv:
		return "tls-recv"
	case SyscallTLSSend:
		return "tls-send"
	default:
		return "unknown"
	}
}

// isRecv reports whether the observation is bytes arriving at this node, on either
// path. It exists so the direction question is asked in one place: a new path added
// without updating every `== SyscallRecv` in the package would silently classify its
// connections outbound, and the aggregator never revisits that verdict.
func (p SyscallPath) isRecv() bool {
	return p == SyscallRecv || p == SyscallTLSRecv
}

// isTLS reports whether the bytes were read at a TLS library.
func (p SyscallPath) isTLS() bool {
	return p == SyscallTLSRecv || p == SyscallTLSSend
}

// SocketEvent is one observation of bytes crossing a TCP socket, read off the
// socket structure rather than parsed out of packet headers. Reading the socket
// rather than the wire is what removes both header parsing and NAT ambiguity:
// the addresses are the ones the kernel itself associates with the connection.
type SocketEvent struct {
	// SocketCookie identifies the socket the bytes crossed. It is opaque and only
	// unique among sockets alive at the same instant: the kernel recycles the
	// structure it derives from, so it must be paired with the connection's
	// four-tuple before two observations can be called the same connection.
	SocketCookie uint64

	// Path is the syscall the bytes crossed on.
	Path SyscallPath

	// LocalAddr and LocalPort are this node's side of the connection. For an
	// inbound service request these are the served pod and the port it listens on,
	// which is what attribution keys off.
	LocalAddr netip.Addr
	LocalPort uint16

	// RemoteAddr and RemotePort are the peer's side of the connection. They are
	// recorded but never aggregated by: keying on the caller is exactly what would
	// make the in-memory map grow with caller cardinality.
	RemoteAddr netip.Addr
	RemotePort uint16

	// TrueLen is the length the syscall actually carried, whatever prefix of it the
	// probe copied. The decoder walks by this rather than by len(Payload), which is
	// what lets a body larger than the copy limit be stepped over without losing the
	// stream position.
	TrueLen uint32

	// Payload is the prefix of those bytes the probe copied, at most PayloadCap of
	// them and often fewer. It is a copy rather than a view of the ring buffer
	// sample, which the kernel reuses the moment the record is released.
	//
	// It may be shorter than TrueLen and may be empty. A decoder must treat a
	// boundary that falls beyond it as unreadable rather than as absent.
	Payload []byte

	// Timestamp is when the kernel saw the call, already mapped onto wall clock.
	Timestamp time.Time
}
