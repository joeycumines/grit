package git

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// A TreeEntry records the desired state of a single path within a tree:
// its repository-relative path, its mode, and its blob digest.
type TreeEntry struct {
	Path string
	Mode string
	Blob string
}

// Parents returns the digests of the provided commit's parents, in
// order. A root commit has no parents.
func (r *Repo) Parents(commit string) ([]string, error) {
	out, err := r.git(nil, "rev-list", "--parents", "-n", "1", commit)
	if err != nil {
		return nil, err
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return nil, fmt.Errorf("no output for commit %s", commit)
	}
	// The first token is the commit itself; the rest are its parents.
	return fields[1:], nil
}

// IsMerge reports whether the provided commit has more than one parent.
func (r *Repo) IsMerge(commit string) (bool, error) {
	parents, err := r.Parents(commit)
	if err != nil {
		return false, err
	}
	return len(parents) > 1, nil
}

// InPrefix reports whether the provided repository-relative path lies
// within the repo's prefix view: equal to the prefix or nested beneath
// it, respecting directory boundaries.
func (r *Repo) InPrefix(p string) bool {
	return pathInPrefix(p, r.prefix)
}

// joinDst relocates a prefix-stripped path under a destination prefix,
// whatever spelling the prefix uses: an empty prefix leaves the path alone,
// a slash-terminated prefix concatenates, and any other non-empty prefix
// gains the separator it lacks.
func joinDst(prefix, rel string) string {
	if prefix == "" {
		return rel
	}
	if strings.HasSuffix(prefix, "/") {
		return prefix + rel
	}
	if rel == "" {
		return prefix
	}
	return prefix + "/" + rel
}

// scopedPath pairs a candidate path's repository-full form with its
// prefix-stripped form: the full path addresses git exactly as the tree
// stores it, the stripped form relocates the path under the destination
// prefix.
type scopedPath struct {
	full string
	rel  string
}

// MergeChangeset computes what reconciling the merge commit into a
// destination requires, as viewed through dstPrefix: entries whose
// content and mode must hold after the merge, and paths that must be
// removed. Candidate paths are those changed between the merge and any
// of its parents; a candidate absent from the merge's own tree is a
// removal (an "-s ours" discard, for instance). A path matching the
// repo's prefix only by letter case aborts loudly rather than being
// silently dropped by tree-level matching.
//
// Entries and removals both carry destination-relative paths: entries
// pin the merge tree's blobs and modes, removals name the paths to
// clear. An empty result means the merge touches nothing in scope.
func (r *Repo) MergeChangeset(commit string, parents []string, dstPrefix string) ([]TreeEntry, []string, error) {
	candidates := map[string]bool{}
	for _, p := range parents {
		out, err := r.git(nil, "diff-tree", "-r", "--name-only", "--no-renames", "-z", p, commit)
		if err != nil {
			return nil, nil, err
		}
		for path := range strings.SplitSeq(string(out), "\x00") {
			if path != "" {
				candidates[path] = true
			}
		}
	}
	sorted := make([]string, 0, len(candidates))
	for p := range candidates {
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)

	var inScope []scopedPath
	for _, p := range sorted {
		if !pathInPrefix(p, r.prefix) {
			if isCaseMismatch(p, r.prefix) {
				return nil, nil, fmt.Errorf("merge %s changes %s which matches prefix %q only by letter case; fix the configured prefix", commit, p, r.prefix)
			}
			continue
		}
		inScope = append(inScope, scopedPath{
			full: p,
			rel:  strings.TrimPrefix(strings.TrimPrefix(p, r.prefix), "/"),
		})
	}
	if len(inScope) == 0 {
		return nil, nil, nil
	}

	// Specs are resolved in bounded batches: a merge touching thousands
	// of files would otherwise exceed the OS argv limit (notably small on
	// macOS) when every path rides along as a command-line argument.
	const lsTreeBatch = 500
	state := map[string]TreeEntry{}
	for start := 0; start < len(inScope); start += lsTreeBatch {
		end := min(start+lsTreeBatch, len(inScope))
		specs := make([]string, 0, end-start)
		for _, s := range inScope[start:end] {
			specs = append(specs, ":(literal)"+s.full)
		}
		out, err := r.git(nil, append([]string{"-c", "core.quotePath=false", "ls-tree", "-r", "-z", commit, "--"}, specs...)...)
		if err != nil {
			return nil, nil, err
		}
		for line := range strings.SplitSeq(string(out), "\x00") {
			if line == "" {
				continue
			}
			meta, p, ok := strings.Cut(line, "\t")
			if !ok {
				return nil, nil, fmt.Errorf("malformed ls-tree output %q", line)
			}
			fields := strings.Fields(meta)
			if len(fields) != 3 {
				return nil, nil, fmt.Errorf("malformed ls-tree entry %q", line)
			}
			state[p] = TreeEntry{Path: p, Mode: fields[0], Blob: fields[2]}
		}
	}
	var (
		entries  []TreeEntry
		removals []string
	)
	for _, s := range inScope {
		if e, ok := state[s.full]; ok {
			e.Path = joinDst(dstPrefix, s.rel)
			entries = append(entries, e)
		} else {
			removals = append(removals, joinDst(dstPrefix, s.rel))
		}
	}
	return entries, removals, nil
}

