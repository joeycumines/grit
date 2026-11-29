// Copyright 2018 GRAIL, Inc. All rights reserved.
// Use of this source code is governed by the Apache 2.0
// license that can be found in the LICENSE file.

package main

import (
	"bytes"
	"maps"

	"github.com/grailbio/base/log"
	"github.com/joeycumines/grit/git"
)

// convergenceFrontier tracks the source commits a run found already reflected
// by the destination without landing anything for them. Left unrecorded, they
// would be re-examined by later runs against destination state that may have
// legitimately moved on. Only the maximal ones are kept: a record accounts for
// all ancestors of the commit it names.
type convergenceFrontier struct {
	src    *git.Repo
	line   string
	heads  []string
	landed string // destination HEAD as of the last commit landed by this run
}

// add records a converged source commit. Commits arrive parents first, so
// one can only supersede heads recorded before it.
func (f *convergenceFrontier) add(id string) error {
	heads, err := f.notCoveredBy(id)
	if err != nil {
		return err
	}
	f.heads = append(heads, id)
	return nil
}

// fold lets a merge that needs no record of its own stand in for the heads it
// joins, keeping them few.
func (f *convergenceFrontier) fold(merge string) error {
	heads, err := f.notCoveredBy(merge)
	if err != nil {
		return err
	}
	if len(f.heads)-len(heads) > 1 {
		f.heads = append(heads, merge)
	}
	return nil
}

// notCoveredBy returns the heads that are not ancestors of the source commit.
func (f *convergenceFrontier) notCoveredBy(id string) ([]string, error) {
	var heads []string
	for _, head := range f.heads {
		covered, err := f.src.IsAncestor(head, id)
		if err != nil {
			return nil, err
		}
		if !covered {
			heads = append(heads, head)
		}
	}
	return heads, nil
}

// trailers returns the trailers of the patch replicating the source commit:
// its tag, preceded by the converged commits found so far. They travel with
// the patch itself so that a paused session records them exactly if, and
// when, its patch lands.
func (f *convergenceFrontier) trailers(id string) []string {
	return append(f.converged(), git.SourceTrailer(id))
}

func (f *convergenceFrontier) converged() []string {
	var trailers []string
	for _, head := range f.heads {
		trailers = append(trailers, git.ConvergedTrailer(head, f.line))
	}
	return trailers
}

// settle notes that a patch carrying the frontier's trailers has landed.
func (f *convergenceFrontier) settle(dstHead string) {
	f.heads = nil
	f.landed = dstHead
}

// record persists whatever remains of the frontier at the end of a run,
// reporting whether it created a commit. The last commit the run landed
// carries the record when there is one, keeping the destination history
// free of bookkeeping commits; otherwise a single empty anchor does, however
// many commits converged. Commits that existed before the run are never
// rewritten.
func (f *convergenceFrontier) record(dst *git.Repo, view string) (bool, error) {
	if len(f.heads) == 0 {
		return false, nil
	}
	head, err := dst.Head()
	if err != nil {
		return false, err
	}
	trailers := f.converged()
	if head == f.landed {
		return false, dst.AppendTrailersToHead(trailers...)
	}
	trailers = append(trailers, git.EmptyAnchorTrailer(view), git.SourceTrailer(f.heads[len(f.heads)-1]))
	return true, dst.RecordEmptyAnchor(git.AppendTrailers("Record synchronization point\n\n"+
		"The destination already reflects the source through this point.", trailers...))
}

// pruneConverged drops the diffs whose post-image already matches the
// destination: the change is present through another route (cherry-picks,
// direct merges), and applying it again would only conflict with itself.
// Type changes serialize as a deletion followed by an addition of the same
// path, so a path is judged as a whole by its last diff.
func pruneConverged(src, dst *git.Repo, rules rules, c *git.Commit, diffs []git.Diff) ([]git.Diff, error) {
	final := make(map[string]git.Diff, len(diffs))
	for _, diff := range diffs {
		final[diff.Path] = diff
	}
	converged := make(map[string]bool, len(final))
	for path, diff := range final {
		ok, err := isConverged(src, dst, rules, diff)
		if err != nil {
			return nil, err
		}
		if ok {
			log.Printf("skipping converged %s in %s", path, c)
			converged[path] = true
		}
	}
	var kept []git.Diff
	for _, diff := range diffs {
		if !converged[diff.Path] {
			kept = append(kept, diff)
		}
	}
	return kept, nil
}

