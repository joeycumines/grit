package main_test

import (
	"path/filepath"
	"strings"
	"testing"
)

// This file pins that nothing grit skips as settled elsewhere is lost: every
// history here ends with the destination matching the source.

func requireMirrored(t *testing.T, src, dst *gritRepo, srcSpec, dstSpec string) {
	t.Helper()
	dst.pull()
	compareDirs(t, filepath.Join(src.dir, "proj"), dst.dir)
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
}

// TestDiscardOfSynchronizedWorkReplicates pins that a side branch discarding
// mainline work that was synchronized before the merge existed replicates the
// discard, although path limited history omits its merge.
func TestDiscardOfSynchronizedWorkReplicates(t *testing.T) {
	for _, ff := range []bool{false, true} {
		name := "merged"
		if ff {
			name = "fast-forwarded"
		}
		t.Run(name, func(t *testing.T) {
			src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": "good\n"})
			src.git("branch", "side")
			src.write("proj/f.txt", "bad\n")
			src.commit("mainline change")
			src.write("proj/n.txt", "n\n")
			src.commit("mainline next")
			src.push()
			gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
			src.git("checkout", "side")
			src.git("merge", "-s", "ours", "-m", "discard mainline change", testBranch+"~1")
			src.write("proj/w.txt", "w\n")
			src.commit("side work")
			if ff {
				src.git("merge", "-m", "catch up", testBranch)
			} else {
				src.git("checkout", testBranch)
				src.write("proj/m.txt", "m\n")
				src.commit("mainline work")
			}
			src.git("checkout", testBranch)
			mode := "--no-ff"
			if ff {
				mode = "--ff-only"
			}
			src.git("merge", mode, "side")
			src.push()
			gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
			dst.pull()
			if got := dstRead(t, dst.dir, "f.txt"); got != "good\n" {
				t.Fatalf("discard did not replicate: %q", got)
			}
			requireMirrored(t, src, dst, srcSpec, dstSpec)
		})
	}
}

// TestCherryPickedTagCoversOnlyItself pins that a tagged commit picked between
// mirrored destination branches does not account for what preceded it, nor do
// converged records picked along with it.
func TestCherryPickedTagCoversOnlyItself(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"a.txt": "a\n"})
	relSrc, relDst := src.bare+",proj/,release", dst.bare+",,release"
	for _, r := range []*gritRepo{src, dst} {
		r.git("branch", "release")
		r.git("push", "origin", "release")
	}
	src.write("proj/m1.txt", "1\n")
	src.commit("m1")
	// m2 lands carrying a record of converged work that release lacks.
	dst.write("c.txt", "c\n")
	dst.commit("destination holds c")
	dst.push()
	src.write("proj/c.txt", "c\n")
	src.commit("converges")
	src.write("proj/m2.txt", "2\n")
	src.commit("m2 hotfix")
	src.write("proj/m3.txt", "3\n")
	src.commit("m3")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	pick := strings.TrimSpace(dst.gitOut("log", "-1", "--format=%H", "--grep=m2 hotfix"))
	if msg := dst.gitOut("log", "-1", "--format=%B", pick); !strings.Contains(msg, "grit-converged-source-id: ") {
		t.Fatalf("fixture commit carries no converged record:\n%s", msg)
	}
	dst.git("checkout", "release")
	dst.git("cherry-pick", pick)
	dst.git("push", "origin", "release")

	src.git("checkout", "release")
	src.write("proj/r.txt", "r\n")
	src.commit("release work")
	src.git("push", "origin", "release")
	gritOutputStrict(t, src.gritBin, relSrc, relDst)
	src.git("merge", "--no-ff", "-m", "merge mainline", testBranch)
	src.git("push", "origin", "release")
	gritOutputStrict(t, src.gritBin, relSrc, relDst)
	dst.git("pull", "--ff-only", "origin", "release")
	compareDirs(t, filepath.Join(src.dir, "proj"), dst.dir)
	if out := gritOutputStrict(t, src.gritBin, relSrc, relDst); !strings.Contains(out, "nothing to do") {
		t.Fatalf("not a fixed point:\n%s", out)
	}
}

// TestForeignCopiesArriveThroughMerges pins that commits skipped for carrying
// another mirror's id still arrive with the merge bringing them in.
func TestForeignCopiesArriveThroughMerges(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"a.txt": "a\n"})
	src.git("checkout", "-b", "vendor")
	src.write("proj/up.txt", "up\n")
	src.commit("upstream change\n\nfbshipit-source-id: 1234567890123456789012345678901234567890")
	src.git("checkout", testBranch)
	src.write("proj/m.txt", "m\n")
	src.commit("mainline work")
	src.git("merge", "--no-ff", "-m", "merge vendor", "vendor")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	requireMirrored(t, src, dst, srcSpec, dstSpec)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "up.txt", "destination\n")
}

