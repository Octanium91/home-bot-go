// Package update looks for a newer release of the bot on GitHub: the latest
// release of the repository the running build came from (a fork's release
// pipeline stamps its own, buildinfo.Repository) and the changelog of that
// release, so the owner can be told what a new build brings in their
// language. It asks only when the owner turned it on (internal/telegram,
// ℹ️ About): two requests, to api.github.com and raw.githubusercontent.com,
// with nothing about the home in them.
package update

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/changelog"
)

const (
	// DefaultRepository is where the releases are when the build does not
	// say (a local build).
	DefaultRepository = "https://github.com/Octanium91/home-bot-go"

	requestTimeout = 20 * time.Second
	// maxBody bounds an answer: the changelog is tens of kilobytes.
	maxBody = 4 << 20
	// changelogPath is the changelog in the repository.
	changelogPath = "internal/changelog/changelog.json"
)

// ErrNotGitHub: the repository of the build is not on github.com, so there
// is nothing to ask.
var ErrNotGitHub = errors.New("update: the repository is not on github.com")

// tagPattern is the tag of a release of the pipeline.
var tagPattern = regexp.MustCompile(`^build-(\d+)$`)

// Release is the latest release of the repository.
type Release struct {
	// Number is the build number ("57"), Tag its tag ("build-57").
	Number string
	Tag    string
	// URL is the page of the release.
	URL       string
	Published time.Time
	// Entries are the changelog of the release, newest first.
	Entries []changelog.Entry
}

// Newer reports whether the release is a later build than number (a
// release build's number; false when either does not parse).
func (r Release) Newer(number string) bool {
	a, err1 := strconv.Atoi(r.Number)
	b, err2 := strconv.Atoi(number)
	return err1 == nil && err2 == nil && a > b
}

// Checker asks GitHub for the latest release.
type Checker struct {
	owner, repo string
	http        *http.Client
	// api and raw are the addresses of the GitHub API and of the files of
	// a repository (tests swap them).
	api, raw string
}

// New returns a checker of the releases of repository, the web address of
// a repository on github.com ("" is DefaultRepository).
func New(repository string) (*Checker, error) {
	if repository == "" {
		repository = DefaultRepository
	}
	u, err := url.Parse(repository)
	if err != nil || !strings.EqualFold(u.Host, "github.com") {
		return nil, ErrNotGitHub
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return nil, ErrNotGitHub
	}
	return &Checker{
		owner: parts[0], repo: strings.TrimSuffix(parts[1], ".git"),
		http: &http.Client{Timeout: requestTimeout},
		api:  "https://api.github.com", raw: "https://raw.githubusercontent.com",
	}, nil
}

// Latest returns the latest release with its changelog.
func (c *Checker) Latest(ctx context.Context) (Release, error) {
	var rel struct {
		TagName     string    `json:"tag_name"`
		HTMLURL     string    `json:"html_url"`
		PublishedAt time.Time `json:"published_at"`
	}
	data, err := c.get(ctx, fmt.Sprintf("%s/repos/%s/%s/releases/latest", c.api, c.owner, c.repo), true)
	if err != nil {
		return Release{}, err
	}
	if err := json.Unmarshal(data, &rel); err != nil {
		return Release{}, fmt.Errorf("update: the release: %w", err)
	}
	m := tagPattern.FindStringSubmatch(rel.TagName)
	if m == nil {
		return Release{}, fmt.Errorf("update: the latest release %q is not a build of the pipeline", rel.TagName)
	}
	data, err = c.get(ctx, fmt.Sprintf("%s/%s/%s/%s/%s", c.raw, c.owner, c.repo, url.PathEscape(rel.TagName), changelogPath), false)
	if err != nil {
		return Release{}, err
	}
	entries, err := changelog.Parse(data)
	if err != nil {
		return Release{}, fmt.Errorf("update: the changelog of %s: %w", rel.TagName, err)
	}
	return Release{Number: m[1], Tag: rel.TagName, URL: rel.HTMLURL, Published: rel.PublishedAt, Entries: entries}, nil
}

func (c *Checker) get(ctx context.Context, u string, api bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	// GitHub refuses a request without a User-Agent.
	req.Header.Set("User-Agent", "home-bot-go")
	if api {
		req.Header.Set("Accept", "application/vnd.github+json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, fmt.Errorf("update: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("update: %s answered %s", req.URL.Host, resp.Status)
	}
	return data, nil
}
