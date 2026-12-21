package goheap

import (
	"bufio"
	"bytes"
	"debug/buildinfo"
	"debug/elf"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// Reasons a binary is not probed. Each is counted (see Stats) and none is
// logged per process: on a busy node most of them repeat every cycle.
var (
	// ErrNotGo: no Go build info, or no .gopclntab section.
	ErrNotGo = errors.New("not a Go executable")
	// ErrUnknownVersion: a Go version outside the offsets table.
	ErrUnknownVersion = errors.New("go version not in the offsets table")
	// ErrArch: an executable for another architecture than nodemon's (a
	// binary run under emulation), or a 32-bit one.
	ErrArch = errors.New("executable architecture not supported")
	// ErrSymbolNotFound: the probe function is not in the binary's pclntab.
	ErrSymbolNotFound = errors.New("probe function not found")
	// ErrLayout: the pclntab, moduledata or function prologue did not have the
	// shape this package reads, so the probe address cannot be trusted.
	ErrLayout = errors.New("unexpected executable layout")
)

// Target is where and how to probe one executable.
type Target struct {
	// FileOffset is the probe function's entry as a file offset, the address
	// form a uprobe takes.
	FileOffset uint64
	// GoVersion is the toolchain version from the binary's own build info.
	GoVersion string
	Offsets   Offsets
}

// Go 1.18+ pclntab header magics (runtime/symtab.go).
const (
	pclnMagic118 = 0xfffffff0
	pclnMagic120 = 0xfffffff1
)

// moduledata word indexes, Go 1.18 through 1.27 (cmd/link symtab.go): the
// pcHeader pointer, six slices of three words, findfunctab, minpc, maxpc,
// text, etext. Resolve validates every one of them against pclntab before it
// trusts text, so a release that reorders them is rejected, not misread.
const (
	mdPCHeader    = 0
	mdFuncnametab = 1
	mdMinPC       = 20
	mdMaxPC       = 21
	mdText        = 22
	mdETEXT       = 23
	mdWords       = 24
)

// Resolve finds the probe target in a Go executable. It reads only the
// executable: .gopclntab for the function's offset from runtime.text, and
// runtime.firstmoduledata for runtime.text itself. That works on stripped
// binaries (-ldflags=-s -w), which keep both because the runtime needs them,
// and on externally linked (cgo) binaries, where runtime.text is not the start
// of the .text section.
//
// arch is the ELF machine nodemon's BPF program reads registers for.
func Resolve(r io.ReaderAt, arch elf.Machine) (Target, error) {
	f, err := elf.NewFile(r)
	if err != nil {
		return Target{}, fmt.Errorf("%w: %w", ErrNotGo, err)
	}
	if f.Machine != arch || f.Class != elf.ELFCLASS64 || f.Data != elf.ELFDATA2LSB {
		return Target{}, fmt.Errorf("%w: %s", ErrArch, f.Machine)
	}

	bi, err := buildinfo.Read(r)
	if err != nil {
		return Target{}, fmt.Errorf("%w: %w", ErrNotGo, err)
	}
	offsets, ok := OffsetsFor(bi.GoVersion)
	if !ok {
		return Target{}, fmt.Errorf("%w: %s", ErrUnknownVersion, bi.GoVersion)
	}

	pcln := pclntab(f)
	if pcln == nil {
		return Target{}, fmt.Errorf("%w: no .gopclntab section", ErrNotGo)
	}
	fn, err := findFunc(pcln, ProbeSymbol)
	if err != nil {
		return Target{}, err
	}
	text, err := findRuntimeText(f, pcln.Addr, fn)
	if err != nil {
		return Target{}, err
	}

	va := text + uint64(fn.entryOff)
	if err := checkPrologue(f, va); err != nil {
		return Target{}, err
	}
	off, err := fileOffset(f, va)
	if err != nil {
		return Target{}, err
	}
	return Target{FileOffset: off, GoVersion: bi.GoVersion, Offsets: offsets}, nil
}

// pclntab returns the executable's pclntab section. Internally linked
// position-independent executables from Go 1.21 through at least 1.23 name it
// .data.rel.ro.gopclntab (measured: plain and cgo builds alike); newer
// toolchains and every other build mode name it .gopclntab.
func pclntab(f *elf.File) *elf.Section {
	for _, name := range []string{".gopclntab", ".data.rel.ro.gopclntab"} {
		// A compressed section has no ReaderAt (debug/elf), and findFunc
		// reads at offsets; Go never compresses its pclntab.
		if s := f.Section(name); s != nil && s.Type != elf.SHT_NOBITS && s.ReaderAt != nil {
			return s
		}
	}
	return nil
}

// Bounds on what findFunc allocates, so a malformed executable cannot make
// nodemon allocate what its header claims. The largest Go binaries measured
// (argocd, kyverno, trivy: about 250 MiB each, 220k functions) carry 18 MiB
// of function names and a 1.7 MiB function table.
const (
	maxFuncnameBytes = 64 << 20
	maxFuncs         = 1 << 21
)

// funcInfo is what findFunc learns from pclntab.
type funcInfo struct {
	entryOff uint32 // the function's entry, relative to runtime.text
	// funcnameOffset, firstEntry and lastEntry let findRuntimeText check a
	// moduledata candidate: its funcnametab pointer is pcHeader+funcnameOffset,
	// minpc is text+firstEntry and maxpc is text+lastEntry.
	funcnameOffset uint64
	firstEntry     uint32
	lastEntry      uint32
}

// findFunc looks name up in a Go 1.18+ pclntab, reading only the name table,
// the function table and an 8-byte header per function, never the whole
// section (tens of MiB in a large binary).
func findFunc(pcln *elf.Section, name string) (funcInfo, error) {
	sr := pcln.ReaderAt
	var hdr [8 + 8*8]byte
	if _, err := sr.ReadAt(hdr[:], 0); err != nil {
		return funcInfo{}, fmt.Errorf("%w: pclntab header: %w", ErrLayout, err)
	}
	magic := binary.LittleEndian.Uint32(hdr[0:])
	if (magic != pclnMagic118 && magic != pclnMagic120) || hdr[7] != 8 {
		return funcInfo{}, fmt.Errorf("%w: pclntab magic %#x, pointer size %d", ErrLayout, magic, hdr[7])
	}
	word := func(i int) uint64 { return binary.LittleEndian.Uint64(hdr[8+8*i:]) }
	nfunc, funcnameOff, cuOff, pclnOff := word(0), word(3), word(4), word(7)
	if nfunc == 0 || nfunc > maxFuncs || funcnameOff >= cuOff || cuOff > pcln.Size || cuOff-funcnameOff > maxFuncnameBytes ||
		pclnOff >= pcln.Size || (nfunc+1)*8 > pcln.Size-pclnOff {
		return funcInfo{}, fmt.Errorf("%w: pclntab header out of range", ErrLayout)
	}
	// The section header's size is the file's claim too: check the file
	// really extends that far before trusting offsets within it.
	var last [1]byte
	if _, err := sr.ReadAt(last[:], int64(pcln.Size)-1); err != nil { //nolint:gosec // section sizes fit int64
		return funcInfo{}, fmt.Errorf("%w: pclntab extends past the file: %w", ErrLayout, err)
	}

	names := make([]byte, cuOff-funcnameOff)
	if _, err := sr.ReadAt(names, int64(funcnameOff)); err != nil {
		return funcInfo{}, fmt.Errorf("%w: pclntab names: %w", ErrLayout, err)
	}
	nameOff, ok := indexName(names, name)
	if !ok {
		return funcInfo{}, ErrSymbolNotFound
	}

	ftab := make([]byte, (nfunc+1)*8)
	if _, err := sr.ReadAt(ftab, int64(pclnOff)); err != nil {
		return funcInfo{}, fmt.Errorf("%w: pclntab function table: %w", ErrLayout, err)
	}
	info := funcInfo{
		funcnameOffset: funcnameOff,
		firstEntry:     binary.LittleEndian.Uint32(ftab[0:]),
		lastEntry:      binary.LittleEndian.Uint32(ftab[nfunc*8:]),
	}

	// The _func records follow the function table in entry order; read their
	// first 8 bytes (entryOff, nameOff) in one forward pass.
	base := int64(pclnOff)
	br := bufio.NewReaderSize(io.NewSectionReader(sr, base, int64(pcln.Size)-base), 64<<10) //nolint:gosec // section sizes fit int64
	var pos int64
	var rec [8]byte
	for i := range nfunc {
		funcOff := int64(binary.LittleEndian.Uint32(ftab[i*8+4:]))
		if funcOff < pos {
			return funcInfo{}, fmt.Errorf("%w: pclntab function records out of order", ErrLayout)
		}
		if _, err := br.Discard(int(funcOff - pos)); err != nil {
			return funcInfo{}, fmt.Errorf("%w: pclntab function record: %w", ErrLayout, err)
		}
		if _, err := io.ReadFull(br, rec[:]); err != nil {
			return funcInfo{}, fmt.Errorf("%w: pclntab function record: %w", ErrLayout, err)
		}
		pos = funcOff + int64(len(rec))
		if binary.LittleEndian.Uint32(rec[4:]) == nameOff {
			info.entryOff = binary.LittleEndian.Uint32(rec[0:])
			if info.entryOff != binary.LittleEndian.Uint32(ftab[i*8:]) {
				return funcInfo{}, fmt.Errorf("%w: function record disagrees with function table", ErrLayout)
			}
			return info, nil
		}
	}
	return funcInfo{}, ErrSymbolNotFound
}

// indexName returns the offset of the NUL-terminated name in the funcnametab.
func indexName(names []byte, name string) (uint32, bool) {
	needle := []byte(name + "\x00")
	for from := 0; from < len(names); {
		i := bytes.Index(names[from:], needle)
		if i < 0 {
			return 0, false
		}
		at := from + i
		if at == 0 || names[at-1] == 0 {
			return uint32(at), true //nolint:gosec // bounded by the section size checked above
		}
		from = at + 1
	}
	return 0, false
}

// findRuntimeText reads runtime.text from runtime.firstmoduledata, the one
// data word that holds the pcHeader address (the start of .gopclntab). In a
// position-independent executable that word is filled in by a dynamic
// relocation, so its link-time value is the relocation's addend.
func findRuntimeText(f *elf.File, pcHeader uint64, fn funcInfo) (uint64, error) {
	img := newImage(f)
	candidates, err := img.wordsEqual(pcHeader)
	if err != nil {
		return 0, err
	}
	if err := img.loadRelocs(candidates, mdWords*8); err != nil {
		return 0, err
	}
	for _, md := range candidates {
		var w [mdWords]uint64
		ok := true
		for i := range w {
			if w[i], ok = img.word(md + uint64(i)*8); !ok {
				break
			}
		}
		if !ok {
			continue
		}
		text := w[mdText]
		if w[mdPCHeader] == pcHeader &&
			w[mdFuncnametab] == pcHeader+fn.funcnameOffset &&
			w[mdMinPC] == text+uint64(fn.firstEntry) &&
			w[mdMaxPC] == text+uint64(fn.lastEntry) &&
			w[mdETEXT] >= w[mdMaxPC] {
			return text, nil
		}
	}
	return 0, fmt.Errorf("%w: runtime.firstmoduledata not found", ErrLayout)
}

// maxCandidates bounds the data words findRuntimeText checks as
// runtime.firstmoduledata. A real binary has one or two words holding the
// pcHeader address; a file with more is not trusted.
const maxCandidates = 64

// image reads the link-time value of 8-byte words in an executable's loaded
// data, applying R_*_RELATIVE relocations for position-independent ones.
// Relocation sections are streamed, never held: a large PIE carries millions
// of entries, and only the few covering the words read are kept.
type image struct {
	f         *elf.File
	segs      []*elf.Prog
	relocSecs []*elf.Section
	relative  uint32
	reloc     map[uint64]uint64 // address -> addend, for the words loadRelocs covers
}

func newImage(f *elf.File) *image {
	img := &image{f: f}
	// runtime.firstmoduledata is in .noptrdata, in the writable segment.
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_W != 0 {
			img.segs = append(img.segs, p)
		}
	}
	if f.Type != elf.ET_DYN {
		return img
	}
	img.relative = map[elf.Machine]uint32{elf.EM_X86_64: uint32(elf.R_X86_64_RELATIVE), elf.EM_AARCH64: uint32(elf.R_AARCH64_RELATIVE)}[f.Machine]
	for _, s := range f.Sections {
		if s.Type == elf.SHT_RELA { //nolint:misspell // the ELF section type
			img.relocSecs = append(img.relocSecs, s)
		}
	}
	return img
}

