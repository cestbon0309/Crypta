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

type startupTailPlan struct {
	nearStart int64 // [nearStart, size) fetched on tailCtx
	farStart  int64 // if >= 0, [farStart, nearStart) fetched on cancellable farTailCtx
	tailStart int64 // earliest byte covered by speculative tail streams
}

// planStartupTail sizes the speculative tail-moov window(s) for an MP4 of the
// given size. For large files (>256 MiB) it splits asymmetrically into a tight
// 2.5 MiB near-tail (which covers most 1080p MP4 moov atoms with minimal wasted
// mdat) and a cancellable 6 MiB far-tail (for larger moov atoms).
func planStartupTail(size int64) startupTailPlan {
	switch {
	case size <= 8<<20:
		s := max(int64(0), size-128<<10)
		return startupTailPlan{nearStart: s, farStart: -1, tailStart: s}
	case size <= 256<<20:
		s := max(int64(0), size-1<<20)
		return startupTailPlan{nearStart: s, farStart: -1, tailStart: s}
	default:
		nearStart := ((size - (2<<20 + 512<<10)) / crypt.BlockData) * crypt.BlockData
		farStart := max(int64(0), nearStart-6<<20)
		return startupTailPlan{nearStart: nearStart, farStart: farStart, tailStart: farStart}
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
	f.mu.Lock()
	if at, ok := f.startupFlights[part0Key]; ok && time.Since(at) < 4*time.Second {
		f.mu.Unlock()
		return
	}
	f.startupFlights[part0Key] = time.Now()
	f.mu.Unlock()

	fileID := TraceFileID(it.Path)
	// Independent timeout context so the player closing its initial probe
	// does NOT cancel in-flight moov / keyframe prefetch before the next range.
	baseCtx, baseCancel := context.WithTimeout(WithTraceSID(context.Background(), TraceSID(ctx)), 15*time.Second)
	headCtx, headCancel := context.WithCancel(baseCtx)
	tailCtx, tailCancel := context.WithCancel(baseCtx)
	farTailCtx, farTailCancel := context.WithCancel(tailCtx)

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
			wg.Add(1)
			go func(sp partSpan, rf *rangeFlight) {
				defer wg.Done()
				defer f.blocks.endFlight(rf)
				var capFn func() int64
				if checkHeadCap {
					capFn = getHeadCap
				}
				f.prefetchSpan(wctx, fileID, sp, rf, capFn)
			}(sp, rf)
		}
	}

	// 1. For short probes (AVPlayer's bytes=0-1), start a continuous head stream
	// from block 0 so req=1 joins blk=0 immediately and blocks 1..N keep flowing
	// on the exact same TCP connection with zero 2nd RTT!
	var headEnd int64
	if shortProbe {
		switch {
		case it.Size <= 8<<20:
			headEnd = min(it.Size, 1<<20)
		case it.Size <= 256<<20:
			headEnd = min(it.Size, 2<<20)
		default:
			headEnd = min(it.Size, 10<<20+512<<10)
		}
		launchRange(headCtx, 0, headEnd, true)
	}

	// 2. Lean tail window (covers tail-moov MP4s in parallel with block 0 RTT
	// without over-opening cold TLS connections or wasting bandwidth on mdat).
	tailPlan := planStartupTail(it.Size)
	var farTailBytes int64
	if tailPlan.farStart >= 0 && tailPlan.farStart < tailPlan.nearStart {
		farTailBytes = tailPlan.nearStart - tailPlan.farStart
	}
	RecordTrace(baseCtx, "mp4.prefetch_start",
		"file", fileID,
		"size", it.Size,
		"parts", max(1, len(it.parts)),
		"short_probe", shortProbe,
		"head_end", headEnd,
		"near_tail", it.Size-tailPlan.nearStart,
		"far_tail", farTailBytes,
	)
	launchRange(tailCtx, tailPlan.nearStart, it.Size-tailPlan.nearStart, false)
	if tailPlan.farStart >= 0 && tailPlan.farStart < tailPlan.nearStart {
		launchRange(farTailCtx, tailPlan.farStart, tailPlan.nearStart-tailPlan.farStart, false)
	}

	// 3. Layout watcher: as soon as block 0 lands, inspect the MP4 box headers
	// and immediately trim or cancel the unneeded branch.
	go func() {
		defer func() {
			wg.Wait()
			headCancel()
			farTailCancel()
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
		switch layout.kind {
		case "head":
			tailCancel()
			RecordTrace(baseCtx, "mp4.prefetch", "file", fileID, "layout", "head", "moov_end", layout.moovEnd)
			// Ensure head moov + 1.5 MiB of initial keyframes are covered.
			wantEnd := min(it.Size, layout.moovEnd+1536<<10)
			if shortProbe && wantEnd > headEnd && layout.moovEnd <= 24<<20 {
				launchRange(headCtx, headEnd, wantEnd-headEnd, false)
			}
		case "tail":
			// Keep up to 1 MiB (blocks 0..15) of initial mdat keyframes on the
			// head stream so once moov is parsed, playback starts at 0ms from RAM!
			if shortProbe {
				maxKeyframeBlk := min(int64(15), (layout.moovOff-1)/crypt.BlockData)
				setHeadCap(maxKeyframeBlk)
			} else {
				headCancel()
			}
			moovBytes := it.Size - layout.moovOff
			farCanceled := false
			if tailPlan.farStart >= 0 && layout.moovOff >= tailPlan.nearStart {
				farTailCancel()
				farCanceled = true
			}
			RecordTrace(baseCtx, "mp4.prefetch", "file", fileID, "layout", "tail", "moov_off", layout.moovOff, "moov_bytes", moovBytes, "far_tail_canceled", farCanceled)
			// If tail moov starts earlier than our initial speculative window (e.g. 9.8 MB moov), fetch the gap.
			if layout.moovOff < tailPlan.tailStart && moovBytes <= 24<<20 {
				launchRange(tailCtx, layout.moovOff, tailPlan.tailStart-layout.moovOff, false)
			}
		default:
			RecordTrace(baseCtx, "mp4.prefetch", "file", fileID, "layout", "unknown")
		}
	}()
}

// prefetchSpan streams blocks [sp.start, sp.end] of sp.part over a dedicated
// HTTP/1.1 connection directly into f.blocks, advancing rf after each block.
func (f *FS) prefetchSpan(ctx context.Context, fileID string, sp partSpan, rf *rangeFlight, capBlk func() int64) {
	if ctx.Err() != nil {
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
			rc, err := f.R.Open(dataCtx, sp.part.id, 0, encEnd)
			if err != nil {
				return
			}
			n, err := readNonce(rc)
			if err != nil {
				rc.Close()
				return
			}
			f.mu.Lock()
			f.nonces[sp.fileKey] = n
			f.mu.Unlock()
			nonce, body = n, rc
		} else {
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
		f.blocks.put(blockKey{sp.fileKey, blk}, buf)
		rf.advance(blk + 1)
	}
}
