package nodemon

import (
	"debug/elf"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// writePidFile writes a file into a fake /proc/<pid> dir.
func writePidFile(t *testing.T, pidDir, name string, content []byte) {
	t.Helper()
	require.NoError(t, os.WriteFile(filepath.Join(pidDir, name), content, 0o644))
}

func TestResolveDotnetVersion(t *testing.T) {
	t.Run("from env", func(t *testing.T) {
		pidDir := t.TempDir()
		writePidFile(t, pidDir, "environ", []byte("DOTNET_VERSION=8.0.11\x00PATH=/usr/bin\x00"))
		v, src := resolveDotnetVersion(pidDir)
		assert.Equal(t, "8.0.11", v)
		assert.Equal(t, runtimeVersionSourceEnv, src)
	})

	t.Run("from maps", func(t *testing.T) {
		pidDir := t.TempDir()
		writePidFile(t, pidDir, "environ", []byte("PATH=/usr/bin\x00"))
		writePidFile(t, pidDir, "maps", []byte(
			"7f0000000000-7f0000001000 r-xp 00000000 00:00 1 /usr/share/dotnet/shared/Microsoft.NETCore.App/9.0.4/libcoreclr.so\n"))
		v, src := resolveDotnetVersion(pidDir)
		assert.Equal(t, "9.0.4", v)
		assert.Equal(t, runtimeVersionSourceMaps, src)
	})

	t.Run("unresolvable", func(t *testing.T) {
		pidDir := t.TempDir()
		v, src := resolveDotnetVersion(pidDir)
		assert.Empty(t, v)
		assert.Empty(t, src)
	})
}

func TestResolveGoVersion_FromTestBinaryBuildInfo(t *testing.T) {
	pidDir := t.TempDir()
	self, err := os.Executable()
	require.NoError(t, err)
	require.NoError(t, os.Symlink(self, filepath.Join(pidDir, "exe")))

	v, src := resolveGoVersion(pidDir)
	assert.NotEmpty(t, v)
	assert.NotContains(t, v, "go", "version should have the go prefix stripped")
	assert.Equal(t, runtimeVersionSourceBuildInfo, src)
}

func TestResolvePythonVersion(t *testing.T) {
	t.Run("from env", func(t *testing.T) {
		pidDir := t.TempDir()
		writePidFile(t, pidDir, "environ", []byte("PYTHON_VERSION=3.12.4\x00"))
		v, src := resolvePythonVersion(pidDir)
		assert.Equal(t, "3.12.4", v)
		assert.Equal(t, runtimeVersionSourceEnv, src)
	})

	t.Run("from exe path", func(t *testing.T) {
		pidDir := t.TempDir()
		// Fake target binary under the pid's /root overlay so readlink+join resolves.
		binDir := filepath.Join(pidDir, "root", "usr", "local", "bin")
		require.NoError(t, os.MkdirAll(binDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "python3.11"), []byte{}, 0o755))
		require.NoError(t, os.Symlink("/usr/local/bin/python3.11", filepath.Join(pidDir, "exe")))

		v, src := resolvePythonVersion(pidDir)
		assert.Equal(t, "3.11", v)
		assert.Equal(t, runtimeVersionSourceExePath, src)
	})

	t.Run("from comm", func(t *testing.T) {
		pidDir := t.TempDir()
		writePidFile(t, pidDir, "comm", []byte("python3.9\n"))
		v, src := resolvePythonVersion(pidDir)
		assert.Equal(t, "3.9", v)
		assert.Equal(t, runtimeVersionSourceComm, src)
	})
}

