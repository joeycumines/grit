package main_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// This file covers how merges and uncovered converged commits are recorded:
// nothing a previous run settled may be reopened by a later destination edit,
// and recording it may not litter the destination history.

// TestConvergedMergeSurvivesDestinationEdit pins that a merge found converged
// is never re-reconciled over a later destination edit, at no extra commit:
// neither one whose parents account for everything, nor one joining edits of
// the same file, which needs a record.
func TestConvergedMergeSurvivesDestinationEdit(t *testing.T) {
	for _, tc := range []struct{ name, file string }{{"disjoint", "g.txt"}, {"join", "k.txt"}} {
		t.Run(tc.name, func(t *testing.T) {
			src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"k.txt": numbered(nil), "g.txt": numbered(nil)})
			src.git("branch", "side")
			src.write("proj/k.txt", numbered(map[int]string{1: "main"}))
			src.commit("mainline edit")
			src.git("checkout", "side")
			src.write("proj/"+tc.file, numbered(map[int]string{10: "side"}))
			src.commit("side work")
			src.git("checkout", testBranch)
			src.git("merge", "--no-ff", "-m", "trivial merge", "side")
			id := srcHead(src)
			src.push()

			before := dstCommitCount(t, dst)
			gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
			dst.pull()
			if got := dstCommitCount(t, dst); got != before+2 {
				t.Fatalf("merge added %d commits, want exactly the two changes", got-before)
			}
			compareDirs(t, filepath.Join(src.dir, "proj"), dst.dir)
			recorded := strings.Contains(dst.gitOut("log", "-1", "--format=%B"), "grit-converged-source-id: "+id)
			if want := tc.name == "join"; recorded != want {
				t.Fatalf("merge recorded = %v, want %v", recorded, want)
			}
			requireFixedPoint(t, src, dst, srcSpec, dstSpec)
			requireEditSurvives(t, src, dst, srcSpec, dstSpec, "k.txt", "destination k\n")
			requireEditSurvives(t, src, dst, srcSpec, dstSpec, "g.txt", "destination g\n")
		})
	}
}

// TestConvergedMergeWithoutLandingIsRecorded covers the same hazard when the
// run lands nothing to carry the record: one empty anchor takes its place.
func TestConvergedMergeWithoutLandingIsRecorded(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"k.txt": "k1\n"})
	dst.write("k.txt", "k2\n")
	dst.write("g.txt", "g\n")
	dst.commit("destination already holds both sides")
	dst.push()
	src.git("branch", "side")
	src.write("proj/k.txt", "k2\n")
	src.commit("mainline edit")
	src.git("checkout", "side")
	src.write("proj/g.txt", "g\n")
	src.commit("side work")
	src.git("checkout", testBranch)
	src.git("merge", "--no-ff", "-m", "internal merge subject", "side")
	id := srcHead(src)
	src.push()

	before := dstCommitCount(t, dst)
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	if got := dstCommitCount(t, dst); got != before+1 {
		t.Fatalf("converged history added %d commits, want one anchor", got-before)
	}
	if msg := requireTag(t, dst, id); strings.Contains(msg, "internal merge subject") {
		t.Fatalf("anchor repeats the source message:\n%s", msg)
	}
	if got := strings.TrimSpace(dst.gitOut("diff-tree", "--no-commit-id", "--name-only", "-r", "HEAD")); got != "" {
		t.Fatalf("anchor changes files: %s", got)
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "k.txt", "destination k\n")
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "g.txt", "destination g\n")
}

// TestStaleSideBranchDoesNotReopenMerges pins that resuming from a side
// branch's tag does not re-reconcile mainline merges whose descendants landed.
func TestStaleSideBranchDoesNotReopenMerges(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "f1\n", "x.txt": "x1\n"})
	src.git("branch", "stale")
	src.git("checkout", "-b", "topic")
	src.write("proj/f.txt", "f2\n")
	src.commit("topic edits f")
	src.git("checkout", testBranch)
	src.write("proj/x.txt", "x2\n")
	src.commit("mainline edits x")
	src.git("merge", "--no-ff", "-m", "merge topic", "topic")
	src.write("proj/f.txt", "f3\n")
	src.commit("mainline edits f after the merge")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()

	src.git("checkout", "stale")
	src.write("proj/s.txt", "s\n")
	src.commit("stale side work")
	src.git("checkout", testBranch)
	src.git("merge", "--no-ff", "-m", "merge stale", "stale")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	compareDirs(t, filepath.Join(src.dir, "proj"), dst.dir)
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f.txt", "destination f\n")
}

