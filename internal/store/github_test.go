package store

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fakeGitHub implements the parts of the Releases API that slipway uses.
type fakeGitHub struct {
	mu         sync.Mutex
	next       int64
	releases   map[int64]*fakeRelease
	blobs      map[int64][]byte
	cdn        *httptest.Server
	leaked     bool
	failUpload string
	losePatch  bool // do the work, then answer 504
	limited    bool
	unchanged  int // number of 304 answers
	self       string
}

type fakeRelease struct {
	ghRelease
	tag   string
	draft bool
}

func (g *fakeGitHub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer tok" {
		w.WriteHeader(401)
		return
	}
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/repos/o/r")
	if g.limited {
		w.Header().Set("Retry-After", "120")
		w.WriteHeader(403)
		return
	}
	var id int64
	switch {
	case r.Method == "GET" && strings.HasPrefix(path, "/releases/tags/"):
		tag, _ := url.PathUnescape(strings.TrimPrefix(path, "/releases/tags/"))
		for _, rel := range g.releases {
			if rel.tag == tag && !rel.draft {
				b, _ := json.Marshal(rel.ghRelease)
				etag := fmt.Sprintf(`"%x"`, sha256.Sum256(b))
				if r.Header.Get("If-None-Match") == etag {
					g.unchanged++
					w.WriteHeader(304)
					return
				}
				w.Header().Set("ETag", etag)
				json.NewEncoder(w).Encode(rel.ghRelease)
				return
			}
		}
		w.WriteHeader(404)
	case r.Method == "POST" && path == "/releases":
		var in struct {
			Tag   string `json:"tag_name"`
			Draft bool   `json:"draft"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		g.next++
		rel := &fakeRelease{ghRelease{ID: g.next, Draft: in.Draft, UploadURL: fmt.Sprintf("%s/upload/%d{?name,label}", g.self, g.next)}, in.Tag, in.Draft}
		g.releases[g.next] = rel
		json.NewEncoder(w).Encode(rel.ghRelease)
	case r.Method == "POST" && scan(path, "/upload/%d", &id):
		name := r.URL.Query().Get("name")
		if name == g.failUpload {
			w.WriteHeader(502)
			return
		}
		b, _ := io.ReadAll(r.Body)
		if r.ContentLength != int64(len(b)) {
			w.WriteHeader(411) // GitHub needs a length
			return
		}
		for _, a := range g.releases[id].Assets {
			if a.Name == name {
				w.WriteHeader(422)
				io.WriteString(w, `{"message":"Validation Failed","errors":[{"resource":"ReleaseAsset","code":"already_exists","field":"name"}]}`)
				return
			}
		}
		g.next++
		g.blobs[g.next] = b
		a := ghAsset{ID: g.next, Name: name, State: "uploaded"}
		g.releases[id].Assets = append(g.releases[id].Assets, a)
		w.WriteHeader(201)
		json.NewEncoder(w).Encode(a)
	case r.Method == "PATCH" && scan(path, "/releases/%d", &id):
		g.releases[id].draft, g.releases[id].Draft = false, false
		if g.losePatch {
			w.WriteHeader(504)
		}
	case r.Method == "DELETE" && scan(path, "/releases/assets/%d", &id):
		for _, rel := range g.releases {
			for i, a := range rel.Assets {
				if a.ID == id {
					rel.Assets = append(rel.Assets[:i:i], rel.Assets[i+1:]...)
				}
			}
		}
		w.WriteHeader(204)
	case r.Method == "GET" && scan(path, "/releases/%d", &id):
		json.NewEncoder(w).Encode(g.releases[id].ghRelease)
	case r.Method == "DELETE" && scan(path, "/releases/%d", &id):
		delete(g.releases, id)
		w.WriteHeader(204)
	case r.Method == "GET" && scan(path, "/releases/assets/%d", &id):
		http.Redirect(w, r, fmt.Sprintf("%s/%d", g.cdn.URL, id), http.StatusFound)
	default:
		w.WriteHeader(500)
	}
}

func scan(path, format string, id *int64) bool {
	n, _ := fmt.Sscanf(path, format, id)
	return n == 1
}

func TestGitHub(t *testing.T) {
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

func TestNoTokenOverPlainHTTP(t *testing.T) {
	if _, err := Open("http://example.com/x", "tok"); err == nil {
		t.Error("token would be sent unencrypted")
	}
}
