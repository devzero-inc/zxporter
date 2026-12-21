# Runtime detection (Node.js, .NET, Go, Rust, C, C++, GraalVM, Python, Ruby, Deno, Bun)

`zxporter-nodemon` automatically detects the language runtime running in every
container on the node — no customer opt-in, no workload changes — and reports
existence + best-effort version to the control plane, the same way JVM and
Node.js detection work. This seeds runtime-aware heuristics for memory
request/limit recommendations (each runtime has different heap-sizing and
OOM-failure behavior).

Detection is entirely passive: nothing is ever executed, and only /proc
pseudo-files and bounded, streamed reads of on-disk binaries are used. It rides
on the same privilege grant as JVM detection (`hostPID` + root + `SYS_PTRACE`),
gated by `runtimeMetrics.enabled` (default `true`).

## Detection & version resolution per runtime

| Runtime | Detected via | Version sources (in order) |
|---|---|---|
| Node.js (`nodejs`) | comm/argv0 `node`, or interpreter exe basename (npm/npx-style script comms) | `NODE_VERSION` env (official Docker Hub images); embedded `nodejs.org/download/release/vX.Y.Z/` release-URL scan |
| .NET (`dotnet`) | comm/argv0 `dotnet`, or mapped `libcoreclr.so` (apphost-deployed apps) | `DOTNET_VERSION` env; `Microsoft.NETCore.App/<ver>/` in `/proc/<pid>/maps` |
| Go (`go`) | embedded Go build info in the executable (probe) | build info (`go1.x.y`, prefix stripped) |
| Rust (`rust`) | rustc toolchain stamp in the ELF `.comment` section (probe); fallback: embedded `/rustc/<hash>/` panic-metadata paths | rustc version from `.comment` (toolchain version — Rust has no runtime; empty for fully stripped binaries) |
| C++ (`cpp`) | native ELF executable no other runtime claimed (last probe stage) that links `libstdc++`/`libc++` (DT_NEEDED) or carries one statically (the `St9exception` typeinfo name in `.rodata` — envoy, mongod) | compiler stamp in `.comment`, as `clang X.Y.Z` / `gcc X.Y.Z` (empty when `.comment` was stripped, as Debian packages do) |
| C (`c`) | any other native ELF executable at that stage (nginx, postgres, redis, haproxy) | same as C++ |
| GraalVM native-image (`graalvm-native-image`) | SubstrateVM ELF section in the executable (probe) | embedded `GraalVM ...` release string (best-effort) |
| Python (`python`) | comm/argv0 `python[x[.y]]`, or interpreter exe basename (gunicorn/celery-style script comms) | `PYTHON_VERSION` env; exe basename; comm |
| Ruby (`ruby`) | comm/argv0 `ruby`, or interpreter exe basename (puma/rails-style) | `RUBY_VERSION` env; `libruby.so.<ver>` in maps |
| Deno (`deno`) | comm/argv0 `deno` | `DENO_VERSION` env; embedded `Deno/x.y.z` user-agent scan |
| Bun (`bun`) | comm/argv0 `bun` | `BUN_VERSION` env; embedded `Bun/x.y.z` user-agent scan |

Version may legitimately be empty (stripped/custom builds) — the workload is
still reported as detected.

C/C++ is decided by elimination, so the last probe stage guards against the
binaries that are native but are not a C/C++ workload:

- **Wrappers are never reported.** Shells, init shims (`tini`, `dumb-init`,
  `catatonit`, `pause`, `su-exec`, s6/runit supervisors), `busybox`/`toybox`
  applets and idle coreutils (`sleep`, `tail`, ...) are matched by exe basename
  and dropped. Otherwise nearly every container would also report C.
- **Native hosts of another runtime report as that runtime.** A binary that
  maps or links `libpython` (uWSGI, mod_wsgi), `libruby` or `libnode` reports
  as Python/Ruby/Node.js. `.rodata` markers catch stripped Rust binaries
  (`RUST_BACKTRACE`) and .NET hosts (`hostfxr_main_startupinfo`, which covers
  self-contained single-file apps and an apphost seen before it maps
  libcoreclr), since those link libstdc++ too.
- Rarer native languages (Zig, Nim, Haskell, Swift, Fortran) carry no marker
  here and report as C.

GraalVM native-image detection exists specifically because those are Java
workloads the hsperfdata-based JVM detector cannot see (no HotSpot, no perf
counters file).

## Endpoint

These detections are served in the `runtimes` bucket of the combined endpoint
(alongside the `jvm` bucket — see `docs/jvm-metrics.md`; JVM stays separate
because its payload is hsperfdata-backed heap metrics + flag extraction, not
just existence + version):

```
GET http://<nodemon>:6061/container/runtime-metrics
```

Supports the same `?container=`, `?pod=`, `?namespace=`, `?node=` filters.
Example entry:

