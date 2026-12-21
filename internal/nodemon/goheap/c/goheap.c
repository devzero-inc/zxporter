// SPDX-License-Identifier: (GPL-2.0-only OR BSD-2-Clause)
//
// uprobe on runtime.(*gcControllerState).resetLive, which the Go GC calls once
// per cycle, with the world stopped, as resetLive(&gcController, bytesMarked).
// Under the Go register ABI the receiver is the first integer argument register
// and bytesMarked (this cycle's live heap) the second.
//
// Per process (tgid) it keeps the largest live heap, a GC count, and the last
// memory limit and GOGC read from the receiver. Two maps are filled in turn:
// user space flips `active` and then drains the other map, so reading and
// resetting never races a writer.
//
// Self-contained on purpose: no vmlinux.h, no libbpf headers, no CO-RE. It
// reads only user memory and the uapi pt_regs layout, both stable.

typedef unsigned int __u32;
typedef int __s32;
typedef unsigned long long __u64;
typedef long long __s64;

#define SEC(name) __attribute__((section(name), used))
#define __uint(name, val) int (*name)[val]
#define __type(name, val) typeof(val) *name

#define BPF_MAP_TYPE_ARRAY 2
#define BPF_MAP_TYPE_LRU_HASH 9
#define BPF_ANY 0
#define BPF_NOEXIST 1

static void *(*bpf_map_lookup_elem)(void *map, const void *key) = (void *)1;
static long (*bpf_map_update_elem)(void *map, const void *key, const void *value, __u64 flags) = (void *)2;
static __u64 (*bpf_get_current_pid_tgid)(void) = (void *)14;
static long (*bpf_probe_read_user)(void *dst, __u32 size, const void *unsafe_ptr) = (void *)112;

#if defined(__TARGET_ARCH_x86)
// arch/x86/include/uapi/asm/ptrace.h, x86_64
struct pt_regs {
	unsigned long r15, r14, r13, r12, bp, bx, r11, r10, r9, r8;
	unsigned long ax, cx, dx, si, di, orig_ax, ip, cs, flags, sp, ss;
};
#define GO_ARG1(r) ((r)->ax)
#define GO_ARG2(r) ((r)->bx)
#elif defined(__TARGET_ARCH_arm64)
// arch/arm64/include/uapi/asm/ptrace.h, struct user_pt_regs
struct pt_regs {
	unsigned long regs[31];
	unsigned long sp, pc, pstate;
};
#define GO_ARG1(r) ((r)->regs[0])
#define GO_ARG2(r) ((r)->regs[1])
#else
#error "unsupported architecture"
#endif

struct heap_stats {
	__u64 gc_cycles;
	__u64 max_live_bytes;
	__s64 memory_limit;
	__s32 gc_percent;
	__u32 _pad;
};

#define MAX_PROCS 8192

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, MAX_PROCS);
	__type(key, __u32);
	__type(value, struct heap_stats);
} heap_stats_0 SEC(".maps");

struct {
	__uint(type, BPF_MAP_TYPE_LRU_HASH);
	__uint(max_entries, MAX_PROCS);
	__type(key, __u32);
	__type(value, struct heap_stats);
} heap_stats_1 SEC(".maps");

// active[0] selects the map the probe writes: 0 or 1.
struct {
	__uint(type, BPF_MAP_TYPE_ARRAY);
	__uint(max_entries, 1);
	__type(key, __u32);
	__type(value, __u32);
} active SEC(".maps");

// Per Go layout; set by user space before load. One program is loaded per
// distinct pair, since every binary it attaches to shares the layout.
volatile const __u64 memory_limit_offset = 0;
volatile const __u64 gc_percent_offset = 0;

SEC("uprobe")
int go_reset_live(struct pt_regs *ctx)
{
	__u32 zero = 0;
	__u32 *idx = bpf_map_lookup_elem(&active, &zero);
	if (!idx)
		return 0;
	void *stats = *idx ? (void *)&heap_stats_1 : (void *)&heap_stats_0;

	__u32 tgid = bpf_get_current_pid_tgid() >> 32;
	__u64 live = GO_ARG2(ctx);
	unsigned long ctrl = GO_ARG1(ctx);

	__s64 memory_limit = 0;
	__s32 gc_percent = 0;
	if (bpf_probe_read_user(&memory_limit, sizeof(memory_limit), (void *)(ctrl + memory_limit_offset)) ||
	    bpf_probe_read_user(&gc_percent, sizeof(gc_percent), (void *)(ctrl + gc_percent_offset)))
		return 0;

	struct heap_stats *s = bpf_map_lookup_elem(stats, &tgid);
	if (!s) {
		struct heap_stats init = {};
		bpf_map_update_elem(stats, &tgid, &init, BPF_NOEXIST);
		s = bpf_map_lookup_elem(stats, &tgid);
		if (!s)
			return 0;
	}
	// One process runs at most one GC cycle at a time, and resetLive runs
	// with its world stopped, so these plain updates do not race.
	s->gc_cycles++;
	if (live > s->max_live_bytes)
		s->max_live_bytes = live;
	s->memory_limit = memory_limit;
	s->gc_percent = gc_percent;
	return 0;
}

char LICENSE[] SEC("license") = "Dual BSD/GPL";