// TestLegacyStaleSideBranchHeals pins that coverage derives from landed tags
// alone, so a destination written by a version without the converged trailer
// does not reopen merges whose descendants landed.
func TestLegacyStaleSideBranchHeals(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "f1\n", "x.txt": "x1\n"})
	src.git("branch", "stale")
	src.git("checkout", "-b", "topic")
	src.write("proj/f.txt", "f2\n")
	src.commit("topic edits f")
	src.git("checkout", testBranch)
	src.write("proj/x.txt", "x2\n")
	src.commit("mainline edits x")
	src.git("merge", "--no-ff", "-m", "merge topic", "topic")
	src.write("proj/f.txt", "f3\n")
	src.commit("mainline edits f after the merge")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	src.git("checkout", "stale")
	src.write("proj/s.txt", "s\n")
	src.commit("stale side work")
	staleID := srcHead(src)
	src.git("checkout", testBranch)
	src.git("merge", "--no-ff", "-m", "merge stale", "stale")
	src.push()
	// What an earlier version leaves behind: the side commit, tagged, with
	// the trailing merge unrecorded.
	dst.write("s.txt", "s\n")
	dst.commit("stale side work\n\nfbshipit-source-id: " + staleID)
	dst.push()

	out := gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	if strings.Contains(out, "applying ") {
		t.Fatalf("settled merges were reopened:\n%s", out)
	}
	dst.pull()
	compareDirs(t, filepath.Join(src.dir, "proj"), dst.dir)
}

// TestUnrelatedMergesLeaveNoTrace pins monorepo hygiene: merging branches
// that contribute nothing to the mirrored view neither creates destination
// commits nor overrides destination edits, however stale the branches are.
func TestUnrelatedMergesLeaveNoTrace(t *testing.T) {
	rule := "strip:^BUILD$"
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "f1\n"}, rule)
	src.git("branch", "outside")
	src.git("branch", "buildonly")
	src.write("proj/f.txt", "f2\n")
	src.commit("in-view edit")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec, rule)
	dst.pull()

	src.git("checkout", "outside")
	src.write("elsewhere/o.txt", "o\n")
	src.commit("out-of-prefix work")
	src.git("merge", "--no-ff", "-m", "sync mainline into outside", testBranch)
	src.write("elsewhere/p.txt", "p\n")
	src.commit("more out-of-prefix work")
	src.git("checkout", "buildonly")
	src.write("proj/BUILD", "stripped\n")
	src.commit("stripped-only work")
	src.git("checkout", testBranch)
	src.git("merge", "--no-ff", "-m", "merge outside", "outside")
	src.git("merge", "--no-ff", "-m", "merge buildonly", "buildonly")
	src.write("proj/BUILD", "stripped again\n")
	src.commit("stripped-only mainline work")
	src.push()

	requireFixedPoint(t, src, dst, srcSpec, dstSpec, rule)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f.txt", "destination f\n", rule)
}

// TestPartiallyStrippedMergeIsFinal pins that a partially stripped merge is
// tagged, with or without rewrite rules, and never overrides later edits.
func TestPartiallyStrippedMergeIsFinal(t *testing.T) {
	for _, tc := range []struct {
		name  string
		rules []string
		want  string
	}{
		{"strip", []string{"strip:^BUILD$"}, "RAW merged\n"},
		{"strip and rewrite", []string{"strip:^BUILD$", "rewrite:f.txt$:/RAW/DONE/"}, "DONE merged\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "RAW base\n"}, tc.rules...)
			src.git("checkout", "-b", "side")
			src.write("proj/BUILD", "internal\n")
			src.write("proj/s.txt", "s\n")
			src.commit("side work")
			src.git("checkout", testBranch)
			src.write("proj/m.txt", "m\n")
			src.commit("mainline work")
			src.git("merge", "--no-ff", "--no-commit", "side")
			src.write("proj/f.txt", "RAW merged\n")
			src.commit("evil merge")
			id := srcHead(src)
			src.push()

			gritOutputStrict(t, src.gritBin, srcSpec, dstSpec, tc.rules...)
			dst.pull()
			requireTag(t, dst, id)
			if got := dstRead(t, dst.dir, "f.txt"); got != tc.want {
				t.Fatalf("merge result = %q, want %q", got, tc.want)
			}
			if _, err := os.Stat(filepath.Join(dst.dir, "BUILD")); !os.IsNotExist(err) {
				t.Fatal("stripped path leaked")
			}
			requireFixedPoint(t, src, dst, srcSpec, dstSpec, tc.rules...)
			requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f.txt", "destination f\n", tc.rules...)
		})
	}
}

