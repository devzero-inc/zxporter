#!/usr/bin/env bash
# Loads and attaches zxporter-netmon's request-metric BPF programs on several kernels,
# each in a small VM. Needs docker, cpio, qemu-system-x86_64 and qemu-system-aarch64.
# Runs on macOS too.
#
#   hack/bpf-kernel-test.sh                        # every kernel below
#   hack/bpf-kernel-test.sh amd64/6.1 arm64/6.1    # only these
set -euo pipefail

cd "$(dirname "$0")/.."
kernels=("$@")
[ ${#kernels[@]} -gt 0 ] || kernels=(
  amd64/5.10 amd64/5.15 amd64/6.1 amd64/6.6 amd64/6.12 amd64/6.18
  arm64/5.10 arm64/5.15 arm64/6.1 arm64/6.6 arm64/6.12
)

work=$(mktemp -d)
trap 'rm -rf "${work:?}"' EXIT

for arch in amd64 arm64; do
  mkdir "$work/$arch"
  GOOS=linux GOARCH=$arch CGO_ENABLED=0 go test -c -o "$work/$arch/init" \
    ./internal/networkmonitor/redmetrics/socketprobe
  (cd "$work/$arch" && echo init | cpio -o -H newc 2>/dev/null | gzip -1 >initrd.gz)
done

run() {
  local arch=${1%/*} version=${1#*/} id
  local dir=$work/$arch image=ghcr.io/cilium/ci-kernels:$version
  local log=$dir/$version.log console
  local -a qemu
  # By digest of the one platform, because docker keeps a single platform per tag.
  image=ghcr.io/cilium/ci-kernels@$(docker manifest inspect "$image" |
    python3 -c 'import json,sys; print(next(m["digest"] for m in json.load(sys.stdin)["manifests"] if m["platform"]["architecture"] == sys.argv[1]))' "$arch")
  docker pull -q --platform "linux/$arch" "$image" >/dev/null
  id=$(docker create --platform "linux/$arch" "$image" none)
  docker cp -q "$id:/boot/vmlinuz" "$dir/vmlinuz-$version"
  docker rm "$id" >/dev/null

  case $arch in
    amd64) qemu=(qemu-system-x86_64 -M q35) console=ttyS0 ;;
    arm64) qemu=(qemu-system-aarch64 -M virt) console=ttyAMA0 ;;
  esac
  # The tracing pair needs 5.17, and 6.4 on arm64.
  local receive=fentry/fexit
  case $1 in */5.10 | */5.15 | arm64/6.1) receive=kprobe/kretprobe ;; esac

  # Emulated, not KVM, so that it runs on any machine.
  perl -e 'alarm 180; exec @ARGV' "${qemu[@]}" -accel tcg -cpu max -smp 2 -m 1024 \
    -nographic -no-reboot -kernel "$dir/vmlinuz-$version" -initrd "$dir/initrd.gz" \
    -append "console=$console quiet panic=-1 rdinit=/init BPF_TEST_VM=init BPF_TEST_RECEIVE=$receive" >"$log" 2>&1 || true

  # A skipped test also ends without an error, so look for the pass itself.
  if grep -qa '^--- PASS: TestEveryProgramLoads' "$log" && grep -qa 'BPF_TEST_RESULT err=<nil>' "$log"; then
    echo "ok   $1"
    return
  fi
  echo "FAIL $1"
  tail -n 60 "$log"
  return 1
}

pids=()
for kernel in "${kernels[@]}"; do
  run "$kernel" &
  pids+=($!)
done
failed=0
for pid in "${pids[@]}"; do wait "$pid" || failed=1; done
exit "$failed"
