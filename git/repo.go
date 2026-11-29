// Copyright 2018 GRAIL, Inc. All rights reserved.
// Use of this source code is governed by the Apache 2.0
// license that can be found in the LICENSE file.

// Package git implements support for querying and patching
// git repositories. Operations in this package are intended
// to be used in command line tooling and are therefore
// generally fatal on error.
package git

import (
	"bytes"
	"crypto"
	_ "crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/grailbio/base/digest"
	"github.com/grailbio/base/flock"
	"github.com/grailbio/base/log"
)

// Dir is the directory in which git checkouts are made. It resolves to
// the OS temporary location by default, so caches are ephemeral and
// bounded by grit's built-in sweep; pointing GRIT_CACHE_DIR at durable
// storage is the explicit opt-in to persistent caching. TEST_TMPDIR
// overrides both for sandboxed test environments.
var Dir = resolveDir()

// CachePath returns the clone directory grit derives for the provided
// endpoint. The key covers everything that changes the clone's
// semantics: two configurations sharing a URL but differing in branch
// or prefix must not share a working clone, or preservation logic could
// carry one configuration's unpushed state into the other's push.
func CachePath(url, prefix, branch string) string {
	base := filepath.Base(url)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	h := sha256.New()
	h.Write([]byte(url))
	h.Write([]byte{0})
	h.Write([]byte(prefix))
	h.Write([]byte{0})
	h.Write([]byte(branch))
	b := h.Sum(nil)
	// 128 bits of digest make cross-configuration collisions negligible
	// while keeping directory names reasonably short.
	return filepath.Join(Dir, fmt.Sprintf("%s%x", base, b[:16]))
}

// LegacyCachePath returns the clone directory that versions prior to the
// per-endpoint keying derived for a URL, for announcement purposes.
func LegacyCachePath(url string) string {
	base := filepath.Base(url)
	base = strings.TrimSuffix(base, filepath.Ext(base))
	sum := sha256.Sum256([]byte(url))
	return filepath.Join(Dir, fmt.Sprintf("%s%02x%02x%02x%02x",
		base, sum[0], sum[1], sum[2], sum[3]))
}

// SHA1 is the digester used to represent Git hashes.
var SHA1 = digest.Digester(crypto.SHA1)

const gitTimeLayout = "Mon, 2 Jan 2006 15:04:05 -0700"

// A Repo is a cached git repository against which
// supported git operations are issued.
type Repo struct {
	url        string
	branch     string
	root       string
	prefix     string
	lock       *flock.T
	config     map[string]string
	originHead string
	preserve   bool
}

// CheckPrefixCasing verifies that every component of the configured
// prefix matches a path in HEAD's tree exactly. A component differing
// only by letter case would silently select nothing on tree-level
// pathspec matching and drop every diff on case-insensitive hosts;
// misconfiguration must abort loudly. Components that do not exist at
// all are allowed: they can legitimately appear later in the history
// during initial synchronization. Unborn repositories are permitted and
// handled by their callers.
func (r *Repo) CheckPrefixCasing(prefix string) error {
	p := strings.Trim(prefix, "/")
	if p == "" {
		return nil
	}
	cur := ""
	for part := range strings.SplitSeq(p, "/") {
		var args []string
		if cur == "" {
			args = []string{"-c", "core.quotePath=false", "ls-tree", "-z", "--name-only", "HEAD"}
		} else {
			args = []string{"-c", "core.quotePath=false", "ls-tree", "-z", "--name-only", "HEAD:" + strings.TrimSuffix(cur, "/")}
		}
		out, err := r.git(nil, args...)
		if err != nil {
			// An unborn or otherwise unreadable HEAD is not a casing
			// problem; leave it to the caller's normal flows.
			return nil
		}
		var foldMatch string
		found := false
		for entry := range strings.SplitSeq(string(out), "\x00") {
			if entry == "" {
				continue
			}
			name := path.Base(entry)
			if name == part {
				found = true
				break
			}
			if foldMatch == "" && strings.EqualFold(name, part) {
				foldMatch = name
			}
		}
		if !found {
			if foldMatch != "" {
				have := p[:len(cur)]
				return fmt.Errorf("configured prefix %q does not match the repository: at HEAD, %q differs from %q only by letter case; fix the prefix spelling", p, have+foldMatch, have+part)
			}
			return nil
		}
		cur = cur + part + "/"
	}
	return nil
}

