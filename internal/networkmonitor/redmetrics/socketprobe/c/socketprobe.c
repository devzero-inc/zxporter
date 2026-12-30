// Socket probes for service-level RED metrics.
//
// Six programs across three attach points, of which four attach on any one node:
//
//	kprobe/tcp_sendmsg      bytes leaving this node
//	kprobe/tcp_close        the socket is going away
//
//	fentry/tcp_recvmsg      remembers where the bytes will land
//	fexit/tcp_recvmsg       bytes that arrived at this node
//
//	kprobe/tcp_recvmsg      the same two, for kernels that cannot load the
//	kretprobe/tcp_recvmsg   trampoline pair
//
// The receive path is written twice on purpose and the loader picks one pair; see
// sr_recv_begin for why the trampoline is the one to want. Both pairs share the two
// helpers that do the actual work, so the fallback cannot drift into measuring
// something different from the primary.
//
// Addresses and ports are read off the socket structure, so nothing here parses
// an IP or TCP header. There is no connect probe and no accept probe: this file
// reports the local endpoint of every event and takes no view on direction. The
// aggregator decides that, from whether the local endpoint is one this node has
// been seen receiving on -- which is what lets a connection already open when the
// agent attached be recognised as inbound rather than written off.
//
// There IS a close probe, and earlier revisions of this file argued there should
// not be. Without one, death can only be inferred from idleness, and idleness
// does not distinguish a socket the kernel has already freed from a live gRPC
// stream between messages or an HTTP keep-alive connection between requests. The
// TTL that reclaims the first quickly enough to bound the connection table
// destroys the decode state of the second, which is unrecoverable: the HPACK
// dynamic table is gone, so later header blocks cannot be read at all. tcp_close
// runs exactly once per socket and its first argument is the same struct sock,
// so it yields the identical connection key through sr_fill_tuple with no new
// helper, no new map and no change to this record's layout.
//
// The TLS programs at the end of the file read a connection's plaintext at its TLS
// library, and have three maps of their own; see the comments there.
//
// The socket programs use five maps. sr_events is the ring buffer the events travel
// on, and sr_lost counts the events that found no room in it. sr_ready holds all of
// them back until every program is attached. sr_skip holds the connections
// userspace has finished with. sr_recv_inflight carries the destination buffer
// address from tcp_recvmsg entry to tcp_recvmsg return, because the address is
// only known at entry and the bytes only exist at return; its entries live for
// the duration of one syscall and are deleted on the way out.

#include <vmlinux.h>
#include <vmlinux_missing.h>

#include <bpf_core_read.h>
#include <bpf_endian.h>
#include <bpf_helpers.h>
#include <bpf_tracing.h>

char __license[] SEC("license") = "Dual MIT/GPL";

// bpf_get_func_ret is helper 184. The vendored bpf_helper_defs.h stops at 180, so it
// is declared here rather than by regenerating a header shared with every other
// program in this tree -- the declaration is the ABI, and helper numbers never move.
//
// It exists because tcp_recvmsg's argument list has changed across kernel versions,
// and an fexit program reads its arguments and its return value out of one array by
// index: the return value sits at index nr_args, so naming it as a trailing BPF_PROG
// parameter would hardcode an index that is right on one kernel and reads an
// argument on another. This helper asks the kernel where it actually is.
//
// Kernels older than 5.17 do not have it, so the fexit program fails to load there
// and the loader falls back to the kretprobe pair. That is the intended behaviour and
// the only reason the fallback still exists.
static long (*bpf_get_func_ret)(void *ctx, __u64 *value) = (void *) 184;

// bpf_get_func_arg is helper 183, from the same kernel release. It returns an error for
// an argument the function does not have, where naming that argument in BPF_PROG makes
// the kernel refuse to load the program.
static long (*bpf_get_func_arg)(void *ctx, __u32 n, __u64 *value) = (void *) 183;

#ifndef statfunc
#define statfunc static __always_inline
#endif

// SR_MAX_PAYLOAD is the copy cap. At most this many bytes of any one call are
// carried into userspace; the call's true length is reported separately and is
// always accurate.
#define SR_MAX_PAYLOAD 2048

#define SR_DIR_SEND 0
#define SR_DIR_RECV 1
// SR_DIR_CLOSE carries no bytes: true_len and copy_len are zero and the payload is
// untouched. It says only that this socket is being torn down, so userspace can
// stop holding state for it.
#define SR_DIR_CLOSE 2

// The TLS directions say the bytes were read where the application hands them to its
// TLS library, not on the socket. The record layout is identical -- the same header,
// the same payload cap, the same ring buffer -- because the plaintext of an encrypted
// connection is exactly what the socket would have carried had it not been encrypted.
//
// There is no TLS close. A TLS event carries the identity of the socket under the
// session, so the socket's own close ends both.
//
// These values are append-only. Userspace decodes a direction it does not recognise
// by rejecting the record, and during a rolling upgrade the loaded program and the
// decoder are routinely different revisions, so renumbering an existing value
// mis-reads events that are already in flight.
#define SR_DIR_TLS_SEND 3
#define SR_DIR_TLS_RECV 4

// SR_EVENTS_BYTES sizes the ring buffer. It is the only sizeable allocation this
// program makes and is charged to the DaemonSet's memory limit.
#define SR_EVENTS_BYTES (1 << 23) // 8 MiB