// TestResolveVersionFromCmdline covers the rootless path: environ, exe and
// root/ are unreadable (absent here), only comm and cmdline remain.
func TestResolveVersionFromCmdline(t *testing.T) {
	cases := []struct {
		name    string
		kind    processKind
		comm    string
		cmdline string
		want    string
	}{
		{"python versioned binary", processKindPython, "python", "/usr/local/bin/python3.12\x00app.py\x00", "3.12"},
		{"python shebang script", processKindPython, "gunicorn", "/usr/local/bin/python3.11\x00/usr/local/bin/gunicorn\x00", "3.11"},
		{"python version in a later argument is ignored", processKindPython, "gunicorn",
			"/usr/local/bin/python\x00/usr/local/lib/python3.11/site-packages/gunicorn/__main__.py\x00", ""},
		{"python uv-managed interpreter beats the binary name", processKindPython, "python",
			"/root/.local/share/uv/python/cpython-3.12.4-linux-x86_64-gnu/bin/python3.12\x00-m\x00app\x00", "3.12.4"},
		{"python pyenv", processKindPython, "python", "/root/.pyenv/versions/3.10.14/bin/python\x00main.py\x00", "3.10.14"},
		{"python unversioned", processKindPython, "python", "python\x00-m\x00uvicorn\x00app:api\x00", ""},
		{"node nvm", processKindNode, "node", "/home/app/.nvm/versions/node/v20.11.1/bin/node\x00server.js\x00", "20.11.1"},
		{"node volta", processKindNode, "node", "/root/.volta/tools/image/node/22.3.0/bin/node\x00dist/main.js\x00", "22.3.0"},
		{"node tarball", processKindNode, "node", "/opt/node-v18.20.4-linux-x64/bin/node\x00index.js\x00", "18.20.4"},
		{"node unversioned", processKindNode, "node", "node\x00/app/node_modules/.bin/next\x00start\x00", ""},
		{"node argv0 beats a versioned script path", processKindNode, "node",
			"/opt/node-v20.11.1-linux-x64/bin/node\x00/cache/node/18.20.4/server.js\x00", "20.11.1"},
		{"node version in a script path is ignored", processKindNode, "node", "node\x00/cache/node/18.20.4/server.js\x00", ""},
		{"java distro jdk path", processKindJava, "java", "/usr/lib/jvm/java-17-openjdk-amd64/bin/java\x00-jar\x00app.jar\x00", "17"},
		{"java only argv0 counts", processKindJava, "java", "java\x00-jar\x00/app/java-21-tools.jar\x00", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pidDir := t.TempDir()
			writePidFile(t, pidDir, "comm", []byte(tc.comm+"\n"))
			writePidFile(t, pidDir, "cmdline", []byte(tc.cmdline))
			v, src := resolveRuntimeVersion(tc.kind, pidDir)
			assert.Equal(t, tc.want, v)
			if tc.want == "" {
				assert.Empty(t, src)
			} else {
				assert.Equal(t, runtimeVersionSourceCmdline, src)
			}
		})
	}
}

func TestResolveRubyVersion(t *testing.T) {
	t.Run("from env", func(t *testing.T) {
		pidDir := t.TempDir()
		writePidFile(t, pidDir, "environ", []byte("RUBY_VERSION=3.3.4\x00"))
		v, src := resolveRubyVersion(pidDir)
		assert.Equal(t, "3.3.4", v)
		assert.Equal(t, runtimeVersionSourceEnv, src)
	})

	t.Run("from maps", func(t *testing.T) {
		pidDir := t.TempDir()
		writePidFile(t, pidDir, "maps", []byte(
			"7f0000000000-7f0000001000 r-xp 00000000 00:00 1 /usr/local/lib/libruby.so.3.2.4\n"))
		v, src := resolveRubyVersion(pidDir)
		assert.Equal(t, "3.2.4", v)
		assert.Equal(t, runtimeVersionSourceMaps, src)
	})
}

func TestResolveDenoAndBunVersion_FromBinaryScan(t *testing.T) {
	makePidDirWithExeContent := func(t *testing.T, content string) string {
		pidDir := t.TempDir()
		binDir := filepath.Join(pidDir, "root", "usr", "bin")
		require.NoError(t, os.MkdirAll(binDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "rt"),
			[]byte("\x00junk\x00"+content+"\x00more"), 0o755))
		require.NoError(t, os.Symlink("/usr/bin/rt", filepath.Join(pidDir, "exe")))
		return pidDir
	}

	t.Run("deno", func(t *testing.T) {
		pidDir := makePidDirWithExeContent(t, "Deno/1.44.2")
		v, src := resolveDenoVersion(pidDir)
		assert.Equal(t, "1.44.2", v)
		assert.Equal(t, runtimeVersionSourceBinaryScan, src)
	})

	t.Run("bun", func(t *testing.T) {
		pidDir := makePidDirWithExeContent(t, "Bun/1.1.20")
		v, src := resolveBunVersion(pidDir)
		assert.Equal(t, "1.1.20", v)
		assert.Equal(t, runtimeVersionSourceBinaryScan, src)
	})

	t.Run("deno env precedence", func(t *testing.T) {
		pidDir := makePidDirWithExeContent(t, "Deno/1.44.2")
		writePidFile(t, pidDir, "environ", []byte("DENO_VERSION=1.45.0\x00"))
		v, src := resolveDenoVersion(pidDir)
		assert.Equal(t, "1.45.0", v)
		assert.Equal(t, runtimeVersionSourceEnv, src)
	})
}

