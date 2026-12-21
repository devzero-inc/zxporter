package goheap

import (
	"bytes"
	"debug/elf"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var machines = map[string]elf.Machine{"amd64": elf.EM_X86_64, "arm64": elf.EM_AARCH64}

// buildGo builds a trivial Go program for linux/goarch with the toolchain
// running the test and returns its path.
func buildGo(t *testing.T, goarch, buildmode string, cgo bool, ldflags string) string {
	t.Helper()
	dir := t.TempDir()
	src := "package main\n\nimport \"runtime\"\n\nfunc main() { runtime.GC() }\n"
	if cgo {
		src = "package main\n\n// static int one(void) { return 1; }\nimport \"C\"\n\nimport \"runtime\"\n\nfunc main() { _ = C.one(); runtime.GC() }\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(src), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module probe\n\ngo 1.21\n"), 0o600))
	out := filepath.Join(dir, "bin")
	// The toolchain running this test, so the binary's Go version is known.
	goCmd := filepath.Join(runtime.GOROOT(), "bin", "go") //nolint:staticcheck // GOROOT of the test's own toolchain is exactly what is wanted
	cmd := exec.Command(goCmd, "build", "-buildmode="+buildmode, "-ldflags="+ldflags, "-o", out, ".")
	cmd.Dir = dir
	cgoEnabled := "0"
	if cgo {
		cgoEnabled = "1"
	}
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH="+goarch, "CGO_ENABLED="+cgoEnabled, "GOFLAGS=", "GOTOOLCHAIN=local", "GOROOT=")
	b, err := cmd.CombinedOutput()
	require.NoError(t, err, string(b))
	return out
}

// symtabFileOffset is the probe function's file offset per the ELF symbol
// table, which only an unstripped binary has.
func symtabFileOffset(t *testing.T, path string) uint64 {
	t.Helper()
	f, err := elf.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	syms, err := f.Symbols()
	require.NoError(t, err)
	for _, s := range syms {
		if s.Name != ProbeSymbol {
			continue
		}
		off, err := fileOffset(f, s.Value)
		require.NoError(t, err)
		return off
	}
	t.Fatalf("%s not in the symbol table of %s", ProbeSymbol, path)
	return 0
}

func resolveFile(t *testing.T, path string, arch elf.Machine) (Target, error) {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	return Resolve(f, arch)
}

// Resolve never reads the symbol table, so a stripped build must resolve to
// the same offset its unstripped twin's symbol table gives.
func TestResolve_StrippedBinaryResolvesToTheSymbolTableOffset(t *testing.T) {
	if testing.Short() {
		t.Skip("builds Go binaries")
	}
	type variant struct {
		goarch, buildmode string
		cgo               bool
		extldflags        string
	}
	variants := []variant{
		{"amd64", "exe", false, ""},
		{"arm64", "exe", false, ""},
		{"amd64", "pie", false, ""},
		{"arm64", "pie", false, ""},
	}
	// External linking puts C start-up code ahead of runtime.text, so .text
	// no longer starts at it. Needs a C toolchain for the host.
	if _, err := exec.LookPath("gcc"); err == nil && runtime.GOOS == "linux" && machines[runtime.GOARCH] != 0 {
		variants = append(variants, variant{runtime.GOARCH, "exe", true, ""}, variant{runtime.GOARCH, "pie", true, ""})
		// lld leaves a PIE's relocated data words zero in the file, so
		// runtime.firstmoduledata is only found through its relocations.
		if _, err := exec.LookPath("ld.lld"); err == nil {
			variants = append(variants, variant{runtime.GOARCH, "pie", true, "-fuse-ld=lld"})
		} else {
			t.Log("no ld.lld: a PIE whose relocated words are zero in the file is not covered")
		}
	} else {
		t.Log("no gcc on linux/amd64|arm64: externally linked binaries not covered")
	}
	for _, v := range variants {
		name := v.goarch + "/" + v.buildmode
		if v.cgo {
			name += "/cgo"
		}
		ldflags := ""
		if v.extldflags != "" {
			name += "/" + v.extldflags
			ldflags = "-extldflags=" + v.extldflags
		}
		t.Run(name, func(t *testing.T) {
			want := symtabFileOffset(t, buildGo(t, v.goarch, v.buildmode, v.cgo, ldflags))
			got, err := resolveFile(t, buildGo(t, v.goarch, v.buildmode, v.cgo, strings.TrimSpace("-s -w "+ldflags)), machines[v.goarch])
			require.NoError(t, err)
			assert.Equal(t, want, got.FileOffset)
			assert.Equal(t, runtime.Version(), strings.Fields(got.GoVersion)[0])
			wantOffsets, ok := OffsetsFor(runtime.Version())
			require.True(t, ok, "toolchain %s is not in the offsets table; regenerate it", runtime.Version())
			assert.Equal(t, wantOffsets, got.Offsets)
		})
	}
}

func TestResolve_RefusesWhatItCannotProbe(t *testing.T) {
	if testing.Short() {
		t.Skip("builds Go binaries")
	}
	amd64 := buildGo(t, "amd64", "exe", false, "-s -w")

	t.Run("another architecture", func(t *testing.T) {
		_, err := resolveFile(t, amd64, elf.EM_AARCH64)
		assert.ErrorIs(t, err, ErrArch)
	})
	t.Run("not an ELF file", func(t *testing.T) {
		_, err := Resolve(bytes.NewReader([]byte("#!/bin/sh\necho hi\n")), elf.EM_X86_64)
		assert.ErrorIs(t, err, ErrNotGo)
	})
	t.Run("Go version not in the table", func(t *testing.T) {
		minor, ok := goMinor(runtime.Version())
		require.True(t, ok)
		saved := offsetsByMinor[minor]
		delete(offsetsByMinor, minor)
		t.Cleanup(func() { offsetsByMinor[minor] = saved })

		_, err := resolveFile(t, amd64, elf.EM_X86_64)
		assert.ErrorIs(t, err, ErrUnknownVersion)
	})
	t.Run("function not in pclntab", func(t *testing.T) {
		f, err := elf.Open(amd64)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		_, err = findFunc(f.Section(".gopclntab"), "runtime.(*gcControllerState).noSuchMethod")
		assert.ErrorIs(t, err, ErrSymbolNotFound)
	})
	t.Run("address off the function prologue", func(t *testing.T) {
		f, err := elf.Open(amd64)
		require.NoError(t, err)
		defer func() { _ = f.Close() }()
		fn, err := findFunc(f.Section(".gopclntab"), ProbeSymbol)
		require.NoError(t, err)
		text, err := findRuntimeText(f, f.Section(".gopclntab").Addr, fn)
		require.NoError(t, err)
		require.NoError(t, checkPrologue(f, text+uint64(fn.entryOff)))
		assert.ErrorIs(t, checkPrologue(f, text+uint64(fn.entryOff)+1), ErrLayout)
	})
}