// SR_INFLIGHT_ENTRIES bounds the in-flight recvmsg scratch. It is an LRU map, so
// a leaked entry (a task killed between entry and return) is reclaimed by
// pressure rather than growing without bound.
#define SR_INFLIGHT_ENTRIES 8192

// sr_event is the wire format between kernel and userspace. Every field is
// naturally aligned, and the decoder in Go reads it by offset, so both sides
// pin the same literals: the offsets below are asserted here at compile time and
// again from the Go side's test. Reordering a field breaks this build rather
// than quietly shifting what userspace reads.
// The header is a struct of its own so that an event carrying no bytes can reserve
// only the 64 bytes it fills. A close event otherwise costs the same 2112 bytes as a
// full data event, and the ring buffer is the resource that decides whether a
// measurement is taken at all: when it fills, events are dropped silently, so bytes
// spent on a payload nobody wrote are bytes taken from requests nobody measures.
struct sr_event_hdr {
	__u64 socket_cookie;
	__u64 timestamp_ns;
	__u8 saddr[16];
	__u8 daddr[16];
	__u16 family;
	__u16 lport;
	__u16 dport;
	__u8 direction;
	__u8 _pad;
	__u32 true_len;
	__u32 copy_len;
};

struct sr_event {
	struct sr_event_hdr hdr;
	__u8 payload[SR_MAX_PAYLOAD];
};

// sr_event_small carries a message of at most SR_SMALL_PAYLOAD bytes. A ring buffer
// reservation has to be a constant size, and most requests and responses are far
// smaller than the copy cap, so without it a 100-byte request costs 2112 bytes and
// the buffer holds under four thousand events: a fraction of a second of traffic on
// a busy node, which is less than one CPU throttling period of the reader.
#define SR_SMALL_PAYLOAD 256
struct sr_event_small {
	struct sr_event_hdr hdr;
	__u8 payload[SR_SMALL_PAYLOAD];
};
_Static_assert(sizeof(struct sr_event_small) == 64 + SR_SMALL_PAYLOAD, "sr_event_small gained padding");

// The record layout, pinned. These literals are the same ones the Go decoder
// reads by, so drift on either side is a build failure rather than a field read
// from the wrong place.
#define SR_ASSERT_OFFSET(field, want) \
	_Static_assert(__builtin_offsetof(struct sr_event, field) == (want), "sr_event." #field " moved")

SR_ASSERT_OFFSET(hdr.socket_cookie, 0);
SR_ASSERT_OFFSET(hdr.timestamp_ns, 8);
SR_ASSERT_OFFSET(hdr.saddr, 16);
SR_ASSERT_OFFSET(hdr.daddr, 32);
SR_ASSERT_OFFSET(hdr.family, 48);
SR_ASSERT_OFFSET(hdr.lport, 50);
SR_ASSERT_OFFSET(hdr.dport, 52);
SR_ASSERT_OFFSET(hdr.direction, 54);
SR_ASSERT_OFFSET(hdr.true_len, 56);
SR_ASSERT_OFFSET(hdr.copy_len, 60);
SR_ASSERT_OFFSET(payload, 64);
_Static_assert(sizeof(struct sr_event) == 64 + SR_MAX_PAYLOAD, "sr_event grew or gained padding");

// Nesting must not add padding: the header-only reservation is exactly the prefix a
// full event starts with, so userspace decodes both with one set of offsets.
_Static_assert(sizeof(struct sr_event_hdr) == 64, "sr_event_hdr is no longer the 64-byte record header");

struct {
	__uint(type, BPF_MAP_TYPE_RINGBUF);
	__uint(max_entries, SR_EVENTS_BYTES);
} sr_events SEC(".maps");

// sr_lost counts events dropped because the ring buffer was full, per CPU. A dropped
// event is otherwise invisible: the request it carried looks like one that never
// happened.
struct {
	__uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, __u64);
} sr_lost SEC(".maps");

// sr_ready is set once every program is attached, and nothing is reported before.
//
// They attach one at a time, and between two of them a connection that is already open
// is seen in one direction only. Seen sending first, it is taken for an outbound
// connection and ignored for good. Seen receiving first, its request is paired with the
// answer to the next one, and so is every request after it. The gap is long enough to
// matter when the agent's CPU is limited.
struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, __u32);
} sr_ready SEC(".maps");

statfunc bool sr_is_ready(void)
{
	__u32 key = 0;
	__u32 *ready = bpf_map_lookup_elem(&sr_ready, &key);
	return ready && *ready;
}

// SR_SKIP_ENTRIES is four times the aggregator's connection cap. Evicting a live
// entry costs only efficiency: its events flow again and userspace skips it again.
#define SR_SKIP_ENTRIES 65536

// sr_tuple is what makes a socket address safe to use as a key: the kernel recycles
// socket structures, so an entry applies only while the connection is the same one.
// The loader writes it from Go, so its layout is part of the wire format too.
struct sr_tuple {
	__u8 saddr[16];
	__u8 daddr[16];
	__u16 lport;
	__u16 dport;
	__u16 family;
	// tls is set on an sr_skip entry when what userspace gave up on was the plaintext.
	__u8 tls;
	__u8 _pad;
};
_Static_assert(sizeof(struct sr_tuple) == 40, "sr_tuple changed size");