// pathInPrefix reports whether p lies within prefix's scope: equal to
// it, or nested beneath it when the prefix is slash-terminated or the
// next path byte is a slash. A bare string-prefix match ("docs"
// matching "docs.txt") must not count as containment: TrimPrefix would
// mangle such a path into a phantom sibling of the prefix directory.
func pathInPrefix(p, prefix string) bool {
	if prefix == "" {
		return true
	}
	if !strings.HasPrefix(p, prefix) {
		return false
	}
	return len(p) == len(prefix) || strings.HasSuffix(prefix, "/") || p[len(prefix)] == '/'
}

// isCaseMismatch reports whether diffPath falls within prefix's scope
// but differs from it by letter case alone, a state that tree-level
// matching silently drops and that must therefore abort loudly.
// Comparison is rune-wise simple case folding without any lowercasing
// precheck, so fold-equivalent scripts (Greek sigma variants) count as
// case differences. The span must respect the same directory boundary
// as pathInPrefix; byte inequality of the leading span then
// distinguishes genuine mismatches from exact matches, which report
// false.
func isCaseMismatch(diffPath, prefix string) bool {
	if prefix == "" {
		return false
	}
	prefixRunes := []rune(prefix)
	diffRunes := []rune(diffPath)
	if len(diffRunes) < len(prefixRunes) {
		return false
	}
	for i, r := range prefixRunes {
		if !strings.EqualFold(string(diffRunes[i]), string(r)) {
			return false
		}
	}
	if len(diffRunes) > len(prefixRunes) &&
		prefixRunes[len(prefixRunes)-1] != '/' && diffRunes[len(prefixRunes)] != '/' {
		return false
	}
	return string(diffRunes[:len(prefixRunes)]) != prefix
}

