package git

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestAppendTrailers(t *testing.T) {
	for _, tc := range []struct{ message, want string }{
		{"", "t: 1"},
		{"subject", "subject\n\nt: 1"},
		{"subject\n\nbody\n\n\n", "subject\n\nbody\n\nt: 1"},
		{"subject\r\n", "subject\n\nt: 1"},
		{"subject\n\nfbshipit-source-id: abc\n", "subject\n\nfbshipit-source-id: abc\nt: 1"},
		{"grit-convergence-pruned: 1/2", "grit-convergence-pruned: 1/2\nt: 1"},
		// Prose quoting a trailer is still prose.
		{"see fbshipit-source-id: abc", "see fbshipit-source-id: abc\n\nt: 1"},
	} {
		if got := AppendTrailers(tc.message, "t: 1"); got != tc.want {
			t.Errorf("AppendTrailers(%q) = %q, want %q", tc.message, got, tc.want)
		}
	}
}

// TestAnchorTrailersAreOwnLineOnly pins that the new trailers parse only in
// grit's flush-left serialization and are never mistaken for shipit ids.
func TestAnchorTrailersAreOwnLineOnly(t *testing.T) {
	c := &Commit{Body: "s\n\n  grit-converged-source-id: aa 01\nsee grit-empty-anchor: bb\n" +
		"grit-converged-source-id: ee 02\ngrit-converged-source-id: cc 01\r\ngrit-empty-anchor: dd\n"}
	if got := c.OwnLineConvergedIDs("01"); !slices.Equal(got, []string{"cc"}) {
		t.Errorf("converged ids = %v", got)
	}
	if got := c.OwnLineAnchorScopes(); !slices.Equal(got, []string{"dd"}) {
		t.Errorf("scopes = %v", got)
	}
	if got := c.ShipitID(); len(got) != 0 {
		t.Errorf("trailers were mistaken for shipit ids: %v", got)
	}
}

func anchorRepo(t *testing.T) (*Repo, func(...string) string) {
	t.Helper()
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=Some One", "-c", "user.email=one@example.com"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "master")
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("f\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git("add", "f")
	git("commit", "-qm", "base")
	if err := os.WriteFile(filepath.Join(dir, "f"), []byte("g\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git("commit", "-qam", "landed\n\nfbshipit-source-id: abc")
	return &Repo{root: dir, config: map[string]string{"user.name": "grit", "user.email": "grit@example.com"}}, git
}

func TestAppendTrailersToHead(t *testing.T) {
	r, git := anchorRepo(t)
	if err := os.WriteFile(filepath.Join(r.root, "staged"), []byte("s"), 0644); err != nil {
		t.Fatal(err)
	}
	git("add", "staged")
	const format = "--format=%T %P %an %ae %aI"
	before := git("show", "-s", format, "HEAD")
	if err := r.AppendTrailersToHead(ConvergedTrailer("cd", "01")); err != nil {
		t.Fatal(err)
	}
	if got := git("show", "-s", format, "HEAD"); got != before {
		t.Fatalf("content, parents or author changed: %q, want %q", got, before)
	}
	if got, want := git("show", "-s", "--format=%B", "HEAD"), "landed\n\nfbshipit-source-id: abc\ngrit-converged-source-id: cd 01"; got != want {
		t.Fatalf("message = %q, want %q", got, want)
	}
	if got := git("status", "--porcelain"); got != "A  staged" {
		t.Fatalf("index or worktree disturbed: %q", got)
	}
}

func TestRecordEmptyAnchor(t *testing.T) {
	r, git := anchorRepo(t)
	if err := os.WriteFile(filepath.Join(r.root, "staged"), []byte("s"), 0644); err != nil {
		t.Fatal(err)
	}
	git("add", "staged")
	parent := git("rev-parse", "HEAD")
	if err := r.RecordEmptyAnchor("anchor"); err != nil {
		t.Fatal(err)
	}
	if got := git("rev-parse", "HEAD^"); got != parent {
		t.Fatalf("anchor parent = %s, want %s", got, parent)
	}
	if got := git("rev-parse", "HEAD^{tree}"); got != git("rev-parse", parent+"^{tree}") {
		t.Fatal("anchor changed content")
	}
	if got := git("status", "--porcelain"); got != "A  staged" {
		t.Fatalf("index or worktree disturbed: %q", got)
	}
}

// TestCommitTreeHonorsSigning pins that commits created through plumbing are
// signed when the repository demands it, as git am's own would be.
func TestCommitTreeHonorsSigning(t *testing.T) {
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("ssh-keygen is unavailable")
	}
	key := filepath.Join(t.TempDir(), "key")
	if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Skipf("cannot generate key: %v\n%s", err, out)
	}
	r, git := anchorRepo(t)
	r.Configure("gpg.format", "ssh")
	r.Configure("user.signingKey", key)
	r.Configure("commit.gpgSign", "true")
	if err := r.RecordEmptyAnchor("anchor"); err != nil {
		t.Fatal(err)
	}
	if raw := git("cat-file", "commit", "HEAD"); !strings.Contains(raw, "\ngpgsig ") {
		t.Fatalf("anchor is unsigned:\n%s", raw)
	}
	r.Configure("commit.gpgSign", "false")
	if err := r.RecordEmptyAnchor("anchor"); err != nil {
		t.Fatal(err)
	}
	if raw := git("cat-file", "commit", "HEAD"); strings.Contains(raw, "\ngpgsig ") {
		t.Fatalf("anchor is signed against configuration:\n%s", raw)
	}
}
