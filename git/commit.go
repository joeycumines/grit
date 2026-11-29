// Copyright 2018 GRAIL, Inc. All rights reserved.
// Use of this source code is governed by the Apache 2.0
// license that can be found in the LICENSE file.

package git

import (
	"bytes"
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"github.com/grailbio/base/digest"
	"github.com/grailbio/base/log"
)

var ownLineShipitIDRe = regexp.MustCompile(`(?m)^\s*(?:fb)?shipit-source-id: ([a-z0-9]+)\r?$`)

var ownLineGritTagRe = regexp.MustCompile(`(?m)^fbshipit-source-id: ([a-z0-9]+)\r?$`)

// OwnLineShipitIDs returns the shipit source ids recorded on their own
// lines in the commit message, the form grit writes. Matching anywhere
// in the body would let prose that quotes an id be mistaken for one;
// Log dedents four-space-indented lines, so indented
// quotations of ids remain an accepted residual ambiguity shared with
// ShipitID.
func (c *Commit) OwnLineShipitIDs() []string {
	var ids []string
	for _, match := range ownLineShipitIDRe.FindAllStringSubmatch(c.Body, -1) {
		ids = append(ids, match[1])
	}
	return ids
}

// OwnLineGritTagIDs returns the subset of ids written flush-left with
// the fb prefix, the exact serialization grit emits. Safety decisions
// about grit-authored state use this stricter form: prose quotations
// are conventionally indented or unprefixed, and a false positive here
// would publish foreign state.
func (c *Commit) OwnLineGritTagIDs() []string {
	var ids []string
	for _, match := range ownLineGritTagRe.FindAllStringSubmatch(c.Body, -1) {
		ids = append(ids, match[1])
	}
	return ids
}

var ownLineConvergedIDRe = regexp.MustCompile(`(?m)^grit-converged-source-id: ([0-9a-f]+) ([0-9a-f]+)\r?$`)

// OwnLineConvergedIDs returns the source ids recorded, within the provided
// scope, as already reflected by the destination without a commit of their
// own.
func (c *Commit) OwnLineConvergedIDs(scope string) []string {
	var ids []string
	for _, match := range ownLineConvergedIDRe.FindAllStringSubmatch(c.Body, -1) {
		if match[2] == scope {
			ids = append(ids, match[1])
		}
	}
	return ids
}

var ownLineEmptyAnchorRe = regexp.MustCompile(`(?m)^grit-empty-anchor: ([0-9a-f]+)\r?$`)

// OwnLineAnchorScopes returns the view scopes an empty anchor is bound to.
// Anchors written by hand or by earlier versions carry none.
func (c *Commit) OwnLineAnchorScopes() []string {
	var scopes []string
	for _, match := range ownLineEmptyAnchorRe.FindAllStringSubmatch(c.Body, -1) {
		scopes = append(scopes, match[1])
	}
	return scopes
}

var ownLineConvergenceMarkerRe = regexp.MustCompile(`(?m)^grit-convergence-pruned: ([0-9]+)/([0-9]+)\r?$`)

// OwnLineConvergenceMarkers reports the convergence-pruned markers grit
// writes on commits landed without their already converged diffs. Earlier
// versions left such commits untagged, so the authorship gates accept the
// marker as a second serialization.
// Each entry is the clean "old/new" id pair; line-ending bytes never
// leak into the returned values, matching OwnLineShipitIDs and
// OwnLineGritTagIDs.
func (c *Commit) OwnLineConvergenceMarkers() []string {
	var markers []string
	for _, match := range ownLineConvergenceMarkerRe.FindAllStringSubmatch(c.Body, -1) {
		markers = append(markers, match[1]+"/"+match[2])
	}
	return markers
}

func parseCommits(r *Repo, out []byte) (commits []*Commit, err error) {
	err = foreach(out, "commit", func(commit []byte) error {
		c := &Commit{repo: r}
		headers := scan(&commit, "\n")
		digest := scanLine(&headers)
		digest = bytes.TrimPrefix(digest, []byte("commit "))
		var err error
		c.Digest, err = SHA1.Parse(string(digest))
		if err != nil {
			return fmt.Errorf("invalid commit digest %v: %v", digest, err)
		}
		for headers != nil {
			line := scanLine(&headers)
			keyval := strings.SplitN(string(line), ":", 2)
			if len(keyval) != 2 {
				return fmt.Errorf("malformed commit header %q for commit %s", line, c.Digest)
			}
			key, val := keyval[0], keyval[1]
			val = strings.TrimLeftFunc(val, unicode.IsSpace)
			c.Headers = append(c.Headers, Header{key, val})
		}
		commit = bytes.TrimPrefix(commit, []byte("    "))
		c.Body = string(bytes.Replace(commit, []byte("\n    "), []byte("\n"), -1))
		commits = append(commits, c)
		return nil
	})
	return
}

// Header is a commit header.
type Header struct{ K, V string }

// Commit represents a single commit.
type Commit struct {
	// Digest is the git hash for the commit.
	Digest digest.Digest
	// Headers is the set of headers present in the commit.
	Headers []Header
	// Body is the commit message.
	Body string

	repo *Repo
}

var shipitRe = regexp.MustCompile(`(?:fb)?shipit-source-id: ([a-z0-9]+)`)

// ShipitID returns the shipit ID, if any.
func (c *Commit) ShipitID() (ids []string) {
	for _, g := range shipitRe.FindAllStringSubmatch(c.Body, -1) {
		if len(g) != 2 {
			log.Fatalf("invalid commit %s (%+v)", c, g)
			panic("not reached")
		}
		ids = append(ids, g[1])
	}
	return
}

// String returns a "one-line" commit message.
func (c *Commit) String() string {
	return fmt.Sprintf("%s: %s", c.Digest.Short(), c.Title())
}

// Title returns the commit's title (the first line of its body).
func (c *Commit) Title() string {
	return strings.SplitN(c.Body, "\n", 2)[0]
}
