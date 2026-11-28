package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cestbon0309/crypta/core/crypt"
	"github.com/cestbon0309/crypta/core/remote"
)

type Item struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	IsDir   bool      `json:"isDir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`

	id      string
	md5     string // of the stored file
	encSize int64
	// The chunks of a file stored in rclone chunker's way; id is then the
	// metadata object.
	parts []*Item
}

type dirCache struct {
	id    string
	items map[string]*Item // nil until listed
	at    time.Time
}

// FS is the decrypted, path based view of the encrypted folder.
type FS struct {
	R remote.Remote
	C *crypt.Cipher
	// ChunkSize is the size above which a file is uploaded as chunks.
	ChunkSize int64
	base      string
	mu        sync.Mutex
	mk        sync.Mutex           // serializes folder creation
	dirs      map[string]*dirCache // by clean path, "" is the root
	nonces    map[string]crypt.Nonce
	blocks    *blockCache
}

const listTTL = 30 * time.Second

func New(cfg *Config) (*FS, error) {
	c, err := crypt.New(cfg.Crypt)
	if err != nil {
		return nil, err
	}
	var r remote.Remote
	switch cfg.Backend {
	case "drive":
		r, err = remote.NewDrive(cfg.Drive)
	case "local":
		r, err = remote.NewLocal(cfg.LocalRoot)
	default:
		err = fmt.Errorf("unknown backend %q", cfg.Backend)
	}
	if err != nil {
		return nil, err
	}
	chunk := cfg.ChunkSize
	if chunk <= 0 {
		chunk = DefaultChunkSize
	}
	return &FS{
		R:         r,
		C:         c,
		ChunkSize: chunk,
		base:      strings.Trim(cfg.Path, "/"),
		dirs:      map[string]*dirCache{},
		nonces:    map[string]crypt.Nonce{},
		blocks:    newBlockCache(maxBlockCacheBytes),
	}, nil
}

func Clean(p string) string {
	p = path.Clean("/" + p)
	return strings.TrimPrefix(p, "/")
}

func split(p string) (dir, name string) {
	dir, name = path.Split(p)
	return strings.TrimSuffix(dir, "/"), name
}

// find returns the newest entry with that name, the one listings show
// when Drive holds duplicates.
func find(entries []remote.Entry, name string, dir bool) *remote.Entry {
	var best *remote.Entry
	for i := range entries {
		e := &entries[i]
		if e.Name == name && e.IsDir == dir && (best == nil || best.ModTime.Before(e.ModTime)) {
			best = e
		}
	}
	return best
}

// rootID resolves (and optionally creates) the unencrypted base path.
func (f *FS) rootID(ctx context.Context, create bool) (string, error) {
	id := f.R.RootID()
	if f.base == "" {
		return id, nil
	}
	for _, seg := range strings.Split(f.base, "/") {
		entries, err := f.R.List(ctx, id)
		if err != nil {
			return "", err
		}
		if e := find(entries, seg, true); e != nil {
			id = e.ID
		} else if create {
			e, err := f.R.Mkdir(ctx, id, seg)
			if err != nil {
				return "", err
			}
			id = e.ID
		} else {
			return "", fmt.Errorf("folder %q: %w", f.base, remote.ErrNotFound)
		}
	}
	return id, nil
}

