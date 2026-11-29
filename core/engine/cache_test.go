package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/cestbon0309/crypta/core/crypt"
	"github.com/cestbon0309/crypta/core/remote"
)

type countingRemote struct {
	remote.Remote
	opens atomic.Int64
}

func (c *countingRemote) Open(ctx context.Context, id string, offset, length int64) (io.ReadCloser, error) {
	c.opens.Add(1)
	return c.Remote.Open(ctx, id, offset, length)
}

func TestBlockCacheEliminatesDuplicateRemoteReads(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "store")
	files := filepath.Join(dir, "files")
	os.MkdirAll(files, 0o755)

	// 256 KiB random file (4 crypt blocks of 64 KiB).
	payload := make([]byte, 256<<10)
	rand.Read(payload)
	os.WriteFile(filepath.Join(files, "sample.bin"), payload, 0o644)

	fs, err := New(&Config{Backend: "local", LocalRoot: store, Crypt: crypt.Options{Password: "pw"}})
	if err != nil {
		t.Fatal(err)
	}
	cr := &countingRemote{Remote: fs.R}
	fs.R = cr

	m, err := NewManager(filepath.Join(dir, "state"), files)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.SetFS(fs)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	tr, err := m.Add(Transfer{Kind: KindUpload, Local: "sample.bin", Remote: ""})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, tr.ID, StateDone)

	it, err := fs.Stat(ctx, "sample.bin")
	if err != nil {
		t.Fatal(err)
	}

	// 1. Cold seek directly to block 3 (parallel nonce + data fetch = 2 remote opens).
	cr.opens.Store(0)
	rc, err := fs.Open(ctx, it, 192<<10+100, 500)
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload[192<<10+100:192<<10+600]) {
		t.Fatal("cold seek data mismatch")
	}
	if n := cr.opens.Load(); n != 2 {
		t.Fatalf("cold seek opens = %d, want 2 (nonce + block)", n)
	}

	// 2. Re-reading anywhere inside block 3 must hit RAM cache with 0 remote opens.
	cr.opens.Store(0)
	rc, err = fs.Open(ctx, it, 192<<10, 64<<10)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload[192<<10:]) {
		t.Fatal("cached block data mismatch")
	}
	if n := cr.opens.Load(); n != 0 {
		t.Fatalf("cached block read triggered %d remote opens, want 0", n)
	}

	// 3. Read full file: blocks 0..2 fetched in 1 open, block 3 already cached (or read once);
	// then re-reading full file triggers 0 remote opens!
	rc, err = fs.Open(ctx, it, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("full read mismatch: err=%v len=%d", err, len(got))
	}

	cr.opens.Store(0)
	rc, err = fs.Open(ctx, it, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("cached full read mismatch: err=%v len=%d", err, len(got))
	}
	if n := cr.opens.Load(); n != 0 {
		t.Fatalf("cached full read triggered %d remote opens, want 0", n)
	}

	// 4. Bulk downloads bypass blockCache so they do not serve from or evict streaming blocks.
	cr.opens.Store(0)
	rc, err = fs.Open(remote.WithBulk(ctx), it, 0, -1)
	if err != nil {
		t.Fatal(err)
	}
	got, err = io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("bulk read mismatch: err=%v len=%d", err, len(got))
	}
	if n := cr.opens.Load(); n != 1 {
		t.Fatalf("bulk read triggered %d remote opens, want 1", n)
	}
}

func TestBlockCacheLRUEviction(t *testing.T) {
	c := newBlockCache(128)
	c.put(blockKey{"f", 0}, make([]byte, 64))
	c.put(blockKey{"f", 1}, make([]byte, 64))
	// Touch block 0 so block 1 becomes LRU.
	if c.get(blockKey{"f", 0}) == nil {
		t.Fatal("expected block 0 in cache")
	}
	c.put(blockKey{"f", 2}, make([]byte, 64))
	if c.get(blockKey{"f", 1}) != nil {
		t.Fatal("expected block 1 evicted")
	}
	if c.get(blockKey{"f", 0}) == nil || c.get(blockKey{"f", 2}) == nil {
		t.Fatal("expected blocks 0 and 2 retained")
	}
}

