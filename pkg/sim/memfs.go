package sim

import (
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
)

// pageSize is the unit in which unsynced bytes survive or are lost, and sectorSize
// the unit in which a garbled page is torn (spec R2, D4).
const (
	pageSize   = 4096
	sectorSize = 512
)

// MemFS is an in-memory FS that simulates power loss. Every method is safe for
// concurrent use. Crash methods live on MemFS, not on FS, so code that holds an FS
// cannot crash the disk (spec R15).
type MemFS struct {
	mu    sync.Mutex
	files map[string]*memFile
	gen   uint64     // crash generation; a handle from an older generation is dead
	rng   *rand.Rand // every crash choice; seeded, so a run replays (spec R14)
}

// memFile is the state of one file, which outlives handles and crashes.
type memFile struct {
	data   []byte // what reads see; len(data) is the written size W
	synced int    // the synced size S, set by the last successful Sync
}

// memHandle is an open File. It belongs to the "process" that opened it: after a
// crash its generation is stale and every call fails with ErrCrashed (spec R17).
type memHandle struct {
	fs     *MemFS
	f      *memFile
	name   string
	gen    uint64
	closed bool
}

var (
	_ FS   = (*MemFS)(nil)
	_ File = (*memHandle)(nil)
)

// NewMemFS returns an empty MemFS. The seed drives every crash choice, so the same
// seed and operations give the same bytes after every crash (spec R14).
func NewMemFS(seed uint64) *MemFS {
	return &MemFS{
		files: make(map[string]*memFile),
		rng:   rand.New(newChaCha8(seed)),
	}
}

// Create creates a new, empty file. It fails with fs.ErrExist if name exists and
// with fs.ErrInvalid if name is empty or contains a slash (flat names, spec D3).
func (m *MemFS) Create(name string) (File, error) {
	if err := checkName("create", name); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.files[name]; ok {
		return nil, &fs.PathError{Op: "create", Path: name, Err: fs.ErrExist}
	}
	f := &memFile{}
	m.files[name] = f
	return m.handle(name, f), nil
}

// Open opens an existing file. It fails with fs.ErrNotExist if name is missing.
func (m *MemFS) Open(name string) (File, error) {
	if err := checkName("open", name); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[name]
	if !ok {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrNotExist}
	}
	return m.handle(name, f), nil
}

// PowerLoss simulates the machine losing power: every open handle dies, and each
// file loses its unsynced bytes page by page (spec R1-R4). Files are visited in
// name order, never map order, so a seed always draws the same choices.
func (m *MemFS) PowerLoss() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	for _, name := range slices.Sorted(maps.Keys(m.files)) {
		m.files[name].loseUnsynced(m.rng)
	}
}

// loseUnsynced applies a power loss to one file. Bytes [0, S) stay exactly (R1).
// The new size is drawn in [S, W] (R4); then each page touching [S, size) survives,
// vanishes (reads as zeros) or is garbled, torn per sector (R2). On the page shared
// with synced bytes only the bytes from S on are touched (R3). Draw order: size,
// then for each page in file order its outcome, and if garbled its sectors' draws.
func (f *memFile) loseUnsynced(rng *rand.Rand) {
	s, w := f.synced, len(f.data)
	if s == w {
		return // nothing unsynced
	}
	size := s + rng.IntN(w-s+1)
	out := make([]byte, size) // a new buffer, so a vanished page is truly zero
	copy(out, f.data[:s])
	for start := s - s%pageSize; start < size; start += pageSize {
		lo, hi := max(start, s), min(start+pageSize, size)
		switch rng.IntN(3) {
		case 0: // survived
			copy(out[lo:hi], f.data[lo:hi])
		case 1: // vanished: out is already zero
		case 2: // garbled
			tearSectors(out, f.data, lo, hi, rng)
		}
	}
	f.data = out
}

// tearSectors garbles out[lo:hi] sector by sector: each sector holds its new bytes
// from data, stays zero, or gets random bytes (spec D4). Sectors are aligned to file
// offsets, so a sector that starts before lo is torn only from lo on. Draw order:
// per sector in file order its outcome, then its random bytes if any.
func tearSectors(out, data []byte, lo, hi int, rng *rand.Rand) {
	for start := lo - lo%sectorSize; start < hi; start += sectorSize {
		a, b := max(start, lo), min(start+sectorSize, hi)
		switch rng.IntN(3) {
		case 0: // the new bytes reached the disk
			copy(out[a:b], data[a:b])
		case 1: // the sector never reached the disk: out is already zero
		case 2: // the drive returned garbage
			for i := a; i < b; i++ {
				out[i] = byte(rng.Uint32())
			}
		}
	}
}

// handle returns a new handle at the current generation. The caller holds m.mu.
func (m *MemFS) handle(name string, f *memFile) *memHandle {
	return &memHandle{fs: m, f: f, name: name, gen: m.gen}
}

// checkName rejects names that are not a single flat file name.
func checkName(op, name string) error {
	if name == "" || strings.Contains(name, "/") {
		return &fs.PathError{Op: op, Path: name, Err: fs.ErrInvalid}
	}
	return nil
}

// check returns an error if h is closed or predates a crash. The caller holds
// h.fs.mu.
func (h *memHandle) check(op string) error {
	switch {
	case h.closed:
		return &fs.PathError{Op: op, Path: h.name, Err: fs.ErrClosed}
	case h.gen != h.fs.gen:
		return &fs.PathError{Op: op, Path: h.name, Err: ErrCrashed}
	}
	return nil
}

// Write appends p to the file. The bytes are readable at once but not durable
// until Sync.
func (h *memHandle) Write(p []byte) (int, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.check("write"); err != nil {
		return 0, err
	}
	h.f.data = append(h.f.data, p...)
	return len(p), nil
}

// ReadAt reads len(p) bytes at offset off. Following io.ReaderAt, it returns
// io.EOF whenever it reads fewer than len(p) bytes.
func (h *memHandle) ReadAt(p []byte, off int64) (int, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.check("read"); err != nil {
		return 0, err
	}
	if off < 0 {
		return 0, &fs.PathError{Op: "read", Path: h.name, Err: fs.ErrInvalid}
	}
	if off >= int64(len(h.f.data)) {
		return 0, io.EOF
	}
	n := copy(p, h.f.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// Sync makes every byte written so far durable by moving the synced size to the
// written size.
func (h *memHandle) Sync() error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.check("sync"); err != nil {
		return err
	}
	h.f.synced = len(h.f.data)
	return nil
}

// Size returns the written size W.
func (h *memHandle) Size() (int64, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.check("size"); err != nil {
		return 0, err
	}
	return int64(len(h.f.data)), nil
}

// Close closes the handle; later calls on it fail with fs.ErrClosed.
func (h *memHandle) Close() error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.check("close"); err != nil {
		return err
	}
	h.closed = true
	return nil
}
