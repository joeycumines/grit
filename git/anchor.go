// Copyright 2018 GRAIL, Inc. All rights reserved.
// Use of this source code is governed by the Apache 2.0
// license that can be found in the LICENSE file.

package git

import (
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
)

// SourceTrailer returns the trailer tagging a commit with the source commit
// it accounts for.
func SourceTrailer(id string) string { return "fbshipit-source-id: " + id }

// ConvergedTrailer returns the trailer recording that, along the line of
// history identified by scope, the destination already reflects the source
// commit and that all of its ancestors were dealt with.
func ConvergedTrailer(id, scope string) string {
	return "grit-converged-source-id: " + id + " " + scope
}

// EmptyAnchorTrailer returns the trailer binding an empty anchor to the view
// (source and destination prefix) it was recorded for: an empty commit
// touches no path that could otherwise tell views apart.
func EmptyAnchorTrailer(scope string) string { return "grit-empty-anchor: " + scope }

var gritTrailerRe = regexp.MustCompile(`^(?:fbshipit-source-id|grit-[a-z-]+): \S.*$`)

// AppendTrailers appends trailer lines to a commit message, separated from
// prose by exactly one blank line and joining any trailers grit already
// wrote at its end. The result carries no trailing newline.
func AppendTrailers(message string, trailers ...string) string {
	message = strings.TrimRight(message, "\r\n")
	if message != "" {
		message += "\n"
		if !gritTrailerRe.MatchString(message[strings.LastIndexByte(message[:len(message)-1], '\n')+1 : len(message)-1]) {
			message += "\n"
		}
	}
	return message + strings.Join(trailers, "\n")
}

// RecordEmptyAnchor commits the provided message on top of HEAD without any
// content change. Neither the index nor the worktree participates, so state
// left in them cannot leak into the commit.
func (r *Repo) RecordEmptyAnchor(message string) error {
	head, err := r.Head()
	if err != nil {
		return err
	}
	commit, err := r.commitTree(nil, message+"\n", "HEAD^{tree}", head)
	if err != nil {
		return fmt.Errorf("create empty anchor: %w", err)
	}
	return r.advanceHead("grit: record empty anchor", commit, head)
}

// AppendTrailersToHead replaces HEAD with a copy whose message additionally
// carries the provided trailers. It is meant for commits the current run
// created itself and has not published.
func (r *Repo) AppendTrailersToHead(trailers ...string) error {
	head, err := r.Head()
	if err != nil {
		return err
	}
	parents, err := r.Parents(head)
	if err != nil {
		return err
	}
	message, err := r.git(nil, "show", "--no-show-signature", "-s", "--format=%B", head)
	if err != nil {
		return err
	}
	authorEnv, err := r.authorEnvForCommit(head)
	if err != nil {
		return err
	}
	commit, err := r.commitTree(authorEnv, AppendTrailers(string(message), trailers...)+"\n", "HEAD^{tree}", parents...)
	if err != nil {
		return fmt.Errorf("append trailers to %s: %w", head, err)
	}
	return r.advanceHead("grit: record converged source commits", commit, head)
}

// commitTree creates a commit object without moving any ref. Unlike the
// porcelain, commit-tree ignores commit.gpgSign, so it is honored here: grit
// must not publish unsigned commits where git am would have signed them.
func (r *Repo) commitTree(env []string, message, treeish string, parents ...string) (string, error) {
	tree, err := r.RevParse(treeish)
	if err != nil {
		return "", err
	}
	sign, err := r.git(nil, "config", "--type=bool", "--get", "commit.gpgSign")
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return "", err
		}
	}
	args := []string{"commit-tree", tree}
	if strings.TrimSpace(string(sign)) == "true" {
		args = append(args, "-S")
	}
	for _, p := range parents {
		args = append(args, "-p", p)
	}
	out, err := r.gitEnv(env, []byte(message), args...)
	if err != nil {
		return "", err
	}
	commit := strings.TrimSpace(string(out))
	if commit == "" {
		return "", errors.New("commit-tree returned no commit id")
	}
	return commit, nil
}

// advanceHead moves HEAD from one commit to another, failing if it has moved
// in the meantime.
func (r *Repo) advanceHead(reason, to, from string) error {
	_, err := r.git(nil, "update-ref", "-m", reason, "HEAD", to, from)
	return err
}
