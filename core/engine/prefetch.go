package engine

import (
	"context"
	"encoding/binary"
	"io"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/cestbon0309/crypta/core/crypt"
	"github.com/cestbon0309/crypta/core/remote"
)

// IsMP4Name reports whether name is an MP4/QuickTime-family container whose
// moov index sits either at the start or the end of the file.
func IsMP4Name(name string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".mp4", ".m4v", ".mov", ".3gp":
		return true
	default:
		return false
	}
}

type mp4Layout struct {
	kind    string // "head", "tail", or "unknown"
	moovOff int64  // start of moov box (for tail)
	moovEnd int64  // end of moov box (for head)
}

// inspectMP4Head parses top-level ISO BMFF box headers inside the first 64 KiB
// block to determine whether moov is at the head (fast-start) or after mdat.
func inspectMP4Head(blk0 []byte, fileSize int64) mp4Layout {
	var off int64
	for i := 0; i < 16 && off+8 <= int64(len(blk0)); i++ {
		n := int64(binary.BigEndian.Uint32(blk0[off:]))
		hdr := int64(8)
		typ := string(blk0[off+4 : off+8])
		switch n {
		case 0:
			n = fileSize - off
		case 1:
			if off+16 > int64(len(blk0)) {
				return mp4Layout{kind: "unknown"}
			}
			n = int64(binary.BigEndian.Uint64(blk0[off+8:]))
			hdr = 16
		}
		if i == 0 && typ != "ftyp" || n < hdr || n > fileSize-off {
			return mp4Layout{kind: "unknown"}
		}
		switch typ {
		case "moov":
			return mp4Layout{kind: "head", moovOff: off, moovEnd: off + n}
		case "mdat":
			if off+n < fileSize {
				return mp4Layout{kind: "tail", moovOff: off + n, moovEnd: fileSize}
			}
			return mp4Layout{kind: "unknown"}
		}
		off += n
	}
	return mp4Layout{kind: "unknown"}
}

type partSpan struct {
	part    *Item
	partIdx int
	fileKey string
	start   int64 // block index (inclusive)
	end     int64 // block index (inclusive)
}

// resolvePartSpans maps a logical file byte range [off, off+length) onto
// block-aligned spans inside the underlying crypt part(s).
func resolvePartSpans(it *Item, off, length int64) []partSpan {
	if off < 0 {
		off = 0
	}
	if off >= it.Size || length <= 0 {
		return nil
	}
	end := min(off+length, it.Size)
	parts := it.parts
	if len(parts) == 0 {
		parts = []*Item{it}
	}
	var out []partSpan
	var base int64
	for idx, p := range parts {
		pEnd := base + p.Size
		if pEnd > off && base < end {
			s := max(off, base) - base
			e := min(end, pEnd) - base
			startBlk := s / crypt.BlockData
			endBlk := (e - 1) / crypt.BlockData
			out = append(out, partSpan{
				part:    p,
				partIdx: idx,
				fileKey: partFileKey(p),
				start:   startBlk,
				end:     endBlk,
			})
		}
		base = pEnd
		if base >= end {
			break
		}
	}
	return out
}

const smallMP4FullPrefetchMax = 10 << 20

type startupTailPlan struct {
	nearStart int64 // [nearStart, size) fetched on tailCtx (-1 when full-file head covers EOF)
	midStart  int64 // if >= 0, [midStart, nearStart) fetched on cancellable midTailCtx
	farStart  int64 // if >= 0, [farStart, midOrNearStart) fetched on cancellable farTailCtx
	tailStart int64 // earliest byte covered by speculative tail streams (-1 if none)
}

