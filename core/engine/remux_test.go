package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cestbon0309/crypta/core/crypt"
	"github.com/cestbon0309/crypta/core/internal/fakedrive"
	"github.com/cestbon0309/crypta/core/remote"
)

// With Remux on, a video whose index is at the end is stored index first
// with all of its tracks; one that is fine, one that is broken and one of
// another kind are stored byte for byte.
func TestRemuxBeforeUpload(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("no ffprobe")
	}
	srv := fakedrive.New()
	defer srv.Close()
	cfg := &Config{Backend: "drive", Path: "enc", Crypt: crypt.Options{Password: "pw"},
		Drive: remote.DriveConfig{ClientID: "id", Token: json.RawMessage(`{"refresh_token":"rt"}`), APIBase: srv.URL, TokenURL: srv.URL + "/token"}}
	dir := t.TempDir()
	files := filepath.Join(dir, "files")
	os.MkdirAll(files, 0o755)
	av := []string{"-f", "lavfi", "-i", "testsrc=s=320x180:d=4", "-f", "lavfi", "-i", "sine=frequency=440:duration=4", "-f", "lavfi", "-i", "sine=frequency=880:duration=4",
		"-map", "0", "-map", "1", "-map", "2", "-pix_fmt", "yuv420p", "-c:a", "aac"}
	for _, args := range [][]string{
		append(append([]string{}, av...), "-f", "mp4", "staged"),
		append(append([]string{}, av...), "kept.mov"),
		append(append([]string{}, av...), "-movflags", "+faststart", "fine.mp4"),
	} {
		cmd := exec.Command(ffmpeg, append([]string{"-v", "error"}, args...)...)
		cmd.Dir = files
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}
	os.WriteFile(filepath.Join(files, "broken.mp4"), []byte("not a video"), 0o644)
	os.WriteFile(filepath.Join(files, "notes.txt"), []byte("hello"), 0o644)
	want := map[string][]byte{}
	for _, name := range []string{"kept.mov", "fine.mp4", "broken.mp4", "notes.txt"} {
		want[name], _ = os.ReadFile(filepath.Join(files, name))
	}
	// As a fetched file is: staged under a name without an extension.
	want["tail.mp4"], _ = os.ReadFile(filepath.Join(files, "staged"))
	if need, err := needsRemux(filepath.Join(files, "staged")); err != nil || !need {
		t.Fatalf("tail.mp4: need=%v err=%v", need, err)
	}
	if need, err := needsRemux(filepath.Join(files, "fine.mp4")); err != nil || need {
		t.Fatalf("fine.mp4: need=%v err=%v", need, err)
	}

	fs, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewManager(filepath.Join(dir, "state"), files)
	if err != nil {
		t.Fatal(err)
	}
	m.Remux = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	m.SetFS(fs)
	go m.Run(ctx)
	stored := func(name string) []byte {
		t.Helper()
		it, err := fs.Stat(ctx, "media/"+name)
		if err != nil {
			t.Fatal(err)
		}
		rc, err := fs.Open(ctx, it, 0, -1)
		if err != nil {
			t.Fatal(err)
		}
		defer rc.Close()
		data, _ := io.ReadAll(rc)
		return data
	}
	for name, del := range map[string]bool{"tail.mp4": true, "kept.mov": false, "fine.mp4": true, "broken.mp4": true, "notes.txt": true} {
		local := name
		if name == "tail.mp4" {
			local = "staged"
		}
		tr, err := m.Add(Transfer{Kind: KindUpload, Local: local, Name: name, Remote: "media", DeleteSource: del})
		if err != nil {
			t.Fatal(err)
		}
		waitState(t, m, tr.ID, StateDone)
		if _, err := os.Stat(filepath.Join(m.workDir, tr.ID)); !os.IsNotExist(err) {
			t.Fatalf("%s: work directory left behind: %v", name, err)
		}
	}
	for _, name := range []string{"fine.mp4", "broken.mp4", "notes.txt"} {
		if !bytes.Equal(stored(name), want[name]) {
			t.Fatalf("%s was changed", name)
		}
	}
	// The source of an upload that keeps it is not touched.
	if b, _ := os.ReadFile(filepath.Join(files, "kept.mov")); !bytes.Equal(b, want["kept.mov"]) {
		t.Fatal("kept.mov was changed on disk")
	}
	if _, err := os.Stat(filepath.Join(files, "staged")); !os.IsNotExist(err) {
		t.Fatalf("staged file not deleted: %v", err)
	}
	for _, name := range []string{"tail.mp4", "kept.mov"} {
		data := stored(name)
		if bytes.Equal(data, want[name]) {
			t.Fatalf("%s was not rewritten", name)
		}
		moov, first, err := mp4Order(int64(len(data)), func(off, n int64) ([]byte, error) { return data[off : off+n], nil })
		if err != nil || !moov || !first {
			t.Fatalf("%s: moov=%v first=%v err=%v", name, moov, first, err)
		}
		out := filepath.Join(dir, "got-"+name)
		os.WriteFile(out, data, 0o644)
		// Same tracks, and every packet the same bytes: nothing was re-encoded.
		probe := func(file string) string {
			b, err := exec.Command(ffprobe, "-v", "error", "-show_entries", "stream=codec_type,codec_name,nb_frames", "-of", "csv=p=0", file).Output()
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		hash := func(file string) string {
			b, err := exec.Command(ffmpeg, "-v", "error", "-i", file, "-map", "0", "-c", "copy", "-f", "streamhash", "-hash", "md5", "-").Output()
			if err != nil {
				t.Fatal(err)
			}
			return string(b)
		}
		orig := filepath.Join(dir, "orig-"+name)
		os.WriteFile(orig, want[name], 0o644)
		if a, b := probe(orig), probe(out); a != b || strings.Count(b, "audio") != 2 || strings.Count(b, "video") != 1 {
			t.Fatalf("%s tracks:\n%s\nbecame\n%s", name, a, b)
		}
		if a, b := hash(orig), hash(out); a != b || a == "" {
			t.Fatalf("%s packets changed:\n%s\n%s", name, a, b)
		}
	}
}

// Off, which is the default, nothing is rewritten.
func TestNoRemuxByDefault(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	dir := t.TempDir()
	cmd := exec.Command(ffmpeg, "-v", "error", "-f", "lavfi", "-i", "testsrc=s=320x180:d=1", "-pix_fmt", "yuv420p", "tail.mp4")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	m, err := NewManager(filepath.Join(dir, "state"), dir)
	if err != nil {
		t.Fatal(err)
	}
	tr := &Transfer{ID: "x", Kind: KindUpload, Local: "tail.mp4", Name: "tail.mp4"}
	if err := m.tidy(context.Background(), tr); err != nil || tr.Tidy != "" || tr.Phase != "" {
		t.Fatalf("err=%v tidy=%q phase=%q", err, tr.Tidy, tr.Phase)
	}
}
