package remote

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A server that offers HTTP/2 is still spoken to in HTTP/1.1.
func TestHTTP1Transport(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(r.Proto))
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	tr := http1Transport()
	if tr.TLSClientConfig.ClientSessionCache == nil {
		t.Fatal("expected TLS ClientSessionCache enabled for HTTP/1.1 session resumption")
	}
	if tr.ReadBufferSize < 64<<10 {
		t.Fatalf("ReadBufferSize = %d, want >= 64 KiB", tr.ReadBufferSize)
	}
	tr.TLSClientConfig.RootCAs = srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	resp, err := (&http.Client{Transport: tr}).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.Proto != "HTTP/1.1" {
		t.Fatalf("spoke %s", resp.Proto)
	}
}

func TestDriveNetTimingAndCloseIdle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusPartialContent)
		w.Write([]byte("hello world"))
	}))
	defer srv.Close()

	tokJSON, _ := json.Marshal(map[string]any{
		"access_token":  "test-access",
		"refresh_token": "test-refresh",
		"expiry":        time.Now().Add(time.Hour).Format(time.RFC3339),
	})
	d, err := NewDrive(DriveConfig{
		ClientID: "cid",
		Token:    tokJSON,
		APIBase:  srv.URL,
	})
	if err != nil {
		t.Fatal(err)
	}

	openOnce := func() *NetTiming {
		ctx, nt := WithNetTiming(WithParallelHTTP(context.Background()))
		rc, err := d.Open(ctx, "file1", 0, 5)
		if err != nil {
			t.Fatal(err)
		}
		io.Copy(io.Discard, rc)
		rc.Close()
		return nt
	}

	nt1 := openOnce()
	if !nt1.Recorded || nt1.Proto != "HTTP/1.1" || nt1.Reused {
		t.Fatalf("first open timing unexpected: %+v", *nt1)
	}

	nt2 := openOnce()
	if !nt2.Recorded || !nt2.Reused {
		t.Fatalf("second open should reuse keep-alive conn: %+v", *nt2)
	}

	d.CloseIdleConnections()
	nt3 := openOnce()
	if !nt3.Recorded || nt3.Reused {
		t.Fatalf("open after CloseIdleConnections should not reuse conn: %+v", *nt3)
	}
}
