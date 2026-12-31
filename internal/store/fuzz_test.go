package store

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// The local endpoint deliberately emits malformed HTTP documents and adverse status codes.
func FuzzHTTPStoreResponses(f *testing.F) {
	for _, s := range []string{"{}", "not json", "", "truncated", "oversized", "slow", "redirect", "500", "duplicate", "wrong type"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, mode string) {
		if len(mode) > 128 {
			return
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch mode {
			case "slow":
				time.Sleep(40 * time.Millisecond)
				_, _ = w.Write([]byte("{}"))
			case "never":
				<-r.Context().Done()
			case "redirect":
				http.Redirect(w, r, "/target", http.StatusFound)
			case "500":
				w.WriteHeader(500)
			case "oversized":
				w.Header().Set("Content-Length", fmt.Sprint(maxDocument+32))
				_, _ = w.Write(make([]byte, maxDocument+32))
			case "truncated":
				w.Header().Set("Content-Length", "100")
				_, _ = w.Write([]byte("{}"))
			case "wrong length":
				w.Header().Set("Content-Length", "1")
				_, _ = w.Write([]byte("{}"))
			case "drop":
				panic(http.ErrAbortHandler)
			case "duplicate":
				_, _ = w.Write([]byte(`{"schema":1,"schema":2}`))
			case "wrong type":
				_, _ = w.Write([]byte(`{"schema":[]}`))
			default:
				_, _ = w.Write([]byte(mode))
			}
		}))
		defer srv.Close()
		s, err := newHTTP(srv.URL, "")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
		defer cancel()
		done := make(chan struct{})
		go func() { defer close(done); _, _ = s.Manifest(ctx, "app", "1.0.0") }()
		select {
		case <-done:
		case <-ctx.Done():
			t.Fatal("request did not honor deadline")
		}
	})
}
