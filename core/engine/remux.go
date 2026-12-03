package engine

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"
)

// remuxFormats are the containers a file is rewritten in before its upload:
// only these keep their index at the end or their tracks apart.
var remuxFormats = map[string]string{".mp4": "mp4", ".m4v": "mp4", ".mov": "mov"}

const (
	tidyDone = "done"
	tidySkip = "skip"
)

// mp4Order walks the top-level boxes of an MP4: whether it has a moov at
// all, and whether that comes before the media data. A fragmented file has
// neither problem and reports no moov.
func mp4Order(size int64, read func(off, n int64) ([]byte, error)) (moov, first bool, err error) {
	mdat := false
	for off, i := int64(0), 0; off+16 <= size && i < 32; i++ {
		h, err := read(off, 16)
		if err != nil {
			return false, false, err
		}
		n, hdr := int64(binary.BigEndian.Uint32(h)), int64(8)
		switch n {
		case 0:
			n = size - off
		case 1:
			n, hdr = int64(binary.BigEndian.Uint64(h[8:])), 16
		}
		typ := string(h[4:8])
		if i == 0 && typ != "ftyp" || n < hdr || n > size-off {
			return false, false, nil
		}
		switch typ {
		case "moof":
			return false, false, nil
		case "mdat":
			mdat = true
		case "moov":
			return true, !mdat, nil
		}
		off += n
	}
	return false, false, nil
}

// needsRemux reports whether a player would have to jump around in file:
// its index is behind the media data, or its audio and video are far apart.
func needsRemux(file string) (bool, error) {
	f, err := os.Open(file)
	if err != nil {
		return false, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return false, err
	}
	read := func(off, n int64) ([]byte, error) {
		b := make([]byte, n)
		_, err := f.ReadAt(b, off)
		return b, err
	}
	moov, first, err := mp4Order(fi.Size(), read)
	if err != nil || !moov {
		return false, err
	}
	if !first {
		return true, nil
	}
	split, _, err := mp4SplitTracks(fi.Size(), read)
	return split, err
}

// tidyPath is where the rewritten copy of t's file is kept until the job ends.
func (m *Manager) tidyPath(t *Transfer) string {
	return filepath.Join(m.workDir, t.ID, "tidy"+remuxExt(t))
}

// remuxExt is the extension of the name t's file is stored under: a file
// that was fetched is staged under a name without one.
func remuxExt(t *Transfer) string {
	name := t.Name
	if name == "" {
		name = path.Base(t.Remote)
	}
	return strings.ToLower(path.Ext(name))
}

// source is the file an upload sends: the rewritten copy when there is one.
func (m *Manager) source(t *Transfer) string {
	if t.Tidy == tidyDone {
		if p := m.tidyPath(t); fileExists(p) {
			return p
		}
	}
	return m.abs(t.Local)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

// tidy rewrites an MP4 or MOV that needs it before its upload, without
// re-encoding and with all its tracks: index first, audio and video
// interleaved. A file that cannot be rewritten is uploaded as it is. The
// only error is the job being stopped.
func (m *Manager) tidy(ctx context.Context, t *Transfer) error {
	m.mu.Lock()
	local, id, state := t.Local, t.ID, t.Tidy
	started := t.Session != "" || len(t.Parts) > 0
	// The file is the job's own: fetched for it, or deleted once stored.
	own := t.DeleteSource && t.Kind == KindUpload || t.Kind == KindURL
	out := m.tidyPath(t)
	format := remuxFormats[remuxExt(t)]
	m.mu.Unlock()
	if own {
		// Next to the file it replaces: the work directory may be on
		// another volume, where a rename would not work. The job's id keeps
		// the name off any file that is already there.
		out = m.abs(local) + "." + id + ".tidy"
	}
	if !m.Remux || format == "" || state != "" || started {
		return nil
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil
	}
	src := m.abs(local)
	skip := func(why string) error {
		os.Remove(out)
		m.update(t, func() { t.Tidy = tidySkip })
		if why != "" {
			log.Printf("file=%s remux skipped reason=%s", id, why)
		}
		return nil
	}
	need, err := needsRemux(src)
	if err != nil {
		return skip("unreadable")
	}
	if !need {
		return skip("")
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return skip("no work directory")
	}
	started0 := time.Now()
	m.update(t, func() { t.Phase = "remuxing" })
	// Every track first; a track the container cannot hold (timecode and
	// other data tracks) fails that, then video, audio and subtitles go.
	var said string
	for _, maps := range [][]string{{"-map", "0"}, {"-map", "0:v?", "-map", "0:a?", "-map", "0:s?"}} {
		args := []string{"-v", "error", "-nostdin", "-y", "-protocol_whitelist", "file", "-format_whitelist", "mov", "-i", src}
		args = append(args, maps...)
		args = append(args, "-c", "copy", "-movflags", "+faststart", "-f", format, out)
		var msg bytes.Buffer
		cmd := exec.CommandContext(ctx, ffmpeg, args...)
		cmd.Stderr = &msg
		cmd.WaitDelay = time.Second
		err = cmd.Run()
		if ctx.Err() != nil {
			os.Remove(out)
			return ctx.Err()
		}
		if err == nil {
			err = checkRemux(src, out)
		}
		if err == nil {
			break
		}
		said, _, _ = strings.Cut(strings.TrimSpace(msg.String()), "\n")
		if said == "" {
			said = err.Error()
		}
	}
	if err != nil {
		m.mu.Lock()
		snap := *t
		m.mu.Unlock()
		return skip("ffmpeg: " + redactTransferError(m, &snap, fmt.Errorf("%s", said)))
	}
	// A file of the job's own is replaced, so that no second copy is kept
	// while it is uploaded and a canceled job leaves what it would have.
	if own {
		if err := os.Rename(out, src); err != nil {
			return skip("cannot replace the file")
		}
	}
	m.update(t, func() { t.Tidy = tidyDone })
	log.Printf("file=%s remux done duration=%s", id, time.Since(started0).Round(time.Millisecond))
	return nil
}

// checkRemux is a sanity check of what ffmpeg wrote: the index is first and
// about as much data is there as before.
func checkRemux(src, out string) error {
	a, err := os.Stat(src)
	if err != nil {
		return err
	}
	b, err := os.Stat(out)
	if err != nil {
		return err
	}
	if b.Size() < a.Size()-a.Size()/10 {
		return fmt.Errorf("output has %d of %d bytes", b.Size(), a.Size())
	}
	f, err := os.Open(out)
	if err != nil {
		return err
	}
	defer f.Close()
	moov, first, err := mp4Order(b.Size(), func(off, n int64) ([]byte, error) {
		buf := make([]byte, n)
		_, err := f.ReadAt(buf, off)
		return buf, err
	})
	if err != nil {
		return err
	}
	if !moov || !first {
		return fmt.Errorf("output has no leading index")
	}
	return nil
}
