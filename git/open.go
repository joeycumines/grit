// Copyright 2018 GRAIL, Inc. All rights reserved.
// Use of this source code is governed by the Apache 2.0
// license that can be found in the LICENSE file.

package git

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/grailbio/base/flock"
	"github.com/grailbio/base/log"
)

// Open returns a repo representing the provided git remote url, branch, and
// prefix within the repository. The prefix is interpreted to provide
// a "view" into the git repository: all operations apply only to
// this prefix. The clone is a read-through cache of the remote: nothing
// is ever pushed from it, so its local state is always discarded in
// favor of the remote tip. Use OpenDestination for repositories whose
// local commits grit itself creates and must preserve across runs.
// Repositories are safe for concurrent operations across multiple uses
// on the same machine.
func Open(url, prefix, branch string) (*Repo, error) {
	return open(url, prefix, branch, false)
}

// OpenDestination behaves like Open but marks the clone as a
// synchronization destination: unpushed commits that grit authored (a
// paused or manually continued am session) survive across runs. Any other
// unpushed commits (foreign work, or a tail the remote has diverged from)
// are never published: they are set aside under refs/grit/preserved/ in
// the clone, announced loudly, and the clone is reset to the remote tip.
func OpenDestination(url, prefix, branch string) (*Repo, error) {
	return open(url, prefix, branch, true)
}

func open(url, prefix, branch string, preserve bool) (*Repo, error) {
	os.MkdirAll(Dir, 0700)
	path := CachePath(url, prefix, branch)
	r := &Repo{url: url, root: path, prefix: prefix, branch: branch, preserve: preserve}
	lock := flock.New(path + ".lock")
	if err := lock.Lock(context.Background()); err != nil {
		return nil, fmt.Errorf("lock %s: %v", path, err)
	}
	repo, err := r.openLocked()
	if err != nil {
		// Open failures release the lock; only success hands its
		// lifetime to the caller (until Close).
		lock.Unlock()
		return nil, err
	}
	r.lock = lock
	return repo, nil
}

// preservedRefPrefix namespaces the refs that keep unpublishable unpushed
// commits reachable after a destination clone is reset. They are local to
// the clone, never pushed, and live as long as the cache entry does.
const preservedRefPrefix = "refs/grit/preserved/"