func TestScanFileSubmatch_MatchSpanningChunkBoundary(t *testing.T) {
	// Place the match straddling the 4MiB chunk boundary to exercise the
	// carried-overlap path.
	const chunkSize = 4 << 20
	path := filepath.Join(t.TempDir(), "bin")
	content := make([]byte, 0, chunkSize+64)
	content = append(content, make([]byte, chunkSize-5)...)
	content = append(content, []byte("Deno/1.2.3 trailing")...)
	require.NoError(t, os.WriteFile(path, content, 0o644))

	assert.Equal(t, "1.2.3", scanFileSubmatch(path, 64<<20, denoUserAgentRe))
}

func TestScanFileSubmatch_RespectsMaxBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "bin")
	content := append(make([]byte, 1<<20), []byte("Deno/1.2.3")...)
	require.NoError(t, os.WriteFile(path, content, 0o644))

	assert.Empty(t, scanFileSubmatch(path, 1<<20, denoUserAgentRe),
		"match beyond maxBytes must not be found")
	assert.Equal(t, "1.2.3", scanFileSubmatch(path, 2<<20, denoUserAgentRe))
}

func TestProbeRuntimeProcess(t *testing.T) {
	t.Run("go binary via buildinfo", func(t *testing.T) {
		pidDir := t.TempDir()
		self, err := os.Executable()
		require.NoError(t, err)
		require.NoError(t, os.Symlink(self, filepath.Join(pidDir, "exe")))
		assert.Equal(t, processKindGo, probeRuntimeProcess(procEntry{PidDir: pidDir}))
	})

	t.Run("script-named python process via exe basename", func(t *testing.T) {
		// gunicorn/celery pattern: comm is the script name, exe is the interpreter.
		pidDir := t.TempDir()
		binDir := filepath.Join(pidDir, "root", "usr", "local", "bin")
		require.NoError(t, os.MkdirAll(binDir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(binDir, "python3.12"), []byte{}, 0o755))
		require.NoError(t, os.Symlink("/usr/local/bin/python3.12", filepath.Join(pidDir, "exe")))
		assert.Equal(t, processKindPython, probeRuntimeProcess(procEntry{PidDir: pidDir, Comm: "gunicorn"}))
	})

	// A native host whose maps show an embedded runtime reports as that
	// runtime. The exe is a C ELF, so without the maps check each would
	// report as C.
	for _, tc := range []struct {
		name, lib string
		want      processKind
	}{
		{"dotnet apphost via mapped libcoreclr", "/usr/share/dotnet/shared/Microsoft.NETCore.App/8.0.11/libcoreclr.so", processKindDotnet},
		{"uwsgi embedding libpython", "/usr/local/lib/libpython3.12.so.1.0", processKindPython},
		{"native host embedding libruby", "/usr/lib/x86_64-linux-gnu/libruby-3.1.so.3.1.2", processKindRuby},
		{"native host embedding libnode", "/usr/lib/libnode.so.115", processKindNode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidDir := t.TempDir()
			writeTestELF(t, filepath.Join(pidDir, "exe"), testELF{needed: []string{"libc.so.6"}})
			writePidFile(t, pidDir, "maps", []byte("7f0000000000-7f0000001000 r-xp 00000000 00:00 1 "+tc.lib+"\n"))
			assert.Equal(t, tc.want, probeRuntimeProcess(procEntry{PidDir: pidDir, Comm: "myapp"}))
		})
	}

	t.Run("non-binary stays unknown", func(t *testing.T) {
		pidDir := t.TempDir()
		writePidFile(t, pidDir, "exe", []byte("just text, not an ELF"))
		assert.Equal(t, processKindUnknown, probeRuntimeProcess(procEntry{PidDir: pidDir}))
	})

	t.Run("missing exe stays unknown", func(t *testing.T) {
		assert.Equal(t, processKindUnknown, probeRuntimeProcess(procEntry{PidDir: t.TempDir()}))
	})
}

