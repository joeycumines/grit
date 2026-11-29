// Copyright 2018 GRAIL, Inc. All rights reserved.
// Use of this source code is governed by the Apache 2.0
// license that can be found in the LICENSE file.

package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/grailbio/base/log"
	"github.com/joeycumines/grit/git"
)

// dropForeignMergedAncestry removes candidates merged in from a history
// sharing no common ancestor with the source-side resume revision ("repo
// absorption" merges): such patches are expressed against parent states the
// destination never held, so replaying them corrupts drifted files, while
// their net content arrives through the merges' own reconciliation. Internal
// side branches, which do share history with the anchor, keep being copied
// individually.
//
// Every parent of every merge is inspected: git assigns parent order from
// the committer's checkout state at merge time, so an unrelated lineage can
// be the FIRST parent (a foreign branch merged the mainline and was itself
// fast-forwarded), and a foreign history can internally merge anchored side
// branches whose shared ancestry must not mask the foreign first parent.
// Merge reconciliation is parent-symmetric: it unions candidate paths over
// all parents and pins the merge's own tree, so excluding any disjoint
// parent loses no content. A related first parent costs one merge-base call
// and nothing else.
//
// An empty anchor revision (initial synchronization) is passed through
// unchanged: with no synchronized revision there is no reference to be
// disjoint from (every root is equally unrelated), and refusing to
// replay would mirror nothing for sources absorbed before their first sync.
// Overlapping paths across disjoint roots pause loudly through the ordinary
// conflict machinery; merged content still converges through reconciliation.
//
// An anchor sharing no history with the source branch itself (a rewritten
// source history whose pre-rewrite digests still resolve, or similar legacy
// state) is now caught earlier in the anchor walk: such ids are treated as
// unresolvable and walked past, and the resume revision handed to this
// function is the last id the walk verified as ancestral to the source
// branch, so this function's disjoint-anchor branch is unreachable from
// the main flow. It is retained as a defensive guard.
// An anchor that is itself an absorbed foreign commit left behind by older
// grit versions remains outside automatic recovery and needs manual repair;
// grit no longer creates one, because excluded commits are never applied or
// tagged.
func dropForeignMergedAncestry(src *git.Repo, commits []*git.Commit, srcAnchor, srcTip string) []*git.Commit {
	if srcAnchor == "" {
		return commits
	}
	switch shared, err := src.HasCommonAncestor(srcAnchor, srcTip); {
	case err != nil:
		log.Fatalf("%s: merge-base between resume anchor %s and %s: %v", src, srcAnchor, srcTip, err)
	case !shared:
		log.Printf("resume anchor %s shares no history with source branch %s: "+
			"skipping unrelated-history exclusion for this run", srcAnchor, srcTip)
		return commits
	}
	var foreign map[string]bool
	for _, c := range commits {
		parents, err := src.Parents(c.Digest.Hex())
		if err != nil {
			log.Fatalf("%s: inspecting %s for merge parents: %v", src, c.Digest.Hex()[:7], err)
		}
		if len(parents) < 2 {
			continue
		}
		for _, parent := range parents {
			shared, err := src.HasCommonAncestor(srcAnchor, parent)
			if err != nil {
				log.Fatalf("%s: merge-base against merged-in parent %s: %v", src, parent[:7], err)
			}
			if shared {
				continue
			}
			lineage, err := src.RevListExcluding(parent, srcAnchor)
			if err != nil {
				log.Fatalf("%s: rev-list %s: %v", src, parent[:7], err)
			}
			if foreign == nil {
				foreign = make(map[string]bool, len(lineage))
			}
			for _, hex := range lineage {
				foreign[hex] = true
			}
			log.Printf("merge %s brings unrelated history via parent %s: excluding %d commits from replay; their content arrives through the merge reconciliation", c, parent[:7], len(lineage))
		}
	}
	if len(foreign) == 0 {
		return commits
	}
	kept := make([]*git.Commit, 0, len(commits))
	for _, c := range commits {
		if !foreign[c.Digest.Hex()] {
			kept = append(kept, c)
		}
	}
	return kept
}

// viewScope identifies the view a run mirrors, the pair of source and
// destination prefixes, within a destination that may mirror several. The
// source repository itself is identified by the ids it resolves. The scope is
// a digest so that private source paths are not published verbatim.
func viewScope(srcPrefix, dstPrefix string) string {
	return scopeDigest(strings.Trim(srcPrefix, "/"), strings.Trim(dstPrefix, "/"))
}

// lineScope identifies the line of history a run extends: its view of a pair
// of branches. Statements about everything preceding a source commit hold
// along that line only: messages travel between the branches of a destination
// by cherry-pick, without the commits that preceded theirs.
func lineScope(view, srcBranch, dstBranch string) string {
	return scopeDigest(view, srcBranch, dstBranch)
}