func TestSmallRangeReadAheadAvoidsSerialSeekOpens(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "store")
	files := filepath.Join(dir, "files")
	os.MkdirAll(files, 0o755)

	// 4 MiB file (64 blocks of 64 KiB).
	payload := make([]byte, 4<<20)
	rand.Read(payload)
	os.WriteFile(filepath.Join(files, "seek.mp4"), payload, 0o644)

	fs, err := New(&Config{Backend: "local", LocalRoot: store, Crypt: crypt.Options{Password: "pw"}})
	if err != nil {
		t.Fatal(err)
	}
	cr := &countingRemote{Remote: fs.R}
	fs.R = cr

	m, err := NewManager(filepath.Join(dir, "state"), files)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.SetFS(fs)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	tr, err := m.Add(Transfer{Kind: KindUpload, Local: "seek.mp4", Remote: ""})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, tr.ID, StateDone)

	it, err := fs.Stat(ctx, "seek.mp4")
	if err != nil {
		t.Fatal(err)
	}
	// Warm nonce first, then clear block cache to simulate a mid-playback seek.
	rc0, err := fs.Open(ctx, it, 0, 16)
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(rc0)
	rc0.Close()
	fs.blocks.clear()

	// Simulate AVPlayer issuing a 64 KiB seek probe at 1 MiB followed by
	// consecutive 64 KiB reads; expanded 2 MiB read-ahead should serve all of
	// them from a single remote open.
	cr.opens.Store(0)
	start := int64(1 << 20)
	for i := int64(0); i < 12; i++ {
		off := start + i*(64<<10)
		rc, err := fs.Open(ctx, it, off, 64<<10)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || !bytes.Equal(got, payload[off:off+64<<10]) {
			t.Fatalf("chunk %d mismatch: err=%v len=%d", i, err, len(got))
		}
	}
	if n := cr.opens.Load(); n != 1 {
		t.Fatalf("12 sequential 64 KiB seek probes triggered %d remote opens, want 1", n)
	}
}

func TestLiveStreamDoesNotCloseOverTinyCachedIsland(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "store")
	files := filepath.Join(dir, "files")
	os.MkdirAll(files, 0o755)

	// 3 MiB file (48 blocks of 64 KiB).
	payload := make([]byte, 3<<20)
	rand.Read(payload)
	os.WriteFile(filepath.Join(files, "island.mp4"), payload, 0o644)

	fs, err := New(&Config{Backend: "local", LocalRoot: store, Crypt: crypt.Options{Password: "pw"}})
	if err != nil {
		t.Fatal(err)
	}
	cr := &countingRemote{Remote: fs.R}
	fs.R = cr

	m, err := NewManager(filepath.Join(dir, "state"), files)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	m.SetFS(fs)
	done := make(chan struct{})
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	tr, err := m.Add(Transfer{Kind: KindUpload, Local: "island.mp4", Remote: ""})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, tr.ID, StateDone)

	it, err := fs.Stat(ctx, "island.mp4")
	if err != nil {
		t.Fatal(err)
	}
	// Warm nonce, clear cache, then plant a 2-block cached island at blocks 10..11.
	rc0, err := fs.Open(ctx, it, 0, 16)
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(rc0)
	rc0.Close()
	fs.blocks.clear()

	fk := partFileKey(it)
	fs.blocks.put(blockKey{fk, 10}, append([]byte(nil), payload[10*(64<<10):11*(64<<10)]...))
	fs.blocks.put(blockKey{fk, 11}, append([]byte(nil), payload[11*(64<<10):12*(64<<10)]...))

	cr.opens.Store(0)
	rc, err := fs.Open(ctx, it, 0, int64(len(payload)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("stream read mismatch: err=%v len=%d", err, len(got))
	}
	if n := cr.opens.Load(); n != 1 {
		t.Fatalf("live stream over 2-block cached island triggered %d remote opens, want 1", n)
	}
}