func TestNewMemoizedProbe(t *testing.T) {
	makeEntry := func(t *testing.T, target string) procEntry {
		pidDir := t.TempDir()
		require.NoError(t, os.Symlink(target, filepath.Join(pidDir, "exe")))
		return procEntry{PidDir: pidDir, ContainerID: "c1"}
	}

	t.Run("classified result probed once across cycles", func(t *testing.T) {
		calls := 0
		inner := func(procEntry) processKind { calls++; return processKindGo }
		e := makeEntry(t, "/app/mybinary")

		probe, next := newMemoizedProbe(nil, inner)
		assert.Equal(t, processKindGo, probe(e))
		assert.Equal(t, processKindGo, probe(e))   // same cycle
		probe2, _ := newMemoizedProbe(next, inner) // next cycle, seeded
		assert.Equal(t, processKindGo, probe2(e))
		assert.Equal(t, 1, calls)
	})

	t.Run("unknown retried up to cap then pinned", func(t *testing.T) {
		calls := 0
		inner := func(procEntry) processKind { calls++; return processKindUnknown }
		e := makeEntry(t, "/usr/sbin/nginx")

		cache := map[string]probeCacheEntry(nil)
		for cycle := 0; cycle < maxVersionResolveAttempts+3; cycle++ {
			var probe func(procEntry) processKind
			probe, cache = newMemoizedProbe(cache, inner)
			assert.Equal(t, processKindUnknown, probe(e))
		}
		assert.Equal(t, maxVersionResolveAttempts, calls)
	})

	t.Run("different exe in same container probed separately", func(t *testing.T) {
		calls := 0
		inner := func(procEntry) processKind { calls++; return processKindGo }
		probe, _ := newMemoizedProbe(nil, inner)
		assert.Equal(t, processKindGo, probe(makeEntry(t, "/app/one")))
		assert.Equal(t, processKindGo, probe(makeEntry(t, "/app/two")))
		assert.Equal(t, 2, calls)
	})

	t.Run("unreadable exe probed but not cached", func(t *testing.T) {
		calls := 0
		inner := func(procEntry) processKind { calls++; return processKindUnknown }
		e := procEntry{PidDir: t.TempDir(), ContainerID: "c1"} // no exe link
		probe, next := newMemoizedProbe(nil, inner)
		probe(e)
		probe(e)
		assert.Equal(t, 2, calls, "transient unreadable exe must not be memoized")
		assert.Empty(t, next)
	})
}

func TestGraalVMVersionRe(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"GraalVM CE 22.3.1", "22.3.1"},
		{"Oracle GraalVM 21+35.1", ""}, // "Oracle GraalVM" prefix form: version follows directly
		{"GraalVM 21+35.1", "21+35.1"},
		{"nothing here", ""},
	}
	for _, tc := range tests {
		m := graalVMVersionRe.FindStringSubmatch(tc.in)
		if tc.want == "" && tc.in == "Oracle GraalVM 21+35.1" {
			// Documenting current behavior: the "Oracle GraalVM 21+35.1" form DOES
			// match via the bare "GraalVM " prefix.
			require.Len(t, m, 2)
			assert.Equal(t, "21+35.1", m[1])
			continue
		}
		if tc.want == "" {
			assert.Nil(t, m)
			continue
		}
		require.Len(t, m, 2)
		assert.Equal(t, tc.want, m[1])
	}
}

func TestIsNodeProcess(t *testing.T) {
	tests := []struct {
		comm    string
		cmdline string
		want    bool
	}{
		{"node", "", true},
		{"node", "/usr/local/bin/node server.js", true},
		{"", "/usr/local/bin/node server.js", true},
		{"", "/usr/local/bin/node18 server.js", false},
		{"python3", "/usr/bin/python3 app.py", false},
		{"", "", false},
		{"nodejs", "/usr/bin/nodejs app.js", false},
	}

	for _, tc := range tests {
		t.Run(tc.comm+"|"+tc.cmdline, func(t *testing.T) {
			assert.Equal(t, tc.want, isNodeProcess(tc.comm, tc.cmdline))
		})
	}
}

