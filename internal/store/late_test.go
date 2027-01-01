package store

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLatePublisher(t *testing.T) {
	ctx := context.Background()
	g := &fakeGitHub{releases: map[int64]*fakeRelease{}, blobs: map[int64][]byte{}}
	g.cdn = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.leaked = g.leaked || r.Header.Get("Authorization") != ""
		var id int64
		scan(r.URL.Path, "/%d", &id)
		w.Write(g.blobs[id])
	}))
	defer g.cdn.Close()
	// A different host name, as with GitHub's real download servers.
	g.cdn.URL = strings.Replace(g.cdn.URL, "127.0.0.1", "localhost", 1)
	api := httptest.NewServer(g)
	defer api.Close()
	g.self = api.URL
	s := &gitHub{api: api.URL + "/repos/o/r", token: "tok", c: client()}

	file := filepath.Join(t.TempDir(), "a.tar.gz")
	os.WriteFile(file, []byte("archive"), 0o644)

	g.failUpload = "manifest.json"
	if err := s.Publish(ctx, "web", "1.0.0", []byte("m"), []string{file}); err == nil {
		t.Fatal("a failed upload was reported as success")
	}
	if len(g.releases) != 0 {
		t.Error("a half-finished release was left behind")
	}
	g.failUpload = ""
	if err := s.Publish(ctx, "web", "1.0.0", []byte("m"), []string{file}); err != nil {
		t.Fatal(err)
	}
	if err := s.Publish(ctx, "web", "1.0.0", []byte("m2"), []string{file}); !errors.Is(err, ErrExists) {
		t.Errorf("republishing: %v", err)
	}
	if b, err := s.Manifest(ctx, "web", "1.0.0"); err != nil || string(b) != "m" {
		t.Errorf("manifest %q %v", b, err)
	}
	if b, err := readAll(s.Artifact(ctx, "web", "1.0.0", "a.tar.gz")); err != nil || string(b) != "archive" {
		t.Errorf("artifact %q %v", b, err)
	}
	if _, err := s.Pointer(ctx, "web", "stable"); !errors.Is(err, ErrNotFound) {
		t.Errorf("missing pointer: %v", err)
	}
	for seq := int64(1); seq <= 12; seq++ { // 9 -> 10 must sort as numbers, not text
		if err := s.SetPointer(ctx, "web", "stable", nil, seq, fmt.Appendf(nil, "p%d", seq)); err != nil {
			t.Fatal(err)
		}
		if b, err := s.Pointer(ctx, "web", "stable"); err != nil || string(b) != fmt.Sprintf("p%d", seq) {
			t.Fatalf("pointer after %d: %q %v", seq, b, err)
		}
	}
	for _, rel := range g.releases {
		if rel.tag == "channels/web" && len(rel.Assets) != keepPointers {
			t.Errorf("%d pointers kept, want %d", len(rel.Assets), keepPointers)
		}
	}
	if err := s.SetPointer(ctx, "web", "stable", nil, 12, []byte("late")); !errors.Is(err, ErrConflict) {
		t.Errorf("a second publisher overwrote pointer 12: %v", err)
	}
	if err := s.SetPointer(ctx, "web", "stable", []byte("p1"), 2, []byte("late")); err == nil {
		t.Error("late write succeeded while p12 remained live")
	}
	if b, err := s.Pointer(ctx, "web", "stable"); err != nil || string(b) != "p12" {
		t.Fatal(err, string(b))
	}
	g.unchanged = 0
	for range 3 {
		if b, err := s.Pointer(ctx, "web", "stable"); err != nil || string(b) != "p12" {
			t.Errorf("polling: %q %v", b, err)
		}
	}
	if g.unchanged != 3 {
		t.Errorf("polling an unchanged channel used up the rate limit (%d of 3 were free)", g.unchanged)
	}
	g.losePatch = true
	if err := s.Publish(ctx, "web", "2.0.0", []byte("m"), []string{file}); err != nil {
		t.Errorf("release went live but was reported as failed: %v", err)
	}
	if _, err := s.Manifest(ctx, "web", "2.0.0"); err != nil {
		t.Errorf("a live release was deleted: %v", err)
	}
	g.limited = true
	if _, err := s.Pointer(ctx, "web", "stable"); err == nil || !strings.Contains(err.Error(), "rate limit") {
		t.Errorf("rate limit: %v", err)
	}
	g.limited = false
	if _, err := s.Pointer(ctx, "web", "stable"); err == nil {
		t.Error("kept asking while GitHub said to wait")
	}
	if g.leaked {
		t.Error("the token was sent to the download host")
	}
}
