package main_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// This file covers how regular commits are recorded once the destination
// already holds some or all of their content: every outcome must be a fixed
// point that later destination-side edits cannot reopen.

// syncedPair returns repositories whose base content has been mirrored from
// the source's proj/ prefix to the destination root.
func syncedPair(t *testing.T, base map[string]string, rules ...string) (src, dst *gritRepo, srcSpec, dstSpec string) {
	t.Helper()
	src, dst = setupGritRepos(t)
	srcSpec = src.bare + ",proj/," + testBranch
	dstSpec = dst.bare + ",," + testBranch
	for name, content := range base {
		src.write("proj/"+name, content)
	}
	src.commit("base")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec, rules...)
	dst.pull()
	return src, dst, srcSpec, dstSpec
}

// head returns the digest the repository's bare remote records for the
// test branch, independent of any working clone.
func (r *gritRepo) head() string {
	r.t.Helper()
	out, err := exec.Command("git", "--git-dir", r.bare, "rev-parse", testBranch).CombinedOutput()
	if err != nil {
		r.t.Fatalf("rev-parse %s: %v\n%s", r.bare, err, out)
	}
	return strings.TrimSpace(string(out))
}

// requireFixedPoint runs grit and fails unless the run is a complete no-op.
func requireFixedPoint(t *testing.T, src, dst *gritRepo, srcSpec, dstSpec string, rules ...string) {
	t.Helper()
	before := dst.head()
	out := gritOutputStrict(t, src.gritBin, srcSpec, dstSpec, rules...)
	if !strings.Contains(out, "nothing to do") || strings.Contains(out, "applying ") {
		t.Fatalf("run is not a fixed point:\n%s", out)
	}
	if got := dst.head(); got != before {
		t.Fatalf("fixed-point run moved the destination %s -> %s:\n%s", before, got, out)
	}
}

// requireEditSurvives pushes a destination-side edit and fails if a
// following grit run disturbs it.
func requireEditSurvives(t *testing.T, src, dst *gritRepo, srcSpec, dstSpec, name, content string, rules ...string) {
	t.Helper()
	dst.pull()
	dst.write(name, content)
	dst.commit("destination edits " + name)
	dst.push()
	requireFixedPoint(t, src, dst, srcSpec, dstSpec, rules...)
	dst.pull()
	if got := dstRead(t, dst.dir, name); got != content {
		t.Fatalf("destination edit of %s was reverted: %q", name, got)
	}
}

func numbered(edits map[int]string) string {
	var b strings.Builder
	for i := 1; i <= 10; i++ {
		if s, ok := edits[i]; ok {
			b.WriteString(s + "\n")
			continue
		}
		b.WriteString("line" + string(rune('a'+i)) + "\n")
	}
	return b.String()
}

func requireTag(t *testing.T, dst *gritRepo, id string) string {
	t.Helper()
	msg := dst.gitOut("log", "-1", "--format=%B", "--grep=^fbshipit-source-id: "+id+"$")
	if !strings.Contains(msg, "fbshipit-source-id: "+id) {
		t.Fatalf("no destination commit is tagged %s:\n%s", id, dst.gitOut("log", "--format=%h %s%n%b"))
	}
	return msg
}

func srcHead(src *gritRepo) string {
	return strings.TrimSpace(src.gitOut("rev-parse", "HEAD"))
}

// TestPartialConvergenceCleanThreeWay pins that a partially converged commit
// whose remainder three-way merges to a blob unlike the source's is recorded.
func TestPartialConvergenceCleanThreeWay(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": numbered(nil), "g.txt": "g1\n"})

	dst.write("f.txt", numbered(map[int]string{5: "dst5"}))
	dst.write("g.txt", "g2\n")
	dst.commit("destination drifts f and receives g")
	dst.push()
	src.write("proj/f.txt", numbered(map[int]string{8: "src8"}))
	src.write("proj/g.txt", "g2\n")
	src.commit("source edits f and g")
	id := srcHead(src)
	src.push()

	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	if got, want := dstRead(t, dst.dir, "f.txt"), numbered(map[int]string{5: "dst5", 8: "src8"}); got != want {
		t.Fatalf("three-way result = %q, want %q", got, want)
	}
	if msg := requireTag(t, dst, id); !strings.Contains(msg, "grit-convergence-pruned: 1/2") {
		t.Fatalf("partial commit does not document its pruning:\n%s", msg)
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f.txt", numbered(map[int]string{8: "dst8"}))
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "g.txt", "g3\n")
}

// pausePartial pauses grit on a commit whose g.txt half has converged and
// whose f.txt half conflicts, returning the source id and paused clone.
func pausePartial(t *testing.T, src, dst *gritRepo, srcSpec, dstSpec string) (id, clone string) {
	t.Helper()
	dst.write("f.txt", "destination f\n")
	dst.write("g.txt", "source g\n")
	dst.commit("destination change")
	dst.push()
	src.write("proj/f.txt", "source f\n")
	src.write("proj/g.txt", "source g\n")
	src.commit("partially converged source commit")
	id = srcHead(src)
	src.push()
	out := gritOutput(t, src.gritBin, srcSpec, dstSpec)
	if !strings.Contains(out, "conflict") {
		t.Fatalf("expected a conflict, got:\n%s", out)
	}
	return id, gritCloneDir(t, dst.bare, "", testBranch)
}