// newFakePidDir builds a /proc/<pid>-like directory: an "environ" file with the
// given NUL-separated content, and (if exeTarget is non-empty) an "exe" symlink
// pointing at exeTarget with binaryContent written under root/<exeTarget>.
func newFakePidDir(t *testing.T, environ string, exeTarget string, binaryContent string) string {
	t.Helper()
	pidDir := t.TempDir()

	require.NoError(t, os.WriteFile(filepath.Join(pidDir, "environ"), []byte(environ), 0o644))

	if exeTarget == "" {
		return pidDir
	}

	require.NoError(t, os.Symlink(exeTarget, filepath.Join(pidDir, "exe")))

	rootPath := filepath.Join(pidDir, "root", exeTarget)
	require.NoError(t, os.MkdirAll(filepath.Dir(rootPath), 0o755))
	require.NoError(t, os.WriteFile(rootPath, []byte(binaryContent), 0o644))

	return pidDir
}

func TestResolveNodeVersion_FromEnv(t *testing.T) {
	pidDir := newFakePidDir(t, "PATH=/usr/bin\x00NODE_VERSION=20.11.1\x00OTHER=x\x00", "", "")

	version, source := resolveNodeVersion(pidDir)
	assert.Equal(t, "20.11.1", version)
	assert.Equal(t, runtimeVersionSourceEnv, source)
}

func TestResolveNodeVersion_FromBinaryScan(t *testing.T) {
	binary := "some junk bytes ... https://nodejs.org/download/release/v18.19.1/node-v18.19.1.tar.gz ... more junk"
	pidDir := newFakePidDir(t, "PATH=/usr/bin\x00", "/usr/local/bin/node", binary)

	version, source := resolveNodeVersion(pidDir)
	assert.Equal(t, "18.19.1", version)
	assert.Equal(t, runtimeVersionSourceBinaryScan, source)
}

func TestResolveNodeVersion_EnvTakesPrecedenceOverBinaryScan(t *testing.T) {
	binary := "https://nodejs.org/download/release/v16.0.0/node-v16.0.0.tar.gz"
	pidDir := newFakePidDir(t, "NODE_VERSION=20.11.1\x00", "/usr/local/bin/node", binary)

	version, source := resolveNodeVersion(pidDir)
	assert.Equal(t, "20.11.1", version, "env var must win over binary scan")
	assert.Equal(t, runtimeVersionSourceEnv, source)
}

func TestResolveNodeVersion_Unknown(t *testing.T) {
	tests := []struct {
		name      string
		environ   string
		exeTarget string
		binary    string
	}{
		{
			name:    "no env, no exe symlink",
			environ: "PATH=/usr/bin\x00",
		},
		{
			name:      "no env, binary lacks release-URL string",
			environ:   "PATH=/usr/bin\x00",
			exeTarget: "/usr/local/bin/node",
			binary:    "not a match here",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			pidDir := newFakePidDir(t, tc.environ, tc.exeTarget, tc.binary)

			version, source := resolveNodeVersion(pidDir)
			assert.Empty(t, version)
			assert.Empty(t, source)
		})
	}
}

func TestResolveExePath(t *testing.T) {
	pidDir := t.TempDir()
	require.NoError(t, os.Symlink("/usr/local/bin/node", filepath.Join(pidDir, "exe")))

	assert.Equal(t, filepath.Join(pidDir, "root", "usr", "local", "bin", "node"), resolveExePath(pidDir))
}

func TestResolveExePath_MissingSymlink(t *testing.T) {
	pidDir := t.TempDir()
	assert.Empty(t, resolveExePath(pidDir))
}

// testELF describes the minimal ELF64 file writeTestELF builds: an ELF type,
// optional .comment and .rodata contents, and DT_NEEDED entries (emitted as
// .dynamic + .dynstr, which is where debug/elf's ImportedLibraries reads them).
type testELF struct {
	typ     uint64 // e_type; 0 means ET_EXEC
	comment string
	rodata  string
	needed  []string
}

