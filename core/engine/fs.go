package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strconv"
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

type listFlight struct {
	done  chan struct{}
	items map[string]*Item
	dc    *dirCache
	err   error
}

type nonceFlight struct {
	done  chan struct{}
	nonce crypt.Nonce
	err   error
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

	listFlights    map[string]*listFlight
	nonceFlights   map[string]*nonceFlight
	startupFlights map[string]time.Time
	lingerMu       sync.Mutex
	lingerQ        []chan struct{}
}

const (
	listTTL      = 90 * time.Second
	listStaleMax = 10 * time.Minute
)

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
		R:              r,
		C:              c,
		ChunkSize:      chunk,
		base:           strings.Trim(cfg.Path, "/"),
		dirs:           map[string]*dirCache{},
		nonces:         map[string]crypt.Nonce{},
		blocks:         newBlockCache(maxBlockCacheBytes),
		listFlights:    map[string]*listFlight{},
		nonceFlights:   map[string]*nonceFlight{},
		startupFlights: map[string]time.Time{},
	}, nil
}

func partFileKey(it *Item) string {
	return it.id + "@" + it.ModTime.UTC().Format(time.RFC3339Nano) + "@" + strconv.FormatInt(it.encSize, 10)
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
	if items != nil && !fresh && time.Since(at) < listTTL {
		f.mu.Unlock()
		return items, dc, nil
	}
	// Deduplicate concurrent remote directory listings for the same path.
	if lf := f.listFlights[p]; lf != nil && !fresh {
		f.mu.Unlock()
		select {
		case <-lf.done:
			return lf.items, lf.dc, lf.err
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		}
	}
	lf := &listFlight{done: make(chan struct{})}
	f.listFlights[p] = lf
	f.mu.Unlock()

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
		f.mu.Lock()
		if f.listFlights[p] == lf {
			delete(f.listFlights, p)
		}
		f.mu.Unlock()
		lf.err = err
		close(lf.done)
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
	// Drop cached child folders whose id changed; file nonces and blockCache
	// are keyed by immutable (id, ModTime, encSize) so they remain valid.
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
	if f.listFlights[p] == lf {
		delete(f.listFlights, p)
	}
	f.mu.Unlock()
	lf.items, lf.dc = items, dc
	close(lf.done)
	RecordTrace(ctx, "fs.list", "dir", TraceDirID(p), "fresh", fresh, "ttl_expired", ttlExpired, "entries", len(entries), "ms", listMs, "cleared_cache", false)
	return items, dc, nil
}

func (f *FS) invalidate(p string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// file nonces and blockCache are keyed by immutable (id, ModTime, encSize)
	// so directory mutations must not wipe warm video caches.
	if dc := f.dirs[p]; dc != nil {
		dc.items = nil
	}
}