// relocs calls fn with the address and addend of every RELATIVE relocation.
func (img *image) relocs(fn func(addr, addend uint64)) error {
	var e [24]byte
	for _, s := range img.relocSecs {
		r := bufio.NewReaderSize(s.Open(), 64<<10)
		for {
			if _, err := io.ReadFull(r, e[:]); err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
					break
				}
				return fmt.Errorf("%w: %s: %w", ErrLayout, s.Name, err)
			}
			if uint32(binary.LittleEndian.Uint64(e[8:])) == img.relative {
				fn(binary.LittleEndian.Uint64(e[0:]), binary.LittleEndian.Uint64(e[16:]))
			}
		}
	}
	return nil
}

// loadRelocs keeps the relocations of the n bytes from each of starts.
func (img *image) loadRelocs(starts []uint64, n uint64) error {
	img.reloc = map[uint64]uint64{}
	if len(img.relocSecs) == 0 {
		return nil
	}
	return img.relocs(func(addr, addend uint64) {
		for _, s := range starts {
			if addr >= s && addr < s+n {
				img.reloc[addr] = addend
				return
			}
		}
	})
}

func (img *image) word(va uint64) (uint64, bool) {
	if v, ok := img.reloc[va]; ok {
		return v, true
	}
	for _, p := range img.segs {
		if va >= p.Vaddr && va+8 <= p.Vaddr+p.Filesz {
			var b [8]byte
			if _, err := p.ReadAt(b[:], int64(va-p.Vaddr)); err != nil { //nolint:gosec // bounded by Filesz
				return 0, false
			}
			return binary.LittleEndian.Uint64(b[:]), true
		}
	}
	return 0, false
}