// writeTestELF writes spec to path. Layout: ELF header, section data, section
// header table (NULL, the present sections, .shstrtab last).
func writeTestELF(t *testing.T, path string, spec testELF) {
	t.Helper()

	type sec struct {
		name      string
		typ, link uint64
		data      []byte
	}
	var secs []sec
	if spec.comment != "" {
		secs = append(secs, sec{name: ".comment", typ: 1, data: []byte(spec.comment)}) // PROGBITS
	}
	if spec.rodata != "" {
		secs = append(secs, sec{name: ".rodata", typ: 1, data: []byte(spec.rodata)})
	}
	if len(spec.needed) > 0 {
		dynstr := []byte{0}
		var dynamic []byte
		le64 := func(v uint64) {
			for i := 0; i < 8; i++ {
				dynamic = append(dynamic, byte(v>>(8*i)))
			}
		}
		for _, lib := range spec.needed {
			le64(1) // DT_NEEDED
			le64(uint64(len(dynstr)))
			dynstr = append(append(dynstr, lib...), 0)
		}
		le64(0) // DT_NULL
		le64(0)
		// .dynstr's index is the next one after .dynamic (+1 for the NULL section).
		secs = append(secs,
			sec{name: ".dynamic", typ: 6, link: uint64(len(secs) + 2), data: dynamic}, // SHT_DYNAMIC
			sec{name: ".dynstr", typ: 3, data: dynstr},                                // SHT_STRTAB
		)
	}

	shstrtab := []byte{0}
	nameOff := make([]uint64, len(secs))
	for i, s := range secs {
		nameOff[i] = uint64(len(shstrtab))
		shstrtab = append(append(shstrtab, s.name...), 0)
	}
	shstrtabNameOff := uint64(len(shstrtab))
	shstrtab = append(shstrtab, ".shstrtab\x00"...)
	secs = append(secs, sec{name: ".shstrtab", typ: 3, data: shstrtab})
	nameOff = append(nameOff, shstrtabNameOff)

	var body []byte
	offs := make([]uint64, len(secs))
	for i, s := range secs {
		offs[i] = 64 + uint64(len(body))
		body = append(body, s.data...)
	}
	shoff := 64 + uint64(len(body))

	var buf []byte
	le := func(v uint64, n int) {
		for i := 0; i < n; i++ {
			buf = append(buf, byte(v>>(8*i)))
		}
	}
	typ := spec.typ
	if typ == 0 {
		typ = 2 // ET_EXEC
	}

	// ELF header
	buf = append(buf, 0x7f, 'E', 'L', 'F', 2, 1, 1, 0) // magic, 64-bit, LE, current
	buf = append(buf, make([]byte, 8)...)              // padding
	le(typ, 2)                                         // e_type
	le(0x3e, 2)                                        // e_machine EM_X86_64
	le(1, 4)                                           // e_version
	le(0, 8)                                           // e_entry
	le(0, 8)                                           // e_phoff
	le(shoff, 8)                                       // e_shoff
	le(0, 4)                                           // e_flags
	le(64, 2)                                          // e_ehsize
	le(0, 2)                                           // e_phentsize
	le(0, 2)                                           // e_phnum
	le(64, 2)                                          // e_shentsize
	le(uint64(len(secs)+1), 2)                         // e_shnum
	le(uint64(len(secs)), 2)                           // e_shstrndx (.shstrtab, last)

	buf = append(buf, body...)

	section := func(nameOff, typ, link, off, size, entsize uint64) {
		le(nameOff, 4) // sh_name
		le(typ, 4)     // sh_type
		le(0, 8)       // sh_flags
		le(0, 8)       // sh_addr
		le(off, 8)     // sh_offset
		le(size, 8)    // sh_size
		le(link, 4)    // sh_link
		le(0, 4)       // sh_info
		le(1, 8)       // sh_addralign
		le(entsize, 8) // sh_entsize
	}
	section(0, 0, 0, 0, 0, 0) // NULL
	for i, s := range secs {
		var entsize uint64
		if s.typ == 6 {
			entsize = 16
		}
		section(nameOff[i], s.typ, s.link, offs[i], uint64(len(s.data)), entsize)
	}

	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, buf, 0o755))
}

// makeELFWithComment writes a test ELF with only a .comment section as the
// fake process's exe.
func makeELFWithComment(t *testing.T, dir, comment string) {
	t.Helper()
	writeTestELF(t, filepath.Join(dir, "exe"), testELF{comment: comment})
}