// sr_skip is the connections userspace will read nothing more from: outbound ones,
// ones no container serves, and ones it could not decode. Those are most of the
// bytes on a typical node -- database traffic, TLS, image pulls -- and sending them
// up only to be thrown away is what fills the ring buffer.
struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, SR_SKIP_ENTRIES);
	__type(key, __u64);
	__type(value, struct sr_tuple);
} sr_skip SEC(".maps");

// sr_inflight is one in-progress tcp_recvmsg, keyed by the calling task.
struct sr_inflight {
	__u64 sk;
	__u64 buf;
	__u64 buf_len;
};

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, SR_INFLIGHT_ENTRIES);
	__type(key, __u64);
	__type(value, struct sr_inflight);
} sr_recv_inflight SEC(".maps");

// SR_TLS_SESSIONS bounds the TLS sessions tracked at once, at the aggregator's
// connection cap. The loader shrinks both maps to one entry when TLS coverage is off.
// Past the bound the least recently used session is evicted, and its connection goes
// back to being read, and given up on, at the socket.
#define SR_TLS_SESSIONS 16384

// sr_tls_key identifies a session: the address of the library's session object, and
// the process it is an address in. Without the process, the workers of a forking
// server would share entries, since they inherit one heap layout.
struct sr_tls_key {
	__u64 ssl;
	__u32 tgid;
	__u32 _pad;
};

// sr_tls_session is the socket under a session, as it was when the two were bound.
// Events are stamped from here, not from the live socket: a session can outlive its
// descriptor, and by then the structure may belong to another connection.
struct sr_tls_session {
	__u64 sk;
	struct sr_tuple tuple;
};

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, SR_TLS_SESSIONS);
	__type(key, struct sr_tls_key);
	__type(value, struct sr_tls_session);
} sr_tls_sessions SEC(".maps");

// sr_tls_socks finds the session from the socket, for the socket programs to stay
// quiet about a connection being read above them. It proves nothing by itself: the
// session it names has to exist and to name the same connection back.
struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, SR_TLS_SESSIONS);
	__type(key, __u64);
	__type(value, struct sr_tls_key);
} sr_tls_socks SEC(".maps");

// sr_tls_call is one library call in progress, keyed by the calling task.
struct sr_tls_call {
	__u64 ssl;
	__u64 buf;
	__u64 len_ptr; // where the _ex calls write their byte count; 0 for the others
	__u64 at;
};

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, SR_INFLIGHT_ENTRIES);
	__type(key, __u64);
	__type(value, struct sr_tls_call);
} sr_tls_calls SEC(".maps");

// CO-RE flavors for the iterator that carries a socket call's buffer. The member
// holding the buffer has moved three times: iov through 6.3, __iov from 6.4, and
// a separate single-buffer form from 6.0 (ubuf, becoming __ubuf_iovec in 6.10).
// Only the names matter here; libbpf resolves the offsets against the running
// kernel.
struct iov_iter___red {
	__u8 iter_type;
	void *ubuf;
	struct iovec __ubuf_iovec;
	const struct iovec *iov;
	const struct iovec *__iov;
};

struct msghdr___red {
	void *msg_name;
	struct iov_iter___red msg_iter;
};

// iter_type___red exists so the iterator forms can be recognised by name rather
// than by a numeric value, which was renumbered in 6.4. Only these two describe
// a userspace buffer: ITER_BVEC, ITER_KVEC, ITER_XARRAY and ITER_DISCARD point at
// kernel memory or at nothing, and their first member is not an iovec at all.
enum iter_type___red {
	ITER_IOVEC = 1000,
	ITER_UBUF = 1001,
};

// sr_iter_buf finds the first buffer segment of a socket call, returning its
// address and length. A call whose payload spans several segments is copied only
// as far as the first: the true length still reports the whole call.
//
// It reads a buffer only from the two iterator forms that describe one. Anything
// else -- a bvec, a kvec, an xarray -- is left alone: its first member is a page
// or a kernel address, not an iov_base, so reading it as one would be reading a
// different field entirely.
statfunc int sr_iter_buf(struct msghdr *msg, __u64 *buf, __u64 *buf_len)
{
	struct msghdr___red *m = (struct msghdr___red *)msg;

	*buf = 0;
	*buf_len = 0;

	if (bpf_core_field_exists(m->msg_iter.iter_type)) {
		__u8 iter_type = 0xff;
		bpf_core_read(&iter_type, sizeof(iter_type), &m->msg_iter.iter_type);

		if (bpf_core_enum_value_exists(enum iter_type___red, ITER_UBUF) &&
		    iter_type == (__u8)bpf_core_enum_value(enum iter_type___red, ITER_UBUF)) {
			if (bpf_core_field_exists(m->msg_iter.ubuf)) {
				bpf_core_read(buf, sizeof(*buf), &m->msg_iter.ubuf);
			} else if (bpf_core_field_exists(m->msg_iter.__ubuf_iovec)) {
				bpf_core_read(buf, sizeof(*buf), &m->msg_iter.__ubuf_iovec.iov_base);
				bpf_core_read(buf_len, sizeof(*buf_len), &m->msg_iter.__ubuf_iovec.iov_len);
			}
			return *buf != 0 ? 0 : -1;
		}

		// Every kernel that has iter_type also has ITER_IOVEC, so a type that is
		// neither it nor ITER_UBUF is an iterator this program does not read.
		if (iter_type != (__u8)bpf_core_enum_value(enum iter_type___red, ITER_IOVEC))
			return -1;
	}

	const struct iovec *iov = NULL;
	if (bpf_core_field_exists(m->msg_iter.__iov))
		bpf_core_read(&iov, sizeof(iov), &m->msg_iter.__iov);
	else if (bpf_core_field_exists(m->msg_iter.iov))
		bpf_core_read(&iov, sizeof(iov), &m->msg_iter.iov);

	if (!iov)
		return -1;

	bpf_core_read(buf, sizeof(*buf), &iov->iov_base);
	bpf_core_read(buf_len, sizeof(*buf_len), &iov->iov_len);
	return *buf != 0 ? 0 : -1;
}