// wordsEqual returns the 8-aligned data addresses whose link-time value is v,
// at most maxCandidates of them.
func (img *image) wordsEqual(v uint64) ([]uint64, error) {
	var out []uint64
	tooMany := fmt.Errorf("%w: more than %d words hold the pclntab address", ErrLayout, maxCandidates)
	if err := img.relocs(func(addr, addend uint64) {
		if addend == v && len(out) <= maxCandidates {
			out = append(out, addr)
		}
	}); err != nil {
		return nil, err
	}
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	for _, p := range img.segs {
		r := bufio.NewReaderSize(p.Open(), 64<<10)
		chunk := make([]byte, 8)
		for off := uint64(0); off+8 <= p.Filesz && len(out) <= maxCandidates; off += 8 {
			if _, err := io.ReadFull(r, chunk); err != nil {
				break
			}
			if bytes.Equal(chunk, buf[:]) && (p.Vaddr+off)%8 == 0 {
				out = append(out, p.Vaddr+off)
			}
		}
	}
	if len(out) > maxCandidates {
		return nil, tooMany
	}
	return out, nil
}

// Function entry prologues of resetLive, the goroutine stack-bound check,
// identical in every release in the table: amd64 CMPQ SP, 16(R14) and arm64
// MOVD 16(R28), R16. A probe address that does not start with it is wrong,
// and a uprobe placed off an instruction boundary corrupts the program.
var prologues = map[elf.Machine][]byte{
	elf.EM_X86_64:  {0x49, 0x3b, 0x66, 0x10},
	elf.EM_AARCH64: {0x90, 0x0b, 0x40, 0xf9},
}

func checkPrologue(f *elf.File, va uint64) error {
	want := prologues[f.Machine]
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_X != 0 && va >= p.Vaddr && va+uint64(len(want)) <= p.Vaddr+p.Filesz {
			got := make([]byte, len(want))
			if _, err := p.ReadAt(got, int64(va-p.Vaddr)); err != nil { //nolint:gosec // bounded by Filesz
				return fmt.Errorf("%w: reading prologue: %w", ErrLayout, err)
			}
			if !bytes.Equal(got, want) {
				return fmt.Errorf("%w: unexpected prologue % x at %#x", ErrLayout, got, va)
			}
			return nil
		}
	}
	return fmt.Errorf("%w: %#x is not in an executable segment", ErrLayout, va)
}

func fileOffset(f *elf.File, va uint64) (uint64, error) {
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_X != 0 && va >= p.Vaddr && va < p.Vaddr+p.Filesz {
			return va - p.Vaddr + p.Off, nil
		}
	}
	return 0, fmt.Errorf("%w: %#x is not in an executable segment", ErrLayout, va)
}