func TestProbeAndResolveRust_ELFComment(t *testing.T) {
	pidDir := t.TempDir()
	makeELFWithComment(t, pidDir, "GCC: (GNU) 12.2.0\x00rustc version 1.88.0 (6b00bc388 2025-06-23)\x00")

	assert.Equal(t, processKindRust, probeRuntimeProcess(procEntry{PidDir: pidDir, Comm: "vector"}))

	v, src := resolveRustVersion(pidDir)
	assert.Equal(t, "1.88.0", v)
	assert.Equal(t, runtimeVersionSourceELFComment, src)
}

func TestProbeRust_PathMarkerFallback(t *testing.T) {
	// .comment-stripped binary: not a valid ELF for the section checks (plain
	// content file), but carries the /rustc/<hash>/ panic-metadata path.
	pidDir := t.TempDir()
	content := "junk /rustc/6b00bc3880198600130e1cf62b8f8a93494488cc/library/std/src/panicking.rs junk"
	require.NoError(t, os.WriteFile(filepath.Join(pidDir, "exe"), []byte(content), 0o755))

	assert.Equal(t, processKindRust, probeRuntimeProcess(procEntry{PidDir: pidDir, Comm: "myapp"}))

	// Marker-only detection resolves no version — still reported as detected.
	v, src := resolveRustVersion(pidDir)
	assert.Empty(t, v)
	assert.Empty(t, src)
}

// TestProbeNativeKind covers the last probe stage: a native ELF executable no
// other runtime claimed is C or C++, with the C++ standard library (linked
// dynamically or statically) as the dividing signal, and Rust/.NET markers in
// .rodata taking precedence over both.
func TestProbeNativeKind(t *testing.T) {
	cases := []struct {
		name string
		spec testELF
		want processKind
	}{
		{"gcc-stamped C binary without rustc stamp", testELF{comment: "GCC: (GNU) 12.2.0\x00"}, processKindC},
		{"stripped C binary: no .comment, libc only", testELF{needed: []string{"libc.so.6"}}, processKindC},
		{"dynamically linked libstdc++", testELF{needed: []string{"libm.so.6", "libstdc++.so.6", "libc.so.6"}}, processKindCPP},
		{"dynamically linked libc++", testELF{needed: []string{"libc++.so.1", "libc.so.6"}}, processKindCPP},
		{"statically linked C++ runtime (envoy shape)", testELF{rodata: "abc\x00St9exception\x00xyz", needed: []string{"libc.so.6"}}, processKindCPP},
		{"stripped Rust binary linking libstdc++", testELF{rodata: "St9exception\x00RUST_BACKTRACE\x00", needed: []string{"libstdc++.so.6"}}, processKindRust},
		{".NET host before libcoreclr is mapped, or self-contained single-file", testELF{rodata: "hostfxr_main_startupinfo\x00", needed: []string{"libstdc++.so.6"}}, processKindDotnet},
		{"uwsgi linking libpython, maps unreadable", testELF{needed: []string{"libpython3.12.so.1.0", "libc.so.6"}}, processKindPython},
		{"host linking libruby, maps unreadable", testELF{needed: []string{"libruby.so.3.3", "libc.so.6"}}, processKindRuby},
		{"host linking libnode, maps unreadable", testELF{needed: []string{"libnode.so.115", "libstdc++.so.6"}}, processKindNode},
		{"relocatable object is not an executable", testELF{typ: 1, comment: "GCC: (GNU) 12.2.0\x00"}, processKindUnknown},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pidDir := t.TempDir()
			writeTestELF(t, filepath.Join(pidDir, "exe"), tc.spec)
			assert.Equal(t, tc.want, probeRuntimeProcess(procEntry{PidDir: pidDir, Comm: "nginx"}))
		})
	}
}

func TestScanELFRodataMarkers_MarkerSpanningChunkBoundary(t *testing.T) {
	// Put the marker across the 1MiB chunk boundary of the .rodata scan.
	rodata := strings.Repeat("x", (1<<20)-5) + "St9exception" + "tail"
	path := filepath.Join(t.TempDir(), "exe")
	writeTestELF(t, path, testELF{rodata: rodata})
	f, err := elf.Open(path)
	require.NoError(t, err)
	defer func() { _ = f.Close() }()
	assert.Equal(t, []bool{true}, scanELFRodataMarkers(f, maxRodataScanBytes, cppRuntimeMarker))
}