// dir returns the cache record of a directory, resolving its id.
func (f *FS) dir(ctx context.Context, p string, create bool) (*dirCache, error) {
	f.mu.Lock()
	dc := f.dirs[p]
	f.mu.Unlock()
	if dc != nil {
		return dc, nil
	}
	var id string
	if p == "" {
		var err error
		if id, err = f.rootID(ctx, true); err != nil {
			return nil, err
		}
	} else {
		parent, name := split(p)
		items, pdc, err := f.list(ctx, parent, create, false)
		if err != nil {
			return nil, err
		}
		if it := items[name]; it != nil && it.IsDir {
			id = it.id
		} else if create {
			// One creator at a time, or two uploads into a new folder
			// would each make their own copy of it.
			f.mk.Lock()
			defer f.mk.Unlock()
			f.mu.Lock()
			dc := f.dirs[p]
			f.mu.Unlock()
			if dc != nil {
				return dc, nil
			}
			// Ask the remote directly: going through list could come
			// back here for the parent while the lock is held.
			enc := f.C.EncryptName(name, true)
			entries, err := f.R.List(ctx, pdc.id)
			if err != nil {
				return nil, err
			}
			if e := find(entries, enc, true); e != nil {
				id = e.ID
			} else {
				e, err := f.R.Mkdir(ctx, pdc.id, enc)
				if err != nil {
					return nil, err
				}
				id = e.ID
			}
			f.invalidate(parent)
		} else {
			return nil, fmt.Errorf("%s: %w", p, remote.ErrNotFound)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dirs[p] == nil {
		f.dirs[p] = &dirCache{id: id}
	}
	return f.dirs[p], nil
}

func (f *FS) list(ctx context.Context, p string, create, fresh bool) (map[string]*Item, *dirCache, error) {
	dc, err := f.dir(ctx, p, create)
	if err != nil {
		return nil, nil, err
	}
	f.mu.Lock()
	items, at := dc.items, dc.at
	f.mu.Unlock()
	if items != nil && !fresh && time.Since(at) < listTTL {
		return items, dc, nil
	}
	ttlExpired := items != nil && !fresh
	listStart := time.Now()
	entries, err := f.R.List(ctx, dc.id)
	if err != nil {
		RecordTrace(ctx, "fs.list", "dir", TraceDirID(p), "fresh", fresh, "ttl_expired", ttlExpired, "ms", time.Since(listStart).Milliseconds(), "err", redactError(err, TraceDirID(p), p))
		if errors.Is(err, remote.ErrNotFound) {
			f.invalidate(p)
			f.mu.Lock()
			delete(f.dirs, p)
			f.mu.Unlock()
		}
		return nil, nil, err
	}
	listMs := time.Since(listStart).Milliseconds()
	items = map[string]*Item{}
	var extra []*Item
	for _, e := range entries {
		name, err := f.C.DecryptName(e.Name, e.IsDir)
		if err != nil || name == "" {
			continue // not part of the encrypted set
		}
		it := &Item{Name: name, Path: path.Join(p, name), IsDir: e.IsDir, ModTime: e.ModTime, id: e.ID, md5: e.MD5, encSize: e.Size}
		if !e.IsDir {
			if it.Size, err = crypt.DecryptedSize(e.Size); err != nil {
				continue
			}
		}
		// Drive allows duplicate names; the newest keeps the name like in
		// rclone.
		old := items[name]
		if old == nil {
			items[name] = it
			continue
		}
		if old.ModTime.Before(it.ModTime) || old.ModTime.Equal(it.ModTime) && it.id < old.id {
			items[name], it = it, old
		}
		if !it.IsDir {
			extra = append(extra, it)
		}
	}
	// Other files of the same name (two clients uploading at once) are
	// shown as "name (2).ext" so that none is hidden.
	sort.Slice(extra, func(i, j int) bool {
		a, b := extra[i], extra[j]
		if !a.ModTime.Equal(b.ModTime) {
			return a.ModTime.After(b.ModTime)
		}
		return a.id < b.id
	})
	for _, it := range extra {
		ext := path.Ext(it.Name)
		stem := strings.TrimSuffix(it.Name, ext)
		for i := 2; items[it.Name] != nil; i++ {
			it.Name = fmt.Sprintf("%s (%d)%s", stem, i, ext)
		}
		it.Path = path.Join(p, it.Name)
		items[it.Name] = it
	}
	joinChunks(items)
	f.mu.Lock()
	dc.items, dc.at = items, time.Now()
	// Another client may have replaced files or folders under the same
	// names: drop cached headers, and cached folders whose id changed.
	clear(f.nonces)
	f.blocks.clear()
	prefix := p + "/"
	if p == "" {
		prefix = ""
	}
	for k := range f.dirs {
		if k == p || !strings.HasPrefix(k, prefix) {
			continue
		}
		child, _, _ := strings.Cut(k[len(prefix):], "/")
		if top := f.dirs[prefix+child]; top == nil || items[child] == nil || !items[child].IsDir || items[child].id != top.id {
			delete(f.dirs, k)
		}
	}
	f.mu.Unlock()
	RecordTrace(ctx, "fs.list", "dir", TraceDirID(p), "fresh", fresh, "ttl_expired", ttlExpired, "entries", len(entries), "ms", listMs, "cleared_cache", true)
	return items, dc, nil
}

func (f *FS) invalidate(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.nonces)
	f.blocks.clear()
	if dc := f.dirs[p]; dc != nil {
		dc.items = nil
	}
}

// forget drops a directory and everything below it from the cache.
func (f *FS) forget(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k := range f.dirs {
		if k == p || strings.HasPrefix(k, p+"/") {
			delete(f.dirs, k)
		}
	}
}

func (f *FS) List(ctx context.Context, p string, fresh bool) ([]Item, error) {
	items, _, err := f.list(ctx, Clean(p), false, fresh)
	if err != nil {
		return nil, err
	}
	out := make([]Item, 0, len(items))
	for _, it := range items {
		out = append(out, *it)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

func (f *FS) Stat(ctx context.Context, p string) (*Item, error) {
	p = Clean(p)
	if p == "" {
		return &Item{IsDir: true}, nil
	}
	parent, name := split(p)
	items, _, err := f.list(ctx, parent, false, false)
	if err != nil {
		return nil, err
	}
	if it := items[name]; it != nil {
		return it, nil
	}
	return nil, fmt.Errorf("%s: %w", p, remote.ErrNotFound)
}

func (f *FS) Mkdir(ctx context.Context, p string) error {
	_, err := f.dir(ctx, Clean(p), true)
	return err
}

func (f *FS) Delete(ctx context.Context, p string) error {
	it, err := f.Stat(ctx, p)
	if err != nil {
		return err
	}
	if it.id == "" {
		return errors.New("cannot delete the root folder")
	}
	parent, _ := split(it.Path)
	// The metadata first: without it the chunks are no longer a file.
	if err := f.R.Delete(ctx, it.id); err != nil {
		return err
	}
	f.invalidate(parent)
	for _, part := range it.parts {
		if err := f.R.Delete(ctx, part.id); err != nil && !errors.Is(err, remote.ErrNotFound) {
			return err
		}
	}
	f.forget(it.Path)
	return nil
}

// Move renames and/or moves src to dst (both full paths).
func (f *FS) Move(ctx context.Context, src, dst string) error {
	dst = Clean(dst)
	it, err := f.Stat(ctx, src)
	if err != nil {
		return err
	}
	if it.id == "" || dst == "" {
		return errors.New("invalid move")
	}
	if dst == it.Path || strings.HasPrefix(dst, it.Path+"/") {
		return errors.New("cannot move a folder into itself")
	}
	if _, err := f.Stat(ctx, dst); err == nil {
		return fmt.Errorf("%s already exists", dst)
	}
	srcParent, _ := split(it.Path)
	dstParent, name := split(dst)
	sdc, err := f.dir(ctx, srcParent, false)
	if err != nil {
		return err
	}
	ddc, err := f.dir(ctx, dstParent, true)
	if err != nil {
		return err
	}
	f.invalidate(srcParent)
	f.invalidate(dstParent)
	if len(it.parts) > 0 {
		// Chunks left under the new name by an upload that was given up.
		if err := f.dropChunks(ctx, ddc.id, name); err != nil {
			return err
		}
	}
	_, srcName := split(it.Path)
	for i, part := range it.parts {
		err := f.R.Move(ctx, part.id, sdc.id, ddc.id, f.C.EncryptName(chunkFile(name, i), false))
		if err == nil && i == len(it.parts)-1 {
			err = f.R.Move(ctx, it.id, sdc.id, ddc.id, f.C.EncryptName(name, false))
		}
		if err != nil {
			// Back with the chunks that went: half a file on each side
			// is a file on neither.
			bctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			for j := i; j >= 0; j-- {
				f.R.Move(bctx, it.parts[j].id, ddc.id, sdc.id, f.C.EncryptName(chunkFile(srcName, j), false))
			}
			return err
		}
	}
	if len(it.parts) == 0 {
		if err := f.R.Move(ctx, it.id, sdc.id, ddc.id, f.C.EncryptName(name, it.IsDir)); err != nil {
			return err
		}
	}
	f.forget(it.Path)
	return nil
}

type multiCloser struct {
	io.Reader
	c io.Closer
}

func (m multiCloser) Close() error { return m.c.Close() }

// Open returns length plain text bytes of it from offset (length < 0: to the
// end). Only the encrypted blocks that cover the range are fetched.
func (f *FS) Open(ctx context.Context, it *Item, offset, length int64) (io.ReadCloser, error) {
	if offset >= it.Size || length == 0 {
		return io.NopCloser(strings.NewReader("")), nil
	}
	if length < 0 || offset+length > it.Size {
		length = it.Size - offset
	}
	fileID := TraceFileID(it.Path)
	if len(it.parts) > 0 {
		return &partsReader{f: f, ctx: ctx, parts: it.parts, off: offset, left: length, fileID: fileID}, nil
	}
	return f.openPart(ctx, it, offset, length, fileID, 0)
}

// openPart is Open for one crypt file; the range lies inside it.
func (f *FS) openPart(ctx context.Context, it *Item, offset, length int64, fileID string, partIdx int) (io.ReadCloser, error) {
	r := &cachedPartReader{
		f:       f,
		ctx:     ctx,
		it:      it,
		fileKey: it.id + "@" + it.ModTime.String(),
		fileID:  fileID,
		partIdx: partIdx,
		curBlk:  offset / crypt.BlockData,
		lastBlk: (offset + length - 1) / crypt.BlockData,
		blkOff:  offset % crypt.BlockData,
		left:    length,
		cache:   !remote.IsBulk(ctx),
		metrics: streamMetricsFrom(ctx),
	}
	// If caching is disabled (bulk downloads) or the starting block is not cached,
	// open the remote eagerly so errors (e.g. bad header / 404) are returned from
	// Open before HTTP headers go out.
	if !r.cache || f.blocks.get(blockKey{r.fileKey, r.curBlk}) == nil {
		if err := r.openRemote(); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func plainBlockLen(fileSize, blk int64) int64 {
	rem := fileSize - blk*crypt.BlockData
	if rem <= 0 {
		return 0
	}
	return min(rem, crypt.BlockData)
}

// cachedPartReader serves cached 64 KiB decrypted blocks from memory first,
// lazily opening the remote range only on a cache miss and caching every
// completed block as it streams. Bulk downloads bypass the cache so they do
// not evict hot streaming blocks (such as MP4 moov atoms).
type cachedPartReader struct {
	f       *FS
	ctx     context.Context
	it      *Item
	fileKey string
	fileID  string
	partIdx int
	curBlk  int64
	lastBlk int64
	blkOff  int64
	left    int64
	cache   bool
	metrics *StreamMetrics

	curBuf []byte
	body   io.ReadCloser
	dec    io.Reader
}

func (r *cachedPartReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}
	for len(r.curBuf) == 0 {
		if r.curBlk > r.lastBlk {
			return 0, io.EOF
		}
		if r.body == nil {
			if r.cache {
				if data := r.f.blocks.get(blockKey{r.fileKey, r.curBlk}); data != nil {
					if r.metrics != nil {
						r.metrics.CacheHits.Add(1)
					}
					r.setBlock(data)
					continue
				}
			}
			if err := r.openRemote(); err != nil {
				return 0, err
			}
		}
		want := plainBlockLen(r.it.Size, r.curBlk)
		buf := make([]byte, want)
		if _, err := io.ReadFull(r.dec, buf); err != nil {
			r.closeRemote()
			return 0, err
		}
		if r.metrics != nil {
			r.metrics.CacheMisses.Add(1)
		}
		if r.cache {
			r.f.blocks.put(blockKey{r.fileKey, r.curBlk}, buf)
		}
		r.setBlock(buf)
	}
	n := copy(p, r.curBuf)
	if int64(n) > r.left {
		n = int(r.left)
	}
	r.curBuf = r.curBuf[n:]
	r.left -= int64(n)
	if r.left <= 0 {
		r.closeRemote()
	}
	return n, nil
}

func (r *cachedPartReader) setBlock(data []byte) {
	start := r.blkOff
	r.blkOff = 0
	r.curBlk++
	if start < int64(len(data)) {
		r.curBuf = data[start:]
	}
}

func (r *cachedPartReader) openRemote() error {
	t0 := time.Now()
	blk := r.curBlk
	encEnd := crypt.BlockOffset(r.lastBlk + 1)
	if encEnd > r.it.encSize {
		encEnd = r.it.encSize
	}
	r.f.mu.Lock()
	nonce, have := r.f.nonces[r.fileKey]
	r.f.mu.Unlock()

	var body io.ReadCloser
	var startOff int64
	var hdrMs, dataMs int64
	if !have {
		if blk == 0 {
			startOff = 0
			rc, err := r.f.R.Open(r.ctx, r.it.id, 0, encEnd)
			if err != nil {
				if r.cache {
					RecordTrace(r.ctx, "fs.remote_open", "file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", r.lastBlk, "enc_bytes", encEnd, "nonce_hit", false, "open_ms", time.Since(t0).Milliseconds(), "err", redactItemError(r.it, r.fileID, err))
				}
				return err
			}
			n, err := readNonce(rc)
			if err != nil {
				rc.Close()
				if r.cache {
					RecordTrace(r.ctx, "fs.remote_open", "file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", r.lastBlk, "enc_bytes", encEnd, "nonce_hit", false, "open_ms", time.Since(t0).Milliseconds(), "err", redactItemError(r.it, r.fileID, err))
				}
				return err
			}
			nonce, body = n, rc
		} else {
			// Fetch the 32-byte crypt header and target block range concurrently
			// so cold seeks on chunked or tail ranges take 1 RTT instead of 2.
			type hdrRes struct {
				nonce crypt.Nonce
				ms    int64
				err   error
			}
			hch := make(chan hdrRes, 1)
			go func() {
				ht0 := time.Now()
				rc, err := r.f.R.Open(r.ctx, r.it.id, 0, crypt.HeaderSize)
				if err != nil {
					hch <- hdrRes{ms: time.Since(ht0).Milliseconds(), err: err}
					return
				}
				defer rc.Close()
				n, err := readNonce(rc)
				hch <- hdrRes{nonce: n, ms: time.Since(ht0).Milliseconds(), err: err}
			}()
			startOff = crypt.BlockOffset(blk)
			dt0 := time.Now()
			rc, derr := r.f.R.Open(r.ctx, r.it.id, startOff, encEnd-startOff)
			dataMs = time.Since(dt0).Milliseconds()
			hres := <-hch
			hdrMs = hres.ms
			if hres.err != nil {
				if rc != nil {
					rc.Close()
				}
				if r.cache {
					RecordTrace(r.ctx, "fs.remote_open", "file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", r.lastBlk, "enc_bytes", encEnd-startOff, "nonce_hit", false, "hdr_ms", hdrMs, "data_ms", dataMs, "open_ms", time.Since(t0).Milliseconds(), "err", redactItemError(r.it, r.fileID, hres.err))
				}
				return hres.err
			}
			if derr != nil {
				if r.cache {
					RecordTrace(r.ctx, "fs.remote_open", "file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", r.lastBlk, "enc_bytes", encEnd-startOff, "nonce_hit", false, "hdr_ms", hdrMs, "data_ms", dataMs, "open_ms", time.Since(t0).Milliseconds(), "err", redactItemError(r.it, r.fileID, derr))
				}
				return derr
			}
			nonce, body = hres.nonce, rc
		}
		r.f.mu.Lock()
		r.f.nonces[r.fileKey] = nonce
		r.f.mu.Unlock()
	} else {
		startOff = crypt.BlockOffset(blk)
		var err error
		if body, err = r.f.R.Open(r.ctx, r.it.id, startOff, encEnd-startOff); err != nil {
			if r.cache {
				RecordTrace(r.ctx, "fs.remote_open", "file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", r.lastBlk, "enc_bytes", encEnd-startOff, "nonce_hit", true, "open_ms", time.Since(t0).Milliseconds(), "err", redactItemError(r.it, r.fileID, err))
			}
			return err
		}
	}
	if r.metrics != nil {
		r.metrics.RemoteOpens.Add(1)
	}
	if r.cache {
		openMs := time.Since(t0).Milliseconds()
		if !have && blk > 0 {
			RecordTrace(r.ctx, "fs.remote_open", "file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", r.lastBlk, "enc_bytes", encEnd-startOff, "nonce_hit", false, "hdr_ms", hdrMs, "data_ms", dataMs, "open_ms", openMs)
		} else {
			RecordTrace(r.ctx, "fs.remote_open", "file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", r.lastBlk, "enc_bytes", encEnd-startOff, "nonce_hit", have, "open_ms", openMs)
		}
	}
	r.body = body
	r.dec = r.f.C.NewDecrypter(body, nonce, blk)
	return nil
}

func readNonce(rc io.Reader) (crypt.Nonce, error) {
	var hdr [crypt.HeaderSize]byte
	if _, err := io.ReadFull(rc, hdr[:]); err != nil {
		return crypt.Nonce{}, crypt.ErrBadHeader
	}
	return crypt.ParseHeader(hdr[:])
}

func (r *cachedPartReader) closeRemote() {
	if r.body != nil {
		r.body.Close()
		r.body = nil
		r.dec = nil
	}
}

func (r *cachedPartReader) Close() error {
	r.closeRemote()
	return nil
}
