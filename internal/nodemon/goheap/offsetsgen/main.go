// Command offsetsgen regenerates goheap's per-Go-minor offsets table from the
// DWARF of real Go builds, so supporting a new Go release is a regeneration,
// not hand work.
//
// For every toolchain given, it builds a trivial program for amd64 and arm64
// with GOTOOLCHAIN=<toolchain> (the go command downloads it), then reads from
// the unstripped binary's DWARF:
//
//   - the offsets of memoryLimit's and gcPercent's value fields in
//     runtime.gcControllerState;
//   - the parameters of runtime.(*gcControllerState).resetLive, which must be
//     (c *gcControllerState, bytesMarked uint64): the probe reads the receiver
//     and bytesMarked (the live heap this cycle marked, which resetLive stores
//     into heapMarked) from the first two integer argument registers.
//
// It fails, emitting nothing, when the two architectures disagree, when two
// patch releases of one minor disagree, or when the signature changed: a
// version the probe cannot read must stay out of the table, never be guessed.
//
// Usage, from operators/zxporter (needs network access to fetch toolchains):
//
//	make generate-goheap-offsets
//
// which passes the Makefile's GOHEAP_GO_TOOLCHAINS, the first and last patch
// release of every supported minor, the list the committed table was made from.
package main

import (
	"bytes"
	"debug/dwarf"
	"debug/elf"
	"errors"
	"flag"
	"fmt"
	"go/format"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// offsets mirrors goheap.Offsets; kept separate so the generator does not
// import the package it generates.
type offsets struct {
	MemoryLimit uint64
	GCPercent   uint64
}

var minorRe = regexp.MustCompile(`^go(1\.\d+)(\.\d+)?$`)

func main() {
	out := flag.String("o", "", "output file (default stdout)")
	flag.Parse()
	if flag.NArg() == 0 {
		log.Fatal("usage: offsetsgen [-o file] go1.X.Y ...")
	}

	tmp, err := os.MkdirTemp("", "goheap-offsetsgen-")
	if err != nil {
		log.Fatal(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	if err := os.WriteFile(filepath.Join(tmp, "main.go"), []byte("package main\n\nfunc main() {}\n"), 0o600); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "go.mod"), []byte("module probe\n\ngo 1.21\n"), 0o600); err != nil {
		log.Fatal(err)
	}

	table := map[string]offsets{}
	sources := map[string][]string{}
	for _, toolchain := range flag.Args() {
		m := minorRe.FindStringSubmatch(toolchain)
		if m == nil {
			log.Fatalf("%s: want a release toolchain name such as go1.26.4", toolchain)
		}
		minor := m[1]
		for _, arch := range []string{"amd64", "arm64"} {
			got, err := offsetsFor(tmp, toolchain, arch)
			if err != nil {
				log.Fatalf("%s/%s: %v", toolchain, arch, err)
			}
			if prev, ok := table[minor]; ok && prev != got {
				log.Fatalf("%s/%s: offsets %+v differ from %+v (%s); a minor whose layout changed between patches or architectures needs a finer key",
					toolchain, arch, got, prev, strings.Join(sources[minor], ", "))
			}
			table[minor] = got
			sources[minor] = append(sources[minor], toolchain+"/"+arch)
		}
	}

	src, err := render(table, sources)
	if err != nil {
		log.Fatal(err)
	}
	if *out == "" {
		_, _ = os.Stdout.Write(src)
		return
	}
	if err := os.WriteFile(*out, src, 0o644); err != nil { //nolint:gosec // generated source, world-readable like any other
		log.Fatal(err)
	}
}

func offsetsFor(dir, toolchain, arch string) (offsets, error) {
	bin := filepath.Join(dir, "probe-"+toolchain+"-"+arch)
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN="+toolchain, "GOOS=linux", "GOARCH="+arch, "CGO_ENABLED=0", "GOFLAGS=")
	if b, err := cmd.CombinedOutput(); err != nil {
		return offsets{}, fmt.Errorf("go build: %w: %s", err, b)
	}

	f, err := elf.Open(bin)
	if err != nil {
		return offsets{}, err
	}
	defer func() { _ = f.Close() }()
	d, err := f.DWARF()
	if err != nil {
		return offsets{}, err
	}

	ctrl, err := structMembers(d, "runtime.gcControllerState")
	if err != nil {
		return offsets{}, err
	}
	var o offsets
	for _, want := range []struct {
		field     string
		valueType string
		dst       *uint64
	}{
		{"memoryLimit", "int64", &o.MemoryLimit},
		{"gcPercent", "int32", &o.GCPercent},
	} {
		mem, ok := ctrl[want.field]
		if !ok {
			return offsets{}, fmt.Errorf("runtime.gcControllerState has no field %s", want.field)
		}
		// Both are atomic.Int64 / atomic.Int32 wrappers: descend to the value.
		inner, err := structMembers(d, mem.typeName)
		if err != nil {
			return offsets{}, fmt.Errorf("%s: %w", want.field, err)
		}
		v, ok := inner["value"]
		if !ok {
			return offsets{}, fmt.Errorf("%s (%s) has no value field", want.field, mem.typeName)
		}
		if v.typeName != want.valueType {
			return offsets{}, fmt.Errorf("%s.value is %s, want %s", want.field, v.typeName, want.valueType)
		}
		*want.dst = mem.offset + v.offset
	}

	params, err := funcParams(d, "runtime.(*gcControllerState).resetLive")
	if err != nil {
		return offsets{}, err
	}
	wantParams := []string{"*runtime.gcControllerState", "uint64"}
	if !slices.Equal(params, wantParams) {
		return offsets{}, fmt.Errorf("resetLive parameters are %v, want %v", params, wantParams)
	}
	return o, nil
}

type member struct {
	offset   uint64
	typeName string
}

func structMembers(d *dwarf.Data, name string) (map[string]member, error) {
	r := d.Reader()
	for {
		e, err := r.Next()
		if err != nil {
			return nil, err
		}
		if e == nil {
			return nil, fmt.Errorf("struct %s not found in DWARF", name)
		}
		if e.Tag != dwarf.TagStructType || e.Val(dwarf.AttrName) != name {
			if e.Tag != dwarf.TagCompileUnit {
				r.SkipChildren()
			}
			continue
		}
		members := map[string]member{}
		for {
			c, err := r.Next()
			if err != nil {
				return nil, err
			}
			if c == nil || c.Tag == 0 {
				return members, nil
			}
			if c.Tag != dwarf.TagMember {
				continue
			}
			fname, _ := c.Val(dwarf.AttrName).(string)
			loc, ok := c.Val(dwarf.AttrDataMemberLoc).(int64)
			if !ok {
				return nil, fmt.Errorf("%s.%s: no constant member location", name, fname)
			}
			tname, err := typeName(d, c)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", name, fname, err)
			}
			members[fname] = member{offset: uint64(loc), typeName: tname}
		}
	}
}

