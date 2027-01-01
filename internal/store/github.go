package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var repoRe = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$`)

// gitHub keeps each version as a GitHub Release tagged <app>@<version>. Channel pointers are
// assets of one release per app, tagged channels/<app>, named <channel>.<seq>.json. A new
// pointer is uploaded beside the old one, so there is never a moment without a valid pointer.
type gitHub struct {
	api   string // https://api.github.com/repos/owner/repo
	token string
	c     *http.Client

	// Servers ask the same question every minute. Unchanged answers are free with an ETag,
	// which matters because all servers sharing a token share one hourly limit.
	mu      sync.Mutex
	seen    map[string]seenRelease
	pointer map[int64][]byte
	pause   time.Time // set when GitHub asks us to slow down
}

type seenRelease struct {
	etag string
	r    ghRelease
}

func newGitHub(repo, token string) (*gitHub, error) {
	if !repoRe.MatchString(repo) {
		return nil, fmt.Errorf("github store %q: want owner/repo", repo)
	}
	return &gitHub{api: "https://api.github.com/repos/" + repo, token: token, c: client()}, nil
}

type ghAsset struct {
	ID      int64     `json:"id"`
	Name    string    `json:"name"`
	State   string    `json:"state"`
	Created time.Time `json:"created_at"`
}

type ghRelease struct {
	ID        int64     `json:"id"`
	UploadURL string    `json:"upload_url"`
	Draft     bool      `json:"draft"`
	Assets    []ghAsset `json:"assets"`
}

func (g *gitHub) call(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	resp, err := send(ctx, g.c, method, g.api+path, g.token, map[string]string{
		"Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28",
	}, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxDocument)).Decode(out)
}

func versionTag(app, version string) string { return app + "@" + version }
func channelTag(app string) string          { return "channels/" + app }

func (g *gitHub) release(ctx context.Context, tag string) (ghRelease, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if time.Now().Before(g.pause) {
		return ghRelease{}, &rateLimited{g.pause}
	}
	header := map[string]string{"Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28"}
	last := g.seen[tag]
	if last.etag != "" {
		header["If-None-Match"] = last.etag
	}
	resp, err := send(ctx, g.c, http.MethodGet, g.api+"/releases/tags/"+url.PathEscape(tag), g.token, header, nil)
	if err != nil {
		if limit := (*rateLimited)(nil); errors.As(err, &limit) {
			g.pause = limit.until
		}
		return ghRelease{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return last.r, nil
	}
	var r ghRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDocument)).Decode(&r); err != nil {
		return r, err
	}
	if g.seen == nil {
		g.seen = map[string]seenRelease{}
	}
	g.seen[tag] = seenRelease{resp.Header.Get("ETag"), r}
	return r, nil
}

func (g *gitHub) asset(ctx context.Context, id int64) (io.ReadCloser, error) {
	resp, err := send(ctx, g.c, http.MethodGet, fmt.Sprintf("%s/releases/assets/%d", g.api, id), g.token,
		map[string]string{"Accept": "application/octet-stream"}, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (g *gitHub) Artifact(ctx context.Context, app, version, file string) (io.ReadCloser, error) {
	r, err := g.release(ctx, versionTag(app, version))
	if err != nil {
		return nil, err
	}
	for _, a := range r.Assets {
		if a.Name == file && a.State == "uploaded" {
			return g.asset(ctx, a.ID)
		}
	}
	return nil, fmt.Errorf("%s in %s: %w", file, versionTag(app, version), ErrNotFound)
}

func (g *gitHub) Manifest(ctx context.Context, app, version string) ([]byte, error) {
	return readAll(g.Artifact(ctx, app, version, "manifest.json"))
}

type pointerAsset struct {
	id, seq int64
}

// pointers lists a channel's pointers, newest first.
func pointers(r ghRelease, channel string) (out []pointerAsset) {
	for _, a := range r.Assets {
		name, ok := strings.CutPrefix(a.Name, channel+".")
		if !ok || a.State != "uploaded" {
			continue
		}
		if seq, err := strconv.ParseInt(strings.TrimSuffix(name, ".json"), 10, 64); err == nil {
			out = append(out, pointerAsset{a.ID, seq})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].seq > out[j].seq })
	return out
}

func (g *gitHub) Pointer(ctx context.Context, app, channel string) ([]byte, error) {
	r, err := g.release(ctx, channelTag(app))
	if err != nil {
		return nil, err
	}
	ps := pointers(r, channel)
	if len(ps) == 0 {
		return nil, fmt.Errorf("channel %s: %w", channel, ErrNotFound)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if doc, ok := g.pointer[ps[0].id]; ok { // an uploaded asset never changes
		return doc, nil
	}
	doc, err := readAll(g.asset(ctx, ps[0].id))
	if err == nil {
		g.pointer = map[int64][]byte{ps[0].id: doc}
	}
	return doc, err
}

func (g *gitHub) upload(ctx context.Context, r ghRelease, name string, body io.Reader) error {
	base, _, _ := strings.Cut(r.UploadURL, "{")
	resp, err := send(ctx, g.c, http.MethodPost, base+"?name="+url.QueryEscape(name), g.token,
		map[string]string{"Content-Type": "application/octet-stream"}, body)
	if err != nil {
		return fmt.Errorf("upload %s: %w", name, err)
	}
	defer resp.Body.Close()
	var got ghAsset
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxDocument)).Decode(&got); err != nil {
		return fmt.Errorf("upload %s: %w", name, err)
	}
	if got.Name != name { // GitHub renames what it does not like, and servers would never find it
		return fmt.Errorf("GitHub stored %s as %s; use a simpler app name or version", name, got.Name)
	}
	return nil
}

// Publish uploads to a draft, which servers cannot see, and reveals it once it is complete.
func (g *gitHub) Publish(ctx context.Context, app, version string, manifest []byte, files []string) (err error) {
	tag := versionTag(app, version)
	if _, err := g.release(ctx, tag); err == nil {
		return ErrExists
	} else if !errors.Is(err, ErrNotFound) {
		return err
	}
	var r ghRelease
	if err := g.call(ctx, http.MethodPost, "/releases", map[string]any{
		"tag_name": tag, "name": app + " " + version, "draft": true, "prerelease": strings.Contains(version, "-"),
	}, &r); err != nil {
		return err
	}
	path := fmt.Sprintf("/releases/%d", r.ID)
	private := true // still a draft for certain, so safe to delete
	defer func() {
		if err != nil && private {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_ = g.call(ctx, http.MethodDelete, path, nil, nil)
		}
	}()
	for _, name := range files {
		f, err := os.Open(name)
		if err != nil {
			return err
		}
		err = g.upload(ctx, r, filepath.Base(name), f)
		f.Close()
		if err != nil {
			return err
		}
	}
	if err := g.upload(ctx, r, "manifest.json", bytes.NewReader(manifest)); err != nil {
		return err
	}
	private = false
	err = g.call(ctx, http.MethodPatch, path, map[string]any{"draft": false}, nil)
	if err == nil {
		return nil
	}
	// The answer may have been lost after GitHub did the work. Look before drawing conclusions.
	var now ghRelease
	if look := g.call(ctx, http.MethodGet, path, nil, &now); look != nil {
		return fmt.Errorf("GitHub did not confirm the release; run publish again to finish it: %w", err)
	}
	if private = now.Draft; private {
		return err
	}
	return nil
}

const keepPointers = 5

// SetPointer relies on GitHub refusing two assets with one name: of two publishers that saw the
// same pointer, both try to upload the next number, and only one can.
func (g *gitHub) SetPointer(ctx context.Context, app, channel string, _ []byte, seq int64, data []byte) error {
	r, err := g.release(ctx, channelTag(app))
	if errors.Is(err, ErrNotFound) {
		err = g.call(ctx, http.MethodPost, "/releases", map[string]any{
			"tag_name": channelTag(app), "name": app + " channels", "prerelease": true,
			"body": "Signed channel pointers. Managed by slipway; do not edit.",
		}, &r)
	}
	if err != nil {
		return err
	}
	// The name alone is not enough: once an old pointer is tidied away, its name is free again.
	if now := pointers(r, channel); len(now) > 0 && now[0].seq >= seq {
		return ErrConflict
	}
	name := fmt.Sprintf("%s.%d.json", channel, seq)
	for _, a := range r.Assets { // left behind by an upload that was cut off
		if a.Name == name && a.State != "uploaded" && time.Since(a.Created) > 5*time.Minute {
			_ = g.call(ctx, http.MethodDelete, fmt.Sprintf("/releases/assets/%d", a.ID), nil, nil)
		}
	}
	if err := g.upload(ctx, r, name, bytes.NewReader(data)); err != nil {
		return err
	}
	// Tidying up is best effort: the new pointer is already live.
	if old := pointers(r, channel); len(old) >= keepPointers {
		for _, p := range old[keepPointers-1:] {
			_ = g.call(ctx, http.MethodDelete, fmt.Sprintf("/releases/assets/%d", p.id), nil, nil)
		}
	}
	return nil
}