func scopeDigest(fields ...string) string {
	h := sha256.New()
	for _, field := range fields {
		fmt.Fprintf(h, "%d:%s", len(field), field)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// candidateCommits returns the commits of a source revision range that affect
// the repository's prefix, children first. Path limited history alone would
// hide merges matching their only in-range parent: a side branch discarding
// mainline work that was synchronized before ("-s ours") is such a merge, and
// its discard must replicate like any other.
func candidateCommits(src *git.Repo, revs string) ([]*git.Commit, error) {
	commits, err := src.Log(revs, "--topo-order", "--full-history")
	if err != nil {
		return nil, err
	}
	known := make(map[string]*git.Commit, len(commits))
	for _, c := range commits {
		known[c.Digest.Hex()] = c
	}
	merges, err := src.MergesInScope(revs)
	if err != nil {
		return nil, err
	}
	var hidden []string
	for _, id := range merges {
		if known[id] == nil {
			hidden = append(hidden, id)
		}
	}
	if len(hidden) == 0 {
		return commits, nil
	}
	all, err := src.LogIgnoringPrefix(revs, "--merges")
	if err != nil {
		return nil, err
	}
	for _, c := range all {
		if slices.Contains(hidden, c.Digest.Hex()) {
			known[c.Digest.Hex()] = c
		}
	}
	order, err := src.RevList(revs, "--topo-order")
	if err != nil {
		return nil, err
	}
	commits = commits[:0]
	for _, id := range order {
		if c := known[id]; c != nil {
			commits = append(commits, c)
		}
	}
	return commits, nil
}

// uncoveredSources returns the commits of srcBranch after the resume revision
// that no converged source commit recorded along this line of history covers.
// Commits are dealt with in topological order, so such a record accounts for
// all of its ancestors as well. Tags account for their own commit only: they
// also reach a destination branch through cherry-picks, which say nothing
// about what preceded the picked commit.
func uncoveredSources(src, dst *git.Repo, line, resumeID, srcBranch string) (map[string]bool, error) {
	var exclude []string
	if resumeID != "" {
		exclude = append(exclude, resumeID)
	}
	revs, err := src.RevListExcluding(srcBranch, exclude...)
	if err != nil {
		return nil, err
	}
	uncovered := make(map[string]bool, len(revs))
	for _, id := range revs {
		uncovered[id] = true
	}
	commits, err := dst.LogIgnoringPrefix("--grep=^grit-converged-source-id: ")
	if err != nil {
		return nil, err
	}
	for _, c := range commits {
		for _, id := range c.OwnLineConvergedIDs(line) {
			if !uncovered[id] {
				continue
			}
			covered, err := src.RevListExcluding(id, exclude...)
			if err != nil {
				return nil, err
			}
			for _, id := range covered {
				delete(uncovered, id)
			}
			exclude = append(exclude, id)
		}
	}
	return uncovered, nil
}

// processedSourceIDs returns the set of shipit source ids recorded in
// the destination repository's history, other than by empty anchors bound
// to a different view. Only ids of at least seven
// characters are trusted, mirroring strip-commit's minimum: shorter ids
// would exclude disproportionately large slices of the digest space.
func processedSourceIDs(dst *git.Repo, view string) (map[string]bool, error) {
	// Tag state is message-level; a prefix pathspec would silently empty
	// the set whenever the prefix subtree is absent from the worktree,
	// defeating exactly-once exclusion and degrading to full replays.
	commits, err := dst.LogIgnoringPrefix("--grep=shipit-source-id:")
	if err != nil {
		return nil, err
	}
	processed := make(map[string]bool)
	for _, c := range commits {
		if scopes := c.OwnLineAnchorScopes(); len(scopes) > 0 && !slices.Contains(scopes, view) {
			continue
		}
		for _, id := range c.OwnLineShipitIDs() {
			if len(id) >= 7 {
				processed[id] = true
			}
		}
	}
	return processed, nil
}

// isProcessed reports whether the provided full source digest is
// accounted for by a recorded shipit source id, either exactly or (for
// legacy, abbreviated ids) by prefix. Residual ambiguity: a destination
// message that quotes an id on its own line (including one whose
// four-space indentation Log dedents away) is indistinguishable from a
// real tag, the same exposure the anchor walk has always had.
func isProcessed(hex string, processed map[string]bool) bool {
	if processed[hex] {
		return true
	}
	for id := range processed {
		if len(id) < len(hex) && strings.HasPrefix(hex, id) {
			return true
		}
	}
	return false
}