// planStartupTail sizes the speculative tail-moov window(s) for an MP4 of the
// given size:
//   - <= 1 MiB: single full-file head stream.
//   - 1..4 MiB: two halves covering the full file in 1 RTT.
//   - 4..10 MiB: head + mid + dedicated 512 KiB EOF tail so tail-moov lands
//     immediately without waiting behind 4-5 MiB of middle mdat while still
//     warming the entire file in 1 RTT for fMP4s and instant seeks.
//   - 10..256 MiB: 1 MiB tail window.
//   - 256..768 MiB: 2.5 MiB near-tail + cancellable 6 MiB far-tail (8.5 MiB).
//   - > 768 MiB: 2.5 MiB near + 4 MiB mid + 4 MiB far (10.5 MiB in 3 parallel
//     chunks) so 8-10 MiB moov atoms finish in 1 RTT with less mdat ahead.
func planStartupTail(size int64) startupTailPlan {
	switch {
	case size <= 1<<20:
		return startupTailPlan{nearStart: -1, midStart: -1, farStart: -1, tailStart: -1}
	case size <= 4<<20:
		mid := ((size / 2) / crypt.BlockData) * crypt.BlockData
		if mid <= 0 {
			return startupTailPlan{nearStart: -1, midStart: -1, farStart: -1, tailStart: -1}
		}
		return startupTailPlan{nearStart: mid, midStart: -1, farStart: -1, tailStart: mid}
	case size <= smallMP4FullPrefetchMax:
		nearStart := ((size - 512<<10) / crypt.BlockData) * crypt.BlockData
		midStart := ((nearStart / 2) / crypt.BlockData) * crypt.BlockData
		if midStart <= 0 || midStart >= nearStart {
			return startupTailPlan{nearStart: nearStart, midStart: -1, farStart: -1, tailStart: nearStart}
		}
		return startupTailPlan{nearStart: nearStart, midStart: midStart, farStart: -1, tailStart: midStart}
	case size <= 256<<20:
		s := max(int64(0), size-1<<20)
		return startupTailPlan{nearStart: s, midStart: -1, farStart: -1, tailStart: s}
	case size <= 768<<20:
		nearStart := ((size - (2<<20 + 512<<10)) / crypt.BlockData) * crypt.BlockData
		farStart := max(int64(0), nearStart-6<<20)
		return startupTailPlan{nearStart: nearStart, midStart: -1, farStart: farStart, tailStart: farStart}
	default:
		nearStart := ((size - (2<<20 + 512<<10)) / crypt.BlockData) * crypt.BlockData
		midStart := max(int64(0), nearStart-4<<20)
		farStart := max(int64(0), midStart-4<<20)
		return startupTailPlan{nearStart: nearStart, midStart: midStart, farStart: farStart, tailStart: farStart}
	}
}

