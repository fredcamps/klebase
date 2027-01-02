package sim

import (
	"errors"
	"io"
	"io/fs"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/fredcamps/klebase/pkg/simrand"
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
	mu         sync.Mutex
	files      map[string]*memFile // the names as reads see them
	durableDir map[string]*memFile // the names at the last SyncDir (spec R6)
	gen        uint64              // crash generation; an older handle is dead
	rng        *rand.Rand          // every crash choice; seeded, so a run replays (R14)
	faults     FaultHook           // asked before every Write and Sync; nil: no faults
	limit      int                 // the most bytes in all files; negative: no limit (R22)
	lock       *memLock            // who has the directory; nil: nobody (R23)
}

// memLock is a lock on fs, while fs.lock points to it.
type memLock struct{ fs *MemFS }

// memFile is the state of one file, which outlives handles and crashes.
type memFile struct {
	data    []byte       // what reads see; len(data) is the written size W
	durable []byte       // the disk image D at the last successful Sync; S = len(durable)
	low     int          // the low size L: the smallest len(data) since the last Sync
	holes   map[int]hole // by page: bytes a failed Sync did not save (R18)
}

// hole is a page that a failed Sync left unsaved: durable lacks its bytes from offset
// from on, even after a later Sync succeeds.
type hole struct {
	from  int
	stale bool // the OS calls the page clean, so a Sync skips it (R19)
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
		files:      make(map[string]*memFile),
		durableDir: make(map[string]*memFile),
		rng:        rand.New(simrand.NewChaCha8(seed)),
		limit:      -1,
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

// Remove removes name; an open handle keeps working, as with POSIX unlink. The
// removal is not durable until SyncDir (spec R6).
func (m *MemFS) Remove(name string) error {
	if err := checkName("remove", name); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.files[name]; !ok {
		return &fs.PathError{Op: "remove", Path: name, Err: fs.ErrNotExist}
	}
	delete(m.files, name)
	return nil
}

// Rename gives the file from the name to, replacing the file that had it. Until SyncDir,
// a power loss decides about each of the two names by itself (spec R21).
func (m *MemFS) Rename(from, to string) error {
	if err := errors.Join(checkName("rename", from), checkName("rename", to)); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[from]
	if !ok {
		return &fs.PathError{Op: "rename", Path: from, Err: fs.ErrNotExist}
	}
	delete(m.files, from) // first, so that a rename to its own name keeps the file
	m.files[to] = f
	return nil
}

// List returns the names in the MemFS, sorted, as they are now, durable or not;
// after a crash, the names the crash left (spec test 15).
func (m *MemFS) List() ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.files)), nil
}

// Lock takes the MemFS until the lock is closed or a crash. It fails with ErrLocked if it
// is taken (spec R23).
func (m *MemFS) Lock() (io.Closer, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lock != nil {
		return nil, ErrLocked
	}
	m.lock = &memLock{m}
	return m.lock, nil
}

// Close releases the lock. After that, and after a crash, it returns fs.ErrClosed.
func (l *memLock) Close() error {
	l.fs.mu.Lock()
	defer l.fs.mu.Unlock()
	if l.fs.lock != l {
		return fs.ErrClosed
	}
	l.fs.lock = nil
	return nil
}

// SyncDir makes every earlier Create, Remove and Rename durable: the names as they are now
// survive a power loss (spec R6).
func (m *MemFS) SyncDir() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.durableDir = maps.Clone(m.files)
	return nil
}

// PowerLoss simulates the machine losing power: every open handle dies, each name
// changed since the last SyncDir ends up as one of its allowed outcomes (R6, R7),
// and each surviving file loses its unsynced bytes page by page (R1-R4). What is
// left becomes durable (R5a). Names are visited in sorted order, never map order, so
// a seed always draws the same choices; per name the draw order is: its entry (only
// if not durable), then its bytes.
func (m *MemFS) PowerLoss() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	m.lock = nil
	names := slices.Sorted(maps.Keys(m.files))
	for name := range m.durableDir {
		if _, ok := m.files[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	after := make(map[string]*memFile, len(names))
	for _, name := range names {
		if f := m.entryAfterCrash(m.files[name], m.durableDir[name]); f != nil {
			f.loseUnsynced(m.rng)
			after[name] = f
		}
	}
	m.files = after
	m.durableDir = maps.Clone(after)
}

// Restart simulates the process being killed (kill -9) while the machine keeps
// running: every open handle dies, but the page cache survives, so every written
// byte and every unsynced Create or Remove stays visible. Nothing becomes durable: a
// later PowerLoss loses the same things it would have lost without the restart
// (spec R8), and pages that a failed Sync left stale stay stale (R9). It draws no
// random numbers.
func (m *MemFS) Restart() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.gen++
	m.lock = nil
}