// TestConvergedMergeWithStripAndRewrite pins that a merge whose unstripped
// paths already match in rewritten form converges: judged raw, it would
// produce an empty commit on every run.
func TestConvergedMergeWithStripAndRewrite(t *testing.T) {
	rules := []string{"strip:^BUILD$", "rewrite:f.txt$:/RAW/DONE/"}
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "RAW base\n"}, rules...)
	src.git("checkout", "-b", "side")
	src.write("proj/BUILD", "internal\n")
	src.write("proj/f.txt", "RAW side\n")
	src.commit("side work")
	src.git("checkout", testBranch)
	src.write("proj/m.txt", "m\n")
	src.commit("mainline work")
	src.git("merge", "--no-ff", "-m", "trivial merge", "side")
	src.push()

	before := dstCommitCount(t, dst)
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec, rules...)
	dst.pull()
	if got := dstCommitCount(t, dst); got != before+2 {
		t.Fatalf("destination gained %d commits, want the two changes:\n%s", got-before, dst.gitOut("log", "--format=%h %s%n%b"))
	}
	if got := dstRead(t, dst.dir, "f.txt"); got != "DONE side\n" {
		t.Fatalf("f.txt = %q", got)
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec, rules...)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f.txt", "destination f\n", rules...)
}

// TestPausedMergeResolutionIsFinal pins both resolutions of a paused merge
// reconciliation, forced here by an untracked file it would overwrite.
func TestPausedMergeResolutionIsFinal(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%v", empty), func(t *testing.T) {
			src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "f1\n"})
			src.git("checkout", "-b", "side")
			src.write("proj/s.txt", "s\n")
			src.commit("side work")
			src.git("checkout", testBranch)
			src.write("proj/m.txt", "m\n")
			src.commit("mainline work")
			src.git("merge", "--no-ff", "--no-commit", "side")
			src.write("proj/evil.txt", "evil\n")
			src.commit("evil merge")
			id := srcHead(src)
			src.push()

			clone := gritCloneDir(t, dst.bare, "", testBranch)
			leftover := filepath.Join(clone, "evil.txt")
			writeFile(t, leftover, "untracked\n")
			out := gritOutput(t, src.gritBin, srcSpec, dstSpec)
			if !strings.Contains(out, "paused for manual resolution") {
				t.Fatalf("merge did not pause:\n%s", out)
			}
			if empty {
				if err := os.Remove(leftover); err != nil {
					t.Fatal(err)
				}
				out, err := runGrit(src.gritBin, []string{
					"-config=user.name=test,user.email=" + testAuthorEnv,
					"-push", "-resolve-empty", srcSpec, dstSpec,
				})
				if err != nil {
					t.Fatalf("resolve-empty: %v\n%s", err, out)
				}
			} else {
				writeFile(t, leftover, "resolved\n")
				runGit(t, clone, "add", "evil.txt")
				runGitConfigured(t, clone, "-c", "core.editor=true", "am", "--continue")
				gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
			}
			dst.pull()
			requireTag(t, dst, id)
			requireFixedPoint(t, src, dst, srcSpec, dstSpec)
			requireEditSurvives(t, src, dst, srcSpec, dstSpec, "evil.txt", "destination\n")
		})
	}
}