// openLocked performs the open while the repository's lock is held.
func (r *Repo) openLocked() (*Repo, error) {
	// Announce caches abandoned by the key derivation change (they were
	// keyed by URL alone): paused sessions or resolved-but-unpushed work
	// left there by older versions require manual attention before they
	// are lost to cleanup. The notice fires at most once per process.
	legacy := LegacyCachePath(r.url)
	if legacy != r.root {
		if _, err := os.Stat(legacy); err == nil && announceLegacy(legacy) {
			log.Printf("note: legacy clone cache %s is no longer used; inspect it for paused sessions before deleting", legacy)
		}
	}

	// Stat under the lock: another process may have created the clone
	// while this one waited for it. A leftover directory that never
	// became a git repository (crash mid-clone) is removed so the entry
	// cannot wedge forever.
	fresh := false
	if _, statErr := os.Stat(r.root); statErr != nil {
		if !os.IsNotExist(statErr) {
			return nil, statErr
		}
		fresh = true
	} else if _, gitErr := os.Stat(filepath.Join(r.root, ".git")); gitErr != nil {
		if !os.IsNotExist(gitErr) {
			return nil, gitErr
		}
		if err := os.RemoveAll(r.root); err != nil {
			return nil, err
		}
		fresh = true
		log.Printf("removed incomplete clone cache %s left by an interrupted run", r.root)
	}
	if fresh {
		os.MkdirAll(r.root, 0777)
		// Clone the configured branch itself: a plain --single-branch
		// clone checks out the remote's default branch, which leaves
		// refs/heads/<branch> missing whenever the configuration names
		// a different branch and breaks every later local operation
		// against it.
		if _, err := r.git(nil, "clone", "--single-branch", "--branch", r.branch, r.url, r.root); err != nil {
			return nil, err
		}
	}
	if _, err := r.git(nil, "fetch", "origin", r.branch); err != nil {
		return nil, err
	}
	// Capture the remote tip now: any later fetch (e.g. object seeding)
	// overwrites FETCH_HEAD, and nothing re-reads FETCH_HEAD afterwards
	// (the originHead snapshot serves the preservation gate below and
	// main's push-time gate), so the overwrite is harmless, which keeps
	// grit compatible with git versions lacking --no-write-fetch-head.
	originHead, err := r.RevParse("FETCH_HEAD")
	if err != nil {
		return nil, err
	}
	r.originHead = originHead
	touchHeartbeat(r.root)
	// Destination clones preserve work that must survive across grit
	// invocations: a paused git am session awaiting conflict resolution,
	// and commits that a continued session has already created but that
	// have not been pushed yet. Every such commit is authored by grit,
	// carrying a shipit id or a convergence-pruned marker verified per
	// commit, and discarding it would destroy manually resolved work.
	// HEAD that is merely behind the remote tip is the normal case and
	// gets reset. Source clones are read-through caches: their local
	// state (including anything left behind by -linearize or a stray
	// session) is always discarded in favor of the remote tip, as is
	// the state of a freshly created clone, which simply starts wherever
	// the remote's default branch points and may be unrelated to the
	// configured branch.
	if r.preserve && !fresh {
		inProgress, err := r.InProgressAM()
		if err != nil {
			return nil, err
		}
		if inProgress {
			log.Printf("resuming interrupted git am session in %s", r.root)
			return r, nil
		}
		head, err := r.Head()
		if err != nil {
			return nil, err
		}
		ahead, err := r.IsAncestor(head, r.originHead)
		if err != nil {
			return nil, err
		}
		if !ahead {
			authored, err := r.PreservedTailIsGritAuthored(r.originHead)
			if err != nil {
				return nil, err
			}
			if authored {
				log.Printf("preserving %s: local commits from a resolved session have not been pushed yet", r.root)
				return r, nil
			}
			// Not connected to the remote tip or not entirely
			// grit-authored: a foreign history, a manual commit made
			// without grit's trailers, or a tail stranded by a remote
			// advance. None of it can be published as synchronization
			// work, but it may be the only copy of a manual resolution,
			// so a ref keeps it reachable across the reset below.
			ref := preservedRefPrefix + head
			if _, err := r.git(nil, "update-ref", "-m", "grit: set aside unpublishable commits", ref, head); err != nil {
				return nil, fmt.Errorf("set aside unpushed commits of %s: %w", r.root, err)
			}
			log.Error.Printf("%s holds unpushed commits that are not grit's own or do not descend from the remote tip; "+
				"discarding stale clone cache state; the commits remain at %s (untracked files are left in place): inspect with git -C %s log %s",
				r.root, ref, r.root, ref)
		}
	}
	_, _ = r.git(nil, "am", "--abort")
	if _, err := r.git(nil, "reset", "--hard", r.originHead); err != nil {
		return nil, err
	}
	return r, nil
}

// PreservedTailIsGritAuthored reports whether every commit between the
// provided origin tip and HEAD is state grit itself created: carrying
// either a shipit source id or a convergence-pruned marker. The origin
// tip must be an ancestor of HEAD; a tail sharing only a deeper merge
// base has diverged from the remote tip and can never be pushed (every
// push fails non-fast-forward), so it reports false like any other
// unpreservable lineage rather than deferring the loss to a doomed
// push cycle. Unrelated histories report false as well: nothing held
// locally descends from such a tip.
func (r *Repo) PreservedTailIsGritAuthored(originHead string) (bool, error) {
	mbOut, err := r.git(nil, "merge-base", originHead, "HEAD")
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			// Unrelated histories: nothing local descends from the
			// remote tip.
			return false, nil
		}
		if _, rerr := r.git(nil, "cat-file", "-e", originHead); rerr != nil {
			// The tip object is absent here (never fetched): nothing
			// local can descend from it, so this is disjointness, not
			// a failure worth surfacing.
			return false, nil
		}
		return false, err
	}
	if mb := strings.TrimSpace(string(mbOut)); mb != originHead {
		return false, nil
	}
	commits, err := r.LogIgnoringPrefix(originHead + "..HEAD")
	if err != nil {
		return false, err
	}
	for _, c := range commits {
		if len(c.OwnLineGritTagIDs()) == 0 && len(c.OwnLineConvergenceMarkers()) == 0 {
			return false, nil
		}
	}
	return true, nil
}
