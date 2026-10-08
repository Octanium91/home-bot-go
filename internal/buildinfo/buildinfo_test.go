package buildinfo

import (
	"testing"
	"time"
)

func noVCS() vcs { return vcs{} }

func TestRelease(t *testing.T) {
	i := get("7301401f0c2b9e8d", "42", "2026-10-08T10:15:00Z", "octanium91", "https://github.com/Octanium91/home-bot-go/", noVCS)
	if !i.Release || i.ShortCommit() != "7301401" || i.Number != "42" || i.BuiltBy != "octanium91" {
		t.Fatalf("info = %+v", i)
	}
	if want := time.Date(2026, 10, 8, 10, 15, 0, 0, time.UTC); !i.Date.Equal(want) {
		t.Errorf("date = %v", i.Date)
	}
	if got := i.CommitURL(); got != "https://github.com/Octanium91/home-bot-go/commit/7301401f0c2b9e8d" {
		t.Errorf("CommitURL = %q", got)
	}
	if i.GoVersion == "" || i.Platform == "" || i.Started.IsZero() {
		t.Errorf("runtime = %+v", i)
	}
}

// TestLocal: without the stamps of the pipeline it is no release; what Go
// knows of the checkout fills the commit and the date in.
func TestLocal(t *testing.T) {
	none := get("", "", "", "", "", noVCS)
	if none.Release || none.Commit != "" || !none.Date.IsZero() || none.CommitURL() != "" || none.ShortCommit() != "" {
		t.Errorf("nothing known = %+v", none)
	}
	at := time.Date(2026, 10, 7, 20, 0, 0, 0, time.UTC)
	checkout := func() vcs { return vcs{revision: "abcdef0123456789", time: at, modified: true} }
	local := get("", "", "not a date", "dev", "", checkout)
	if local.Release || local.ShortCommit() != "abcdef0" || !local.Modified || !local.Date.Equal(at) || local.BuiltBy != "dev" {
		t.Errorf("local build = %+v", local)
	}
	// A deploy that stamps the commit but has no build number.
	deployed := get("1234567890", "", "2026-10-08T09:00:00Z", "octanium", "https://github.com/x/y", checkout)
	if deployed.Release || deployed.Modified || deployed.Commit != "1234567890" || deployed.CommitURL() == "" {
		t.Errorf("deployed = %+v", deployed)
	}
	if got := get("abc", "", "", "", "git@github.com:x/y", noVCS).CommitURL(); got != "" {
		t.Errorf("a non-web repository links %q", got)
	}
}
