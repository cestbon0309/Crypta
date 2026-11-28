package engine

import (
	"context"
	"strings"
	"testing"
)

func TestTraceBufferRingEviction(t *testing.T) {
	buf := newTraceBuffer(3)
	buf.Add("core", "e1")
	buf.Add("core", "e2")
	buf.Add("core", "e3")
	buf.Add("core", "e4")

	got := buf.Entries()
	if len(got) != 3 {
		t.Fatalf("len = %d, want 3", len(got))
	}
	want := []string{"e2", "e3", "e4"}
	for i, w := range want {
		if got[i].Line != w {
			t.Fatalf("entry[%d] = %q, want %q", i, got[i].Line, w)
		}
	}
	buf.Clear()
	if len(buf.Entries()) != 0 {
		t.Fatalf("after clear len = %d, want 0", len(buf.Entries()))
	}
}

func TestTraceRedactionNeverLeaksFilenamesOrDirs(t *testing.T) {
	secretDir := "PrivateMovies/机密合集"
	secretName := "ultra_secret_film_2026.mp4"
	fullPath := secretDir + "/" + secretName

	fid := TraceFileID(fullPath)
	did := TraceDirID(secretDir)
	ext := TraceExt(secretName)
	if len(fid) != 8 || len(did) != 8 {
		t.Fatalf("unexpected hash lengths: fid=%q did=%q", fid, did)
	}
	if ext != ".mp4" {
		t.Fatalf("ext = %q, want .mp4", ext)
	}
	if TraceExt("weird.file name!") != ".bin" {
		t.Fatalf("unsafe extension was not sanitized")
	}
	if TraceDirID("") != "root" || TraceDirID(ThumbDir) != "thumbs" {
		t.Fatalf("special dirs mismatch: %q %q", TraceDirID(""), TraceDirID(ThumbDir))
	}
	if SanitizeTraceSID("a1b2c3d4; rm -rf /") != "a1b2c3d4" {
		t.Fatalf("sid sanitization failed: %q", SanitizeTraceSID("a1b2c3d4; rm -rf /"))
	}

	PlaybackTrace.Clear()
	ctx := WithTraceSID(context.Background(), "deadbeef")
	RecordTrace(ctx, "api.file.done", "file", fid, "dir", did, "ext", ext, "open_ms", 123)
	entries := PlaybackTrace.Entries()
	if len(entries) != 1 {
		t.Fatalf("entries = %d, want 1", len(entries))
	}
	line := entries[0].Line
	for _, forbidden := range []string{"PrivateMovies", "机密合集", "ultra_secret", "2026"} {
		if strings.Contains(line, forbidden) {
			t.Fatalf("trace leaked %q in %q", forbidden, line)
		}
	}
	if !strings.Contains(line, "sid=deadbeef") || !strings.Contains(line, "file="+fid) || !strings.Contains(line, "ext=.mp4") {
		t.Fatalf("unexpected trace line: %q", line)
	}
}
