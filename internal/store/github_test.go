package store

import (
	"context"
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
	var id int64
	switch {
	case r.Method == "GET" && strings.HasPrefix(path, "/releases/tags/"):
		tag, _ := url.PathUnescape(strings.TrimPrefix(path, "/releases/tags/"))
		for _, rel := range g.releases {
			if rel.tag == tag && !rel.draft {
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
		rel := &fakeRelease{ghRelease{ID: g.next, UploadURL: fmt.Sprintf("%s/upload/%d{?name,label}", g.self, g.next)}, in.Tag, in.Draft}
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
		g.next++
		g.blobs[g.next] = b
		g.releases[id].Assets = append(g.releases[id].Assets, ghAsset{g.next, name, "uploaded"})
		w.WriteHeader(201)
	case r.Method == "PATCH" && scan(path, "/releases/%d", &id):
		g.releases[id].draft = false
	case r.Method == "DELETE" && scan(path, "/releases/assets/%d", &id):
		for _, rel := range g.releases {
			for i, a := range rel.Assets {
				if a.ID == id {
					rel.Assets = append(rel.Assets[:i:i], rel.Assets[i+1:]...)
				}
			}
		}
		w.WriteHeader(204)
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
	s := &gitHub{api.URL + "/repos/o/r", "tok", client()}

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
		if err := s.SetPointer(ctx, "web", "stable", seq, fmt.Appendf(nil, "p%d", seq)); err != nil {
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
	if g.leaked {
		t.Error("the token was sent to the download host")
	}
}

func TestNoTokenOverPlainHTTP(t *testing.T) {
	if _, err := Open("http://example.com/x", "tok"); err == nil {
		t.Error("token would be sent unencrypted")
	}
}
