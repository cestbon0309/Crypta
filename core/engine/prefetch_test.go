package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cestbon0309/crypta/core/crypt"
	"github.com/cestbon0309/crypta/core/remote"
)

func TestInspectMP4Head(t *testing.T) {
	ftyp := box("ftyp", []byte("isom\x00\x00\x02\x00"))
	// Head moov (fast-start)
	moovHdr := make([]byte, 8)
	binary.BigEndian.PutUint32(moovHdr[0:4], 8<<20)
	copy(moovHdr[4:8], "moov")
	headBlk := append(append([]byte{}, ftyp...), moovHdr...)
	got := inspectMP4Head(headBlk, 1<<30)
	if got.kind != "head" || got.moovEnd != int64(len(ftyp))+8<<20 {
		t.Fatalf("head layout = %+v, want head ending at %d", got, int64(len(ftyp))+8<<20)
	}

	// Tail moov with 64-bit mdat
	mdatSize := int64(2 << 30)
	mdatHdr := binary.BigEndian.AppendUint64([]byte("\x00\x00\x00\x01mdat"), uint64(mdatSize))
	tailBlk := append(append([]byte{}, ftyp...), mdatHdr...)
	total := int64(len(ftyp)) + mdatSize + 7<<20
	got = inspectMP4Head(tailBlk, total)
	if got.kind != "tail" || got.moovOff != int64(len(ftyp))+mdatSize {
		t.Fatalf("tail layout = %+v, want tail at %d", got, int64(len(ftyp))+mdatSize)
	}
}

func TestPlanStartupTail(t *testing.T) {
	// Tiny MP4 (<=1 MiB): single full-file head stream, no separate tail.
	tiny := planStartupTail(1 << 20)
	if tiny.nearStart != -1 || tiny.midStart != -1 || tiny.farStart != -1 || tiny.tailStart != -1 {
		t.Fatalf("tiny plan = %+v", tiny)
	}

	// Small MP4 (1..4 MiB): split into two halves covering full file in 1 RTT.
	smallSize := int64(3<<20 + 500<<10)
	small := planStartupTail(smallSize)
	if small.midStart != -1 || small.farStart != -1 || small.nearStart <= 0 || small.nearStart%crypt.BlockData != 0 || small.tailStart != small.nearStart {
		t.Fatalf("small plan = %+v", small)
	}

	// 4..10 MiB MP4: head + mid + dedicated ~512 KiB EOF tail so tail-moov lands immediately.
	midSmallSize := int64(9<<20 + 900<<10)
	midSmall := planStartupTail(midSmallSize)
	if midSmall.farStart != -1 || midSmall.midStart <= 0 || midSmall.nearStart <= midSmall.midStart || midSmall.tailStart != midSmall.nearStart && midSmall.tailStart != midSmall.midStart {
		t.Fatalf("4..10 MiB plan = %+v", midSmall)
	}
	if midSmall.tailStart != midSmall.midStart || midSmallSize-midSmall.nearStart < 512<<10 || midSmallSize-midSmall.nearStart >= 512<<10+crypt.BlockData {
		t.Fatalf("4..10 MiB tail window = %d (plan=%+v)", midSmallSize-midSmall.nearStart, midSmall)
	}

	// Medium MP4 (10..256 MiB): 1 MiB tail window, no mid/far tail.
	med := planStartupTail(210 << 20)
	if med.midStart != -1 || med.farStart != -1 || med.nearStart != (210<<20)-(1<<20) || med.tailStart != med.nearStart {
		t.Fatalf("medium plan = %+v", med)
	}

	// Large MP4 (256..768 MiB): block-aligned 2.5 MiB near-tail + 6 MiB far-tail.
	size := int64(500<<20 + 12345)
	lg := planStartupTail(size)
	if lg.nearStart%crypt.BlockData != 0 || lg.midStart != -1 {
		t.Fatalf("large plan = %+v", lg)
	}
	if size-lg.nearStart < 2<<20+512<<10 || size-lg.nearStart >= 2<<20+512<<10+crypt.BlockData {
		t.Fatalf("large near window = %d, want [2.5 MiB, 2.5 MiB + 64 KiB)", size-lg.nearStart)
	}
	if lg.nearStart-lg.farStart != 6<<20 || lg.tailStart != lg.farStart {
		t.Fatalf("large far plan = %+v, want 6 MiB far window before nearStart", lg)
	}
	// Verify typical 2.37 MiB 1080p tail moov fits strictly inside near-tail.
	moovOff := size - 2_370_000
	if moovOff < lg.nearStart {
		t.Fatalf("2.37 MB moovOff=%d should be >= nearStart=%d", moovOff, lg.nearStart)
	}

	// XL MP4 (>768 MiB): 2.5 MiB near + 4 MiB mid + 4 MiB far = 10.5 MiB in 3 chunks.
	xlSize := int64(1500<<20 + 54321)
	xl := planStartupTail(xlSize)
	if xl.nearStart%crypt.BlockData != 0 || xl.midStart%crypt.BlockData != 0 || xl.farStart%crypt.BlockData != 0 {
		t.Fatalf("xl starts not block-aligned: %+v", xl)
	}
	if xl.nearStart-xl.midStart != 4<<20 || xl.midStart-xl.farStart != 4<<20 || xl.tailStart != xl.farStart {
		t.Fatalf("xl plan = %+v, want 4 MiB mid + 4 MiB far", xl)
	}
	// Verify a 9.5 MiB tail moov fits strictly inside xl.tailStart (1 RTT).
	if xlSize-(9<<20+512<<10) < xl.tailStart {
		t.Fatalf("9.5 MiB moov should fit inside xl tailStart=%d", xl.tailStart)
	}
}