// isConverged reports whether the destination already holds the diff's
// post-image. Convergence requires content and, when the diff declares one,
// mode to match. A pure mode change declares no content at all, and leaves
// whatever the destination holds alone. Paths targeted by rewrite rules are
// compared in rewritten form: the recorded post-image is pre-rewrite, and
// treating equality with it as convergence would freeze un-rewritten content
// into the destination.
func isConverged(src, dst *git.Repo, rules rules, diff git.Diff) (bool, error) {
	curBlob, curMode, err := dst.HeadEntry(diff.Path)
	if err != nil {
		// Unreadable paths are left for application to judge, loudly.
		return false, nil
	}
	newMode, hasMode := diff.NewMode()
	newBlob, ok := diff.NewBlob()
	if !ok {
		return hasMode && newMode == curMode, nil
	}
	if isZeroBlob(newBlob) {
		return isZeroBlob(curBlob), nil
	}
	if rules.mayRewrite(diff.Path) && newMode != gitlinkMode && !bytes.Contains(diff.Meta, binaryPatchMarker) {
		content, err := src.ReadBlob(newBlob)
		if err != nil {
			return false, err
		}
		if newBlob, err = dst.WriteBlob(rules.rewriteContent(diff.Path, content)); err != nil {
			return false, err
		}
	}
	return curBlob == newBlob && (!hasMode || newMode == curMode), nil
}

// contributions derives, from the source history alone, which mirrored paths
// each commit settles itself rather than inherits.
type contributions struct {
	src       *git.Repo
	rules     rules
	dstPrefix string
	resumeID  string
	memo      map[string]map[string]bool
	// copies maps skipped copies to the paths whose content the destination
	// does not already hold as their original.
	copies map[string]map[string]bool
	// deferred holds paths withheld from superseded merges.
	deferred map[string]bool
}

// of returns the unstripped, destination-relative paths the commit settles. For
// a regular commit those are the paths it changes. A merge settles none that
// it takes unchanged from a parent while nothing it brings in on top of that
// parent touches them: such a path is replicated by that parent's history
// alone, and how the destination resolved that history must not be overridden
// by the mere fact of merging. Everything else is the merge's doing:
// hand-resolved content, paths both sides touched, and work it discards
// ("-s ours"). Monorepos merge branches that never touch the mirrored paths
// all the time; those merges settle nothing at all.
//
// Histories that are not replayed are never inherited from, as only the merge
// itself replicates them: parents unrelated to the resume point, and paths
// touched by skipped copies that the destination does not hold.
func (s *contributions) of(id string) (map[string]bool, error) {
	if paths, ok := s.memo[id]; ok {
		return paths, nil
	}
	parents, err := s.src.Parents(id)
	if err != nil {
		return nil, err
	}
	settled := make(map[string]bool)
	if len(parents) < 2 {
		if err := s.addChanges(settled, "", id); err != nil {
			return nil, err
		}
		s.memo[id] = settled
		return settled, nil
	}
	changes, err := s.parentChanges(id, parents)
	if err != nil {
		return nil, err
	}
	for _, paths := range changes {
		maps.Copy(settled, paths)
	}
	copied, err := s.copiedPaths(id, parents)
	if err != nil {
		return nil, err
	}
	for i, parent := range parents {
		var same []string
		for path := range settled {
			if !changes[i][path] && !copied[path] {
				same = append(same, path)
			}
		}
		if len(same) == 0 {
			continue
		}
		if s.resumeID != "" {
			related, err := s.src.HasCommonAncestor(s.resumeID, parent)
			if err != nil {
				return nil, err
			}
			if !related {
				continue
			}
		}
		brought, err := s.src.RevListTouching(parent, id, same, s.dstPrefix)
		if err != nil {
			return nil, err
		}
		touched := make(map[string]bool)
		for _, c := range brought {
			if c == id {
				continue
			}
			paths, err := s.of(c)
			if err != nil {
				return nil, err
			}
			for path := range paths {
				touched[path] = true
			}
		}
		for _, path := range same {
			if !touched[path] {
				delete(settled, path)
			}
		}
	}
	s.memo[id] = settled
	return settled, nil
}

// parentChanges returns the unstripped paths in which the commit differs from
// each of the parents.
func (s *contributions) parentChanges(id string, parents []string) ([]map[string]bool, error) {
	changes := make([]map[string]bool, len(parents))
	for i, parent := range parents {
		changes[i] = make(map[string]bool)
		if err := s.addChanges(changes[i], parent, id); err != nil {
			return nil, err
		}
	}
	return changes, nil
}