// InScopeChanges returns the destination-relative paths, within the repo's
// prefix and as viewed through dstPrefix, that a commit changes relative to
// the provided parent, or to its sole parent if none is provided.
func (r *Repo) InScopeChanges(parent, commit, dstPrefix string) ([]string, error) {
	args := []string{"diff-tree", "-r", "--name-only", "--no-renames", "-z"}
	if parent != "" {
		args = append(args, parent, commit)
	} else {
		args = append(args, "--root", "--no-commit-id", commit)
	}
	out, err := r.git(nil, append(args, r.scopeSpec()...)...)
	if err != nil {
		return nil, err
	}
	var paths []string
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" && pathInPrefix(p, r.prefix) {
			paths = append(paths, joinDst(dstPrefix, strings.TrimPrefix(strings.TrimPrefix(p, r.prefix), "/")))
		}
	}
	return paths, nil
}

// scopeSpec returns the arguments limiting a command to the repo's prefix.
func (r *Repo) scopeSpec() []string {
	if r.prefix == "" {
		return nil
	}
	return []string{"--", ":(top,literal)" + r.prefix}
}

// RevListTouching returns the commits reachable from commit but not from
// base that may have changed any of the destination-relative paths, as
// produced by InScopeChanges for the same dstPrefix.
func (r *Repo) RevListTouching(base, commit string, paths []string, dstPrefix string) ([]string, error) {
	var commits []string
	// Pathspecs are batched like MergeChangeset's, for the same reason.
	const batch = 500
	for start := 0; start < len(paths); start += batch {
		specs := []string{"--"}
		for _, p := range paths[start:min(start+batch, len(paths))] {
			specs = append(specs, ":(top,literal)"+r.SourcePath(p, dstPrefix))
		}
		regular, err := r.RevList(append([]string{"--no-merges", "--full-history", base + ".." + commit}, specs...)...)
		if err != nil {
			return nil, err
		}
		merges, err := r.mergesChanging(base+".."+commit, specs)
		if err != nil {
			return nil, err
		}
		commits = append(append(commits, regular...), merges...)
	}
	return commits, nil
}

// MergesInScope returns the merges of a revision range whose state within the
// repo's prefix differs from that of any of their parents.
func (r *Repo) MergesInScope(revs string) ([]string, error) {
	return r.mergesChanging(revs, r.scopeSpec())
}

// mergesChanging returns the merges of a revision range that differ from any
// of their parents in the paths of the pathspec arguments. Path limited
// history cannot answer this: it judges a merge by its parents within the
// range alone, hiding merges that override what they merge in.
func (r *Repo) mergesChanging(revs string, specs []string) ([]string, error) {
	list, err := r.git(nil, "rev-list", "--merges", revs)
	if err != nil || len(list) == 0 {
		return nil, err
	}
	out, err := r.git(list, append([]string{"diff-tree", "--stdin", "-m", "-r", "--raw", "--no-renames"}, specs...)...)
	if err != nil {
		return nil, err
	}
	// Each differing parent yields the merge's digest followed by raw diff
	// lines, which begin with a colon.
	var merges []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if line == "" || line[0] == ':' {
			continue
		}
		if id := strings.Fields(line)[0]; len(merges) == 0 || merges[len(merges)-1] != id {
			merges = append(merges, id)
		}
	}
	return merges, nil
}

// SourcePath inverts the relocation of a path under the destination prefix:
// it returns the repository-full path behind a destination-relative one.
func (r *Repo) SourcePath(p, dstPrefix string) string {
	if dstPrefix != "" {
		p = strings.TrimPrefix(strings.TrimPrefix(p, strings.TrimSuffix(dstPrefix, "/")), "/")
	}
	return joinDst(r.prefix, p)
}

