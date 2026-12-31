// Copyright 2021 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package private

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"

	asymkey_model "forgejo.org/models/asymkey"
	"forgejo.org/modules/git"
)

// This file contains commit verification functions for refs passed across in hooks

// verifyCommits returns errUnverifiedCommit for the first commit of fact (git.PushFactRaw) without a verified signature.
// Force pushes are refused before, unless the pusher may make them. The server's own key, when it comes from git's config
// ([repository.signing] SIGNING_KEY = default), is the one git finds in configDir.
func verifyCommits(ctx context.Context, fact git.PushFact, configDir string, readFact func(git.PushFact, func(io.Reader) error) error) error {
	config := &git.Repository{Ctx: ctx, Path: configDir} // only its config is read
	return readFact(fact, func(r io.Reader) error {
		rd := bufio.NewReader(r)
		if _, err := rd.Peek(1); errors.Is(err, io.EOF) && (fact.Old == "" || fact.Old == fact.New) {
			return nil // no commit is new
		}
		for {
			sha, typ, size, err := git.ReadBatchLine(rd)
			if err != nil {
				return fmt.Errorf("unexpected git cat-file output: %w", err)
			}
			id, err := git.NewIDFromString(string(sha))
			if err != nil || typ != "commit" {
				return fmt.Errorf("unexpected git cat-file output for %q (%s)", sha, typ)
			}
			content := io.LimitReader(rd, size)
			commit, err := git.CommitFromReader(config, id, content)
			if err != nil {
				return err
			}
			if !asymkey_model.ParseCommitWithSignature(ctx, commit).Verified {
				return &errUnverifiedCommit{commit.ID.String()}
			}
			if _, err := io.Copy(io.Discard, content); err != nil {
				return err
			}
			if _, err := rd.Discard(1); err != nil {
				return fmt.Errorf("unexpected git cat-file output: %w", err)
			}
			if _, err := rd.Peek(1); errors.Is(err, io.EOF) {
				return nil
			}
		}
	})
}

type errUnverifiedCommit struct {
	sha string
}

func (e *errUnverifiedCommit) Error() string {
	return fmt.Sprintf("Unverified commit: %s", e.sha)
}

func isErrUnverifiedCommit(err error) bool {
	_, ok := err.(*errUnverifiedCommit)
	return ok
}
