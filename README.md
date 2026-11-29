> This is a maintained fork of [Grit](https://github.com/grailbio/grit).

# Grit

![](https://github.com/joeycumines/grit/workflows/CI/badge.svg)

Grit synchronizes Git repository branches, copying commits from a source
repository to a destination repository. It is designed to mirror project
subtrees residing in a monorepo to standalone external repositories.

Merge commits are replicated, including hand-resolved conflict resolutions
("evil merges"), `-s ours` discards, and octopus joins.

## Installation

```sh
go install github.com/joeycumines/grit@latest
```

## Usage

```sh
grit [-push] [-dump] [-linearize] [-resolve-empty] <source> <destination> [rules...]
```

Repositories are specified as `url[,prefix[,branch]]`. The prefix defaults to
`""` (repository root) and branch defaults to `master`.

### Resolving conflicts

A conflicting patch pauses the run in the destination clone and prints how to
proceed. Edit and stage the files, run `git am --continue` there, and rerun the
same grit command: the resolution is final, and is never applied again.

When the patch should make no destination content changes, discard the attempt
and rerun the same command with `-resolve-empty` added:

```sh
git -C <clone> restore --source=HEAD --staged --worktree -- .
```

This works for every patch grit pauses. The paused session is bound to the
source and destination specs, rules, `-config` values, and linearization
setting used to create it. The flag refuses a changed configuration, unmerged
paths, sessions grit did not start, a moved `HEAD`, or any staged or unstaged
tracked changes. For older paused sessions without saved configuration, Grit
can verify source-commit ancestry but warns that it cannot check the original
prefix or rules. Untracked files are not part of this check.

Grit records an empty commit carrying the paused source patch's synchronization
tag and resumes processing in that invocation. With `-push`, it pushes on
success; without `-push`, the commits remain local in the destination cache
until a later invocation pushes them. A later conflict pauses again.

`git am --abort` and `git am --skip` record nothing, since grit cannot tell them
apart afterwards: the next run applies the patch again.

### What is recorded

Every commit grit lands carries a `fbshipit-source-id` trailer accounting for
its source commit: later runs neither reapply it nor override destination edits
made since. A commit whose changes were partly present already lands without
those, as noted by a `grit-convergence-pruned: <present>/<total>` trailer.

Source changes the destination already reflects in full create no commit. They
are recorded by a `grit-converged-source-id` trailer on the next commit grit
lands, on the run's last one, or, if the run lands none, by a single empty
commit, however many changes there were. Such empty commits also carry a
`grit-empty-anchor` trailer. A short digest binds these trailers to the prefixes
(and, for converged changes, the branches) they were recorded for.

A merge writes only the paths it settles itself: hand-resolved content, files
both sides changed, and work it discards. Other paths were replicated through
its parents' commits, and any conflict resolved there is left alone. Commits
excluded by `strip-commit` are likewise not brought back by merges.

Genuinely empty source commits, commits with no applicable diffs after prefixes
and rules, and merges of branches that contribute nothing to the mirrored paths
are skipped without a trace.

Keep the `-linearize` setting consistent across runs: changing it changes the
identity of every source commit behind a merge, so conflicts already resolved
for such commits can come up again.

## Cache Management

Clone caches reside in the operating system temporary directory by default and
are swept automatically: entries unused for 14 days (336 hours) are removed.
Set `GRIT_CACHE_DIR` to an absolute path to relocate caches to persistent
storage, and `GRIT_CACHE_TTL` to modify or disable (`0`) the sweep window.
Paused conflict-resolution sessions and unpushed commits grit authored are
never swept.

Other unpushed commits in a destination clone (made by hand, or stranded by the
destination branch moving) are never published. Grit sets them aside under
`refs/grit/preserved/` in the clone, says so, and continues from the
destination's tip. They remain there for as long as the cache entry does.

## Concurrency

Run one grit process per source/destination pair. On a single host, a
per-endpoint lock in the clone cache serializes concurrent runs against the
same destination. Across hosts without a shared filesystem, competing pushes
to the same destination branch fail non-fast-forward; rerunning sets the rejected
local commits aside and recomputes against the updated destination tip.

## Documentation

See the [package documentation](https://pkg.go.dev/github.com/joeycumines/grit) for
detailed documentation on merge replication, synchronization rules, and configuration.
