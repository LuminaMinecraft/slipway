// Package store is where releases live. A store is never trusted: everything read from it is
// checked against a signature by the caller.
package store

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var (
	ErrNotFound = errors.New("not found")
	ErrExists   = errors.New("version is already published")
)

const maxDocument = 4 << 20

// Reader is all a server needs.
type Reader interface {
	Pointer(ctx context.Context, app, channel string) ([]byte, error)
	Manifest(ctx context.Context, app, version string) ([]byte, error)
	Artifact(ctx context.Context, app, version, file string) (io.ReadCloser, error)
}

// Store can also publish. Publish must be all-or-nothing and must never replace a version.
type Store interface {
	Reader
	Publish(ctx context.Context, app, version string, manifest []byte, files []string) error
	SetPointer(ctx context.Context, app, channel string, seq int64, data []byte) error
}

// Open understands "github:owner/repo", "dir:/path" and, read-only, "https://host/path".
func Open(spec, token string) (Reader, error) {
	switch {
	case strings.HasPrefix(spec, "github:"):
		return newGitHub(strings.TrimPrefix(spec, "github:"), token)
	case strings.HasPrefix(spec, "dir:"):
		return Dir(strings.TrimPrefix(spec, "dir:")), nil
	case strings.HasPrefix(spec, "https://"), strings.HasPrefix(spec, "http://"):
		return newHTTP(spec, token)
	}
	return nil, fmt.Errorf("store %q: want github:owner/repo, dir:/path or https://host/path", spec)
}

// OpenWritable is Open for publishing.
func OpenWritable(spec, token string) (Store, error) {
	r, err := Open(spec, token)
	if err != nil {
		return nil, err
	}
	s, ok := r.(Store)
	if !ok {
		return nil, fmt.Errorf("store %q is read-only; publish to the directory it serves instead", spec)
	}
	return s, nil
}

// Dir is a directory: a shared disk, a synced folder, or the root of any static web server.
//
//	<app>/channels/<channel>.json
//	<app>/releases/<version>/manifest.json and the archives next to it
type Dir string

func (d Dir) read(parts ...string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(append([]string{string(d)}, parts...)...))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return b, err
}

func (d Dir) Pointer(_ context.Context, app, channel string) ([]byte, error) {
	return d.read(app, "channels", channel+".json")
}

func (d Dir) Manifest(_ context.Context, app, version string) ([]byte, error) {
	return d.read(app, "releases", version, "manifest.json")
}

func (d Dir) Artifact(_ context.Context, app, version, file string) (io.ReadCloser, error) {
	f, err := os.Open(filepath.Join(string(d), app, "releases", version, file))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return f, err
}

func (d Dir) Publish(_ context.Context, app, version string, manifest []byte, files []string) error {
	parent := filepath.Join(string(d), app, "releases")
	final := filepath.Join(parent, version)
	if _, err := os.Stat(final); err == nil {
		return ErrExists
	}
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp(parent, ".publish-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := os.Chmod(tmp, 0o755); err != nil {
		return err
	}
	for _, f := range files {
		if err := copyFile(f, filepath.Join(tmp, filepath.Base(f))); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(tmp, "manifest.json"), manifest, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, final)
}

func (d Dir) SetPointer(_ context.Context, app, channel string, _ int64, data []byte) error {
	dir := filepath.Join(string(d), app, "channels")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp := filepath.Join(dir, "."+channel+".tmp")
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, channel+".json"))
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	return errors.Join(err, out.Close())
}

// httpStore reads a Dir layout over the web.
type httpStore struct {
	base  *url.URL
	token string
	c     *http.Client
}

func newHTTP(base, token string) (*httpStore, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	if token != "" && u.Scheme != "https" && !loopback(u.Hostname()) {
		return nil, errors.New("refusing to send a token over plain http")
	}
	return &httpStore{u, token, client()}, nil
}

func loopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || ip != nil && ip.IsLoopback()
}

func (s *httpStore) Pointer(ctx context.Context, app, channel string) ([]byte, error) {
	return readAll(s.get(ctx, app, "channels", channel+".json"))
}

func (s *httpStore) Manifest(ctx context.Context, app, version string) ([]byte, error) {
	return readAll(s.get(ctx, app, "releases", version, "manifest.json"))
}

func (s *httpStore) Artifact(ctx context.Context, app, version, file string) (io.ReadCloser, error) {
	return s.get(ctx, app, "releases", version, file)
}

func (s *httpStore) get(ctx context.Context, parts ...string) (io.ReadCloser, error) {
	resp, err := send(ctx, s.c, http.MethodGet, s.base.JoinPath(parts...).String(), s.token, nil, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// client has no overall timeout, which would cut off large downloads. Slow servers are caught by
// the header timeout and by the idle timeout in send instead.
func client() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: t}
}

const idleTimeout = 60 * time.Second

// send makes a request. The token goes only to the URL the operator configured: net/http drops
// the Authorization header when a redirect leaves that host.
func send(ctx context.Context, c *http.Client, method, url, token string, header map[string]string, body io.Reader) (*http.Response, error) {
	ctx, cancel := context.WithCancel(ctx)
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		cancel()
		return nil, err
	}
	if f, ok := body.(*os.File); ok {
		if info, err := f.Stat(); err == nil {
			req.ContentLength = info.Size()
		}
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &idleBody{ReadCloser: resp.Body, cancel: cancel, timer: time.AfterFunc(idleTimeout, cancel)}
	if resp.StatusCode/100 == 2 {
		return resp, nil
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	switch resp.StatusCode {
	case http.StatusNotFound:
		return nil, fmt.Errorf("%s %s: %w", method, req.URL.Path, ErrNotFound)
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("%s %s: HTTP %d, check the token and its permissions: %s", method, req.URL.Path, resp.StatusCode, msg)
	}
	return nil, fmt.Errorf("%s %s: HTTP %d: %s", method, req.URL.Path, resp.StatusCode, msg)
}

type idleBody struct {
	io.ReadCloser
	cancel context.CancelFunc
	timer  *time.Timer
}

func (b *idleBody) Read(p []byte) (int, error) {
	b.timer.Reset(idleTimeout)
	return b.ReadCloser.Read(p)
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	defer b.cancel()
	return b.ReadCloser.Close()
}

func readAll(r io.ReadCloser, err error) ([]byte, error) {
	if err != nil {
		return nil, err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, maxDocument+1))
	if err == nil && len(b) > maxDocument {
		err = errors.New("document is too large")
	}
	return b, err
}
