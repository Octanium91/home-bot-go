// Package buildinfo tells which build of the bot runs. A release build (the
// CI pipeline, .github/workflows/ci.yml) stamps the commit, the build
// number, the date and who started it into the variables below with
// -ldflags "-X ...". A build made anywhere else (go run, a test, a local
// docker compose build) has none of them or only some (the Makefile and a
// deploy give the commit, the date and the user): Get then fills in what Go
// itself knows (the VCS revision of a build inside a git checkout) and
// tells that it is not a release.
package buildinfo

import (
	"runtime"
	"runtime/debug"
	"strings"
	"time"
)

// Set at link time (-X github.com/Octanium91/home-bot-go/internal/buildinfo.<Name>=...).
var (
	// Commit is the full git hash.
	Commit string
	// Number is the build number of the release pipeline (the CI run).
	Number string
	// Date is when it was built, RFC 3339.
	Date string
	// BuiltBy is who started the build (the GitHub user of the push).
	BuiltBy string
	// Repository is the web address of the repository (commit links).
	Repository string
)

// started is when the process started.
var started = time.Now()

// Info describes the running build.
type Info struct {
	Commit     string
	Number     string
	BuiltBy    string
	Repository string
	// Date is zero when unknown.
	Date time.Time
	// Modified: the working tree had changes not committed (Go's VCS
	// information of a local build).
	Modified bool
	// Release: built by the release pipeline (it has a build number).
	Release   bool
	GoVersion string
	Platform  string
	Started   time.Time
}

// Get returns the information of the running build.
func Get() Info {
	return get(Commit, Number, Date, BuiltBy, Repository, readVCS)
}

// vcs is what Go records of the checkout a binary was built in.
type vcs struct {
	revision string
	time     time.Time
	modified bool
}

func readVCS() vcs {
	var v vcs
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return v
	}
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			v.revision = s.Value
		case "vcs.time":
			v.time, _ = time.Parse(time.RFC3339, s.Value)
		case "vcs.modified":
			v.modified = s.Value == "true"
		}
	}
	return v
}

func get(commit, number, date, builtBy, repo string, vcsOf func() vcs) Info {
	i := Info{
		Commit: strings.TrimSpace(commit), Number: strings.TrimSpace(number),
		BuiltBy: strings.TrimSpace(builtBy), Repository: strings.TrimRight(strings.TrimSpace(repo), "/"),
		GoVersion: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH, Started: started,
	}
	if d, err := time.Parse(time.RFC3339, strings.TrimSpace(date)); err == nil {
		i.Date = d
	}
	if i.Commit == "" || i.Date.IsZero() {
		v := vcsOf()
		if i.Commit == "" {
			i.Commit, i.Modified = v.revision, v.modified
		}
		if i.Date.IsZero() {
			i.Date = v.time
		}
	}
	i.Release = i.Number != "" && i.Commit != ""
	return i
}

// ShortCommit is the first 7 characters of the commit ("" when unknown).
func (i Info) ShortCommit() string {
	if len(i.Commit) > 7 {
		return i.Commit[:7]
	}
	return i.Commit
}

// CommitURL links the commit in the repository ("" when either is
// unknown).
func (i Info) CommitURL() string {
	if i.Commit == "" || i.Repository == "" || !strings.HasPrefix(i.Repository, "https://") {
		return ""
	}
	return i.Repository + "/commit/" + i.Commit
}
