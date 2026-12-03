package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cestbon0309/crypta/core/crypt"
)

// A player that drops a streaming range and asks for the next bytes must be
// served from the lingering remote stream instead of a new remote open.
func TestLingerServesFollowUpRangeWithoutNewRemoteOpen(t *testing.T) {
	dir := t.TempDir()
	files := filepath.Join(dir, "files")
	os.MkdirAll(files, 0o755)
	payload := make([]byte, 8<<20)
	rand.Read(payload)
	os.WriteFile(filepath.Join(files, "movie.bin"), payload, 0o644)

	fs, err := New(&Config{Backend: "local", LocalRoot: filepath.Join(dir, "store"), Crypt: crypt.Options{Password: "pw"}})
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
	tr, err := m.Add(Transfer{Kind: KindUpload, Local: "movie.bin", Remote: ""})
	if err != nil {
		t.Fatal(err)
	}
	waitState(t, m, tr.ID, StateDone)
	it, err := fs.Stat(ctx, "movie.bin")
	if err != nil {
		t.Fatal(err)
	}

	// The player reads 1 MiB of an open-ended range, then drops it.
	const mib = 1 << 20
	rctx, rcancel := context.WithCancel(ctx)
	rc, err := fs.Open(rctx, it, mib, -1)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, mib)
	if _, err := io.ReadFull(rc, buf); err != nil {
		t.Fatal(err)
	}
	rc.(interface{ Linger() }).Linger()
	rc.Close()
	rcancel()
	opens := cr.opens.Load()

	// Nobody has come back yet: the stream stops after its 2 MiB probe.
	time.Sleep(300 * time.Millisecond)
	if far := int64(2*mib/crypt.BlockData) + lingerProbeBlocks + 8; fs.blocks.has(blockKey{partFileKey(it), far}) {
		t.Fatalf("unclaimed stream read past its probe (block %d cached)", far)
	}

	// Follow-up ranges, well past the 2 MiB the stream reads unprompted.
	for _, off := range []int64{2 * mib, 3 * mib, 7 * mib} {
		rc, err := fs.Open(ctx, it, off, mib)
		if err != nil {
			t.Fatal(err)
		}
		got, err := io.ReadAll(rc)
		rc.Close()
		if err != nil || !bytes.Equal(got, payload[off:off+mib]) {
			t.Fatalf("range at %d: err=%v, equal=%v", off, err, bytes.Equal(got, payload[off:off+mib]))
		}
	}
	if n := cr.opens.Load(); n != opens {
		t.Fatalf("follow-up ranges opened the remote %d more times", n-opens)
	}

	// A seek far ahead must not make a lingering stream download the gap.
	big := &Item{Name: "big", Path: "big", Size: 1 << 30}
	rf := fs.blocks.beginFlight(partFileKey(big), 0, 16383)
	rf.lingering, rf.demand, rf.demandCh = true, -1, make(chan struct{}, 1)
	fs.blocks.noteDemand(partFileKey(big), 8000)
	if rf.demand != -1 {
		t.Fatalf("far seek raised lingering demand to %d", rf.demand)
	}
	fs.blocks.noteDemand(partFileKey(big), 100)
	if rf.demand != 100 {
		t.Fatalf("nearby reader demand = %d, want 100", rf.demand)
	}
	fs.blocks.endFlight(rf)
	deadline := time.Now().Add(2 * time.Second)
	for {
		fs.lingerMu.Lock()
		n := len(fs.lingerQ)
		fs.lingerMu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("lingering stream did not finish at the end of the file")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