// sr_fill_tuple reads both ends of the connection off the socket structure.
statfunc int sr_fill_tuple(struct sock *sk, struct sr_event_hdr *hdr)
{
	__u16 family = BPF_CORE_READ(sk, __sk_common.skc_family);
	hdr->family = family;

	if (family == AF_INET) {
		__be32 saddr = BPF_CORE_READ(sk, __sk_common.skc_rcv_saddr);
		__be32 daddr = BPF_CORE_READ(sk, __sk_common.skc_daddr);
		__builtin_memcpy(hdr->saddr, &saddr, sizeof(saddr));
		__builtin_memcpy(hdr->daddr, &daddr, sizeof(daddr));
	} else if (family == AF_INET6) {
		BPF_CORE_READ_INTO(&hdr->saddr, sk, __sk_common.skc_v6_rcv_saddr);
		BPF_CORE_READ_INTO(&hdr->daddr, sk, __sk_common.skc_v6_daddr);
	} else {
		return -1;
	}

	// skc_num is already host order; skc_dport is not.
	hdr->lport = BPF_CORE_READ(sk, __sk_common.skc_num);
	hdr->dport = bpf_ntohs(BPF_CORE_READ(sk, __sk_common.skc_dport));
	return 0;
}

// sr_copy_payload copies at most cap bytes and records how many landed. cap is a
// power of two known at compile time, which is what lets the verifier bound the copy.
// A failed read leaves copy_len at zero: the event is still emitted, because the
// true length is worth reporting on its own.
statfunc void sr_copy_payload(struct sr_event_hdr *hdr, __u8 *payload, const __u32 cap, __u64 buf, __u64 avail)
{
	if (!buf || avail == 0)
		return;

	long err;
	if (avail >= cap) {
		avail = cap;
		err = bpf_probe_read_user(payload, cap, (const void *)buf);
	} else {
		// The mask is what bounds the length for the verifier, up to at least 6.6. The
		// compiler can see it changes nothing here and drops it, unless the value is
		// hidden from it first.
		__u32 n = (__u32)avail;
		asm volatile("" : "+r"(n));
		n &= cap - 1;
		err = bpf_probe_read_user(payload, n, (const void *)buf);
	}

	if (err == 0)
		hdr->copy_len = (__u32)avail;
}

statfunc void sr_count_lost(void)
{
	__u32 key = 0;
	__u64 *lost = bpf_map_lookup_elem(&sr_lost, &key);
	if (lost)
		*lost += 1;
}

// sr_is_conn reports whether a socket is still the connection a tuple describes.
statfunc bool sr_is_conn(struct sock *sk, struct sr_tuple *want)
{
	if (want->lport != BPF_CORE_READ(sk, __sk_common.skc_num) ||
	    want->dport != bpf_ntohs(BPF_CORE_READ(sk, __sk_common.skc_dport)))
		return false;

	if (BPF_CORE_READ(sk, __sk_common.skc_family) == AF_INET)
		return *(__be32 *)want->daddr == BPF_CORE_READ(sk, __sk_common.skc_daddr) &&
		       *(__be32 *)want->saddr == BPF_CORE_READ(sk, __sk_common.skc_rcv_saddr);

	struct in6_addr addr;
	BPF_CORE_READ_INTO(&addr, sk, __sk_common.skc_v6_daddr);
	if (__builtin_memcmp(&addr, want->daddr, sizeof(addr)) != 0)
		return false;
	BPF_CORE_READ_INTO(&addr, sk, __sk_common.skc_v6_rcv_saddr);
	return __builtin_memcmp(&addr, want->saddr, sizeof(addr)) == 0;
}

// sr_skipped reports whether userspace has finished with this connection.
statfunc bool sr_skipped(struct sock *sk)
{
	__u64 key = (__u64)sk;
	struct sr_tuple *want = bpf_map_lookup_elem(&sr_skip, &key);

	return want && sr_is_conn(sk, want);
}

// sr_tls_covered reports whether this connection's plaintext is being read at its TLS
// library, which makes the ciphertext on the socket a second copy of it.
//
// Only for the process that bound the session. One forked afterwards has the same
// session and socket, but its library calls are looked up under its own id and find
// nothing, so its ciphertext is all there is to say the connection exists.
statfunc bool sr_tls_covered(struct sock *sk)
{
	__u64 sk_key = (__u64)sk;
	struct sr_tls_key *found = bpf_map_lookup_elem(&sr_tls_socks, &sk_key);
	if (!found)
		return false;

	struct sr_tls_key key = *found;
	if (key.tgid != bpf_get_current_pid_tgid() >> 32)
		return false;
	struct sr_tls_session *session = bpf_map_lookup_elem(&sr_tls_sessions, &key);

	return session && session->sk == sk_key && sr_is_conn(sk, &session->tuple);
}