// joinsUnrelated reports whether the merge joins histories without a common
// ancestor.
func (s *contributions) joinsUnrelated(id string) (bool, error) {
	parents, err := s.src.Parents(id)
	if err != nil {
		return false, err
	}
	for _, parent := range parents[1:] {
		related, err := s.src.HasCommonAncestor(parents[0], parent)
		if err != nil || !related {
			return !related, err
		}
	}
	return false, nil
}

// copiedPaths returns the paths of the skipped copies that the merge brings in
// on top of any of its parents.
func (s *contributions) copiedPaths(id string, parents []string) (map[string]bool, error) {
	paths := make(map[string]bool)
	if len(s.copies) == 0 {
		return paths, nil
	}
	for _, parent := range parents {
		brought, err := s.src.RevListExcluding(id, parent)
		if err != nil {
			return nil, err
		}
		for _, c := range brought {
			for path := range s.copies[c] {
				paths[path] = true
			}
		}
	}
	return paths, nil
}

// addCopy registers a commit skipped for carrying shipit ids. Paths whose
// content equals what an original in the destination's own history recorded
// merely came back, and need no replication.
func (s *contributions) addCopy(dst *git.Repo, c *git.Commit) error {
	id := c.Digest.Hex()
	changed, err := s.of(id)
	if err != nil {
		return err
	}
	var originals []string
	for _, original := range c.OwnLineShipitIDs() {
		// Unresolvable ids name commits of other repositories.
		if _, err := dst.RevParse(original + "^{commit}"); err != nil {
			continue
		}
		native, err := dst.IsAncestor(original, "HEAD")
		if err != nil {
			return err
		}
		if native {
			originals = append(originals, original)
		}
	}
	paths := make(map[string]bool)
	for path := range changed {
		blob, _, err := s.src.EntryAt(id, s.src.SourcePath(path, s.dstPrefix))
		if err != nil {
			return err
		}
		held := false
		for _, original := range originals {
			if b, _, err := dst.EntryAt(original, path); err != nil {
				return err
			} else if b == blob {
				held = true
				break
			}
		}
		if !held {
			paths[path] = true
		}
	}
	if len(paths) > 0 {
		s.copies[id] = paths
	}
	return nil
}

func (s *contributions) addChanges(paths map[string]bool, parent, id string) error {
	changed, err := s.src.InScopeChanges(parent, id, s.dstPrefix)
	if err != nil {
		return err
	}
	for _, path := range changed {
		if stripped, _ := s.rules.isPathStripped(path); !stripped {
			paths[path] = true
		}
	}
	return nil
}

// toReconcile returns the paths merge m must reconcile. These are the paths it
// settles, less those touched by a descendant of it that the destination
// already accounts for: writing the merge's historical state over them would
// undo that descendant, which is not applied again. That arises for merges
// that earlier versions left unrecorded, once a side branch becomes the resume
// point. Such paths are deferred to the next merge they pass through, whose
// state includes the descendant's.
func (s *contributions) toReconcile(m, srcBranch string, accounted map[string]bool) (map[string]bool, error) {
	settled, err := s.of(m)
	if err != nil {
		return nil, err
	}
	paths := maps.Clone(settled)
	if len(s.deferred) > 0 {
		parents, err := s.src.Parents(m)
		if err != nil {
			return nil, err
		}
		changes, err := s.parentChanges(m, parents)
		if err != nil {
			return nil, err
		}
		for _, changed := range changes {
			for path := range changed {
				if s.deferred[path] {
					paths[path] = true
					delete(s.deferred, path)
				}
			}
		}
	}
	if len(paths) == 0 || len(accounted) == 0 {
		return paths, nil
	}
	descendants, err := s.src.RevList("--ancestry-path", m+".."+srcBranch)
	if err != nil {
		return nil, err
	}
	for _, c := range descendants {
		if !accounted[c] {
			continue
		}
		touched, err := s.of(c)
		if err != nil {
			return nil, err
		}
		for path := range touched {
			if paths[path] {
				log.Printf("merge %s: %s was changed since by already synchronized %s; leaving it alone", m[:7], path, c[:7])
				delete(paths, path)
				s.deferred[path] = true
			}
		}
	}
	return paths, nil
}