```json
{
  "runtime": "go",
  "node_name": "worker-1",
  "pod": "go-app-5b5f7dd8b9-x2j4k",
  "namespace": "default",
  "container": "app",
  "container_id": "42726430c4ac…",
  "pid_host": 6339,
  "pid_ns": 1,
  "version": "1.26.3",
  "version_source": "buildinfo",
  "raw_cmdline": "caddy run --config /etc/caddy/Caddyfile",
  "go_env": {"GOMEMLIMIT": "1800MiB", "GOGC": "off"},
  "timestamp": "2026-07-01T20:41:09Z"
}
```

`go_env` appears only on `"go"` entries. It holds the `GOMEMLIMIT` and `GOGC`
the process started with, read from `/proc/<pid>/environ` on every cycle, so it
includes values a Dockerfile `ENV` or `envFrom` set. It is omitted when environ
cannot be read (nodemon without root) and is `{}` when neither variable is set.
Only values the Go runtime accepts are reported (`GOMEMLIMIT`: a byte count with
an optional `B`/`KiB`/`MiB`/`GiB`/`TiB` suffix, or `off`; `GOGC`: an int32 or
`off`); anything else counts as unset, which is how Go itself treats a malformed
`GOGC`.

### Go heap (`go_heap`, eBPF probe)

In the root mode of `runtimeMetrics` (the default: the chart adds the `BPF`,
`PERFMON`, `SYS_ADMIN` and `SYS_RESOURCE` capabilities there, and keeps the
RuntimeDefault seccomp profile; the probe needs kernel 5.8+),
`"go"` entries also carry what the Go GC itself measured:

```json
"go_heap": {
  "gc_cycles_total": 412,
  "live_heap_max_bytes": 52428800,
  "memory_limit_bytes": 1887436800,
  "gc_percent": 100
}
```

| Field | Meaning |
|---|---|
| `live_heap_max_bytes` | Largest live heap a GC cycle marked during nodemon's last 30 s collection interval: `/gc/heap/live:bytes` in `runtime/metrics` terms (objects allocated during the mark count as live, as in Go). Absent when no cycle ran in the interval. |
| `memory_limit_bytes` | Effective `GOMEMLIMIT` at the last cycle, however it was set: environment, `debug.SetMemoryLimit`, automemlimit. `9223372036854775807` means no limit. |
| `gc_percent` | Effective `GOGC` at the last cycle; negative means off. |
| `gc_cycles_total` | GC cycles seen since the probe attached; cumulative, so a reader polling at its own cadence still gets the rate. |

How: nodemon places one uprobe per executable file (two containers of one image
share it) on `runtime.(*gcControllerState).resetLive`, which the GC calls once
per cycle during mark termination, with the world stopped, as
`resetLive(&gcController, bytesMarked)`. The BPF program reads `bytesMarked`
and the receiver from the Go register ABI argument registers, the two fields
from the receiver at offsets generated per Go minor from DWARF
(`make generate-goheap-offsets`), and keeps per pid the interval maximum, the
cycle count and the last limit and GOGC in a pair of BPF maps nodemon flips and
drains every cycle. The function address comes from the binary's
`.gopclntab` and `runtime.firstmoduledata`, so stripped (`-s -w`), PIE and
externally linked (cgo) binaries all work.

`go_heap` is absent, and nothing is guessed, when:

- the probe is disabled, or cannot load (no capabilities, an old kernel, a
  seccomp profile that blocks `bpf`): nodemon logs it once and otherwise runs
  as without it;
- the Go version is not in the offsets table (Go 1.21 through 1.27 today; a new
  minor needs a regeneration), or the binary does not have the expected shape
  (symbol missing, unexpected prologue or moduledata, another architecture);
  nodemon counts these per executable and logs the counts when they change;
- the process has not completed a GC cycle since the probe attached (the first
  30 s after nodemon sees it, at least).

Cost: one uprobe hit per GC cycle, inside the mark-termination pause. On arm64
the BPF program runs in 0.25-0.4 µs and the hit added about 2 µs to the pause;
no throughput change was measurable on a GC-bound program. The zxporter
snapshot carries it as `goHeap` (`gcCyclesTotal`, `liveHeapMaxBytes`,
`memoryLimitBytes`, `gcPercent`); when a container runs several Go processes,
the one with a measurement, then the larger live heap, is kept.

The zxporter collector attaches these to `ContainerMetricsSnapshot.runtimeProcesses`
(one entry per detected runtime per container) flowing through the generic
`ContainerResource` pipeline to the control plane.

## Cost bounds

- The /proc walk is shared with JVM/Node.js discovery — one walk per query.
- Executable probes (Go build info, GraalVM ELF section) read only file
  headers/sections and run only for containerized processes not classifiable
  from comm/cmdline.
- Binary version scans stream in 4MiB chunks with a hard 64MiB cap — peak
  memory is the chunk buffer, not the scan window — and results are cached per
  container with bounded retries (5 attempts) for unresolvable binaries.