// sr_fill_header writes every header field, and is the only thing that does. Both
// emit paths below go through it, so the header a close event carries cannot drift
// from the one a data event carries.
//
// session is the TLS session the bytes were read from, or NULL for bytes read at the
// socket. at is when they crossed.
statfunc int sr_fill_header(struct sr_event_hdr *hdr, struct sock *sk, const struct sr_tls_session *session,
			    __u8 direction, __u64 at, __u64 true_len)
{
	if (session) {
		__builtin_memcpy(hdr->saddr, session->tuple.saddr, sizeof(hdr->saddr));
		__builtin_memcpy(hdr->daddr, session->tuple.daddr, sizeof(hdr->daddr));
		hdr->family = session->tuple.family;
		hdr->lport = session->tuple.lport;
		hdr->dport = session->tuple.dport;
	} else if (sr_fill_tuple(sk, hdr) != 0) {
		return -1;
	}

	// The kernel socket address identifies the socket, and is unique only among
	// sockets alive at the same instant -- the kernel recycles the structure. It
	// is not a bpf_get_socket_cookie() value: that helper is not available to
	// kprobes, whose sock pointer the verifier will not accept for it. Userspace
	// therefore pairs this with the four-tuple above before treating two
	// observations as the same connection; the TTL sweep bounds memory and does
	// nothing about reuse.
	hdr->socket_cookie = (__u64)sk;
	hdr->timestamp_ns = at;
	hdr->direction = direction;
	hdr->_pad = 0;
	hdr->true_len = true_len > 0xffffffffULL ? 0xffffffffU : (__u32)true_len;
	hdr->copy_len = 0;
	return 0;
}

// sr_submit builds and submits one event carrying the first avail bytes at buf.
statfunc void sr_submit(struct sock *sk, const struct sr_tls_session *session, __u8 direction, __u64 at,
			__u64 true_len, __u64 buf, __u64 avail)
{
	if (avail <= SR_SMALL_PAYLOAD) {
		struct sr_event_small *small = bpf_ringbuf_reserve(&sr_events, sizeof(*small), 0);
		if (!small) {
			sr_count_lost();
			return;
		}
		if (sr_fill_header(&small->hdr, sk, session, direction, at, true_len) != 0) {
			bpf_ringbuf_discard(small, 0);
			return;
		}
		sr_copy_payload(&small->hdr, small->payload, SR_SMALL_PAYLOAD, buf, avail);
		bpf_ringbuf_submit(small, 0);
		return;
	}

	struct sr_event *ev = bpf_ringbuf_reserve(&sr_events, sizeof(*ev), 0);
	if (!ev) {
		sr_count_lost();
		return;
	}
	if (sr_fill_header(&ev->hdr, sk, session, direction, at, true_len) != 0) {
		bpf_ringbuf_discard(ev, 0);
		return;
	}
	sr_copy_payload(&ev->hdr, ev->payload, SR_MAX_PAYLOAD, buf, avail);
	bpf_ringbuf_submit(ev, 0);
}

// sr_emit reports bytes read at the socket.
statfunc void sr_emit(struct sock *sk, __u8 direction, __u64 true_len, __u64 buf, __u64 buf_len)
{
	if (!sr_is_ready() || sr_skipped(sk) || sr_tls_covered(sk))
		return;

	// Never read past the segment the buffer address belongs to.
	__u64 avail = true_len;
	if (buf_len > 0 && buf_len < avail)
		avail = buf_len;

	sr_submit(sk, NULL, direction, bpf_ktime_get_ns(), true_len, buf, avail);
}

// sr_tls_unbind forgets the session on a socket that is going away. The library can
// still hand out plaintext it had buffered, and reporting that would bring back a
// connection whose close has been and gone.
statfunc void sr_tls_unbind(__u64 sk)
{
	struct sr_tls_key *found = bpf_map_lookup_elem(&sr_tls_socks, &sk);
	if (!found)
		return;

	struct sr_tls_key key = *found;
	struct sr_tls_session *session = bpf_map_lookup_elem(&sr_tls_sessions, &key);
	// The session may have been given another socket since.
	if (session && session->sk == sk)
		bpf_map_delete_elem(&sr_tls_sessions, &key);
	bpf_map_delete_elem(&sr_tls_socks, &sk);
}

// sr_emit_close submits a header with no payload behind it.
//
// It reserves sizeof(struct sr_event_hdr) rather than sizeof(struct sr_event) because
// a close carries no bytes: reserving the full record would spend 2112 bytes of ring
// buffer to deliver 64 bytes of meaning. The saving is not cosmetic. A single-request
// connection emits send, recv and close, so the full-size close is a third of the
// bytes that connection costs, and the ring buffer dropping events is invisible --
// dropped requests look like requests that never happened.
//
// This is safe for userspace because the Go decoder is length-driven: it requires
// only the 64-byte header and clamps its payload copy to what the record actually
// contains, so a header-only record decodes with an empty payload rather than
// reading past its end. TestDecodeEvent_CloseRecordIsHeaderOnly pins that.
statfunc void sr_emit_close(struct sock *sk)
{
	if (!sr_is_ready())
		return;

	__u64 key = (__u64)sk;
	bpf_map_delete_elem(&sr_skip, &key);
	sr_tls_unbind(key);

	struct sr_event_hdr *hdr = bpf_ringbuf_reserve(&sr_events, sizeof(*hdr), 0);
	if (!hdr) {
		sr_count_lost();
		return;
	}

	if (sr_fill_header(hdr, sk, NULL, SR_DIR_CLOSE, bpf_ktime_get_ns(), 0) != 0) {
		bpf_ringbuf_discard(hdr, 0);
		return;
	}

	bpf_ringbuf_submit(hdr, 0);
}