// PrefetchStartup warms an MP4 file's head and tail moov in parallel over
// dedicated HTTP/1.1 connections at t=0 so both fast-start and tail-moov MP4s
// complete in ~1 Drive RTT instead of 2-3 serial RTTs.
//
// When shortProbe is true (e.g. AVPlayer's initial "Range: bytes=0-1" probe),
// it also launches a continuous head stream from block 0 so the connection
// keeps streaming past block 0 without incurring a second RTT.
//
// Once block 0 arrives, it inspects the MP4 box headers and immediately
// cancels whichever speculative branch is not needed, keeping total concurrent
// connections lean (2-3 streams) to avoid saturating mobile bandwidth.
func (f *FS) PrefetchStartup(ctx context.Context, it *Item, shortProbe bool) {
	if f == nil || it == nil || it.IsDir || it.Size <= 512<<10 || !IsMP4Name(it.Name) {
		return
	}
	part0 := it
	if len(it.parts) > 0 {
		part0 = it.parts[0]
	}
	part0Key := partFileKey(part0)
	// Already warm in cache: no need for speculative startup prefetch.
	if f.blocks.get(blockKey{part0Key, 0}) != nil {
		return
	}

	// Short cooldown per file so rapid repeat probes (e.g. AVPlayer's 0-1 then 0-65535)
	// don't spawn duplicate waves.
	// A playback session (sid) gets one startup wave: the player re-requests
	// offset 0 mid-playback, and by then block 0 may have left the cache.
	sidKey := ""
	if sid := TraceSID(ctx); sid != "" {
		sidKey = "sid:" + sid + ":" + part0Key
	}
	f.mu.Lock()
	if at, ok := f.startupFlights[part0Key]; ok && time.Since(at) < 4*time.Second {
		f.mu.Unlock()
		return
	}
	if _, ok := f.startupFlights[sidKey]; ok && sidKey != "" {
		f.mu.Unlock()
		return
	}
	if len(f.startupFlights) > 256 {
		clear(f.startupFlights)
	}
	f.startupFlights[part0Key] = time.Now()
	if sidKey != "" {
		f.startupFlights[sidKey] = time.Now()
	}
	f.mu.Unlock()

	fileID := TraceFileID(it.Path)
	// Independent timeout context so the player closing its initial probe
	// does NOT cancel in-flight moov / keyframe prefetch before the next range.
	baseCtx, baseCancel := context.WithTimeout(WithTraceSID(context.Background(), TraceSID(ctx)), 15*time.Second)
	headCtx, headCancel := context.WithCancel(baseCtx)
	tailCtx, tailCancel := context.WithCancel(baseCtx)
	midTailCtx, midTailCancel := context.WithCancel(tailCtx)
	farTailCtx, farTailCancel := context.WithCancel(midTailCtx)

	var wg sync.WaitGroup
	// Optional dynamic cap on the continuous head stream (in blocks) so if a
	// tail-moov MP4 is detected, the head stream stops cleanly after ~1 MiB of
	// initial keyframes instead of competing with the tail moov fetch.
	var headCapMu sync.Mutex
	headCapBlk := int64(-1)
	setHeadCap := func(maxBlk int64) {
		headCapMu.Lock()
		headCapBlk = maxBlk
		headCapMu.Unlock()
	}
	getHeadCap := func() int64 {
		headCapMu.Lock()
		defer headCapMu.Unlock()
		return headCapBlk
	}

	launchRange := func(wctx context.Context, off, length int64, checkHeadCap bool) {
		spans := resolvePartSpans(it, off, length)
		for _, sp := range spans {
			rf := f.blocks.beginFlight(sp.fileKey, sp.start, sp.end)
			// Register nonceFlight synchronously for blk=0 spans before
			// launching tail goroutines so single-part files never race into
			// a redundant bytes=0-31 request.
			var preNF *nonceFlight
			if sp.start == 0 {
				preNF = f.beginNonceFlight(sp.fileKey)
			}
			wg.Add(1)
			go func(sp partSpan, rf *rangeFlight, preNF *nonceFlight) {
				defer wg.Done()
				defer f.blocks.endFlight(rf)
				var capFn func() int64
				if checkHeadCap {
					capFn = getHeadCap
				}
				f.prefetchSpan(wctx, fileID, sp, rf, preNF, capFn)
			}(sp, rf, preNF)
		}
	}

	// launchParallelGap splits a large missing moov gap (>3.5 MiB, e.g. an
	// 18 MiB tail moov) across up to 3 parallel HTTP/1.1 streams so it finishes
	// in ~1/3 the transfer time instead of crawling on one Drive socket.
	launchParallelGap := func(wctx context.Context, off, length int64) {
		if length <= 0 {
			return
		}
		streams := 1
		switch {
		case length > 7<<20:
			streams = 3
		case length > 3<<20+512<<10:
			streams = 2
		}
		if streams == 1 {
			launchRange(wctx, off, length, false)
			return
		}
		end := off + length
		chunk := ((length / int64(streams)) / crypt.BlockData) * crypt.BlockData
		if chunk < crypt.BlockData {
			launchRange(wctx, off, length, false)
			return
		}
		cur := off
		for i := 0; i < streams && cur < end; i++ {
			next := cur + chunk
			if i == streams-1 || next > end {
				next = end
			}
			launchRange(wctx, cur, next-cur, false)
			cur = next
		}
	}

	tailPlan := planStartupTail(it.Size)
	smallFullFile := it.Size <= smallMP4FullPrefetchMax

	// 1. For short probes (AVPlayer's bytes=0-1), start a continuous head stream
	// from block 0 so req=1 joins blk=0 immediately and blocks 1..N keep flowing
	// on the exact same TCP connection with zero 2nd RTT!
	var headEnd int64
	if shortProbe {
		switch {
		case smallFullFile:
			if tailPlan.tailStart > 0 {
				headEnd = tailPlan.tailStart
			} else {
				headEnd = it.Size
			}
		case it.Size <= 256<<20:
			headEnd = min(it.Size, 3<<20)
		default:
			headEnd = min(it.Size, 10<<20+512<<10)
		}
		launchRange(headCtx, 0, headEnd, !smallFullFile)
	}

	// 2. Speculative tail window(s) (or second half for 1..10 MiB full-file
	// prefetch so both tail-moov and fMP4 small videos finish in 1 RTT).
	var nearTailBytes, midTailBytes, farTailBytes int64
	if tailPlan.nearStart >= 0 && tailPlan.nearStart < it.Size {
		nearTailBytes = it.Size - tailPlan.nearStart
	}
	if tailPlan.midStart >= 0 && tailPlan.midStart < tailPlan.nearStart {
		midTailBytes = tailPlan.nearStart - tailPlan.midStart
	}
	farUpper := tailPlan.nearStart
	if tailPlan.midStart >= 0 {
		farUpper = tailPlan.midStart
	}
	if tailPlan.farStart >= 0 && tailPlan.farStart < farUpper {
		farTailBytes = farUpper - tailPlan.farStart
	}
	RecordTrace(baseCtx, "mp4.prefetch_start",
		"file", fileID,
		"size", it.Size,
		"parts", max(1, len(it.parts)),
		"short_probe", shortProbe,
		"head_end", headEnd,
		"near_tail", nearTailBytes,
		"mid_tail", midTailBytes,
		"far_tail", farTailBytes,
	)
	if nearTailBytes > 0 {
		launchRange(tailCtx, tailPlan.nearStart, nearTailBytes, false)
	}
	if midTailBytes > 0 {
		launchRange(midTailCtx, tailPlan.midStart, midTailBytes, false)
	}
	if farTailBytes > 0 {
		launchRange(farTailCtx, tailPlan.farStart, farTailBytes, false)
	}

	// 3. Layout watcher: as soon as block 0 lands, inspect the MP4 box headers
	// and immediately trim or cancel any unneeded speculative branch.
	go func() {
		defer func() {
			wg.Wait()
			headCancel()
			farTailCancel()
			midTailCancel()
			tailCancel()
			baseCancel()
		}()
		var blk0 []byte
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if blk0 = f.blocks.waitBlock(baseCtx, part0Key, 0); blk0 != nil {
				break
			}
			if baseCtx.Err() != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		if len(blk0) < 16 {
			return
		}
		layout := inspectMP4Head(blk0, it.Size)
		// For <=10 MiB files we intentionally keep the full-file 1-RTT prefetch
		// running so fragmented MP4s (fMP4), tail-moov clips, and seeks all hit RAM.
		if smallFullFile {
			RecordTrace(baseCtx, "mp4.prefetch", "file", fileID, "layout", layout.kind, "full_file", true, "moov_end", layout.moovEnd, "moov_off", layout.moovOff)
			return
		}
		switch layout.kind {
		case "head":
			// A tiny head moov (<8 KiB) usually indicates fragmented MP4 (fMP4)
			// whose mfra fragment index sits at EOF; keep near-tail for those.
			isTinyFMP4 := layout.moovEnd > 0 && layout.moovEnd < 8<<10
			if isTinyFMP4 {
				farTailCancel()
				midTailCancel()
			} else {
				tailCancel()
			}
			RecordTrace(baseCtx, "mp4.prefetch", "file", fileID, "layout", "head", "moov_end", layout.moovEnd, "fmp4_hint", isTinyFMP4)
			// Ensure head moov + 1.5 MiB of initial keyframes are covered.
			wantEnd := min(it.Size, layout.moovEnd+1536<<10)
			if shortProbe && wantEnd > headEnd && layout.moovEnd <= 24<<20 {
				launchRange(headCtx, headEnd, wantEnd-headEnd, false)
			}
		case "tail":
			// Keep up to 1.5 MiB (blocks 0..23) of initial mdat keyframes on
			// the head stream so both AVPlayer and VLC fallback (which probes
			// slightly past 1 MiB) start at 0ms from RAM without a 2nd RTT.
			if shortProbe {
				maxKeyframeBlk := min(int64(23), (layout.moovOff-1)/crypt.BlockData)
				setHeadCap(maxKeyframeBlk)
			} else {
				headCancel()
			}
			moovBytes := it.Size - layout.moovOff
			midCanceled := false
			farCanceled := false
			if tailPlan.midStart >= 0 && layout.moovOff >= tailPlan.nearStart {
				midTailCancel()
				midCanceled = true
				farCanceled = true
			} else if tailPlan.farStart >= 0 && layout.moovOff >= farUpper {
				farTailCancel()
				farCanceled = true
			}
			RecordTrace(baseCtx, "mp4.prefetch", "file", fileID, "layout", "tail", "moov_off", layout.moovOff, "moov_bytes", moovBytes, "mid_tail_canceled", midCanceled, "far_tail_canceled", farCanceled)
			// If tail moov starts earlier than our speculative window (e.g. 18 MB moov),
			// fetch the missing gap across parallel streams.
			if tailPlan.tailStart >= 0 && layout.moovOff < tailPlan.tailStart && moovBytes <= 24<<20 {
				launchParallelGap(tailCtx, layout.moovOff, tailPlan.tailStart-layout.moovOff)
			}
		default:
			RecordTrace(baseCtx, "mp4.prefetch", "file", fileID, "layout", "unknown")
		}
	}()
}