// TestAmendedCopyArrivesThroughMerge pins the review flow of a two-way sync: a
// destination change amended while landing at the source comes back amended,
// while one landed verbatim leaves later destination edits alone.
func TestAmendedCopyArrivesThroughMerge(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	dst.write("a.txt", "external\n")
	dst.write("b.txt", "verbatim\n")
	dst.commit("external contribution")
	dst.push()
	id := dst.head()
	src.git("checkout", "-b", "pr")
	src.write("proj/a.txt", "external, reviewed\n")
	src.write("proj/b.txt", "verbatim\n")
	src.commit("external contribution\n\nfbshipit-source-id: " + id)
	src.git("checkout", testBranch)
	src.write("proj/m.txt", "m\n")
	src.commit("mainline work")
	src.git("merge", "--no-ff", "-m", "merge pr", "pr")
	src.push()
	dst.write("b.txt", "edited since\n")
	dst.commit("destination edits b")
	dst.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	for name, want := range map[string]string{"a.txt": "external, reviewed\n", "b.txt": "edited since\n", "m.txt": "m\n"} {
		if got := dstRead(t, dst.dir, name); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	requireFixedPoint(t, src, dst, srcSpec, dstSpec)
}

// TestLegacyJoinIsNotReopened pins that a merge joining edits of one file,
// left unrecorded by an earlier version, is not written over the landed
// change that followed it once a side branch becomes the resume point.
func TestLegacyJoinIsNotReopened(t *testing.T) {
	src, dst, srcSpec, dstSpec := syncedPair(t, map[string]string{"f.txt": numbered(nil)})
	src.git("branch", "stale")
	src.git("branch", "topic")
	src.write("proj/f.txt", numbered(map[int]string{1: "main"}))
	src.commit("mainline edit")
	src.git("checkout", "topic")
	src.write("proj/f.txt", numbered(map[int]string{10: "topic"}))
	src.commit("topic edit")
	src.git("checkout", testBranch)
	src.git("merge", "--no-ff", "-m", "join", "topic")
	src.write("proj/f.txt", numbered(map[int]string{1: "main", 5: "later", 10: "topic"}))
	src.commit("later edit")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	dst.pull()
	src.git("checkout", "stale")
	src.write("proj/s.txt", "s\n")
	src.commit("stale work")
	staleID := srcHead(src)
	src.git("checkout", testBranch)
	src.git("merge", "--no-ff", "-m", "merge stale", "stale")
	src.push()

	// Rewrite the destination as an earlier version would have left it: no
	// converged records, and the side commit landed last.
	tip := dst.head()
	dst.write("s.txt", "s\n")
	dst.commit("stale work\n\nfbshipit-source-id: " + staleID)
	msg := dst.gitOut("log", "-1", "--format=%B", tip)
	if !strings.Contains(msg, "grit-converged-source-id: ") {
		t.Fatalf("fixture commit carries no converged record:\n%s", msg)
	}
	tree := strings.TrimSpace(dst.gitOut("rev-parse", "HEAD^{tree}"))
	legacy := strings.TrimSpace(dst.gitOut("commit-tree", tip+"^{tree}", "-p", tip+"^",
		"-m", msg[:strings.Index(msg, "grit-converged-source-id: ")]+msg[strings.Index(msg, "fbshipit-source-id: "):]))
	legacy = strings.TrimSpace(dst.gitOut("commit-tree", tree, "-p", legacy, "-m", "stale work\n\nfbshipit-source-id: "+staleID))
	dst.git("reset", "--hard", legacy)
	dst.git("push", "--force", "origin", "HEAD")

	out := gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	if !strings.Contains(out, "leaving it alone") {
		t.Fatalf("fixture did not re-select the join:\n%s", out)
	}
	if strings.Contains(dst.gitOut("log", "--format=%s"), "join") {
		t.Fatalf("join was written over the later edit:\n%s", out)
	}
	requireMirrored(t, src, dst, srcSpec, dstSpec)
}

// TestInitialSyncOfJoinedRootsIsFixedPoint pins that a merge of unrelated
// roots replayed by one initial synchronization is settled by it, whichever
// root the next run resumes within.
func TestInitialSyncOfJoinedRootsIsFixedPoint(t *testing.T) {
	src, dst := setupGritRepos(t)
	srcSpec, dstSpec := src.bare+",proj/,"+testBranch, dst.bare+",,"+testBranch
	src.write("proj/a.txt", "a\n")
	src.commit("first root")
	src.git("checkout", "--orphan", "other")
	src.git("rm", "-rf", ".")
	src.write("proj/b.txt", "b\n")
	src.commit("second root")
	src.git("checkout", testBranch)
	src.git("merge", "--allow-unrelated-histories", "--no-ff", "-m", "join roots", "other")
	src.push()
	gritOutputStrict(t, src.gritBin, srcSpec, dstSpec)
	requireMirrored(t, src, dst, srcSpec, dstSpec)
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "a.txt", "destination a\n")
	requireEditSurvives(t, src, dst, srcSpec, dstSpec, "b.txt", "destination b\n")
}