func TestProbeRuntimeProcess_NativeWrapperIsNotReported(t *testing.T) {
	// The exe link names the wrapper and resolves to a real C ELF, so only
	// the wrapper check keeps it out of the C bucket.
	pidDir := t.TempDir()
	target := filepath.Join(t.TempDir(), "bin", "sh")
	writeTestELF(t, target, testELF{comment: "GCC: (GNU) 12.2.0\x00", needed: []string{"libc.so.6"}})
	require.NoError(t, os.Symlink(target, filepath.Join(pidDir, "exe")))
	assert.Equal(t, processKindUnknown, probeRuntimeProcess(procEntry{PidDir: pidDir, Comm: "sh"}))
}

func TestResolveNativeVersion(t *testing.T) {
	cases := []struct {
		name, comment, want string
	}{
		{"gcc", "GCC: (Debian 12.2.0-14) 12.2.0\x00", "gcc 12.2.0"},
		{"clang wins over the crt objects' gcc stamp", "GCC: (GNU) 12.2.0\x00Ubuntu clang version 18.1.3 (1ubuntu1)\x00", "clang 18.1.3"},
		{"stripped .comment", "", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pidDir := t.TempDir()
			writeTestELF(t, filepath.Join(pidDir, "exe"), testELF{comment: tc.comment, needed: []string{"libc.so.6"}})
			v, src := resolveRuntimeVersion(processKindC, pidDir)
			assert.Equal(t, tc.want, v)
			if tc.want == "" {
				assert.Empty(t, src)
			} else {
				assert.Equal(t, runtimeVersionSourceELFComment, src)
			}
		})
	}
}

// TestResolveJavaVersion covers the fallback path taken when a JVM has no
// hsperfdata file (readOnlyRootFilesystem, -XX:-UsePerfData): the dedicated JVM
// pipeline can't read java.property.java.version, so the generic bucket
// resolves it passively instead.
func TestResolveJavaVersion(t *testing.T) {
	t.Run("from env", func(t *testing.T) {
		pidDir := t.TempDir()
		// openzipkin/zipkin-slim and the eclipse-temurin images both set this.
		writePidFile(t, pidDir, "environ", []byte("PATH=/usr/bin\x00JAVA_VERSION=21.0.7_p6\x00"))
		v, src := resolveJavaVersion(pidDir)
		assert.Equal(t, "21.0.7_p6", v)
		assert.Equal(t, runtimeVersionSourceEnv, src)
	})

	t.Run("from exe path", func(t *testing.T) {
		pidDir := t.TempDir()
		require.NoError(t, os.Symlink("/usr/lib/jvm/java-21-openjdk/bin/java", filepath.Join(pidDir, "exe")))
		v, src := resolveJavaVersion(pidDir)
		assert.Equal(t, "21", v)
		assert.Equal(t, runtimeVersionSourceExePath, src)
	})

	t.Run("from JAVA_HOME when exe path carries no version", func(t *testing.T) {
		pidDir := t.TempDir()
		// Temurin's exe path (/opt/java/openjdk/bin/java) has no version in it.
		require.NoError(t, os.Symlink("/opt/java/openjdk/bin/java", filepath.Join(pidDir, "exe")))
		writePidFile(t, pidDir, "environ", []byte("JAVA_HOME=/usr/lib/jvm/jdk-17.0.9\x00"))
		v, src := resolveJavaVersion(pidDir)
		assert.Equal(t, "17.0.9", v)
		assert.Equal(t, runtimeVersionSourceEnv, src)
	})

	t.Run("unresolvable", func(t *testing.T) {
		pidDir := t.TempDir()
		writePidFile(t, pidDir, "environ", []byte("PATH=/usr/bin\x00"))
		v, src := resolveJavaVersion(pidDir)
		assert.Empty(t, v)
		assert.Empty(t, src)
	})

	t.Run("dispatched by resolveRuntimeVersion", func(t *testing.T) {
		pidDir := t.TempDir()
		writePidFile(t, pidDir, "environ", []byte("JAVA_VERSION=11.0.22\x00"))
		v, src := resolveRuntimeVersion(processKindJava, pidDir)
		assert.Equal(t, "11.0.22", v)
		assert.Equal(t, runtimeVersionSourceEnv, src)
	})
}