// TestPartialConvergenceManualResolution pins that resolving a partially
// converged commit with git am --continue is final.
func TestPartialConvergenceManualResolution(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "base f\n", "g.txt": "base g\n"})
	id, clone := pausePartial(t, src, dst, srcSpec, dstSpec)

	writeFile(t, filepath.Join(clone, "f.txt"), "merged f\n")
	runGit(t, clone, "add", "f.txt")
	runGitConfigured(t, clone, "-c", "core.editor=true", "am", "--continue")

	out := gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	if !strings.Contains(out, "pushing previously resolved session") {
		t.Fatalf("resolved session was not published:\n%s", out)
	}
	dst.pull()
	requireTag(t, dst, id)
	if got := dstRead(t, dst.dir, "f.txt"); got != "merged f\n" {
		t.Fatalf("manual resolution was lost: %q", got)
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f.txt", "later f\n")
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "g.txt", "later g\n")
}

// TestPartialConvergenceResolveEmpty pins that a paused partially converged
// commit accepts a no-op resolution, and that it is final.
func TestPartialConvergenceResolveEmpty(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "base f\n", "g.txt": "base g\n"})
	id, clone := pausePartial(t, src, dst, srcSpec, dstSpec)

	runGit(t, clone, "restore", "--source=HEAD", "--staged", "--worktree", "--", ".")
	out, err := runGrit(src.gritBin, []string{
		"-config=user.name=test,user.email=" + testAuthorEnv,
		"-push", "-resolve-empty", srcSpec, dstSpec,
	})
	if err != nil {
		t.Fatalf("partially converged pause refused a no-op resolution: %v\n%s", err, out)
	}
	dst.pull()
	requireTag(t, dst, id)
	if got := dstRead(t, dst.dir, "f.txt"); got != "destination f\n" {
		t.Fatalf("no-op resolution changed content: %q", got)
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f.txt", "later f\n")
}

// TestThreeWayNoOpIsRecorded pins that a patch git am --3way concludes is
// already applied, although its post-image matches nothing, is recorded.
func TestThreeWayNoOpIsRecorded(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": numbered(nil)})

	dst.write("f.txt", numbered(map[int]string{5: "shared5", 7: "dst7"}))
	dst.commit("destination has the change and more")
	dst.push()
	src.write("proj/f.txt", numbered(map[int]string{5: "shared5"}))
	src.commit("source change")
	src.push()

	before := dstCommitCount(t, dst)
	out := gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	if !strings.Contains(out, "no changes for") {
		t.Fatalf("fixture did not exercise the three-way no-op:\n%s", out)
	}
	dst.pull()
	if got := dstCommitCount(t, dst); got != before+1 {
		t.Fatalf("no-op added %d commits, want one anchor", got-before)
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f.txt", numbered(map[int]string{5: "mine5"}))
}

// TestConvergedModificationIsNotReapplied pins that reverting content the
// destination held when a commit converged is respected, not undone.
func TestConvergedModificationIsNotReapplied(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "one\n"})

	dst.write("f.txt", "two\n")
	dst.commit("destination cherry-picks")
	dst.push()
	src.write("proj/f.txt", "two\n")
	src.commit("source change")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f.txt", "one\n")
}

// TestPureModeChange covers mode-only diffs, which carry no index line: one
// the destination already has converges, one it lacks still applies.
func TestPureModeChange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("executable bits are not representable when core.filemode=false")
	}
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"have.txt": "h\n", "lack.txt": "l\n"})
	chmod := func(r *gritRepo, name string, mode os.FileMode) {
		if err := os.Chmod(filepath.Join(r.dir, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	chmod(dst, "have.txt", 0755)
	dst.commit("destination sets the bit")
	dst.push()
	chmod(src, "proj/have.txt", 0755)
	src.commit("source sets the same bit")
	src.push()

	out := gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	if !strings.Contains(out, "skipping converged have.txt") {
		t.Fatalf("mode-only convergence was not recognized:\n%s", out)
	}
	dst.pull()
	chmod(dst, "have.txt", 0644)
	dst.commit("destination clears the bit")
	dst.push()
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)

	chmod(src, "proj/lack.txt", 0755)
	src.commit("source sets a new bit")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	if got := dst.gitOut("ls-tree", "HEAD", "lack.txt"); !strings.HasPrefix(got, "100755") {
		t.Fatalf("pending mode change did not land: %s", got)
	}
}

// TestTypeChangeConvergesAsOnePath pins that the delete/add pair git emits
// for a type change is judged as one path: pruning only the add would leave
// a bare deletion behind.
func TestTypeChangeConvergesAsOnePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("creating symlinks on windows requires privileges")
	}
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"t.txt": "target\n", "lnk": "plain\n"})
	for _, r := range []struct {
		repo *gritRepo
		dir  string
	}{{dst, ""}, {src, "proj/"}} {
		if err := os.Remove(filepath.Join(r.repo.dir, r.dir, "lnk")); err != nil {
			t.Fatal(err)
		}
		r.repo.writeSymlink(r.dir+"lnk", "t.txt")
	}
	src.write("proj/t.txt", "target two\n")
	src.commit("source converts to a link")
	src.push()
	dst.commit("destination converts to a link")
	dst.push()

	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	if got, err := os.Readlink(filepath.Join(dst.dir, "lnk")); err != nil || got != "t.txt" {
		t.Fatalf("converged link was disturbed: %q, %v", got, err)
	}
	if got := dstRead(t, dst.dir, "t.txt"); got != "target two\n" {
		t.Fatalf("surviving half did not land: %q", got)
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
}