SEC("kprobe/tcp_sendmsg")
int BPF_KPROBE(sr_tcp_sendmsg, struct sock *sk, struct msghdr *msg, size_t size)
{
	if (!sk || !msg || size == 0)
		return 0;

	__u64 buf = 0, buf_len = 0;
	sr_iter_buf(msg, &buf, &buf_len);
	sr_emit(sk, SR_DIR_SEND, size, buf, buf_len);
	return 0;
}

// sr_recv_begin remembers where a receive is going to land, because that is only
// knowable on the way in: by the time tcp_recvmsg returns, copy_to_iter has advanced
// the iterator past the bytes it just wrote, and for a buffer filled exactly to its
// end the iterator has moved on to the next segment entirely. The address has to be
// taken at entry or it is not the address the bytes went to.
//
// The entry observation is worth nothing on its own -- it says a read was attempted,
// not that anything arrived -- so it is paired with sr_recv_end below, and how that
// pairing is done is the whole reason this file carries two copies of the receive
// path.
//
// A kretprobe pairs them by taking a return instance from a pool at entry and holding
// it until the function returns. tcp_recvmsg blocks for as long as a keep-alive
// connection is idle, so a server holding N idle connections holds N instances, and
// the pool defaults to max(10, 2 * num_possible_cpus()) -- ten on a two-vCPU node.
// Past that rethook_try_get() returns NULL, the return handler never runs, the miss
// is counted in nmissed where nothing reads it, and every receive on the node is lost
// while the entry probe keeps firing. One moderately busy keep-alive server is enough
// to do that to every container on the node.
//
// A BPF trampoline has no pool. fentry and fexit run on a trampoline the kernel
// patches into the function, so calls in flight are bounded by the number of threads
// rather than by a preallocated array, and there is nothing to exhaust.
//
// arg4 and arg5 are tcp_recvmsg's fourth and fifth arguments, one of which is the
// flags. A peek leaves the bytes in the socket for the next read to return again, so
// reporting it would put them in the stream twice. The flags moved in 5.19:
//
//	before: (sk, msg, len, nonblock, flags, addr_len)
//	since:  (sk, msg, len, flags, addr_len)
//	some:   (sk, msg, len, flags)
//
// The last is Ubuntu's 7.0 kernel for AWS, while upstream 7.0 still has addr_len, so
// the kernel version does not say which one a node has. A caller passes 0 for an
// argument that is not there.
//
// Testing both needs no version check, because the other one can't have the bit:
// nonblock is 0 or MSG_DONTWAIT, and addr_len is an int pointer, aligned to 4.
#define SR_MSG_PEEK 2
statfunc void sr_recv_begin(struct sock *sk, struct msghdr *msg, __u64 arg4, __u64 arg5)
{
	if (!sk || !msg || ((arg4 | arg5) & SR_MSG_PEEK))
		return;

	struct sr_inflight inflight = {};
	inflight.sk = (__u64)sk;
	if (sr_iter_buf(msg, &inflight.buf, &inflight.buf_len) != 0)
		inflight.buf = 0;

	__u64 id = bpf_get_current_pid_tgid();
	bpf_map_update_elem(&sr_recv_inflight, &id, &inflight, BPF_ANY);
}

// sr_recv_end emits what the paired sr_recv_begin was holding, and clears it either
// way: a receive that returned nothing still ends the syscall, and leaving the entry
// behind would let the next read on the same task emit against a stale buffer.
statfunc void sr_recv_end(long ret)
{
	__u64 id = bpf_get_current_pid_tgid();
	struct sr_inflight *inflight = bpf_map_lookup_elem(&sr_recv_inflight, &id);
	if (!inflight)
		return;

	struct sr_inflight saved = *inflight;
	bpf_map_delete_elem(&sr_recv_inflight, &id);

	if (ret <= 0 || saved.sk == 0)
		return;

	sr_emit((struct sock *)saved.sk, SR_DIR_RECV, (__u64)ret, saved.buf, saved.buf_len);
}

// tcp_recvmsg has gained and lost trailing parameters across kernel versions. sk and
// msg are at indices 0 and 1 under every variant, so BPF_PROG can name them. The fourth
// and fifth may not exist, so they are asked for; sr_recv_begin says how it reads them.
SEC("fentry/tcp_recvmsg")
int BPF_PROG(sr_tcp_recvmsg_fentry, struct sock *sk, struct msghdr *msg)
{
	__u64 arg4 = 0, arg5 = 0;

	bpf_get_func_arg(ctx, 3, &arg4);
	if (bpf_get_func_arg(ctx, 4, &arg5) != 0)
		arg5 = 0;
	sr_recv_begin(sk, msg, arg4, arg5);
	return 0;
}

// No arguments are named here: the return value is the only thing this needs, and
// bpf_get_func_ret is what fetches it.
SEC("fexit/tcp_recvmsg")
int BPF_PROG(sr_tcp_recvmsg_fexit)
{
	__u64 ret = 0;

	if (bpf_get_func_ret(ctx, &ret) != 0)
		return 0;

	// tcp_recvmsg returns int. Narrowing before widening keeps a negative errno
	// negative instead of turning it into a very large positive length.
	sr_recv_end((long)(int)ret);
	return 0;
}