// FlipBit simulates a disk that changes one bit by itself: it flips bit bit%8 (0 is
// the lowest) of byte bit/8 of the named file. Reads see the damage at once, and
// damage to a synced byte survives a power loss. Open handles stay valid, and it
// draws no random numbers (spec R13).
func (m *MemFS) FlipBit(name string, bit int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	f, ok := m.files[name]
	if !ok {
		return &fs.PathError{Op: "flip bit", Path: name, Err: fs.ErrNotExist}
	}
	if bit < 0 || bit/8 >= int64(len(f.data)) {
		return &fs.PathError{Op: "flip bit", Path: name, Err: fs.ErrInvalid}
	}
	off, mask := bit/8, byte(1)<<(bit%8)
	f.data[off] ^= mask
	if off < int64(len(f.durable)) {
		f.durable[off] ^= mask
	}
	return nil
}

// SetFaults installs h, which is asked before every Write and Sync; nil removes it.
func (m *MemFS) SetFaults(h FaultHook) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.faults = h
}

// SetFreeSpace lets the files grow by n more bytes. A Write over that stores what fits and
// returns syscall.ENOSPC. Remove and Truncate give space back. A negative n removes the
// limit (spec R22).
func (m *MemFS) SetFreeSpace(n int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.limit = -1; n >= 0 {
		m.limit = m.used() + int(n)
	}
}

// used returns the bytes in all files that have a name. The caller holds m.mu.
func (m *MemFS) used() (n int) {
	for _, f := range m.files {
		n += len(f.data)
	}
	return n
}

// fault asks the hook about op, if one is installed. The caller holds m.mu.
func (m *MemFS) fault(op Op, n int) (int, error) {
	if m.faults == nil {
		return 0, nil
	}
	return m.faults(op, n)
}

// entryAfterCrash returns the file a name points to after a power loss, or nil if
// the name is gone; cur is the entry as reads see it and old the durable one (nil
// when missing). The caller holds m.mu.
func (m *MemFS) entryAfterCrash(cur, old *memFile) *memFile {
	switch {
	case cur == old: // durable, or (both nil) cannot happen
		return cur
	case old == nil: // created since SyncDir: kept or lost (R6)
		if m.rng.IntN(2) == 0 {
			return nil
		}
		return cur
	case cur == nil: // removed since SyncDir: comes back or stays gone (R6)
		if m.rng.IntN(2) == 0 {
			return old
		}
		return nil
	default: // replaced since SyncDir: old file, new file or no entry (R7)
		return [...]*memFile{old, cur, nil}[m.rng.IntN(3)]
	}
}

// loseUnsynced applies a power loss to one file. The exact prefix P = min(L, S) stays
// (R1). The new size is drawn in [L, max(W, S)] (R4); then each page touching
// [P, size) holds its new bytes, its old bytes (zeros past the end of D) or is
// garbled, torn per sector (R2). On the page shared with the prefix only bytes from P
// on change (R3). Draw order: size, then for each page in file order its outcome,
// and if garbled its sectors' draws. Without a Truncate, L = S, so this draws exactly
// as the model did before Truncate existed.
func (f *memFile) loseUnsynced(rng *rand.Rand) {
	s, w := len(f.durable), len(f.data)
	if f.low == s && w == s && len(f.holes) == 0 {
		return // unchanged since the last Sync: data equals durable
	}
	p := min(f.low, s)
	size := f.low + rng.IntN(max(w, s)-f.low+1)
	out := make([]byte, size) // a new buffer, so bytes past D are truly zero
	copy(out, f.data[:p])
	for start := 0; start < size; start += pageSize {
		lo, hi := max(start, p), min(start+pageSize, size)
		if h, ok := f.holes[start/pageSize]; ok {
			lo = min(lo, h.from)
		}
		if lo >= hi {
			continue // the whole page is durable
		}
		clear(out[lo:hi])
		switch rng.IntN(3) {
		case 0: // the new bytes reached the disk
			f.newBytes(out, lo, hi)
		case 1: // the page never reached the disk: its old bytes remain
			fill(out, f.durable, lo, hi)
		case 2: // garbled
			f.tearSectors(out, lo, hi, rng)
		}
	}
	f.data = out
	f.durable = slices.Clone(out)
	f.low = size
	f.holes = nil
}

// failSync makes every page with unsaved bytes stale (R18).
func (f *memFile) failSync() {
	if f.holes == nil {
		f.holes = make(map[int]hole)
	}
	p := min(f.low, len(f.durable))
	for start := p - p%pageSize; start < len(f.data); start += pageSize {
		if _, ok := f.holes[start/pageSize]; !ok {
			f.holes[start/pageSize] = hole{from: max(start, p)}
		}
	}
	for page, h := range f.holes {
		f.holes[page] = hole{h.from, true}
	}
}

// sync makes data durable, except the stale pages: the disk keeps what it had there,
// zeros past its old end (R19).
func (f *memFile) sync() {
	old := f.durable
	f.durable = slices.Clone(f.data)
	f.low = len(f.data)
	for page, h := range f.holes {
		if !h.stale {
			delete(f.holes, page)
			continue
		}
		hi := min((page+1)*pageSize, len(f.durable))
		clear(f.durable[h.from:hi])
		fill(f.durable, old, h.from, hi)
	}
}

