package tlsprobe

import (
	"bufio"
	"bytes"
	"debug/elf"
	"io"
)

// symbolBufferBytes is how much of a table is held at once.
const symbolBufferBytes = 64 << 10

// symbolTable is what a pass over a file's symbols found.
type symbolTable struct {
	// offsets is where each wanted function the file defines starts in the file,
	// which is the address a uprobe attaches to.
	offsets map[string]uint64
	// empty is set when the file defines no symbols at all, so that a function not
	// being found says nothing about whether it is there.
	empty bool
}

// findSymbols looks the wanted functions up in a file's symbol tables.
//
// It streams the tables where debug/elf would load them. This reads whatever programs
// the node happens to run, and some of those have symbol tables larger than the
// agent's memory limit.
//
// Both tables are read. A shared library exports through the dynamic one, but a TLS
// library statically linked into an application binary is in the ordinary one, and
// that case is precisely the one a name-based search would miss. It is missed anyway
// when the binary is stripped, which is what empty reports.
func findSymbols(file io.ReaderAt, wanted []string) (symbolTable, error) {
	f, err := elf.NewFile(file)
	if err != nil {
		return symbolTable{}, err
	}

	out := symbolTable{offsets: map[string]uint64{}, empty: true}
	for _, table := range f.Sections {
		if table.Type != elf.SHT_SYMTAB && table.Type != elf.SHT_DYNSYM {
			continue
		}
		if int(table.Link) >= len(f.Sections) {
			continue
		}
		names, err := findNames(f.Sections[table.Link].Open(), wanted)
		if err != nil {
			return symbolTable{}, err
		}
		if err := readSymbols(f, table, names, &out); err != nil {
			return symbolTable{}, err
		}
	}
	return out, nil
}

// findNames returns the string table offsets at which each wanted name can be read.
// There can be several: a linker may store one name as the tail of another.
func findNames(r io.Reader, wanted []string) (map[uint32]string, error) {
	longest := 0
	for _, w := range wanted {
		longest = max(longest, len(w)+1)
	}

	found := map[uint32]string{}
	buf := make([]byte, 0, symbolBufferBytes+longest)
	base := 0 // the table offset of buf[0]
	for {
		n, err := io.ReadFull(r, buf[len(buf):len(buf)+symbolBufferBytes])
		buf = buf[:len(buf)+n]
		for _, w := range wanted {
			name := append([]byte(w), 0)
			for from := 0; ; {
				i := bytes.Index(buf[from:], name)
				if i < 0 {
					break
				}
				found[uint32(base+from+i)] = w //nolint:gosec // st_name is 32 bits, so no table is larger
				from += i + 1
			}
		}
		if err == io.EOF || err == io.ErrUnexpectedEOF {
			return found, nil
		}
		if err != nil {
			return nil, err
		}
		// Keep a tail, for a name lying across two reads.
		keep := min(len(buf), longest-1)
		base += len(buf) - keep
		buf = append(buf[:0], buf[len(buf)-keep:]...)
	}
}

// readSymbols walks one symbol table and records the functions named in names.
func readSymbols(f *elf.File, table *elf.Section, names map[uint32]string, out *symbolTable) error {
	entry := make([]byte, elf.Sym64Size)
	if f.Class == elf.ELFCLASS32 {
		// Every supported node is 64-bit, and so is any process worth attaching to.
		return nil
	}

	r := bufio.NewReaderSize(table.Open(), symbolBufferBytes)
	for {
		if _, err := io.ReadFull(r, entry); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return nil
			}
			return err
		}
		// Elf64_Sym: name(4) info(1) other(1) shndx(2) value(8) size(8).
		if elf.SectionIndex(f.ByteOrder.Uint16(entry[6:])) == elf.SHN_UNDEF {
			// Imported from another library, or the null entry every table opens with. A
			// program that links libssl names all of its functions and defines none.
			continue
		}
		kind := elf.ST_TYPE(entry[4])
		if kind != elf.STT_FUNC && kind != elf.STT_OBJECT {
			continue
		}
		out.empty = false

		name, ok := names[f.ByteOrder.Uint32(entry)]
		if !ok || kind != elf.STT_FUNC {
			continue
		}
		if offset, ok := fileOffset(f, f.ByteOrder.Uint64(entry[8:])); ok {
			out.offsets[name] = offset
		}
	}
}

// fileOffset converts a function's address into its position in the file.
func fileOffset(f *elf.File, addr uint64) (uint64, bool) {
	for _, p := range f.Progs {
		if p.Type == elf.PT_LOAD && p.Flags&elf.PF_X != 0 && addr >= p.Vaddr && addr < p.Vaddr+p.Memsz {
			return addr - p.Vaddr + p.Off, true
		}
	}
	return 0, false
}
