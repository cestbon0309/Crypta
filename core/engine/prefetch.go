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

// PrefetchStartup warms an MP4 file's head continuation and tail moov in
// parallel on independent HTTP/1.1 connections at t=0 so both fast-start and
// tail-moov MP4s complete in ~1 Drive RTT instead of 2-3 serial RTTs.
//
// Once block 0 arrives, it inspects the MP4 box headers and immediately
// cancels whichever speculative branch is not needed.
func (f *FS) PrefetchStartup(ctx context.Context, it *Item) {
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

	// Short cooldown per file so rapid repeat probes don't spawn duplicate waves.
	f.mu.Lock()
	if at, ok := f.startupFlights[part0Key]; ok && time.Since(at) < 4*time.Second {
		f.mu.Unlock()
		return
	}
	f.startupFlights[part0Key] = time.Now()
	f.mu.Unlock()

	fileID := TraceFileID(it.Path)
	// Independent timeout context so VLC aborting its initial probe (req=1)
	// does NOT cancel our in-flight tail moov fetch before req=2 consumes it.
	baseCtx, baseCancel := context.WithTimeout(WithTraceSID(context.Background(), TraceSID(ctx)), 15*time.Second)
	headCtx, headCancel := context.WithCancel(baseCtx)
	tailCtx, tailCancel := context.WithCancel(baseCtx)

	var wg sync.WaitGroup
	launchRange := func(wctx context.Context, off, length int64) {
		spans := resolvePartSpans(it, off, length)
		for _, sp := range spans {
			// Register rangeFlight synchronously BEFORE returning so Stream A
			// immediately sees our start block and caps its own request range.
			rf := f.blocks.beginFlight(sp.fileKey, sp.start, sp.end)
			wg.Add(1)
			go func(sp partSpan, rf *rangeFlight) {
				defer wg.Done()
				defer f.blocks.endFlight(rf)
				f.prefetchSpan(wctx, fileID, sp, rf)
			}(sp, rf)
		}
	}

	// 1. Tail window (covers tail-moov MP4s in parallel with block 0 RTT).
	var tailStart int64
	switch {
	case it.Size <= 8<<20:
		tailStart = max(int64(0), it.Size-512<<10)
		launchRange(tailCtx, tailStart, it.Size-tailStart)
	case it.Size <= 256<<20:
		tailStart = max(int64(0), it.Size-2<<20)
		launchRange(tailCtx, tailStart, it.Size-tailStart)
	default:
		// Large MP4 (>256 MiB): split the last 8 MiB into two 4 MiB parallel
		// HTTP/1.1 streams so a 7-8 MiB tail moov lands in ~1 RTT + 400ms.
		tailStart = it.Size - 8<<20
		launchRange(tailCtx, tailStart, 4<<20)
		launchRange(tailCtx, tailStart+4<<20, 4<<20)
	}

	// 2. Parallel head continuation (Stream B: 4..10.5 MiB) for large files.
	// Covers 8-9 MiB fast-start moov + initial keyframes in parallel with 0..4 MiB.
	const headSplit = int64(4 << 20)
	const headContEnd = int64(10<<20 + 512<<10)
	if it.Size > 16<<20 {
		launchRange(headCtx, headSplit, min(it.Size, headContEnd)-headSplit)
	}

	// 3. Layout watcher: as soon as block 0 is decrypted by Stream A, inspect
	// the MP4 box headers and cancel the unneeded speculative branch.
	go func() {
		defer func() {
			wg.Wait()
			headCancel()
			tailCancel()
			baseCancel()
		}()
		// Wait briefly for Stream A (req=1) to register its flight and finish blk 0.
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
			// If a huge head moov + 1.5 MiB keyframes extends past 10.5 MiB (up to 24 MiB), pull the rest.
			wantEnd := min(it.Size, layout.moovEnd+1536<<10)
			if it.Size > 16<<20 && wantEnd > headContEnd && layout.moovEnd <= 24<<20 {
				launchRange(headCtx, headContEnd, wantEnd-headContEnd)
			}
		case "tail":
			headCancel()
			moovBytes := it.Size - layout.moovOff
			RecordTrace(baseCtx, "mp4.prefetch", "file", fileID, "layout", "tail", "moov_off", layout.moovOff, "moov_bytes", moovBytes)
			// If tail moov starts earlier than our initial speculative window (up to 24 MiB), fetch the gap.
			if layout.moovOff < tailStart && moovBytes <= 24<<20 {
				launchRange(tailCtx, layout.moovOff, tailStart-layout.moovOff)
			}
		default:
			RecordTrace(baseCtx, "mp4.prefetch", "file", fileID, "layout", "unknown")
		}
	}()
}

// prefetchSpan streams blocks [sp.start, sp.end] of sp.part over a dedicated
// HTTP/1.1 connection directly into f.blocks, advancing rf after each block.
func (f *FS) prefetchSpan(ctx context.Context, fileID string, sp partSpan, rf *rangeFlight) {
	if ctx.Err() != nil {
		return
	}
	t0 := time.Now()
	openCtx := remote.WithParallelHTTP(ctx)
	encStart := crypt.BlockOffset(sp.start)
	encEnd := crypt.BlockOffset(sp.end + 1)
	if encEnd > sp.part.encSize {
		encEnd = sp.part.encSize
	}

	f.mu.Lock()
	nonce, have := f.nonces[sp.fileKey]
	f.mu.Unlock()

	var body io.ReadCloser
	var hdrMs, dataMs int64
	if !have {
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
		rc, derr := f.R.Open(openCtx, sp.part.id, encStart, encEnd-encStart)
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
	} else {
		var err error
		if body, err = f.R.Open(openCtx, sp.part.id, encStart, encEnd-encStart); err != nil {
			return
		}
	}
	defer body.Close()

	openMs := time.Since(t0).Milliseconds()
	if !have {
		RecordTrace(ctx, "fs.prefetch_open", "file", fileID, "part", sp.partIdx, "blk", sp.start, "last_blk", sp.end, "enc_bytes", encEnd-encStart, "nonce_hit", false, "hdr_ms", hdrMs, "data_ms", dataMs, "open_ms", openMs)
	} else {
		RecordTrace(ctx, "fs.prefetch_open", "file", fileID, "part", sp.partIdx, "blk", sp.start, "last_blk", sp.end, "enc_bytes", encEnd-encStart, "nonce_hit", true, "open_ms", openMs)
	}

	dec := f.C.NewDecrypter(body, nonce, sp.start)
	for blk := sp.start; blk <= sp.end; blk++ {
		if ctx.Err() != nil {
			return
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