// The fallback pair, for kernels without BTF trampolines or without helper 184. It
// is attached with an explicit maxactive rather than the default ten -- see
// retprobeMaxActive in probe_linux.go -- which does not make the pool unexhaustible,
// only as large as the kernel allows. The kernels that need this pair all have a fifth
// argument, so reading its register is safe here.
SEC("kprobe/tcp_recvmsg")
int BPF_KPROBE(sr_tcp_recvmsg_entry, struct sock *sk, struct msghdr *msg, size_t len, __u64 arg4, __u64 arg5)
{
	sr_recv_begin(sk, msg, arg4, arg5);
	return 0;
}

SEC("kretprobe/tcp_recvmsg")
int BPF_KRETPROBE(sr_tcp_recvmsg_exit, int ret)
{
	sr_recv_end(ret);
	return 0;
}

// tcp_close is the local file descriptor being closed, which has to happen for the
// socket structure to be freed, and it runs once. For a connection the application
// closes, it is where userspace learns a connection key will never be seen again, so
// a half-decoded stream can be dropped and its requests settled there rather than at
// the end of an idle timer that also expires connections which are merely quiet.
//
// It is not sufficient on its own, which is what sr_tcp_done below is for: a
// connection the kernel ends by itself arrives here with its local port already
// released, so the key read here is not the key the connection was tracked under.
//
// The socket may still linger in TIME_WAIT afterwards, and a retransmit or a late
// ACK may still travel on it. None of that reaches tcp_sendmsg or tcp_recvmsg,
// which are the syscall paths, so no event can arrive for a key after its close.
SEC("kprobe/tcp_close")
int BPF_KPROBE(sr_tcp_close, struct sock *sk)
{
	if (!sk)
		return 0;

	sr_emit_close(sk);
	return 0;
}

// tcp_done is the kernel ending a connection on its own -- a reset arriving, or a
// timeout firing -- rather than the application closing it. It has to be observed as
// well as tcp_close, because it destroys the part of the socket the connection key
// is built from while the file descriptor is still open:
//
//	tcp_done -> tcp_set_state(sk, TCP_CLOSE) -> inet_put_port(sk)
//
// inet_put_port unhashes the socket and zeroes sk->__sk_common.skc_num, so the local
// port is gone. The descriptor stays open until the application gets round to
// closing it, and only then does tcp_close run -- by which point sr_fill_tuple reads
// local port 0 and builds a key that matches nothing. Userspace drops that close as
// one for a connection it never saw, and the entry it should have released survives
// to the idle sweep: ConnTTL of a bounded table held by a connection that ended
// seconds ago.
//
// Measured on a saturated single-threaded server on a 6.12 kernel, 77 of every 416
// connections per second ended this way, filling a 16384-entry table in three
// minutes. The table is what admits new connections, so past that point the agent
// reported a few percent of the actual request rate until the sweep drained it.
//
// At kprobe entry the body of tcp_done has not run yet, so the tuple is still whole.
// Both probes stay attached: a socket closed without ever having connected never
// reaches tcp_done, and on the ordinary path both fire, the first releasing the entry
// and the second finding nothing to release. An unmatched close is already a no-op.
SEC("kprobe/tcp_done")
int BPF_KPROBE(sr_tcp_done, struct sock *sk)
{
	if (!sk)
		return 0;

	sr_emit_close(sk);
	return 0;
}

// The TLS programs. They attach to the read and write calls of a TLS library, where
// the bytes are still, or already, plaintext, and only when TLS coverage is on.
//
//	uprobe     SSL_set_fd                      binds a session to its socket
//	uprobe     SSL_read, SSL_write             remembers the buffer
//	uprobe     SSL_read_ex, SSL_write_ex       the same, with the count by pointer
//	uretprobe  SSL_read, SSL_read_ex           plaintext that arrived
//	uretprobe  SSL_write, SSL_write_ex         plaintext that was sent
//	uprobe     SSL_free                        the session is gone
//
// Every argument used is a register. Nothing inside a session object is read, so the
// programs are the same for OpenSSL 1.1, OpenSSL 3 and BoringSSL.
//
// Events carry the socket's identity, not the session's, so the connection is one
// entry in userspace however it is read, and its close is the socket's.

// The vendored struct fdtable has no max_fds, which is what bounds the index.
struct fdtable___red {
	unsigned int max_fds;
	struct file **fd;
};

#define SR_S_IFMT 00170000
#define SR_S_IFSOCK 0140000
#define SR_SOCK_STREAM 1

// sr_sock_of_fd finds the TCP socket behind a descriptor of the current process.
statfunc struct sock *sr_sock_of_fd(int fd)
{
	struct task_struct *task = (struct task_struct *)bpf_get_current_task();
	struct fdtable___red *fdt = (struct fdtable___red *)BPF_CORE_READ(task, files, fdt);
	if (!fdt || fd < 0 || (__u32)fd >= BPF_CORE_READ(fdt, max_fds))
		return NULL;

	struct file **fds = BPF_CORE_READ(fdt, fd);
	struct file *file = NULL;
	if (bpf_probe_read_kernel(&file, sizeof(file), &fds[fd]) != 0 || !file)
		return NULL;
	if ((BPF_CORE_READ(file, f_inode, i_mode) & SR_S_IFMT) != SR_S_IFSOCK)
		return NULL;

	struct socket *sock = BPF_CORE_READ(file, private_data);
	if (!sock || BPF_CORE_READ(sock, type) != SR_SOCK_STREAM)
		return NULL;
	return BPF_CORE_READ(sock, sk);
}

