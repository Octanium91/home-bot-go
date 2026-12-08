package update

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

const testChangelog = `[
  {"id": 31, "date": "2026-12-09", "lines": {"en": ["New"], "uk": ["Нове"], "ru": ["Новое"]}},
  {"id": 30, "date": "2026-12-08", "lines": {"en": ["Old"], "uk": ["Старе"], "ru": ["Старое"]}}
]`

// TestLatest: the latest release, its number and its changelog, with the
// User-Agent GitHub wants.
func TestLatest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") == "" {
			http.Error(w, "no agent", http.StatusForbidden)
			return
		}
		switch r.URL.Path {
		case "/repos/someone/home-bot-go/releases/latest":
			w.Write([]byte(`{"tag_name":"build-57","html_url":"https://github.com/someone/home-bot-go/releases/tag/build-57","published_at":"2026-12-09T10:00:00Z"}`))
		case "/someone/home-bot-go/build-57/internal/changelog/changelog.json":
			w.Write([]byte(testChangelog))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	c, err := New("https://github.com/someone/home-bot-go")
	if err != nil {
		t.Fatal(err)
	}
	c.api, c.raw = srv.URL, srv.URL
	rel, err := c.Latest(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rel.Number != "57" || rel.Tag != "build-57" || rel.URL == "" || rel.Published.IsZero() {
		t.Errorf("release = %+v", rel)
	}
	if len(rel.Entries) != 2 || rel.Entries[0].ID != 31 {
		t.Errorf("entries = %+v", rel.Entries)
	}
	if !rel.Newer("55") || rel.Newer("57") || rel.Newer("60") || rel.Newer("") {
		t.Error("Newer compares the build numbers wrongly")
	}
}

// TestLatestRefused: a tag that is not a build, a missing changelog or an
// error status is an error.
func TestLatestRefused(t *testing.T) {
	tag := "v1.0"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/releases/latest" {
			w.Write([]byte(`{"tag_name":"` + tag + `"}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c, _ := New("https://github.com/o/r")
	c.api, c.raw = srv.URL, srv.URL
	if _, err := c.Latest(context.Background()); err == nil {
		t.Error("a tag that is not a build passed")
	}
	tag = "build-3"
	if _, err := c.Latest(context.Background()); err == nil {
		t.Error("a release without its changelog passed")
	}
}

// TestNew: only a repository on github.com.
func TestNew(t *testing.T) {
	if c, err := New(""); err != nil || c.owner != "Octanium91" || c.repo != "home-bot-go" {
		t.Errorf("default = %+v, %v", c, err)
	}
	if c, err := New("https://github.com/a/b.git"); err != nil || c.repo != "b" {
		t.Errorf(".git = %+v, %v", c, err)
	}
	for _, bad := range []string{"https://gitlab.com/a/b", "https://github.com/a", "::"} {
		if _, err := New(bad); !errors.Is(err, ErrNotGitHub) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
