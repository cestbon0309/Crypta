package api

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cestbon0309/crypta/core/crypt"
	"github.com/cestbon0309/crypta/core/engine"
	"github.com/cestbon0309/crypta/core/remote"
)

type openCountingRemote struct {
	remote.Remote
	opens atomic.Int64
}

func (c *openCountingRemote) Open(ctx context.Context, id string, offset, length int64) (io.ReadCloser, error) {
	c.opens.Add(1)
	return c.Remote.Open(ctx, id, offset, length)
}

// A player that aborts a streaming range and re-requests the bytes after it
// must not cost a new remote open.
func TestAbortedStreamLingersForFollowUpRange(t *testing.T) {
	dir := t.TempDir()
	files := filepath.Join(dir, "files")
	os.MkdirAll(files, 0o755)
	payload := make([]byte, 48<<20)
	rand.Read(payload)
	os.WriteFile(filepath.Join(files, "movie.bin"), payload, 0o644)

	fs, err := engine.New(&engine.Config{Backend: "local", LocalRoot: filepath.Join(dir, "store"), Crypt: crypt.Options{Password: "pw"}})
	if err != nil {
		t.Fatal(err)
	}
	tm, err := engine.NewManager(filepath.Join(dir, "state"), files)
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{Transfers: tm, Auth: func(tok string) bool { return tok == "ok" }}
	srv.SetFS(fs)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go tm.Run(ctx)
	tr, err := tm.Add(engine.Transfer{Kind: engine.KindUpload, Local: "movie.bin", Remote: ""})
	if err != nil {
		t.Fatal(err)
	}
	for done := false; !done; time.Sleep(10 * time.Millisecond) {
		for _, item := range tm.List() {
			done = done || (item.ID == tr.ID && item.State == engine.StateDone)
		}
	}
	cr := &openCountingRemote{Remote: fs.R}
	fs.R = cr
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	get := func(from int64) *http.Response {
		req, _ := http.NewRequest("GET", ts.URL+"/api/file?path=movie.bin&sid=abcd1234", nil)
		req.Header.Set("Authorization", "Bearer ok")
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", from))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	const mib = 1 << 20
	resp := get(mib)
	if _, err := io.ReadFull(resp.Body, make([]byte, mib)); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	ts.CloseClientConnections()
	time.Sleep(300 * time.Millisecond)
	opens := cr.opens.Load()

	resp = get(2 * mib)
	got, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil || !bytes.Equal(got, payload[2*mib:]) {
		t.Fatalf("follow-up range: err=%v len=%d", err, len(got))
	}
	if n := cr.opens.Load() - opens; n != 0 {
		t.Fatalf("follow-up range opened the remote %d times", n)
	}
}