// TestRewrittenPathConverges pins that rewritable paths converge against the
// rewritten post-image, the form application would have produced.
func TestRewrittenPathConverges(t *testing.T) {
	rule := `rewrite:f\.txt$:/RAWVALUE/DONEVALUE/`
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"base.txt": "b\n"}, rule)

	dst.write("f.txt", "keep\nDONEVALUE\n")
	dst.commit("destination already holds the rewritten form")
	dst.push()
	src.write("proj/f.txt", "keep\nRAWVALUE\n")
	src.commit("source change requiring rewrite")
	src.push()

	out := gritOutputStrict(t, src.gritBin, srcSpec, dstSpec, rule)
	if !strings.Contains(out, "skipping converged f.txt") {
		t.Fatalf("rewritten convergence was not recognized:\n%s", out)
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec, rule)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f.txt", "mine\n", rule)
}

// TestDumpTrailerSpacing pins that a serialized message separates its tag
// from the body with exactly one blank line.
func TestDumpTrailerSpacing(t *testing.T) {
	src, dst := setupGritRepos(t)
	src.write("proj/f.txt", "f\n")
	src.commit("subject\n\nbody text")
	src.push()
	dump := gritDumpOutput(t, src.gritBin, src.bare+",proj/,"+testBranch, dst.bare+",,"+testBranch)
	if !strings.Contains(dump, "body text\n\nfbshipit-source-id: ") {
		t.Fatalf("trailer is not separated by exactly one blank line:\n%s", dump)
	}
}

// requireNoAnchor asserts that no destination commit mentions the source id,
// locally in the clone or on the remote.
func requireNoAnchor(t *testing.T, clone, id string) {
	t.Helper()
	if got := strings.TrimSpace(runGitOut(t, clone, "log", "--format=%H", "--grep="+id)); got != "" {
		t.Fatalf("abandoned commit %s was recorded by %s", id, got)
	}
}

// TestAbandonedSessionIsNotRecorded pins that git am --abort and --skip,
// indistinguishable after the fact, both leave the source commit pending.
func TestAbandonedSessionIsNotRecorded(t *testing.T) {
	for _, how := range []string{"--abort", "--skip"} {
		t.Run(how, func(t *testing.T) {
			src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "base f\n", "g.txt": "base g\n"})
			id, clone := pausePartial(t, src, dst, srcSpec, dstSpec)
			runGitConfigured(t, clone, "am", how)
			requireNoAnchor(t, clone, id)
			out := gritOutput(t, src.gritBin, srcSpec, dstSpec)
			if !strings.Contains(out, "conflict") {
				t.Fatalf("abandoned commit was silently dropped:\n%s", out)
			}
			requireNoAnchor(t, clone, id)
		})
	}
}

// TestLegacyUntaggedPauseResolvesEmpty pins that a session paused by a
// version that left partial patches untagged can still be resolved.
func TestLegacyUntaggedPauseResolvesEmpty(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "base f\n", "g.txt": "base g\n"})
	id, clone := pausePartial(t, src, dst, srcSpec, dstSpec)
	runGit(t, clone, "restore", "--source=HEAD", "--staged", "--worktree", "--", ".")
	state := filepath.Join(clone, ".git", "rebase-apply")
	writeFile(t, filepath.Join(state, "final-commit"),
		"partially converged source commit\n\ngrit-convergence-pruned: 1/2\n")
	if err := os.Remove(filepath.Join(state, "grit-context")); err != nil {
		t.Fatal(err)
	}

	resolve := []string{
		"-config=user.name=test,user.email=" + testAuthorEnv,
		"-push", "-resolve-empty", srcSpec, dstSpec,
	}
	// Without grit's marker the same session is foreign: refuse it.
	writeFile(t, filepath.Join(state, "final-commit"), "somebody's own patch\n")
	if out, err := runGrit(src.gritBin, resolve); err == nil || !strings.Contains(out, "not a Grit patch") {
		t.Fatalf("foreign session was resolved (err=%v):\n%s", err, out)
	}
	writeFile(t, filepath.Join(state, "final-commit"),
		"partially converged source commit\n\ngrit-convergence-pruned: 1/2\n")
	if out, err := runGrit(src.gritBin, resolve); err != nil {
		t.Fatalf("legacy pause was not resolvable: %v\n%s", err, out)
	}
	dst.pull()
	requireTag(t, dst, id)
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
}