func funcParams(d *dwarf.Data, name string) ([]string, error) {
	r := d.Reader()
	for {
		e, err := r.Next()
		if err != nil {
			return nil, err
		}
		if e == nil {
			return nil, fmt.Errorf("function %s not found in DWARF", name)
		}
		if e.Tag != dwarf.TagSubprogram || e.Val(dwarf.AttrName) != name {
			if e.Tag != dwarf.TagCompileUnit {
				r.SkipChildren()
			}
			continue
		}
		var params []string
		for {
			c, err := r.Next()
			if err != nil {
				return nil, err
			}
			if c == nil || c.Tag == 0 {
				return params, nil
			}
			if c.Tag != dwarf.TagFormalParameter {
				if c.Children {
					r.SkipChildren()
				}
				continue
			}
			// Go marks results with DW_AT_variable_parameter=true.
			if isResult, _ := c.Val(dwarf.AttrVarParam).(bool); isResult {
				continue
			}
			t, err := typeName(d, c)
			if err != nil {
				return nil, err
			}
			params = append(params, t)
		}
	}
}

func typeName(d *dwarf.Data, e *dwarf.Entry) (string, error) {
	off, ok := e.Val(dwarf.AttrType).(dwarf.Offset)
	if !ok {
		return "", errors.New("no type")
	}
	t, err := d.Type(off)
	if err != nil {
		return "", err
	}
	return t.String(), nil
}

func render(table map[string]offsets, sources map[string][]string) ([]byte, error) {
	minors := make([]string, 0, len(table))
	for m := range table {
		minors = append(minors, m)
	}
	slices.SortFunc(minors, func(a, b string) int {
		var am, bm int
		_, _ = fmt.Sscanf(a, "1.%d", &am)
		_, _ = fmt.Sscanf(b, "1.%d", &bm)
		return am - bm
	})

	var b bytes.Buffer
	b.WriteString("// Code generated by offsetsgen; DO NOT EDIT.\n\n")
	b.WriteString("package goheap\n\n")
	b.WriteString("// offsetsByMinor holds the runtime.gcControllerState field offsets per Go\n")
	b.WriteString("// minor release, read from DWARF of real builds for amd64 and arm64.\n")
	b.WriteString("var offsetsByMinor = map[string]Offsets{\n")
	for _, m := range minors {
		o := table[m]
		fmt.Fprintf(&b, "\t%q: {MemoryLimit: %d, GCPercent: %d}, // %s\n",
			m, o.MemoryLimit, o.GCPercent, strings.Join(sources[m], ", "))
	}
	b.WriteString("}\n")
	return format.Source(b.Bytes())
}