type slowCountingRemote struct {
	remote.Remote
	openDelay time.Duration
	listDelay time.Duration
	opens     atomic.Int64
	lists     atomic.Int64
}

func (s *slowCountingRemote) Open(ctx context.Context, id string, offset, length int64) (io.ReadCloser, error) {
	s.opens.Add(1)
	if s.openDelay > 0 {
		select {
		case <-time.After(s.openDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Remote.Open(ctx, id, offset, length)
}

func (s *slowCountingRemote) List(ctx context.Context, parentID string) ([]remote.Entry, error) {
	s.lists.Add(1)
	if s.listDelay > 0 {
		select {
		case <-time.After(s.listDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return s.Remote.List(ctx, parentID)
}

func TestRangeFlightDeduplicatesConcurrentReaders(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "store")
	files := filepath.Join(dir, "files")
	os.MkdirAll(files, 0o755)

	payload := randBytes(256 << 10) // 4 blocks
	os.WriteFile(filepath.Join(files, "dedup.mp4"), payload, 0o644)

	fs, err := New(&Config{Backend: "local", LocalRoot: store, Crypt: crypt.Options{Password: "pw"}})
	if err != nil {
		t.Fatal(err)
	}
	sr := &slowCountingRemote{Remote: fs.R, openDelay: 40 * time.Millisecond}
	fs.R = sr

	m, err := NewManager(filepath.Join(dir, "state"), files)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.SetFS(fs)
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	tr, err := m.Add(Transfer{Kind: KindUpload, Local: "dedup.mp4", Remote: ""})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, tr.ID, StateDone)

	it, err := fs.Stat(ctx, "dedup.mp4")
	if err != nil {
		t.Fatal(err)
	}
	// Warm nonce first so we specifically test data-range deduplication.
	rc0, err := fs.Open(ctx, it, 0, 16)
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(rc0)
	rc0.Close()
	fs.blocks.clear()

	sr.opens.Store(0)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			if idx == 1 {
				time.Sleep(15 * time.Millisecond) // join while reader 0's flight is active
			}
			rc, err := fs.Open(ctx, it, 64<<10, 192<<10)
			if err != nil {
				errs <- err
				return
			}
			got, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				errs <- err
				return
			}
			if !bytes.Equal(got, payload[64<<10:]) {
				errs <- io.ErrUnexpectedEOF
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	if n := sr.opens.Load(); n != 1 {
		t.Fatalf("concurrent readers triggered %d remote opens, want 1", n)
	}
}

func TestPrefetchStartupWarmsTailMoovAndStaleStatPreservesCache(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "store")
	files := filepath.Join(dir, "files")
	os.MkdirAll(files, 0o755)

	// Build a 1 MiB tail-moov MP4.
	ftyp := box("ftyp", []byte("isom\x00\x00\x02\x00"))
	moov := box("moov", box("mvhd", make([]byte, 100)))
	mdatBody := make([]byte, (1<<20)-len(ftyp)-8-len(moov))
	mdat := box("mdat", mdatBody)
	mp4Data := append(append(ftyp, mdat...), moov...)
	os.WriteFile(filepath.Join(files, "tail.mp4"), mp4Data, 0o644)

	fs, err := New(&Config{Backend: "local", LocalRoot: store, Crypt: crypt.Options{Password: "pw"}})
	if err != nil {
		t.Fatal(err)
	}
	sr := &slowCountingRemote{Remote: fs.R, listDelay: 60 * time.Millisecond}
	fs.R = sr

	m, err := NewManager(filepath.Join(dir, "state"), files)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.SetFS(fs)
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	tr, err := m.Add(Transfer{Kind: KindUpload, Local: "tail.mp4", Remote: ""})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, tr.ID, StateDone)

	it, err := fs.Stat(ctx, "tail.mp4")
	if err != nil {
		t.Fatal(err)
	}

	// Trigger startup prefetch (shortProbe=true simulating AVPlayer's bytes=0-1)
	// and read 2 bytes from offset 0.
	fs.PrefetchStartup(ctx, it, true)
	rcHead, err := fs.Open(ctx, it, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	gotHead, err := io.ReadAll(rcHead)
	rcHead.Close()
	if err != nil || !bytes.Equal(gotHead, mp4Data[:2]) {
		t.Fatalf("head 2-byte probe mismatch: err=%v len=%d", err, len(gotHead))
	}

	// Wait briefly for tail prefetch to land in cache, then read tail moov.
	time.Sleep(80 * time.Millisecond)
	sr.opens.Store(0)
	moovOff := int64(len(ftyp) + len(mdat))
	rcTail, err := fs.Open(ctx, it, moovOff, int64(len(moov)))
	if err != nil {
		t.Fatal(err)
	}
	gotMoov, err := io.ReadAll(rcTail)
	rcTail.Close()
	if err != nil || !bytes.Equal(gotMoov, moov) {
		t.Fatalf("tail moov mismatch: err=%v len=%d", err, len(gotMoov))
	}
	if n := sr.opens.Load(); n != 0 {
		t.Fatalf("prefetched tail moov triggered %d remote opens, want 0", n)
	}

	// Expire listTTL (>30s) and verify Stat returns immediately via stale-while-revalidate
	// and background refresh does NOT wipe blockCache.
	fs.mu.Lock()
	fs.dirs[""].at = time.Now().Add(-2 * time.Minute)
	fs.mu.Unlock()

	t0 := time.Now()
	if _, err := fs.Stat(ctx, "tail.mp4"); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(t0); d >= 40*time.Millisecond {
		t.Fatalf("stale Stat blocked for %v, want immediate return", d)
	}
	// Let background refresh complete, then confirm blockCache was NOT cleared.
	time.Sleep(120 * time.Millisecond)
	sr.opens.Store(0)
	rcAgain, err := fs.Open(ctx, it, moovOff, int64(len(moov)))
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(rcAgain)
	rcAgain.Close()
	if n := sr.opens.Load(); n != 0 {
		t.Fatalf("background list wiped blockCache (%d remote opens)", n)
	}
}

func TestSmallFMP4FullPrefetchDedupesNonceAndWarmsWholeFile(t *testing.T) {
	dir := t.TempDir()
	store := filepath.Join(dir, "store")
	files := filepath.Join(dir, "files")
	os.MkdirAll(files, 0o755)

	// Build a 3 MiB fMP4-like file (ftyp + tiny 1 KiB head moov + mdat).
	ftyp := box("ftyp", []byte("isom\x00\x00\x02\x00"))
	moov := box("moov", box("mvhd", make([]byte, 1024)))
	mdatBody := randBytes((3 << 20) - len(ftyp) - len(moov) - 8)
	mdat := box("mdat", mdatBody)
	mp4Data := append(append(ftyp, moov...), mdat...)
	os.WriteFile(filepath.Join(files, "fmp4.mp4"), mp4Data, 0o644)

	fs, err := New(&Config{Backend: "local", LocalRoot: store, Crypt: crypt.Options{Password: "pw"}})
	if err != nil {
		t.Fatal(err)
	}
	sr := &slowCountingRemote{Remote: fs.R, openDelay: 25 * time.Millisecond}
	fs.R = sr

	m, err := NewManager(filepath.Join(dir, "state"), files)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.SetFS(fs)
	go func() {
		defer close(done)
		m.Run(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()

	tr, err := m.Add(Transfer{Kind: KindUpload, Local: "fmp4.mp4", Remote: ""})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, tr.ID, StateDone)

	it, err := fs.Stat(ctx, "fmp4.mp4")
	if err != nil {
		t.Fatal(err)
	}

	sr.opens.Store(0)
	fs.PrefetchStartup(ctx, it, true)
	rc0, err := fs.Open(ctx, it, 0, 2)
	if err != nil {
		t.Fatal(err)
	}
	io.ReadAll(rc0)
	rc0.Close()

	// Wait for both halves to finish populating blockCache.
	time.Sleep(150 * time.Millisecond)

	// Strictly 2 opens (head half + tail half): blk=0 shares its nonceFlight so
	// no redundant 3rd bytes=0-31 open is sent.
	if n := sr.opens.Load(); n != 2 {
		t.Fatalf("small fMP4 prefetch triggered %d remote opens, want 2 (no duplicate nonce open)", n)
	}

	// Reading middle and end of the 3 MiB fMP4 must hit RAM with 0 extra opens.
	sr.opens.Store(0)
	for _, off := range []int64{1<<20 + 500<<10, 2<<20 + 900<<10} {
		rc, err := fs.Open(ctx, it, off, 64<<10)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || !bytes.Equal(got, mp4Data[off:off+64<<10]) {
			t.Fatalf("read at %d mismatch: err=%v len=%d", off, err, len(got))
		}
	}
	if n := sr.opens.Load(); n != 0 {
		t.Fatalf("reads across 3 MiB fMP4 triggered %d extra opens, want 0", n)
	}
}