// TestPausedPatchCarriesConvergedSibling pins that a converged commit which
// is no ancestor of the patch that pauses stays settled after resolution.
func TestPausedPatchCarriesConvergedSibling(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "f0\n"})
	dst.write("f.txt", "f1\n")
	dst.commit("destination already holds the mainline change")
	dst.push()
	src.git("branch", "side")
	src.write("proj/f.txt", "f1\n")
	src.commit("mainline sets f1")
	mainID := srcHead(src)
	src.git("checkout", "side")
	src.write("proj/f.txt", "f2\n")
	src.commit("side sets f2")
	src.git("checkout", testBranch)
	src.git("merge", "--no-ff", "-s", "ours", "--no-commit", "side")
	src.write("proj/f.txt", "f12\n")
	src.commit("merge side by hand")
	src.push()

	out := gritOutput(t, src.gritBin, srcSpec, dstSpec)
	if !strings.Contains(out, "skipping converged f.txt") || !strings.Contains(out, "conflict") {
		t.Fatalf("fixture must converge the mainline commit before pausing:\n%s", out)
	}
	clone := gritCloneDir(t, dst.bare, "", testBranch)
	writeFile(t, filepath.Join(clone, "f.txt"), "f12\n")
	runGit(t, clone, "add", "f.txt")
	runGitConfigured(t, clone, "-c", "core.editor=true", "am", "--continue")
	if msg := runGitOut(t, clone, "log", "-1", "--format=%B"); !strings.Contains(msg, "grit-converged-source-id: "+mainID) {
		t.Fatalf("resolved patch does not carry its converged sibling:\n%s", msg)
	}
	out = gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	if strings.Contains(out, "applying "+mainID[:8]) {
		t.Fatalf("converged sibling was reopened:\n%s", out)
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
}

// TestManyConvergedCommitsYieldOneAnchor pins that catching up over a long
// converged history costs a single empty commit, once.
func TestManyConvergedCommitsYieldOneAnchor(t *testing.T) {
	src, dst := setupGritRepos(t)
	srcSpec := src.bare + ",proj/," + testBranch
	dstSpec := dst.bare + ",," + testBranch
	for i := range 100 {
		name := fmt.Sprintf("f%03d.txt", i)
		src.write("proj/"+name, name)
		src.commit("add " + name)
		dst.write(name, name)
	}
	src.push()
	dst.commit("destination seeded out of band")
	dst.push()

	before := dstCommitCount(t, dst)
	out := gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	if !strings.Contains(out, "100 commits skipped as already converged") {
		t.Fatalf("fixture did not converge:\n%s", out)
	}
	dst.pull()
	if got := dstCommitCount(t, dst); got != before+1 {
		t.Fatalf("converged history added %d commits, want one", got-before)
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f050.txt", "destination\n")
}

// TestStrippedOnlyHistoryAddsNothing pins that commits outside the prefix or
// fully stripped by rules never produce destination commits.
func TestStrippedOnlyHistoryAddsNothing(t *testing.T) {
	rule := "strip:^BUILD$"
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "f\n"}, rule)
	for i := range 3 {
		src.write("proj/BUILD", fmt.Sprint(i))
		src.commit("stripped only")
		src.write("outside.txt", fmt.Sprint(i))
		src.commit("outside prefix")
	}
	src.push()
	requireFixedPoint(t, src, dst, srcSpec, dstSpec, rule)
}

// TestAnchorsDoNotEcho pins that anchors and converged trailers never bounce
// between two repositories synchronized in both directions.
func TestAnchorsDoNotEcho(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "f1\n"})
	revSrc, revDst := dst.bare+",,"+testBranch, src.bare+",proj/,"+testBranch

	// An empty anchor: identical content arrives on both sides.
	dst.write("both.txt", "both\n")
	dst.commit("destination adds both")
	dst.push()
	src.write("proj/both.txt", "both\n")
	src.commit("source adds both")
	// A merge whose record rides on a landed commit.
	src.git("branch", "side")
	src.write("proj/k.txt", "k\n")
	src.commit("mainline")
	src.git("checkout", "side")
	src.write("proj/g.txt", "g\n")
	src.commit("side")
	src.git("checkout", testBranch)
	src.git("merge", "--no-ff", "-m", "merge", "side")
	src.push()

	settled := false
	for i := 0; i < 3 && !settled; i++ {
		srcBefore, dstBefore := src.head(), dst.head()
		gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
		gritOutputStrict(t, src.gritBin, revSrc, revDst)
		settled = src.head() == srcBefore && dst.head() == dstBefore
	}
	if !settled {
		t.Fatal("bidirectional runs keep producing commits")
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
	requireFixedPoint(t, dst, src, revSrc, revDst)
	src.pull()
	dst.pull()
	compareDirs(t, filepath.Join(src.dir, "proj"), dst.dir)
}

