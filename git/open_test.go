package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// openFixture returns the URL of a seeded bare repository and a helper
// running git in an arbitrary directory, with Dir isolated to the test.
func openFixture(t *testing.T) (url string, git func(dir string, args ...string) string) {
	t.Helper()
	setCacheRoot(t)
	dir := t.TempDir()
	git = func(dir string, args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	url = filepath.Join(dir, "origin.git")
	git(dir, "init", "-q", "--bare", "-b", "master", url)
	git(dir, "clone", "-q", url, "seed")
	seed := filepath.Join(dir, "seed")
	if err := os.WriteFile(filepath.Join(seed, "f"), []byte("f\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git(seed, "add", ".")
	git(seed, "commit", "-qm", "base")
	git(seed, "push", "-q", "origin", "HEAD:master")
	return url, git
}

func openClose(t *testing.T, url string) *Repo {
	t.Helper()
	r, err := OpenDestination(url, "", "master")
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	return r
}

// TestOpenDestinationUnpushedTails pins which unpushed tails carry over to the
// next run. Those that do not must remain reachable: they may hold the only
// copy of a manual resolution.
func TestOpenDestinationUnpushedTails(t *testing.T) {
	const tag = "fbshipit-source-id: 0123456789abcdef0123456789abcdef01234567"
	for _, tc := range []struct {
		name     string
		messages []string
		carried  bool
	}{
		{"tagged", []string{"s\n\n" + tag}, true},
		{"tagged with converged trailer", []string{"s\n\ngrit-converged-source-id: ab\n" + tag}, true},
		{"empty anchor", []string{"s\n\ngrit-empty-anchor: ab\n" + tag}, true},
		{"legacy convergence marker", []string{"s\n\ngrit-convergence-pruned: 1/2"}, true},
		{"manual commit without trailers", []string{"resolved by hand"}, false},
		{"mixed", []string{"s\n\n" + tag, "resolved by hand"}, false},
		{"indented quotation", []string{"s\n\n    " + tag}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			url, git := openFixture(t)
			r := openClose(t, url)
			origin := git(r.root, "rev-parse", "HEAD")
			for _, m := range tc.messages {
				git(r.root, "commit", "-q", "--allow-empty", "--cleanup=verbatim", "-m", m)
			}
			tail := git(r.root, "rev-parse", "HEAD")
			openClose(t, url)
			want := origin
			if tc.carried {
				want = tail
			}
			if got := git(r.root, "rev-parse", "HEAD"); got != want {
				t.Fatalf("HEAD = %s, want %s", got, want)
			}
			refs := git(r.root, "for-each-ref", "--format=%(objectname)", preservedRefPrefix)
			if tc.carried && refs != "" {
				t.Fatalf("carried tail was also set aside: %s", refs)
			}
			if !tc.carried && refs != tail {
				t.Fatalf("set-aside refs = %q, want %s", refs, tail)
			}
		})
	}
}

// TestOpenDestinationKeepsPausedSession pins that an unfinished session is
// returned exactly as it was left.
func TestOpenDestinationKeepsPausedSession(t *testing.T) {
	url, git := openFixture(t)
	r := openClose(t, url)
	if err := os.Mkdir(filepath.Join(r.root, ".git", "rebase-apply"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.root, "f"), []byte("half resolved\n"), 0644); err != nil {
		t.Fatal(err)
	}
	openClose(t, url)
	if got := git(r.root, "status", "--porcelain", "--untracked-files=no"); got != "M f" {
		t.Fatalf("paused worktree was disturbed: %q", got)
	}
}

// TestSweepKeepsAnchoredTails pins that the sweep judges tails carrying the
// newer trailers like any other grit-authored work.
func TestSweepKeepsAnchoredTails(t *testing.T) {
	url, git := openFixture(t)
	r := openClose(t, url)
	git(r.root, "commit", "-q", "--allow-empty", "-m",
		"Record synchronization point\n\ngrit-empty-anchor: ab\nfbshipit-source-id: 0123456789abcdef0123456789abcdef01234567")
	ageEntry(t, r.root, 400*24*time.Hour)
	SweepCache()
	if _, err := os.Stat(r.root); err != nil {
		t.Fatalf("unpushed anchor was swept: %v", err)
	}
}
