package engine

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cestbon0309/crypta/core/remote"
)

const maxTraceEntries = 4000

// TraceEntry is one sanitized diagnostic log line with a millisecond Unix timestamp.
type TraceEntry struct {
	TS     int64  `json:"ts"`
	Source string `json:"source"`
	Line   string `json:"line"`
}

// TraceBuffer is a bounded in-memory ring buffer for playback diagnostics.
type TraceBuffer struct {
	mu      sync.Mutex
	entries []TraceEntry
	next    int
	full    bool
}

func newTraceBuffer(capacity int) *TraceBuffer {
	if capacity <= 0 {
		capacity = maxTraceEntries
	}
	return &TraceBuffer{entries: make([]TraceEntry, capacity)}
}

// Add appends a single sanitized log entry to the ring buffer.
func (b *TraceBuffer) Add(source, line string) {
	if b == nil || line == "" {
		return
	}
	entry := TraceEntry{
		TS:     time.Now().UnixMilli(),
		Source: source,
		Line:   line,
	}
	b.mu.Lock()
	b.entries[b.next] = entry
	b.next++
	if b.next >= len(b.entries) {
		b.next = 0
		b.full = true
	}
	b.mu.Unlock()
}

// Entries returns a chronological copy of all buffered entries.
func (b *TraceBuffer) Entries() []TraceEntry {
	if b == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.full {
		out := make([]TraceEntry, b.next)
		copy(out, b.entries[:b.next])
		return out
	}
	out := make([]TraceEntry, len(b.entries))
	n := copy(out, b.entries[b.next:])
	copy(out[n:], b.entries[:b.next])
	return out
}

// Clear drops all buffered entries.
func (b *TraceBuffer) Clear() {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.next = 0
	b.full = false
	clear(b.entries)
	b.mu.Unlock()
}

// PlaybackTrace stores recent sanitized playback timing events from Go core.
var PlaybackTrace = newTraceBuffer(maxTraceEntries)

var (
	traceSaltOnce sync.Once
	traceSalt     [16]byte
)

// TraceFileID returns a short, process-salted, non-reversible hex hash for a
// clean file path so logs can correlate repeat accesses to the same file
// without ever revealing filenames, folders, or Drive IDs.
func TraceFileID(p string) string {
	p = Clean(p)
	if p == "" {
		return "root"
	}
	traceSaltOnce.Do(func() {
		if _, err := rand.Read(traceSalt[:]); err != nil {
			panic(err)
		}
	})
	h := sha256.New()
	h.Write(traceSalt[:])
	h.Write([]byte{0})
	h.Write([]byte(p))
	var sum [sha256.Size]byte
	h.Sum(sum[:0])
	return hex.EncodeToString(sum[:4])
}

// TraceDirID anonymizes a directory path while keeping well-known system
// directories ("root", "thumbs") readable for diagnosing cache invalidations.
func TraceDirID(p string) string {
	p = Clean(p)
	switch p {
	case "":
		return "root"
	case ThumbDir:
		return "thumbs"
	default:
		return TraceFileID(p)
	}
}

// TraceExt returns a strictly whitelisted lowercase extension (e.g. ".mp4"),
// never leaking arbitrary filename characters.
func TraceExt(name string) string {
	ext := strings.ToLower(path.Ext(name))
	if len(ext) < 2 || len(ext) > 9 || ext[0] != '.' {
		return ".bin"
	}
	for i := 1; i < len(ext); i++ {
		c := ext[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')) {
			return ".bin"
		}
	}
	return ext
}

type traceSIDKey struct{}

// SanitizeTraceSID keeps only the leading safe hex/identifier prefix (max 16 chars).
func SanitizeTraceSID(sid string) string {
	if sid == "" {
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(sid) && b.Len() < 16; i++ {
		c := sid[i]
		if (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') || c == '-' || c == '_' {
			b.WriteByte(c)
		} else {
			break
		}
	}
	return b.String()
}

// WithTraceSID attaches a playback session ID to ctx for correlating iOS and core logs.
func WithTraceSID(ctx context.Context, sid string) context.Context {
	sid = SanitizeTraceSID(sid)
	if sid == "" {
		return ctx
	}
	return context.WithValue(ctx, traceSIDKey{}, sid)
}

// TraceSID extracts the playback session ID from ctx, if any.
func TraceSID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	s, _ := ctx.Value(traceSIDKey{}).(string)
	return s
}

// StreamMetrics accumulates per-request cache and remote-open counters.
type StreamMetrics struct {
	CacheHits   atomic.Int64
	CacheMisses atomic.Int64
	RemoteOpens atomic.Int64
}

type streamMetricsKey struct{}

// WithStreamMetrics attaches a StreamMetrics counter struct to ctx.
func WithStreamMetrics(ctx context.Context) (context.Context, *StreamMetrics) {
	m := &StreamMetrics{}
	return context.WithValue(ctx, streamMetricsKey{}, m), m
}

func streamMetricsFrom(ctx context.Context) *StreamMetrics {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(streamMetricsKey{}).(*StreamMetrics)
	return m
}

// RecordTrace appends a structured key-value event to PlaybackTrace.
func RecordTrace(ctx context.Context, event string, kv ...any) {
	var b strings.Builder
	b.WriteString(event)
	if sid := TraceSID(ctx); sid != "" {
		b.WriteString(" sid=")
		b.WriteString(sid)
	}
	for i := 0; i+1 < len(kv); i += 2 {
		k, ok := kv[i].(string)
		if !ok || k == "" {
			continue
		}
		b.WriteByte(' ')
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(fmt.Sprint(kv[i+1]))
	}
	PlaybackTrace.Add("core", b.String())
}

// appendNetTimingKV appends sanitized httptrace stage timings to a trace kv slice.
func appendNetTimingKV(kv []any, nt *remote.NetTiming) []any {
	if nt == nil || !nt.Recorded {
		return kv
	}
	kv = append(kv,
		"reused", nt.Reused,
		"dns_ms", nt.DNSMs,
		"conn_ms", nt.ConnectMs,
		"tls_ms", nt.TLSMs,
		"ttfb_ms", nt.TTFBMs,
	)
	if nt.TokenMs > 0 {
		kv = append(kv, "token_ms", nt.TokenMs)
	}
	if nt.Proto != "" {
		kv = append(kv, "proto", nt.Proto)
	}
	if nt.Attempts > 1 {
		kv = append(kv, "attempts", nt.Attempts)
	}
	return kv
}
