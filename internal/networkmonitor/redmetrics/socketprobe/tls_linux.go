//go:build linux

package socketprobe

import (
	"errors"
	"fmt"
	"os"

	bpf "github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"

	"github.com/devzero-inc/zxporter/internal/networkmonitor/redmetrics/tlsprobe"
)

// tlsObjects are the programs that read plaintext at a TLS library. They are loaded
// apart from the socket programs so that a kernel refusing them costs only TLS
// coverage, and they share the socket programs' maps.
type tlsObjects struct {
	SetFD     *bpf.Program `ebpf:"sr_tls_set_fd"`
	Free      *bpf.Program `ebpf:"sr_tls_free"`
	Call      *bpf.Program `ebpf:"sr_tls_rw"`
	CallEx    *bpf.Program `ebpf:"sr_tls_rw_ex"`
	ReadExit  *bpf.Program `ebpf:"sr_tls_read_exit"`
	WriteExit *bpf.Program `ebpf:"sr_tls_write_exit"`
}

func (o *tlsObjects) close() {
	closeAll(o.SetFD, o.Free, o.Call, o.CallEx, o.ReadExit, o.WriteExit)
}

// tlsHook is one program on one library function.
type tlsHook struct {
	symbol   string
	program  *bpf.Program
	atReturn bool
}

// hooks lists what to attach to a library. SSL_set_fd comes last: binding a session
// stops its ciphertext being reported, so everything that reports the plaintext in its
// place, and SSL_free which undoes it, has to be there first.
func (o *tlsObjects) hooks() []tlsHook {
	return []tlsHook{
		{symbol: "SSL_free", program: o.Free},
		{symbol: "SSL_read", program: o.ReadExit, atReturn: true},
		{symbol: "SSL_read", program: o.Call},
		{symbol: "SSL_write", program: o.WriteExit, atReturn: true},
		{symbol: "SSL_write", program: o.Call},
		{symbol: "SSL_read_ex", program: o.ReadExit, atReturn: true},
		{symbol: "SSL_read_ex", program: o.CallEx},
		{symbol: "SSL_write_ex", program: o.WriteExit, atReturn: true},
		{symbol: "SSL_write_ex", program: o.CallEx},
		{symbol: "SSL_set_fd", program: o.SetFD},
	}
}

// tlsAttachment is the programs attached to one library file.
type tlsAttachment struct {
	// path is how the file was reached: through one process's view of its filesystem.
	path  string
	links []link.Link
}

type tlsState struct {
	objs  tlsObjects
	files map[tlsprobe.FileID]tlsAttachment
}

func (s *tlsState) close() {
	if s == nil {
		return
	}
	for _, a := range s.files {
		closeLinks(a.links)
	}
	s.objs.close()
}

// SyncTLS attaches to every target not attached to yet and detaches from every file
// no longer among them, and returns how many files are attached. Attach must have
// succeeded first, on a Probe built for TLS.
//
// A file that cannot be attached to does not stop the others. It is tried again on the
// next call, since the usual reason is that the process it was found through has gone.
func (p *Probe) SyncTLS(targets []tlsprobe.Target) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.attached || !p.tls {
		return 0, errors.New("socketprobe: SyncTLS needs an attached probe built for TLS")
	}
	if p.tlsState == nil {
		state, err := loadTLS(p.objs.shared())
		if err != nil {
			return 0, err
		}
		p.tlsState = state
	}
	files := p.tlsState.files

	var errs []error
	wanted := make(map[tlsprobe.FileID]bool, len(targets))
	for _, target := range targets {
		wanted[target.ID] = true

		old, attached := files[target.ID]
		if attached {
			if _, err := os.Stat(old.path); err == nil {
				continue
			}
			// The container it was reached through is gone, and the attachment is what
			// keeps that container's filesystem, and the disk under it, from being
			// released. Another container still maps the file, so move to that one.
		}
		links, err := attachTLS(target, p.tlsState.objs.hooks())
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", target.LibraryPath, err))
			continue
		}
		files[target.ID] = tlsAttachment{path: target.ProcPath, links: links}
		// Attached twice for a moment, which reports nothing twice: the first return
		// probe to run takes the call, and the second finds none.
		closeLinks(old.links)
	}

	for id, a := range files {
		if !wanted[id] {
			closeLinks(a.links)
			delete(files, id)
		}
	}
	return len(files), errors.Join(errs...)
}

// loadTLS loads the TLS programs onto the maps the socket programs already use.
func loadTLS(shared *commonObjects) (*tlsState, error) {
	state := &tlsState{files: map[tlsprobe.FileID]tlsAttachment{}}
	err := loadSocketprobeObjects(&state.objs, &bpf.CollectionOptions{
		MapReplacements: map[string]*bpf.Map{
			"sr_events":       shared.Events,
			"sr_lost":         shared.Lost,
			"sr_skip":         shared.Skip,
			"sr_tls_sessions": shared.TLSSessions,
			"sr_tls_socks":    shared.TLSSocks,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("loading the TLS programs: %w", err)
	}
	return state, nil
}

// attachTLS attaches every hook the target has a function for, or none.
func attachTLS(target tlsprobe.Target, hooks []tlsHook) ([]link.Link, error) {
	file, err := target.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()

	// Through the open file, so that every hook lands in the file that was checked even
	// if the path comes to mean another one.
	library, err := link.OpenExecutable(fmt.Sprintf("/proc/self/fd/%d", file.Fd()))
	if err != nil {
		return nil, err
	}

	links := make([]link.Link, 0, len(hooks))
	for _, h := range hooks {
		offset, ok := target.Offsets[h.symbol]
		if !ok {
			continue
		}
		attach := library.Uprobe
		if h.atReturn {
			attach = library.Uretprobe
		}
		// Given the address, the library does not read the file's symbols, which can be
		// larger than the agent's memory limit.
		l, err := attach(h.symbol, h.program, &link.UprobeOptions{Address: offset})
		if err != nil {
			closeLinks(links)
			return nil, fmt.Errorf("attaching to %s: %w", h.symbol, err)
		}
		links = append(links, l)
	}
	return links, nil
}