statfunc struct sr_tls_key sr_tls_key_of(__u64 ssl)
{
	struct sr_tls_key key = {};
	key.ssl = ssl;
	key.tgid = bpf_get_current_pid_tgid() >> 32;
	return key;
}

SEC("uprobe/SSL_set_fd")
int BPF_KPROBE(sr_tls_set_fd, void *ssl, int fd)
{
	// Whatever the session was bound to, it is not any more, even if what it is bound
	// to now can't be named below.
	struct sr_tls_key key = sr_tls_key_of((__u64)ssl);
	bpf_map_delete_elem(&sr_tls_sessions, &key);

	struct sock *sk = sr_sock_of_fd(fd);
	if (!sk)
		return 0;

	struct sr_event_hdr hdr = {};
	if (sr_fill_tuple(sk, &hdr) != 0)
		return 0;
	// A client may bind the descriptor before connecting it. There is no connection
	// to name yet, so it stays with the socket programs.
	if (hdr.lport == 0 || hdr.dport == 0)
		return 0;

	struct sr_tls_session session = {};
	session.sk = (__u64)sk;
	__builtin_memcpy(session.tuple.saddr, hdr.saddr, sizeof(hdr.saddr));
	__builtin_memcpy(session.tuple.daddr, hdr.daddr, sizeof(hdr.daddr));
	session.tuple.lport = hdr.lport;
	session.tuple.dport = hdr.dport;
	session.tuple.family = hdr.family;

	// The session first: the socket entry is ignored until it names one that exists.
	bpf_map_update_elem(&sr_tls_sessions, &key, &session, BPF_ANY);
	bpf_map_update_elem(&sr_tls_socks, &session.sk, &key, BPF_ANY);
	return 0;
}

SEC("uprobe/SSL_free")
int BPF_KPROBE(sr_tls_free, void *ssl)
{
	struct sr_tls_key key = sr_tls_key_of((__u64)ssl);
	bpf_map_delete_elem(&sr_tls_sessions, &key);
	return 0;
}

statfunc void sr_tls_begin(void *ssl, void *buf, void *len_ptr)
{
	struct sr_tls_call call = {};
	call.ssl = (__u64)ssl;
	call.buf = (__u64)buf;
	call.len_ptr = (__u64)len_ptr;
	call.at = bpf_ktime_get_ns();

	__u64 id = bpf_get_current_pid_tgid();
	bpf_map_update_elem(&sr_tls_calls, &id, &call, BPF_ANY);
}

SEC("uprobe/SSL_rw")
int BPF_KPROBE(sr_tls_rw, void *ssl, void *buf)
{
	sr_tls_begin(ssl, buf, NULL);
	return 0;
}

SEC("uprobe/SSL_rw_ex")
int BPF_KPROBE(sr_tls_rw_ex, void *ssl, void *buf, size_t num, void *len_ptr)
{
	sr_tls_begin(ssl, buf, len_ptr);
	return 0;
}

// sr_tls_end reports a finished library call. A call that failed, or that has to be
// retried, moved no plaintext and reports nothing.
//
// A read is stamped when it returned and a write when it began, which is when the
// socket programs stamp them, so a latency means the same thing with TLS as without.
statfunc void sr_tls_end(int ret, __u8 direction)
{
	__u64 id = bpf_get_current_pid_tgid();
	struct sr_tls_call *found = bpf_map_lookup_elem(&sr_tls_calls, &id);
	if (!found)
		return;

	struct sr_tls_call call = *found;
	bpf_map_delete_elem(&sr_tls_calls, &id);
	if (ret <= 0)
		return;

	__u64 len = (__u32)ret;
	if (call.len_ptr && bpf_probe_read_user(&len, sizeof(len), (const void *)call.len_ptr) != 0)
		return;
	if (len == 0)
		return;

	struct sr_tls_key key = sr_tls_key_of(call.ssl);
	struct sr_tls_session *bound = bpf_map_lookup_elem(&sr_tls_sessions, &key);
	if (!bound)
		return;
	struct sr_tls_session session = *bound;

	// An entry written for the ciphertext says nothing about the plaintext.
	struct sr_tuple *skip = bpf_map_lookup_elem(&sr_skip, &session.sk);
	if (skip && skip->tls && skip->lport == session.tuple.lport && skip->dport == session.tuple.dport &&
	    __builtin_memcmp(skip->daddr, session.tuple.daddr, sizeof(skip->daddr)) == 0)
		return;

	__u64 at = direction == SR_DIR_TLS_SEND ? call.at : bpf_ktime_get_ns();
	sr_submit((struct sock *)session.sk, &session, direction, at, len, call.buf, len);
}

SEC("uretprobe/SSL_read")
int BPF_KRETPROBE(sr_tls_read_exit, int ret)
{
	sr_tls_end(ret, SR_DIR_TLS_RECV);
	return 0;
}

SEC("uretprobe/SSL_write")
int BPF_KRETPROBE(sr_tls_write_exit, int ret)
{
	sr_tls_end(ret, SR_DIR_TLS_SEND);
	return 0;
}