// TestEmptyAnchorsAreScopedToTheirView pins that an empty anchor recorded
// for one prefix pair never bounds another pair sharing both repositories.
func TestEmptyAnchorsAreScopedToTheirView(t *testing.T) {
	for _, how := range []string{"converged", "resolve-empty"} {
		t.Run(how, func(t *testing.T) {
			src, dst := setupGritRepos(t)
			aSrc, aDst := src.bare+",projA/,"+testBranch, dst.bare+",a/,"+testBranch
			bSrc, bDst := src.bare+",projB/,"+testBranch, dst.bare+",b/,"+testBranch
			src.write("projA/f.txt", "a1\n")
			src.write("projB/f.txt", "b1\n")
			src.commit("base")
			src.push()
			gritOutputStrict(t, src.gritBin, aSrc, aDst)
			// The shared base id is excluded for B by tag; give B its own.
			src.write("projB/g.txt", "bg\n")
			src.commit("B work, unsynced")
			dst.pull()
			if how == "converged" {
				dst.write("a/f.txt", "a2\n")
			} else {
				dst.write("a/f.txt", "other\n")
			}
			dst.commit("destination edit")
			dst.push()
			src.write("projA/f.txt", "a2\n")
			src.commit("newer A work")
			src.push()
			if how == "converged" {
				gritOutputStrict(t, src.gritBin, aSrc, aDst)
			} else {
				if out := gritOutput(t, src.gritBin, aSrc, aDst); !strings.Contains(out, "conflict") {
					t.Fatalf("expected a conflict:\n%s", out)
				}
				clone := gritCloneDir(t, dst.bare, "a/", testBranch)
				runGit(t, clone, "restore", "--source=HEAD", "--staged", "--worktree", "--", ".")
				if out, err := runGrit(src.gritBin, []string{
					"-config=user.name=test,user.email=" + testAuthorEnv,
					"-push", "-resolve-empty", aSrc, aDst,
				}); err != nil {
					t.Fatalf("resolve-empty: %v\n%s", err, out)
				}
			}
			gritOutputStrict(t, src.gritBin, bSrc, bDst)
			dst.pull()
			if got := dstRead(t, dst.dir, "b/g.txt"); got != "bg\n" {
				t.Fatalf("B work was skipped: %q", got)
			}
			requireFixedPoint(t, src, dst, aSrc, aDst)
			requireFixedPoint(t, src, dst, bSrc, bDst)
		})
	}
}

// TestAnchorIgnoresDirtyIndex pins that recording an anchor never sweeps
// staged leftovers of a preserved clone into the destination.
func TestAnchorIgnoresDirtyIndex(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "f1\n"})
	// A preserved, unpushed tail keeps the clone's index as it was left.
	src.write("proj/g.txt", "g\n")
	src.commit("lands locally")
	src.push()
	src.gritSync(dst, srcSpec, dstSpec)
	clone := gritCloneDir(t, dst.bare, "", testBranch)
	writeFile(t, filepath.Join(clone, "stray.txt"), "stray\n")
	runGit(t, clone, "add", "stray.txt")
	// Converged work: the source reverts to what the clone already holds.
	src.git("checkout", "-b", "side", "HEAD~1")
	src.write("proj/g.txt", "g\n")
	src.commit("same change on a side branch")
	src.git("checkout", testBranch)
	src.git("merge", "--no-ff", "-m", "merge side", "side")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	if _, err := os.Stat(filepath.Join(dst.dir, "stray.txt")); !os.IsNotExist(err) {
		t.Fatal("staged leftover was published by an anchor")
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
}

