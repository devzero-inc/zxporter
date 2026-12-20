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