// ReadBlob returns the content of the named blob.
func (r *Repo) ReadBlob(blob string) ([]byte, error) {
	return r.git(nil, "cat-file", "blob", blob)
}

// WriteBlob stores content verbatim, bypassing worktree filters, and returns
// its digest.
func (r *Repo) WriteBlob(content []byte) (string, error) {
	if content == nil {
		content = []byte{}
	}
	out, err := r.git(content, "hash-object", "-w", "--stdin", "--no-filters")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// DesiredTree builds and returns a tree object capturing the provided
// overrides on top of HEAD's current tree: each entry pins its path to
// the given blob and mode; each removal deletes its path. HEAD must
// resolve; an unborn repository fails loudly.
//
// The build runs against a temporary index so that the repository's
// real index and working tree are untouched; the temporary index is
// removed before return. Callers compare the result against
// HEAD^{tree} to detect merges that change nothing in scope.
func (r *Repo) DesiredTree(entries []TreeEntry, removals []string) (string, error) {
	tmp, err := os.CreateTemp(filepath.Join(r.root, ".git"), "grit-index")
	if err != nil {
		return "", err
	}
	indexFile := tmp.Name()
	tmp.Close()
	defer os.Remove(indexFile)
	env := []string{"GIT_INDEX_FILE=" + indexFile}
	if _, err := r.gitEnv(env, nil, "read-tree", "HEAD"); err != nil {
		return "", fmt.Errorf("read-tree HEAD: %v", err)
	}
	// Removals precede additions: a merge converting a file to a
	// directory (or the reverse) would otherwise attempt to add an entry
	// while the conflicting path is still in the temporary index, which
	// git rejects as a file/directory conflict.
	for _, p := range removals {
		if _, err := r.gitEnv(env, nil, "update-index", "--force-remove", "--", p); err != nil {
			return "", fmt.Errorf("update-index --force-remove %s: %v", p, err)
		}
	}
	for _, e := range entries {
		cacheinfo := fmt.Sprintf("%s,%s,%s", e.Mode, e.Blob, e.Path)
		if _, err := r.gitEnv(env, nil, "update-index", "--add", "--cacheinfo", cacheinfo); err != nil {
			return "", fmt.Errorf("update-index --cacheinfo %s: %v", cacheinfo, err)
		}
	}
	out, err := r.gitEnv(env, nil, "write-tree")
	if err != nil {
		return "", fmt.Errorf("write-tree: %v", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// TreeDiffs returns the diffs that take HEAD's tree to the provided
// tree, parsed through the same machinery that reads serialized
// patches: each Diff's Meta carries the extended header lines up to
// the first hunk header (including full index lines), and Body carries
// everything from there on. Identical trees produce no diffs.
func (r *Repo) TreeDiffs(tree string) ([]Diff, error) {
	headTree, err := r.RevParse("HEAD^{tree}")
	if err != nil {
		return nil, err
	}
	if headTree == tree {
		return nil, nil
	}
	out, err := r.git(nil, "diff-tree", "-p", "--binary", "--full-index",
		"--no-renames", "--no-commit-id", headTree, tree)
	if err != nil {
		return nil, err
	}
	var diffs []Diff
	// Split on the full header: bare base85 binary-payload lines can start
	// with "diff" (no space in the payload alphabet), so the short prefix
	// would false-split inside binary sections and fail loudly downstream.
	// The trailing space is critical: base85 cannot encode a space, so
	// "diff --git " cannot appear mid-payload.
	err = foreach(out, "diff --git ", func(section []byte) error {
		header := scanLine(&section)
		path := parseDiffHeader(header)
		if path == nil {
			return errors.New("diff is missing header")
		}
		meta := next(&section, "@@")
		diffs = append(diffs, Diff{Path: string(path), Meta: meta, Body: section})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return diffs, nil
}

// AuthorIdent returns the commit's author ident in git's
// "Name <email>" form.
func (c *Commit) AuthorIdent() string {
	for _, h := range c.Headers {
		if h.K == "Author" {
			return h.V
		}
	}
	return ""
}

// AuthorTime returns the commit's author date.
func (c *Commit) AuthorTime() (time.Time, error) {
	for _, h := range c.Headers {
		if h.K == "Date" {
			return time.Parse(gitTimeLayout, h.V)
		}
	}
	return time.Time{}, errors.New("commit is missing a Date header")
}
