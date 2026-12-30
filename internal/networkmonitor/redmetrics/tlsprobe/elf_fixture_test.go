package tlsprobe

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The fixtures here are real ELF files, not stand-ins. Deciding whether a library
// is worth attaching to is entirely a question about its dynamic symbol table, and
// the two ways to get that wrong -- reading the wrong table, or mishandling a file
// that has none -- both live inside the ELF reader. A fake that answered "these are
// the symbols" would test the part of discovery that was never in doubt.

const (
	shtNull   = 0
	shtStrtab = 3
	shtDynsym = 11

	elfHeaderSize    = 64
	sectionEntrySize = 64
	symbolEntrySize  = 24
	programEntrySize = 56

	textOffset = 0x2000
	textVaddr  = 0x12000
)

// section is one section of a fabricated ELF file.
type section struct {
	name    string
	typ     uint32
	link    uint32 // index of the string table a symbol table names its symbols from
	entsize uint64
	data    []byte
}

// writeSharedObject writes a minimal ELF64 shared object exporting exactly the named
// symbols. Passing no symbols writes a file with no dynamic symbol table at all,
// which is what a stripped build looks like on disk. A name starting with "-" is
// written as an import: named, and defined elsewhere.
func writeSharedObject(t *testing.T, path string, symbols ...string) {
	t.Helper()

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("creating %s: %v", filepath.Dir(path), err)
	}

	sections := []section{{name: "", typ: shtNull}}
	if len(symbols) > 0 {
		dynstr := []byte{0}
		offsets := make([]uint32, len(symbols))
		for i, s := range symbols {
			offsets[i] = uint32(len(dynstr))
			dynstr = append(dynstr, strings.TrimPrefix(s, "-")...)
			dynstr = append(dynstr, 0)
		}

		// The reader skips the first entry, so the table opens with the null symbol
		// every real ELF carries.
		dynsym := make([]byte, symbolEntrySize)
		for i, off := range offsets {
			e := make([]byte, symbolEntrySize)
			binary.LittleEndian.PutUint32(e[0:], off)
			e[4] = 0x12 // STB_GLOBAL | STT_FUNC
			if !strings.HasPrefix(symbols[i], "-") {
				binary.LittleEndian.PutUint16(e[6:], 1) // any defined section
				binary.LittleEndian.PutUint64(e[8:], textVaddr+uint64(i)*16)
			}
			binary.LittleEndian.PutUint64(e[16:], 16)
			dynsym = append(dynsym, e...)
		}

		sections = append(sections,
			section{name: ".dynstr", typ: shtStrtab, data: dynstr},
			section{name: ".dynsym", typ: shtDynsym, link: 1, entsize: symbolEntrySize, data: dynsym},
		)
	}

	// The section name table names itself, so it is built last and appended last.
	names := []byte{0}
	nameOffsets := make([]uint32, len(sections)+1)
	for i, s := range sections {
		if s.name == "" {
			continue
		}
		nameOffsets[i] = uint32(len(names))
		names = append(names, s.name...)
		names = append(names, 0)
	}
	nameOffsets[len(sections)] = uint32(len(names))
	names = append(names, ".shstrtab\x00"...)
	sections = append(sections, section{name: ".shstrtab", typ: shtStrtab, data: names})

	// Lay the section bodies out after the header, then the section header table.
	offsets := make([]uint64, len(sections))
	cursor := uint64(elfHeaderSize + programEntrySize)
	for i, s := range sections {
		if len(s.data) == 0 {
			continue
		}
		cursor = (cursor + 7) &^ 7
		offsets[i] = cursor
		cursor += uint64(len(s.data))
	}
	shoff := (cursor + 7) &^ 7

	out := make([]byte, shoff+uint64(len(sections))*sectionEntrySize)

	copy(out, []byte{0x7f, 'E', 'L', 'F', 2, 1, 1, 0})
	binary.LittleEndian.PutUint16(out[16:], 3)  // ET_DYN
	binary.LittleEndian.PutUint16(out[18:], 62) // EM_X86_64
	binary.LittleEndian.PutUint32(out[20:], 1)  // EV_CURRENT
	binary.LittleEndian.PutUint64(out[32:], elfHeaderSize)
	binary.LittleEndian.PutUint64(out[40:], shoff)
	binary.LittleEndian.PutUint16(out[52:], elfHeaderSize)
	binary.LittleEndian.PutUint16(out[54:], programEntrySize)
	binary.LittleEndian.PutUint16(out[56:], 1)
	binary.LittleEndian.PutUint16(out[58:], sectionEntrySize)
	binary.LittleEndian.PutUint16(out[60:], uint16(len(sections)))
	binary.LittleEndian.PutUint16(out[62:], uint16(len(sections)-1)) // .shstrtab is last

	// One executable segment, loaded at a different address from its place in the file,
	// as a real library's code is.
	ph := out[elfHeaderSize:]
	binary.LittleEndian.PutUint32(ph[0:], 1) // PT_LOAD
	binary.LittleEndian.PutUint32(ph[4:], 5) // R+X
	binary.LittleEndian.PutUint64(ph[8:], textOffset)
	binary.LittleEndian.PutUint64(ph[16:], textVaddr)
	binary.LittleEndian.PutUint64(ph[40:], 0x1000)

	for i, s := range sections {
		copy(out[offsets[i]:], s.data)

		e := out[shoff+uint64(i)*sectionEntrySize:]
		binary.LittleEndian.PutUint32(e[0:], nameOffsets[i])
		binary.LittleEndian.PutUint32(e[4:], s.typ)
		binary.LittleEndian.PutUint64(e[24:], offsets[i])
		binary.LittleEndian.PutUint64(e[32:], uint64(len(s.data)))
		binary.LittleEndian.PutUint32(e[40:], s.link)
		binary.LittleEndian.PutUint64(e[48:], 1)
		binary.LittleEndian.PutUint64(e[56:], s.entsize)
	}

	if err := os.WriteFile(path, out, 0o644); err != nil {
		t.Fatalf("writing %s: %v", path, err)
	}
}

// writeOpenSSL writes a shared object exporting every symbol discovery requires.
func writeOpenSSL(t *testing.T, path string) {
	t.Helper()
	writeSharedObject(t, path, "SSL_read", "SSL_write", "SSL_set_fd", "SSL_free",
		"SSL_new", "SSL_CTX_new", "OPENSSL_init_ssl")
}