// ClearPlaybackCache drops cached decrypted blocks, crypt header nonces, and
// startup prefetch cooldowns so automated benchmarks can measure repeatable
// cold starts. When closeConns is true it also closes idle remote HTTP sockets.
func (f *FS) ClearPlaybackCache(closeConns bool) {
	if f == nil {
		return
	}
	f.mu.Lock()
	clear(f.nonces)
	clear(f.startupFlights)
	f.mu.Unlock()
	f.blocks.clear()
	if closeConns {
		if ic, ok := f.R.(interface{ CloseIdleConnections() }); ok {
			ic.CloseIdleConnections()
		}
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
	// Stale-while-revalidate: if the parent directory is already cached and
	// reasonably fresh (< listStaleMax), return the known item immediately so
	// video playback never blocks 500ms on a directory refresh, and refresh
	// silently in the background when past listTTL.
	f.mu.Lock()
	dc := f.dirs[parent]
	var cached *Item
	var stale bool
	if dc != nil && dc.items != nil && time.Since(dc.at) < listStaleMax {
		cached = dc.items[name]
		stale = time.Since(dc.at) >= listTTL
	}
	f.mu.Unlock()
	if cached != nil {
		if stale {
			go func(dir string) {
				rctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_, _, _ = f.list(rctx, dir, false, false)
			}(parent)
		}
		return cached, nil
	}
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
		fileKey: partFileKey(it),
		fileID:  fileID,
		partIdx: partIdx,
		curBlk:  offset / crypt.BlockData,
		lastBlk: (offset + length - 1) / crypt.BlockData,
		blkOff:  offset % crypt.BlockData,
		left:    length,
		cache:   !remote.IsBulk(ctx),
		metrics: streamMetricsFrom(ctx),
	}
	if r.cache && partIdx == 0 {
		f.blocks.setHead(r.fileKey)
	}
	// If caching is disabled (bulk downloads), or the starting block is neither
	// cached nor already being fetched by an in-flight worker, open the remote
	// eagerly so errors (e.g. bad header / 404) are returned from Open before
	// HTTP headers go out.
	if !r.cache || (f.blocks.get(blockKey{r.fileKey, r.curBlk}) == nil && !f.blocks.hasFlight(r.fileKey, r.curBlk)) {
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
// waits on any in-flight worker already fetching the block, and lazily opens a
// dedicated HTTP/1.1 remote range only on a true miss. Bulk downloads bypass
// the cache so they do not evict hot streaming blocks.
// minSmallReadAheadBlocks sets the minimum remote fetch window (2 MiB) when a
// cached streaming request misses on a tiny range (e.g. AVPlayer's 64 KiB
// seek probes). Remaining blocks drain asynchronously into blockCache so the
// next player ranges hit RAM at 0ms and the HTTP/1.1 socket returns cleanly
// to the idle keep-alive pool.
const minSmallReadAheadBlocks = 32

// When a player drops a streaming range it usually asks for the bytes right
// after it moments later. Instead of closing the remote stream (a new one
// costs about a second), up to maxLingers streams keep reading into the block
// cache, at most lingerAheadBlocks (8 MiB) past the last block a reader asked
// for, and close after lingerIdle without a reader. Until a reader comes back
// to the stream it reads only lingerProbeBlocks (2 MiB): after a seek nobody
// does, and the old position must not take bandwidth from the new one.
const (
	lingerProbeBlocks = 32
	lingerAheadBlocks = 128
	lingerIdle        = 20 * time.Second
	lingerStall       = 15 * time.Second
	maxLingers        = 4
)

type cachedPartReader struct {
	f             *FS
	ctx           context.Context
	it            *Item
	fileKey       string
	fileID        string
	partIdx       int
	curBlk        int64
	lastBlk       int64
	remoteLastBlk int64
	blkOff        int64
	left          int64
	cache         bool
	metrics       *StreamMetrics

	curBuf     []byte
	body       io.ReadCloser
	dec        io.Reader
	flight     *rangeFlight
	detCancel  context.CancelFunc
	stopCancel func() bool
}

func (r *cachedPartReader) Read(p []byte) (int, error) {
	if r.left <= 0 {
		return 0, io.EOF
	}
	for len(r.curBuf) == 0 {
		if r.curBlk > r.lastBlk {
			return 0, io.EOF
		}
		if r.body != nil && r.curBlk > r.remoteLastBlk {
			r.closeRemote()
		}
		if r.body != nil && r.cache {
			// Only close a live remote stream to switch to RAM when a
			// substantial contiguous cached run (>= 1 MiB) or the rest of the
			// request is already cached. Closing a live Drive connection over
			// a 1-2 block cached island forces a brand-new ~800ms RTT two
			// blocks later and stalls playback.
			rem := r.lastBlk - r.curBlk + 1
			need := min(rem, int64(16))
			if r.f.blocks.cachedRunLen(r.fileKey, r.curBlk, need) >= need {
				if data := r.f.blocks.get(blockKey{r.fileKey, r.curBlk}); data != nil {
					r.closeRemote()
					if r.metrics != nil {
						r.metrics.CacheHits.Add(1)
					}
					r.setBlock(data)
					continue
				}
			}
		}
		if r.body == nil {
			if r.cache {
				r.f.blocks.noteDemand(r.fileKey, r.curBlk)
				if data := r.f.blocks.waitBlock(r.ctx, r.fileKey, r.curBlk); data != nil {
					if r.metrics != nil {
						r.metrics.CacheHits.Add(1)
					}
					r.setBlock(data)
					continue
				}
				if r.ctx.Err() != nil {
					return 0, r.ctx.Err()
				}
			}
			if err := r.openRemote(); err != nil {
				return 0, err
			}
		}
		blk := r.curBlk
		want := plainBlockLen(r.it.Size, blk)
		buf := make([]byte, want)
		if _, err := io.ReadFull(r.dec, buf); err != nil {
			r.closeRemote()
			return 0, err
		}
		if r.metrics != nil {
			r.metrics.CacheMisses.Add(1)
		}
		if r.cache {
			r.f.blocks.put(blockKey{r.fileKey, blk}, buf)
			if r.flight != nil {
				r.flight.advance(blk + 1)
			}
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
		r.finishOnComplete()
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

// beginNonceFlight registers an in-flight nonce fetch owned by a blk=0 stream
// so concurrent tail/seek opens for the same fileKey wait for its first 32
// bytes instead of firing a redundant bytes=0-31 request.
func (f *FS) beginNonceFlight(fileKey string) *nonceFlight {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.nonces[fileKey]; ok {
		return nil
	}
	if f.nonceFlights[fileKey] != nil {
		return nil
	}
	nf := &nonceFlight{done: make(chan struct{})}
	f.nonceFlights[fileKey] = nf
	return nf
}

func (f *FS) finishNonceFlight(fileKey string, nf *nonceFlight, n crypt.Nonce, err error) {
	if nf == nil {
		return
	}
	f.mu.Lock()
	if err == nil {
		f.nonces[fileKey] = n
	}
	if f.nonceFlights[fileKey] == nf {
		delete(f.nonceFlights, fileKey)
	}
	f.mu.Unlock()
	nf.nonce, nf.err = n, err
	close(nf.done)
}

// getNonce fetches and caches the 32-byte crypt header nonce for it,
// deduplicating concurrent requests for the same part (including blk=0 streams).
func (f *FS) getNonce(ctx context.Context, it *Item, fileKey string) (crypt.Nonce, bool, int64, error) {
	t0 := time.Now()
	for {
		f.mu.Lock()
		if n, ok := f.nonces[fileKey]; ok {
			f.mu.Unlock()
			return n, true, time.Since(t0).Milliseconds(), nil
		}
		if nf := f.nonceFlights[fileKey]; nf != nil {
			f.mu.Unlock()
			select {
			case <-nf.done:
				if nf.err == nil {
					return nf.nonce, false, time.Since(t0).Milliseconds(), nil
				}
				// If the other owner was canceled while our ctx is still alive,
				// fall through and try fetching the header directly.
				if ctx.Err() != nil {
					return crypt.Nonce{}, false, time.Since(t0).Milliseconds(), ctx.Err()
				}
				continue
			case <-ctx.Done():
				return crypt.Nonce{}, false, time.Since(t0).Milliseconds(), ctx.Err()
			}
		}
		nf := &nonceFlight{done: make(chan struct{})}
		f.nonceFlights[fileKey] = nf
		f.mu.Unlock()

		rc, err := f.R.Open(ctx, it.id, 0, crypt.HeaderSize)
		var n crypt.Nonce
		if err == nil {
			n, err = readNonce(rc)
			rc.Close()
		}
		f.finishNonceFlight(fileKey, nf, n, err)
		return n, false, time.Since(t0).Milliseconds(), err
	}
}

func (r *cachedPartReader) openRemote() error {
	t0 := time.Now()
	blk := r.curBlk
	remoteLast := r.lastBlk
	expanded := false
	if r.cache && r.it.Size > 0 {
		partMaxBlk := (r.it.Size - 1) / crypt.BlockData
		if remoteLast-blk+1 < minSmallReadAheadBlocks && remoteLast < partMaxBlk {
			target := min(partMaxBlk, blk+minSmallReadAheadBlocks-1)
			// Stop speculative extension right before any block already in RAM.
			for b := remoteLast + 1; b <= target; b++ {
				if r.f.blocks.has(blockKey{r.fileKey, b}) {
					target = b - 1
					break
				}
			}
			if target > remoteLast {
				remoteLast = target
				expanded = true
			}
		}
		// Cap our remote range right before any already in-flight large range
		// (>= 1 MiB) so we never download overlapping multi-MB streams while
		// refusing to fragment around tiny 1-2 block player probes.
		if nextStart, ok := r.f.blocks.nextFlightStart(r.fileKey, blk, 16); ok && nextStart-1 < remoteLast {
			remoteLast = nextStart - 1
			expanded = remoteLast > r.lastBlk
		}
	}
	encEnd := crypt.BlockOffset(remoteLast + 1)
	if encEnd > r.it.encSize {
		encEnd = r.it.encSize
	}
	r.f.mu.Lock()
	nonce, have := r.f.nonces[r.fileKey]
	r.f.mu.Unlock()

	// Route cached streaming/prefetch opens through the HTTP/1.1 pool so
	// concurrent ranges never experience HTTP/2 head-of-line blocking.
	// Cached opens use a detached context linked to r.ctx via AfterFunc so
	// the stream can be handed to a background drainer (finishOnComplete,
	// Linger) without being killed by api.file's defer pcancel(). Small-range
	// read-ahead also gets a timeout.
	openCtx := r.ctx
	var detCancel context.CancelFunc
	var stopCancel func() bool
	if r.cache {
		base := WithTraceSID(context.Background(), TraceSID(r.ctx))
		if expanded {
			openCtx, detCancel = context.WithTimeout(base, 10*time.Second)
		} else {
			openCtx, detCancel = context.WithCancel(base)
		}
		stopCancel = context.AfterFunc(r.ctx, detCancel)
	}
	var dataNT *remote.NetTiming
	if r.cache {
		openCtx = remote.WithParallelHTTP(openCtx)
	}
	dataCtx := openCtx
	if r.cache {
		dataCtx, dataNT = remote.WithNetTiming(openCtx)
	}

	var rf *rangeFlight
	if r.cache {
		rf = r.f.blocks.beginFlight(r.fileKey, blk, remoteLast)
	}
	cleanupFlight := func() {
		if rf != nil {
			r.f.blocks.endFlight(rf)
			rf = nil
		}
		if stopCancel != nil {
			stopCancel()
			stopCancel = nil
		}
		if detCancel != nil {
			detCancel()
			detCancel = nil
		}
	}

	var body io.ReadCloser
	var startOff int64
	var hdrMs, dataMs int64
	if !have {
		if blk == 0 {
			startOff = 0
			nf := r.f.beginNonceFlight(r.fileKey)
			rc, err := r.f.R.Open(dataCtx, r.it.id, 0, encEnd)
			if err != nil {
				r.f.finishNonceFlight(r.fileKey, nf, crypt.Nonce{}, err)
				cleanupFlight()
				if r.cache {
					kv := appendNetTimingKV([]any{"file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", remoteLast, "enc_bytes", encEnd, "nonce_hit", false, "open_ms", time.Since(t0).Milliseconds(), "err", redactItemError(r.it, r.fileID, err)}, dataNT)
					RecordTrace(r.ctx, "fs.remote_open", kv...)
				}
				return err
			}
			n, err := readNonce(rc)
			r.f.finishNonceFlight(r.fileKey, nf, n, err)
			if err != nil {
				rc.Close()
				cleanupFlight()
				if r.cache {
					kv := appendNetTimingKV([]any{"file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", remoteLast, "enc_bytes", encEnd, "nonce_hit", false, "open_ms", time.Since(t0).Milliseconds(), "err", redactItemError(r.it, r.fileID, err)}, dataNT)
					RecordTrace(r.ctx, "fs.remote_open", kv...)
				}
				return err
			}
			nonce, body = n, rc
		} else {
			// Fetch the 32-byte crypt header (deduplicated) and target block
			// range concurrently so cold seeks take 1 RTT instead of 2.
			type hdrRes struct {
				nonce crypt.Nonce
				ms    int64
				err   error
			}
			hch := make(chan hdrRes, 1)
			go func() {
				n, _, ms, err := r.f.getNonce(openCtx, r.it, r.fileKey)
				hch <- hdrRes{nonce: n, ms: ms, err: err}
			}()
			startOff = crypt.BlockOffset(blk)
			dt0 := time.Now()
			rc, derr := r.f.R.Open(dataCtx, r.it.id, startOff, encEnd-startOff)
			dataMs = time.Since(dt0).Milliseconds()
			hres := <-hch
			hdrMs = hres.ms
			if hres.err != nil {
				if rc != nil {
					rc.Close()
				}
				cleanupFlight()
				if r.cache {
					kv := appendNetTimingKV([]any{"file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", remoteLast, "enc_bytes", encEnd - startOff, "nonce_hit", false, "hdr_ms", hdrMs, "data_ms", dataMs, "open_ms", time.Since(t0).Milliseconds(), "err", redactItemError(r.it, r.fileID, hres.err)}, dataNT)
					RecordTrace(r.ctx, "fs.remote_open", kv...)
				}
				return hres.err
			}
			if derr != nil {
				cleanupFlight()
				if r.cache {
					kv := appendNetTimingKV([]any{"file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", remoteLast, "enc_bytes", encEnd - startOff, "nonce_hit", false, "hdr_ms", hdrMs, "data_ms", dataMs, "open_ms", time.Since(t0).Milliseconds(), "err", redactItemError(r.it, r.fileID, derr)}, dataNT)
					RecordTrace(r.ctx, "fs.remote_open", kv...)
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
		if body, err = r.f.R.Open(dataCtx, r.it.id, startOff, encEnd-startOff); err != nil {
			cleanupFlight()
			if r.cache {
				kv := appendNetTimingKV([]any{"file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", remoteLast, "enc_bytes", encEnd - startOff, "nonce_hit", true, "open_ms", time.Since(t0).Milliseconds(), "err", redactItemError(r.it, r.fileID, err)}, dataNT)
				RecordTrace(r.ctx, "fs.remote_open", kv...)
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
			kv := appendNetTimingKV([]any{"file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", remoteLast, "enc_bytes", encEnd - startOff, "nonce_hit", false, "hdr_ms", hdrMs, "data_ms", dataMs, "open_ms", openMs}, dataNT)
			RecordTrace(r.ctx, "fs.remote_open", kv...)
		} else {
			kv := appendNetTimingKV([]any{"file", r.fileID, "part", r.partIdx, "blk", blk, "last_blk", remoteLast, "enc_bytes", encEnd - startOff, "nonce_hit", have, "open_ms", openMs}, dataNT)
			RecordTrace(r.ctx, "fs.remote_open", kv...)
		}
	}
	r.body = body
	r.dec = r.f.C.NewDecrypter(body, nonce, blk)
	r.remoteLastBlk = remoteLast
	r.flight = rf
	r.detCancel = detCancel
	r.stopCancel = stopCancel
	return nil
}

func readNonce(rc io.Reader) (crypt.Nonce, error) {
	var hdr [crypt.HeaderSize]byte
	if _, err := io.ReadFull(rc, hdr[:]); err != nil {
		return crypt.Nonce{}, crypt.ErrBadHeader
	}
	return crypt.ParseHeader(hdr[:])
}

// finishOnComplete either hands off the tail of an expanded small-range
// read-ahead to a background drainer (keeping the blocks warm and returning
// the HTTP/1.1 connection cleanly to the idle pool) or closes immediately.
func (r *cachedPartReader) finishOnComplete() {
	if r.body != nil && r.cache && r.detCancel != nil && r.curBlk <= r.remoteLastBlk && r.remoteLastBlk-r.curBlk+1 <= minSmallReadAheadBlocks {
		if r.stopCancel == nil || r.stopCancel() {
			body, dec, rf, cancel := r.body, r.dec, r.flight, r.detCancel
			startBlk, endBlk := r.curBlk, r.remoteLastBlk
			fileKey, fileSize, blocks := r.fileKey, r.it.Size, r.f.blocks
			r.body, r.dec, r.flight, r.detCancel, r.stopCancel = nil, nil, nil, nil, nil
			go func() {
				defer cancel()
				defer body.Close()
				defer blocks.endFlight(rf)
				for blk := startBlk; blk <= endBlk; blk++ {
					want := plainBlockLen(fileSize, blk)
					buf := make([]byte, want)
					if _, err := io.ReadFull(dec, buf); err != nil {
						return
					}
					if rf != nil {
						if !blocks.putIfGen(rf.gen, blockKey{fileKey, blk}, buf) {
							return
						}
						rf.advance(blk + 1)
					} else {
						blocks.put(blockKey{fileKey, blk}, buf)
					}
				}
			}()
			return
		}
	}
	r.closeRemote()
}

// Linger closes the reader like Close, except that a live remote stream keeps
// filling the block cache for the reader that follows (see lingerAheadBlocks).
// The caller must not use the reader concurrently.
func (r *cachedPartReader) Linger() {
	rf := r.flight
	if r.body == nil || !r.cache || rf == nil || r.detCancel == nil || r.curBlk > r.remoteLastBlk {
		r.closeRemote()
		return
	}
	if r.stopCancel != nil && !r.stopCancel() {
		r.closeRemote()
		return
	}
	// The newest stream is where the player is now: it replaces the oldest.
	evict := make(chan struct{})
	r.f.lingerMu.Lock()
	if len(r.f.lingerQ) >= maxLingers {
		close(r.f.lingerQ[0])
		r.f.lingerQ = r.f.lingerQ[1:]
	}
	r.f.lingerQ = append(r.f.lingerQ, evict)
	r.f.lingerMu.Unlock()
	body, dec, cancel := r.body, r.dec, r.detCancel
	startBlk, endBlk := r.curBlk, r.remoteLastBlk
	fileKey, fileSize, f := r.fileKey, r.it.Size, r.f
	traceCtx, fileID, partIdx := WithTraceSID(context.Background(), TraceSID(r.ctx)), r.fileID, r.partIdx
	r.body, r.dec, r.flight, r.detCancel, r.stopCancel = nil, nil, nil, nil, nil
	demandCh := make(chan struct{}, 1)
	rf.mu.Lock()
	rf.lingering = true
	rf.demand = startBlk - 1
	rf.demandCh = demandCh
	rf.mu.Unlock()
	go func() {
		t0 := time.Now()
		blk, reason := startBlk, "end"
		// A remote that stops sending must not hold a linger slot forever.
		stall := time.AfterFunc(lingerStall, cancel)
		defer func() {
			stall.Stop()
			cancel()
			body.Close()
			f.blocks.endFlight(rf)
			f.lingerMu.Lock()
			if i := slices.Index(f.lingerQ, evict); i >= 0 {
				f.lingerQ = slices.Delete(f.lingerQ, i, i+1)
			}
			f.lingerMu.Unlock()
			RecordTrace(traceCtx, "fs.linger_done", "file", fileID, "part", partIdx, "blk", startBlk, "blocks", blk-startBlk, "ms", time.Since(t0).Milliseconds(), "reason", reason)
		}()
		idle := time.NewTimer(lingerIdle)
		defer idle.Stop()
		for ; blk <= endBlk; blk++ {
			for {
				rf.mu.Lock()
				demand := rf.demand
				rf.mu.Unlock()
				ahead := int64(lingerProbeBlocks)
				if demand >= startBlk {
					ahead = lingerAheadBlocks
				}
				if blk-demand <= ahead {
					break
				}
				stall.Stop()
				select {
				case <-demandCh:
					idle.Reset(lingerIdle)
				case <-idle.C:
					reason = "idle"
					return
				case <-evict:
					reason = "evicted"
					return
				}
			}
			select {
			case <-evict:
				reason = "evicted"
				return
			default:
			}
			stall.Reset(lingerStall)
			buf := make([]byte, plainBlockLen(fileSize, blk))
			if _, err := io.ReadFull(dec, buf); err != nil {
				reason = "read_error"
				return
			}
			if !f.blocks.putIfGen(rf.gen, blockKey{fileKey, blk}, buf) {
				reason = "cache_cleared"
				return
			}
			rf.advance(blk + 1)
		}
	}()
}

func (r *cachedPartReader) closeRemote() {
	if r.stopCancel != nil {
		r.stopCancel()
		r.stopCancel = nil
	}
	if r.detCancel != nil {
		r.detCancel()
		r.detCancel = nil
	}
	if r.flight != nil {
		r.f.blocks.endFlight(r.flight)
		r.flight = nil
	}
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