// TestMergeKeepsEarlierResolution pins that merging a branch which forked
// before a conflict was resolved does not undo the resolution: only paths the
// merge itself settles are written.
func TestMergeKeepsEarlierResolution(t *testing.T) {
	for _, empty := range []bool{false, true} {
		t.Run(fmt.Sprintf("empty=%v", empty), func(t *testing.T) {
			src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "base\n", "j.txt": "j1\n"})
			src.git("branch", "side")
			dst.write("f.txt", "destination\n")
			dst.commit("destination edit")
			dst.push()
			src.write("proj/f.txt", "source\n")
			src.commit("conflicting work")
			src.push()
			if out := gritOutput(t, src.gritBin, srcSpec, dstSpec); !strings.Contains(out, "conflict") {
				t.Fatalf("expected a conflict:\n%s", out)
			}
			clone := gritCloneDir(t, dst.bare, "", testBranch)
			want := "destination\n"
			if empty {
				runGit(t, clone, "restore", "--source=HEAD", "--staged", "--worktree", "--", ".")
				if out, err := runGrit(src.gritBin, []string{
					"-config=user.name=test,user.email=" + testAuthorEnv,
					"-push", "-resolve-empty", srcSpec, dstSpec,
				}); err != nil {
					t.Fatalf("resolve-empty: %v\n%s", err, out)
				}
			} else {
				want = "resolved\n"
				writeFile(t, filepath.Join(clone, "f.txt"), want)
				runGit(t, clone, "add", "f.txt")
				runGitConfigured(t, clone, "-c", "core.editor=true", "am", "--continue")
				gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
			}

			src.git("checkout", "side")
			src.write("proj/s.txt", "s\n")
			src.write("proj/j.txt", "j2\n")
			src.commit("side work")
			src.git("checkout", testBranch)
			src.git("merge", "--no-ff", "--no-commit", "side")
			src.write("proj/j.txt", "j evil\n")
			src.commit("merge side, settling j by hand")
			src.push()
			gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
			dst.pull()
			for name, content := range map[string]string{"f.txt": want, "s.txt": "s\n", "j.txt": "j evil\n"} {
				if got := dstRead(t, dst.dir, name); got != content {
					t.Fatalf("%s = %q, want %q", name, got, content)
				}
			}
			requireFixedPoint(t, src, dst, srcSpec, dstSpec)
		})
	}
}

// TestNestedOverridingMergeIsReplicated pins that a merge which discards
// mainline work on its branch, and the outer merge restoring it, both
// replicate: path limiting hides the former from the latter's history.
func TestNestedOverridingMergeIsReplicated(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "f1\n"})
	src.git("branch", "feature")
	src.write("proj/f.txt", "f2\n")
	src.commit("mainline work")
	src.git("checkout", "feature")
	src.write("proj/s.txt", "s\n")
	src.commit("feature work")
	src.git("merge", "--no-ff", "-s", "ours", "-m", "discard mainline", testBranch)
	src.git("checkout", testBranch)
	src.git("merge", "--no-ff", "--no-commit", "feature")
	src.write("proj/f.txt", "f2\n")
	src.commit("merge feature, keeping mainline")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	compareDirs(t, filepath.Join(src.dir, "proj"), dst.dir)
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "f.txt", "mine\n")
}

// TestMergeAnalysisMapsPrefixes covers the path mapping of merge
// analysis under unslashed source and destination prefixes.
func TestMergeAnalysisMapsPrefixes(t *testing.T) {
	src, dst := setupGritRepos(t)
	srcSpec, dstSpec := src.bare+",proj,"+testBranch, dst.bare+",out,"+testBranch
	src.write("proj/f.txt", "f1\n")
	src.write("proj/g.txt", "g1\n")
	src.commit("base")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	src.git("checkout", "-b", "side")
	src.write("proj/g.txt", "g2\n")
	src.write("proj/n/[x].txt", "n\n")
	src.commit("side work")
	src.git("checkout", testBranch)
	src.write("proj/f.txt", "f2\n")
	src.commit("mainline work")
	src.git("merge", "--no-ff", "-s", "ours", "-m", "discard side", "side")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	compareDirs(t, filepath.Join(src.dir, "proj"), filepath.Join(dst.dir, "out"))
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
}