// InProgressAM reports whether a git am session is paused in the
// repository, awaiting conflict resolution.
func (r *Repo) InProgressAM() (bool, error) {
	_, err := os.Stat(filepath.Join(r.root, ".git", "rebase-apply"))
	if err == nil {
		return true, nil
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	return false, err
}

// IsAncestor reports whether ancestor is equal to or an ancestor of
// descendant. Exit status 1 from --is-ancestor is a clean negative for
// every non-ancestral relation: a descendant, a commit on a divergent
// line, or an entirely unrelated history. Every other git failure (bad
// revision, transient error) is returned, so callers cannot mistake a
// broken read for a clean negative and discard state on its strength.
func (r *Repo) IsAncestor(ancestor, descendant string) (bool, error) {
	// Use --is-ancestor rather than parsing merge-base output: the
	// command's exit code is the authoritative signal (0 = ancestor, 1 =
	// not, other = error), and it works correctly for both full digests
	// and legacy abbreviated ids, which the output-string comparison
	// this function previously performed would always reject.
	_, err := r.git(nil, "merge-base", "--is-ancestor", ancestor, descendant)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// HasCommonAncestor reports whether the two revisions share any common
// ancestor, i.e., whether their histories intersect at all. Git documents
// merge-base's exit status 1 as "no merge base found", which is exactly the
// disjoint case; every other failure is an error rather than a silent
// negative.
func (r *Repo) HasCommonAncestor(a, b string) (bool, error) {
	_, err := r.git(nil, "merge-base", a, b)
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

// RevListExcluding returns the digests of commits reachable from tip but not
// reachable from any of the excluded revisions.
func (r *Repo) RevListExcluding(tip string, exclude ...string) ([]string, error) {
	return r.RevList(append([]string{tip, "--not"}, exclude...)...)
}

// RevList returns the digests "git rev-list" reports for the arguments.
func (r *Repo) RevList(args ...string) ([]string, error) {
	out, err := r.git(nil, append([]string{"rev-list"}, args...)...)
	if err != nil {
		return nil, err
	}
	return strings.Fields(string(out)), nil
}

// OriginHead returns the digest of the repository's remote tip for the
// configured branch, as of the most recent Open. The value is a
// snapshot: a concurrent third-party push makes comparisons against it
// stale, which is benign here: the next run re-syncs, and a stale push
// fails loudly rather than silently.
func (r *Repo) OriginHead() string {
	return r.originHead
}

// Head returns the digest of the commit HEAD refers to.
func (r *Repo) Head() (string, error) {
	return r.RevParse("HEAD")
}

// RevParse returns the digest that the provided revision resolves to.
func (r *Repo) RevParse(rev string) (string, error) {
	out, err := r.git(nil, "rev-parse", rev)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// HeadEntry returns the git blob digest and file mode that HEAD's tree
// records for the provided repository-relative path. Paths absent from
// the tree return the zero digest with an empty mode, mirroring the
// index line of git diffs. Tree reads are inherently case-sensitive and
// reflect committed state only, so convergence decisions are immune to
// worktree leftovers (untracked files, conflict markers) and to the
// filesystem's case sensitivity; an incoming addition colliding with an
// untracked leftover instead fails loudly at application time.
func (r *Repo) HeadEntry(path string) (digest, mode string, err error) {
	return r.EntryAt("HEAD", path)
}

// EntryAt behaves like HeadEntry for the tree of an arbitrary revision.
func (r *Repo) EntryAt(rev, path string) (digest, mode string, err error) {
	// :(literal) disables pathspec globbing so metacharacters in file
	// names cannot alias sibling entries; tree reads are case-exact and
	// reflect committed state only.
	out, err := r.git(nil, "ls-tree", "-z", rev, "--", ":(literal)"+path)
	if err != nil {
		return "", "", err
	}
	var lines []string
	for line := range strings.SplitSeq(string(out), "\x00") {
		if line != "" {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return zeroBlob, "", nil
	}
	if len(lines) > 1 {
		return "", "", fmt.Errorf("path %s is ambiguous in the tree of %s (%d entries)", path, rev, len(lines))
	}
	fields := strings.Fields(strings.SplitN(lines[0], "\t", 2)[0])
	if len(fields) < 3 {
		return "", "", fmt.Errorf("malformed ls-tree output for %s: %q", path, lines[0])
	}
	return fields[2], fields[0], nil
}

// FetchObjects fetches the provided branch from the local repository at
// the provided path into a private ref, making the source repository's
// objects (in particular the pre-image blobs recorded by patches)
// available for three-way merges in this repository. The ref is local
// plumbing and is never pushed.
func (r *Repo) FetchObjects(path, branch string) error {
	_, err := r.git(nil, "fetch", "--no-tags", path,
		fmt.Sprintf("+refs/heads/%s:refs/grit/src", branch))
	return err
}

// Prefix returns the prefix within the repository, as specified in Open.
func (r *Repo) Prefix() string {
	return r.prefix
}

// RepoRoot returns the repository's working directory on the local
// filesystem.
func (r *Repo) RepoRoot() string {
	return r.root
}

func (r *Repo) String() string {
	return fmt.Sprintf("%s,%s,%s", r.url, r.prefix, r.branch)
}

// Close relinquishes the repo's lock. Repo operations may not
// be safely performed after the repository has been closed.
func (r *Repo) Close() error {
	if r.lock == nil {
		return nil
	}
	return r.lock.Unlock()
}

// Linearize linearizes the repository's history. The parent filter keeps
// the first parent only: filter-branch feeds the filter "-p <sha> -p <sha>
// ..." with a leading space, so fields 2 and 3 of the space split are the
// first "-p <sha>" pair (verified live on git 2.56.0; merges collapse to
// their first parent and single-parent commits keep theirs).
func (r *Repo) Linearize() error {
	_, err := r.git(nil, "filter-branch", "-f", "--parent-filter", `cut -f 2,3 -d " "`)
	return err
}

// Configure sets the configuration parameter named by key to
// the value value. Properties configured this way override
// Git's defaults (for example, sourced through a user's .gitconfig) for
// repo Git invocations.
func (r *Repo) Configure(key, value string) {
	if r.config == nil {
		r.config = make(map[string]string)
	}
	r.config[key] = value
}

// Log returns a set of commit objects representing the "git log" operation
// with the provided arguments, restricted to the repository's path prefix.
func (r *Repo) Log(args ...string) (commits []*Commit, err error) {
	args = append([]string{"log", "--pretty=medium", "--no-decorate"}, args...)
	if r.prefix != "" {
		args = append(args, "--", r.prefix)
	}
	out, err := r.git(nil, args...)
	if err != nil {
		// A pathspec that never existed in history yields empty output
		// and a successful exit on every git this supports, so this
		// branch is retained only for older gits that failed loudly with
		// this exact message. The empty result is the operative guard,
		// and the never-existed warning in main is what surfaces the
		// misconfiguration to the operator.
		if strings.Contains(err.Error(), "path not in the working tree") {
			log.Printf("%s: prefix %q is absent; treating log as empty", r.root, r.prefix)
			return nil, nil
		}
		return nil, err
	}
	return parseCommits(r, out)
}

// LogIgnoringPrefix behaves like Log but is never restricted to the
// repository's path prefix. Message-level state (such as shipit source
// ids) must be read through this method: worktree-dependent pathspecs
// would silently empty it when the prefix subtree is absent.
func (r *Repo) LogIgnoringPrefix(args ...string) ([]*Commit, error) {
	out, err := r.git(nil, append([]string{"log", "--pretty=medium", "--no-decorate"}, args...)...)
	if err != nil {
		return nil, err
	}
	return parseCommits(r, out)
}

var (
	prefixA = []byte("--- a/")
	prefixB = []byte("+++ b/")
)

// Patch returns a patch representing the commit named by the provided ID. Arg
// dstPrefix is the prefix of the destination repository. If dstPrefix!="",
// it is prepended to the pathnames in the patch.
func (r *Repo) Patch(id digest.Digest, dstPrefix string) (Patch, error) {
	// To minimize the amount of parsing we have to do here, first get the
	// diffs only, and then extract the rest of the message which can be
	// passed directly as a regular email.

	rawdiffs, err := r.git(nil, "format-patch",
		"--always", // to support empty commits
		"--no-renames", "--no-stat", "--stdout",
		"--format=", // diff content only
		// Serialize binary deltas as applicable binary patches, and
		// record full (unabbreviated) blob digests in index lines, so
		// that three-way merges reconstruct exact pre-images and
		// post-images are comparable byte-for-byte.
		"--binary", "--full-index",
		"-1", id.Hex(),
	)
	if err != nil {
		return Patch{}, err
	}
	raw, err := r.git(nil, "format-patch",
		"--always", "--no-renames", "--no-stat", "--binary", "--full-index", "-1", id.Hex(), "--stdout")
	if err != nil {
		return Patch{}, err
	}
	raw = bytes.TrimSuffix(raw, rawdiffs)
	patch, err := parsePatchHeader(raw)
	if err != nil {
		return Patch{}, fmt.Errorf("parse patch %v: %v", id, err)
	}

	// Split on the full header: bare base85 binary-payload lines can start
	// with "diff" (no space in the payload alphabet), so the short prefix
	// would false-split inside binary sections and fail loudly downstream.
	// The trailing space is critical: base85 cannot encode a space, so
	// "diff --git " cannot appear mid-payload.
	err = foreach(rawdiffs, "diff --git ", func(diff []byte) error {
		header := scanLine(&diff)
		path := parseDiffHeader(header)
		if path == nil {
			return errors.New("diff is missing header")
		}
		meta := next(&diff, "@@")
		patch.Diffs = append(patch.Diffs, Diff{Path: string(path), Meta: meta, Body: diff})
		return nil
	})
	if err != nil {
		return Patch{}, err
	}
	fixPath := func(p string) string {
		// Strip the prefix, then a directory separator exposed by an
		// unslash-terminated source prefix ("proj" against "proj/f.txt"
		// leaves "/f.txt"); destination paths must be relative, whatever
		// spelling the source prefix used.
		rest := strings.TrimPrefix(p, r.prefix)
		return joinDst(dstPrefix, strings.TrimPrefix(rest, "/"))
	}

	var diffs []Diff
	for _, diff := range patch.Diffs {
		if pathInPrefix(diff.Path, r.prefix) {
			diff.Path = fixPath(diff.Path)
			// Also rewrite any --- or +++ meta lines that begin with a/ or b/,
			// since they are also paths. The rest of meta is opaque to us.
			diff.Meta = rewriteDiffMeta(diff.Meta, fixPath)
			diffs = append(diffs, diff)
		} else if isCaseMismatch(diff.Path, r.prefix) {
			// A case-insensitive host or a mistyped configuration would
			// otherwise silently drop every diff of a renamed prefix.
			log.Fatalf("diff path %s matches prefix %q only by letter case; fix the configured prefix", diff.Path, r.prefix)
		} else {
			log.Debug.Printf("dropping diff with path %s not in prefix %s", diff.Path, r.prefix)
		}
	}
	patch.Diffs = diffs
	return patch, nil
}

// scanQuotedEnd returns the length of the leading C-quoted string in s
// (opening quote through closing quote), or -1 when unterminated. An odd
// run of backslashes before a quote leaves it escaped; only an unescaped
// quote terminates the scan.
func scanQuotedEnd(s string) int {
	if len(s) == 0 || s[0] != '"' {
		return -1
	}
	for i := 1; i < len(s); i++ {
		if s[i] != '"' {
			continue
		}
		bs := 0
		for j := i - 1; j >= 1 && s[j] == '\\'; j-- {
			bs++
		}
		if bs%2 == 0 {
			return i + 1
		}
	}
	return -1
}

// rewriteDiffMeta rewrites the a/ and b/ pathnames inside a diff's
// metadata section through fixPath, reproducing every other line
// byte-for-byte, including per-line trailing carriage returns, which
// must survive round trips even though they never participate in
// prefix inspection. The result carries no trailing newline, matching
// Diff.Meta's contract.
func rewriteDiffMeta(meta []byte, fixPath func(string) string) []byte {
	var out []byte
	for meta != nil {
		line := scanLine(&meta)
		hasCR := bytes.HasSuffix(line, []byte{'\r'})
		if hasCR {
			line = line[:len(line)-1]
		}
		switch {
		case bytes.HasPrefix(line, prefixA):
			// Unquoted form: `--- a/P`<suffix>. Git appends a tab plus
			// timestamp suffix on some outputs; only the path portion is
			// rewritten, mirroring the C-quoted branch below. When the
			// rewritten path gains quoting triggers, the line is promoted
			// to C-quoted form, mirroring Patch.Write's gate: git
			// rejects raw control bytes in unquoted headers.
			rest := string(line[len(prefixA):])
			path, suffix, _ := strings.Cut(rest, "\t")
			fixed := fixPath(path)
			sfx := ""
			if strings.Contains(rest, "\t") {
				sfx = "\t" + suffix
			}
			if strings.ContainsAny(fixed, "\"\\\t\n\r") || hasControlChars(fixed) {
				out = append(out, []byte(`--- `+quotePath("a/"+fixed))...)
			} else {
				out = append(out, prefixA...)
				out = append(out, fixed...)
			}
			out = append(out, sfx...)
		case bytes.HasPrefix(line, prefixB):
			rest := string(line[len(prefixB):])
			path, suffix, _ := strings.Cut(rest, "\t")
			fixed := fixPath(path)
			sfx := ""
			if strings.Contains(rest, "\t") {
				sfx = "\t" + suffix
			}
			if strings.ContainsAny(fixed, "\"\\\t\n\r") || hasControlChars(fixed) {
				out = append(out, []byte(`+++ `+quotePath("b/"+fixed))...)
			} else {
				out = append(out, prefixB...)
				out = append(out, fixed...)
			}
			out = append(out, sfx...)
		case bytes.HasPrefix(line, []byte(`--- "a/`)), bytes.HasPrefix(line, []byte(`+++ "b/`)):
			// C-quoted form: `--- "a/P"<suffix>` / `+++ "b/P"<suffix>`.
			// The escaped path is decoded, rewritten, and re-emitted in
			// git's exact quoting grammar; any suffix past the closing
			// quote (tab plus timestamp) is preserved byte-for-byte.
			rest := string(line[4:])
			end := scanQuotedEnd(rest)
			if end < 0 {
				out = append(out, line...)
				break
			}
			unquoted, err := strconv.Unquote(rest[:end])
			if err != nil {
				out = append(out, line...)
				break
			}
			suffix := rest[end:]
			side := "a"
			if bytes.HasPrefix(line, []byte("+++")) {
				side = "b"
			}
			fixed := fixPath(strings.TrimPrefix(unquoted, side+"/"))
			out = append(out, line[:4]...)
			out = append(out, []byte(quotePath(side+"/"+fixed))...)
			out = append(out, suffix...)
		default:
			out = append(out, line...)
		}
		if hasCR {
			out = append(out, '\r')
		}
		out = append(out, '\n')
	}
	return bytes.TrimSuffix(out, []byte{'\n'})
}

// Apply applies a patch to the repository.
func (r *Repo) Apply(patch Patch) error {
	if len(patch.Diffs) == 0 {
		return nil
	}
	var b bytes.Buffer
	if err := patch.Write(&b); err != nil {
		return fmt.Errorf("patch write: %v", err)
	}
	log.Debug.Printf("applying patch %s", patch.ID.Hex()[:7])
	// --3way falls back to a three-way merge (base = the pre-image blob
	// recorded in the patch's index line, ours = the local state,
	// theirs = the patched state) whenever the textual patch does not
	// apply. This converges content that arrived through other routes
	// instead of failing, while leaving genuine conflicts paused for
	// resolution.
	_, err := r.git(b.Bytes(), "am", "--3way", "--keep-non-patch", "--keep-cr")
	return err
}

// PatchIsEmpty reports whether the commit named by the provided digest
// contains no file changes (--always format-patch emits headers even
// for empty commits). Output is requested NUL-delimited and tested at
// raw length: pathnames may consist entirely of whitespace, so any
// trimming of line-oriented output would erase a real change.
func (r *Repo) PatchIsEmpty(id string) (bool, error) {
	out, err := r.git(nil, "diff-tree", "--no-commit-id", "--name-only", "-z", "-r", "--root", id)
	if err != nil {
		return false, err
	}
	return len(out) == 0, nil
}

// PrefixEverExisted reports whether any commit in the repository's
// history contains a path under the provided prefix. A prefix that
// never existed anywhere is the signature of a misspelled module name:
// selection legitimately finds nothing, but the misconfiguration would
// otherwise stay silent forever.
func (r *Repo) PrefixEverExisted(prefix string) (bool, error) {
	out, err := r.git(nil, "rev-list", "--count", "HEAD", "--", ":(literal)"+prefix)
	if err != nil {
		return false, err
	}
	count, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return false, fmt.Errorf("malformed rev-list --count output %q: %v", out, err)
	}
	return count > 0, nil
}

// ResetToCommit hard-resets the repository to the provided commit without
// touching any am session state. Used to roll back a just-applied patch
// when a post-commit step fails, so the source commit stays unprocessed.
func (r *Repo) ResetToCommit(commit string) error {
	_, err := r.git(nil, "reset", "--hard", commit)
	return err
}

// Push pushes the current state of the repository to the provided
// branch on the provided remote.
func (r *Repo) Push(remote, remoteBranch string) error {
	_, err := r.git(nil, "lfs", "push", remote, remoteBranch)
	if err != nil {
		return err
	}
	_, err = r.git(nil, "push", remote, "HEAD:"+remoteBranch)
	return err
}

// ListLFSPointers returns paths in the repository which are LFS
// pointers. The paths are relative to the repository's root.
func (r *Repo) ListLFSPointers() (pointers []string, err error) {
	lines, err := r.git(nil, "lfs", "ls-files")
	if err != nil {
		return nil, err
	}
	return lfsPointers(lines, r.prefix)
}

// lfsPointers filters a git-lfs ls-files listing down to the paths
// under prefix, returning them prefix-stripped. Containment uses the
// same directory-boundary semantics as patch routing: a path that
// merely shares the prefix's leading bytes ("catrate.txt" under prefix
// "catrate") is skipped whole instead of being retained and mangled by
// a byte-level TrimPrefix.
func lfsPointers(listing []byte, prefix string) (pointers []string, err error) {
	for lines := listing; lines != nil; {
		line := scanLine(&lines)
		if len(line) == 0 {
			continue
		}
		// The pathname is everything after the first two whitespace
		// fields (oid and marker): it may itself contain spaces, so it
		// must not be split further.
		fields := bytes.Fields(line)
		if len(fields) < 3 {
			return nil, fmt.Errorf("malformed git lfs ls-files output %q", line)
		}
		rest := bytes.TrimPrefix(line, fields[0])
		rest = bytes.TrimLeft(rest, " \t")
		rest = bytes.TrimPrefix(rest, fields[1])
		path := string(bytes.TrimLeft(rest, " \t"))
		if !pathInPrefix(path, prefix) {
			log.Debug.Printf("skipping LFS file %s: not in repo's prefix %s", path, prefix)
			continue
		}
		pointers = append(pointers, strings.TrimPrefix(strings.TrimPrefix(path, prefix), "/"))
	}
	return pointers, nil
}

// CopyLFSObject copies the object referred to by the provided pointer
// from the given source repository.
func (r *Repo) CopyLFSObject(src *Repo, pointer string) error {
	p, err := os.ReadFile(r.path(r.prefix, pointer))
	if err != nil {
		return err
	}
	var (
		q    = p
		line []byte
		oid  string
	)
	for q != nil {
		line = scanLine(&q)
		if !bytes.HasPrefix(line, []byte("oid ")) {
			continue
		}
		id, err := digest.Parse(string(line[4:]))
		if err != nil {
			return err
		}
		oid = id.Hex()
		break
	}
	if oid == "" {
		return errors.New("pointer file is missing oid")
	}
	opath := r.path(".git", "lfs", "objects", oid[:2], oid[2:4], oid)
	// Do we already have the object?
	if _, err := os.Stat(opath); err == nil {
		log.Debug.Printf("object %s for pointer %s already exists", oid[:7], pointer)
		return nil
	}
	log.Debug.Printf("copying object %s for pointer %s", oid[:7], pointer)
	os.MkdirAll(filepath.Dir(opath), 0700)
	tmp, err := os.Create(opath + ".grit")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := src.gitIO(bytes.NewReader(p), tmp, "lfs", "smudge"); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), opath)
}

func (r *Repo) path(elems ...string) string {
	return filepath.Join(append([]string{r.root}, elems...)...)
}

func (r *Repo) git(stdin []byte, arg ...string) ([]byte, error) {
	var in io.Reader
	if stdin != nil {
		in = bytes.NewReader(stdin)
	}
	var out bytes.Buffer
	err := r.gitIO(in, &out, arg...)
	return out.Bytes(), err
}

// gitEnv behaves like git but runs the command with the provided extra
// environment entries layered over the process environment.
func (r *Repo) gitEnv(env []string, stdin []byte, arg ...string) ([]byte, error) {
	var in io.Reader
	if stdin != nil {
		in = bytes.NewReader(stdin)
	}
	var out bytes.Buffer
	err := r.gitIOEnv(env, in, &out, arg...)
	return out.Bytes(), err
}

// GitIO invokes a git command on the repository r. The provided
// arguments are passed to "git"; reader stdin is plumbed to the
// process input and its output is written to writer stdout. If an
// error occurs during the invocation of the "git" command, its
// standard error is included in the returned error.
func (r *Repo) gitIO(stdin io.Reader, stdout io.Writer, arg ...string) error {
	return r.gitIOEnv(nil, stdin, stdout, arg...)
}

func (r *Repo) gitIOEnv(env []string, stdin io.Reader, stdout io.Writer, arg ...string) error {
	args := []string{"-C", r.root}
	for _, k := range sortedKeys(r.config) {
		args = append(args, "-c")
		args = append(args, k+"="+r.config[k])
	}
	args = append(args, arg...)
	cmd := exec.Command("git", args...)
	cmd.Stdout = stdout
	cmd.Env = append(os.Environ(), env...)
	if len(arg) > 0 && arg[0] != "lfs" {
		cmd.Env = append(cmd.Env, "GIT_LFS_SKIP_SMUDGE=1")
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	cmd.Stdin = stdin
	log.Debug.Printf("%s: git %s", r.root, strings.Join(arg, " "))
	if err := cmd.Run(); err != nil {
		outerr := stderr.String()
		if len(outerr) > 0 {
			outerr = "\n" + outerr
		}
		return fmt.Errorf("%s: git %s: error: %w%s", r.root, strings.Join(arg, " "), err, outerr)
	}
	outerr := stderr.String()
	if len(outerr) > 0 {
		outerr = "\n" + outerr
	}
	log.Debug.Printf("%s: git %s: ok%s", r.root, strings.Join(arg, " "), outerr)
	return nil
}

// sortedKeys returns the map's keys in ascending order, so that -c flag
// emission order is deterministic across runs.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