// prefetchSpan streams blocks [sp.start, sp.end] of sp.part over a dedicated
// HTTP/1.1 connection directly into f.blocks, advancing rf after each block.
func (f *FS) prefetchSpan(ctx context.Context, fileID string, sp partSpan, rf *rangeFlight, preNF *nonceFlight, capBlk func() int64) {
	if ctx.Err() != nil {
		f.finishNonceFlight(sp.fileKey, preNF, crypt.Nonce{}, ctx.Err())
		return
	}
	t0 := time.Now()
	openCtx := remote.WithParallelHTTP(ctx)
	dataCtx, dataNT := remote.WithNetTiming(openCtx)
	encEnd := crypt.BlockOffset(sp.end + 1)
	if encEnd > sp.part.encSize {
		encEnd = sp.part.encSize
	}

	f.mu.Lock()
	nonce, have := f.nonces[sp.fileKey]
	f.mu.Unlock()

	var body io.ReadCloser
	var encStart, hdrMs, dataMs int64
	if !have {
		if sp.start == 0 {
			encStart = 0
			nf := preNF
			if nf == nil {
				nf = f.beginNonceFlight(sp.fileKey)
			}
			rc, err := f.R.Open(dataCtx, sp.part.id, 0, encEnd)
			if err != nil {
				f.finishNonceFlight(sp.fileKey, nf, crypt.Nonce{}, err)
				return
			}
			n, err := readNonce(rc)
			f.finishNonceFlight(sp.fileKey, nf, n, err)
			if err != nil {
				rc.Close()
				return
			}
			nonce, body = n, rc
		} else {
			if preNF != nil {
				f.finishNonceFlight(sp.fileKey, preNF, crypt.Nonce{}, context.Canceled)
			}
			encStart = crypt.BlockOffset(sp.start)
			type hdrRes struct {
				nonce crypt.Nonce
				ms    int64
				err   error
			}
			hch := make(chan hdrRes, 1)
			go func() {
				n, _, ms, err := f.getNonce(openCtx, sp.part, sp.fileKey)
				hch <- hdrRes{nonce: n, ms: ms, err: err}
			}()
			dt0 := time.Now()
			rc, derr := f.R.Open(dataCtx, sp.part.id, encStart, encEnd-encStart)
			dataMs = time.Since(dt0).Milliseconds()
			hres := <-hch
			hdrMs = hres.ms
			if hres.err != nil {
				if rc != nil {
					rc.Close()
				}
				return
			}
			if derr != nil {
				return
			}
			nonce, body = hres.nonce, rc
		}
	} else {
		if preNF != nil {
			f.finishNonceFlight(sp.fileKey, preNF, nonce, nil)
		}
		encStart = crypt.BlockOffset(sp.start)
		var err error
		if body, err = f.R.Open(dataCtx, sp.part.id, encStart, encEnd-encStart); err != nil {
			return
		}
	}
	defer body.Close()

	openMs := time.Since(t0).Milliseconds()
	if !have && sp.start > 0 {
		kv := appendNetTimingKV([]any{"file", fileID, "part", sp.partIdx, "blk", sp.start, "last_blk", sp.end, "enc_bytes", encEnd - encStart, "nonce_hit", false, "hdr_ms", hdrMs, "data_ms", dataMs, "open_ms", openMs}, dataNT)
		RecordTrace(ctx, "fs.prefetch_open", kv...)
	} else {
		kv := appendNetTimingKV([]any{"file", fileID, "part", sp.partIdx, "blk", sp.start, "last_blk", sp.end, "enc_bytes", encEnd - encStart, "nonce_hit", have, "open_ms", openMs}, dataNT)
		RecordTrace(ctx, "fs.prefetch_open", kv...)
	}

	dec := f.C.NewDecrypter(body, nonce, sp.start)
	for blk := sp.start; blk <= sp.end; blk++ {
		if ctx.Err() != nil {
			return
		}
		if capBlk != nil {
			if cap := capBlk(); cap >= 0 && blk > cap {
				return
			}
		}
		want := plainBlockLen(sp.part.Size, blk)
		buf := make([]byte, want)
		if _, err := io.ReadFull(dec, buf); err != nil {
			return
		}
		if rf != nil {
			if !f.blocks.putIfGen(rf.gen, blockKey{sp.fileKey, blk}, buf) {
				return
			}
			rf.advance(blk + 1)
		} else {
			f.blocks.put(blockKey{sp.fileKey, blk}, buf)
		}
	}
}