// dirty makes the pages from page on normal again: the next Sync saves them (R20).
func (f *memFile) dirty(page int) {
	for p, h := range f.holes {
		if p >= page {
			f.holes[p] = hole{h.from, false}
		}
	}
}

// tearSectors garbles out[lo:hi] sector by sector: each sector holds its new bytes,
// its old bytes (zeros past the end of D) or random bytes (spec D4). Sectors are
// aligned to file offsets, so a sector that starts before lo is torn only from lo on.
// Draw order: per sector in file order its outcome, then its random bytes if any.
func (f *memFile) tearSectors(out []byte, lo, hi int, rng *rand.Rand) {
	for start := lo - lo%sectorSize; start < hi; start += sectorSize {
		a, b := max(start, lo), min(start+sectorSize, hi)
		switch rng.IntN(3) {
		case 0: // the new bytes reached the disk
			f.newBytes(out, a, b)
		case 1: // the sector never reached the disk: its old bytes remain
			fill(out, f.durable, a, b)
		case 2: // the drive returned garbage
			for i := a; i < b; i++ {
				out[i] = byte(rng.Uint32())
			}
		}
	}
}

// newBytes writes the file's new content for [a, b) into out: data where it
// reaches, and past its end the old bytes, since nothing new was written there (a
// reverted Truncate brings back a size larger than W).
func (f *memFile) newBytes(out []byte, a, b int) {
	fill(out, f.data, a, b)
	if b > len(f.data) {
		fill(out, f.durable, max(a, len(f.data)), b)
	}
}

// fill copies src[a:b] into out[a:b], leaving out unchanged where src ends; out is
// zero there because the caller built it with make.
func fill(out, src []byte, a, b int) {
	if a < len(src) {
		copy(out[a:b], src[a:min(b, len(src))])
	}
}

// handle returns a new handle at the current generation. The caller holds m.mu.
func (m *MemFS) handle(name string, f *memFile) *memHandle {
	return &memHandle{fs: m, f: f, name: name, gen: m.gen}
}

// checkName rejects names that are not a single flat file name: empty, "." or "..",
// or containing a slash. OSFS joins names to its root, so a name must never leave it.
func checkName(op, name string) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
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
// until Sync. An injected fault stores only the first keep bytes of p, clamped to
// [0, len(p)], and returns (keep, err): a short write (spec R10). So does a
// full disk, with the bytes that fit (R22).
func (h *memHandle) Write(p []byte) (int, error) {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.check("write"); err != nil {
		return 0, err
	}
	keep, err := h.fs.fault(OpWrite, len(p))
	if free := h.fs.limit - h.fs.used(); err == nil && h.fs.limit >= 0 && len(p) > free {
		keep, err = free, syscall.ENOSPC
	}
	if err != nil {
		keep = min(max(keep, 0), len(p))
		if keep > 0 {
			h.f.dirty(len(h.f.data) / pageSize)
		}
		h.f.data = append(h.f.data, p[:keep]...)
		return keep, &fs.PathError{Op: "write", Path: h.name, Err: err}
	}
	if len(p) > 0 {
		h.f.dirty(len(h.f.data) / pageSize)
	}
	h.f.data = append(h.f.data, p...)
	return len(p), nil
}

// Rewrite writes the file's bytes again in place, so the next Sync saves the pages
// that an earlier failed Sync left stale (spec R20). The fault hook sees one Write.
func (h *memHandle) Rewrite() error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.check("rewrite"); err != nil {
		return err
	}
	if _, err := h.fs.fault(OpWrite, len(h.f.data)); err != nil {
		return &fs.PathError{Op: "rewrite", Path: h.name, Err: err}
	}
	h.f.dirty(0)
	return nil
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

// Sync makes the file as reads see it durable, Truncates included, except pages that
// an earlier failed Sync left stale (spec R19). An injected fault returns the error
// and leaves the durable image unchanged; the bytes stay readable, but their pages
// become stale (R11, R18).
func (h *memHandle) Sync() error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.check("sync"); err != nil {
		return err
	}
	if _, err := h.fs.fault(OpSync, 0); err != nil {
		h.f.failSync()
		return &fs.PathError{Op: "sync", Path: h.name, Err: err}
	}
	h.f.sync()
	return nil
}

// Truncate shrinks the file to size bytes. Reads see the new size at once, but the
// disk keeps the old size and bytes until Sync, so a power loss may revert it (R5).
func (h *memHandle) Truncate(size int64) error {
	h.fs.mu.Lock()
	defer h.fs.mu.Unlock()
	if err := h.check("truncate"); err != nil {
		return err
	}
	if size < 0 || size > int64(len(h.f.data)) {
		return &fs.PathError{Op: "truncate", Path: h.name, Err: fs.ErrInvalid}
	}
	h.f.data = h.f.data[:size]
	h.f.low = min(h.f.low, int(size))
	maps.DeleteFunc(h.f.holes, func(_ int, o hole) bool { return o.from >= int(size) })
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
