// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package private

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	git_model "forgejo.org/models/git"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/git"
	"forgejo.org/modules/log"
	"forgejo.org/modules/private"
)

// Limits per hook request, so a huge push can't stall the hook. Vars so tests can lower them.
var (
	PushRuleMaxCommits = 1000
	PushRuleMaxPaths   = 100_000
)

const pushRuleMaxOutput = 16 << 20 // bytes buffered from one git command

var errPushTooLarge = errors.New("push too large to check")

// pushRuleError is a rejection reported to the pusher.
type pushRuleError string

func (e pushRuleError) Error() string { return string(e) }

// cappedBuffer fails writes past pushRuleMaxOutput, so a truncated output is never evaluated.
type cappedBuffer struct{ bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > pushRuleMaxOutput {
		return 0, errPushTooLarge
	}
	return b.Buffer.Write(p)
}

// loadPushRule returns the repository's push rule, nil without one. If it can't be loaded, it writes the response and
// returns false.
func (ctx *preReceiveContext) loadPushRule() (*git_model.PushRule, bool) {
	if !ctx.gotPushRule {
		repo := ctx.Repo.Repository
		rule, err := git_model.GetPushRule(ctx, repo.ID)
		if err == nil && rule != nil {
			err = rule.Compile()
		}
		if err != nil {
			log.Error("Unable to load the push rule of %-v: %v", repo, err)
			ctx.JSON(http.StatusInternalServerError, private.Response{Err: fmt.Sprintf("Unable to load the push rule: %v", err)})
			return nil, false
		}
		ctx.pushRule, ctx.gotPushRule = rule, true
	}
	return ctx.pushRule, true
}

// checkPushRules checks the repository's push rule against a branch update. If the update is rejected, it writes
// the response and returns false.
func (ctx *preReceiveContext) checkPushRules(oldCommitID, newCommitID, branchName string) bool {
	repo := ctx.Repo.Repository
	emptyID := ctx.Repo.GetObjectFormat().EmptyObjectID().String()
	if ctx.opts.IsWiki || newCommitID == emptyID {
		return true
	}
	rule, ok := ctx.loadPushRule()
	if !ok || rule == nil {
		return ok
	}

	err := ctx.checkPushRule(rule, oldCommitID == emptyID, newCommitID, branchName)
	var ruleErr pushRuleError
	switch {
	case err == nil:
		ctx.pushRuleCheckedTips = append(ctx.pushRuleCheckedTips, newCommitID)
		return true
	case errors.As(err, &ruleErr), errors.Is(err, errPushTooLarge):
		log.Warn("Forbidden: push to branch %s in %-v rejected by push rule: %v", branchName, repo, err)
		ctx.refuse(http.StatusForbidden, "push_rule", git.BranchPrefix+branchName, fmt.Sprintf("push rule: %v", err))
	default:
		log.Error("Unable to check the push rule for branch %s in %-v: %v", branchName, repo, err)
		ctx.JSON(http.StatusInternalServerError, private.Response{Err: fmt.Sprintf("Unable to check the push rule: %v", err)})
	}
	return false
}

func (ctx *preReceiveContext) checkPushRule(rule *git_model.PushRule, isCreate bool, newCommitID, branchName string) error {
	if isCreate && rule.BranchNameRe != nil && branchName != ctx.Repo.Repository.DefaultBranch && !rule.BranchNameRe.MatchString(branchName) {
		return pushRuleError(fmt.Sprintf("branch name %q does not match %q", branchName, rule.BranchNameRegex))
	}
	checkAuthor := ctx.checksAuthor(rule)
	commitsFact, filesFact := ctx.pushRuleFacts(rule, newCommitID, ctx.pushRuleCheckedTips)
	if commitsFact == nil {
		return nil
	}

	var out cappedBuffer
	if err := ctx.readFact(*commitsFact, func(r io.Reader) error {
		_, err := io.Copy(&out, r)
		return err
	}); err != nil {
		return err
	}
	// %B ends at the first NUL in a commit message, so the message rules only see the text before it.
	fields := strings.Split(strings.TrimSuffix(out.String(), "\x00"), "\x00")
	if out.Len() == 0 {
		return nil
	} else if len(fields)%3 != 0 {
		return fmt.Errorf("unexpected git log output (%d fields)", len(fields))
	} else if len(fields)/3 > PushRuleMaxCommits {
		return pushRuleError(fmt.Sprintf("the push contains more than %d new commits, push them in smaller batches", PushRuleMaxCommits))
	} else if fields[0] != newCommitID {
		return fmt.Errorf("the new commits start at %q instead of %s", fields[0], newCommitID)
	}

	var allowedEmails map[string]bool
	if checkAuthor {
		emails, err := user_model.GetActivatedEmailAddresses(ctx, ctx.user.ID)
		if err != nil {
			return err
		}
		allowedEmails = map[string]bool{strings.ToLower(ctx.user.GetPlaceholderEmail()): true}
		for _, e := range emails {
			allowedEmails[strings.ToLower(e.Email)] = true
		}
	}

	for i := 0; i < len(fields); i += 3 {
		sha, email, message := fields[i], fields[i+1], fields[i+2]
		if rule.CommitMessageRe != nil && !rule.CommitMessageRe.MatchString(message) {
			return pushRuleError(fmt.Sprintf("commit %.10s: message does not match %q", sha, rule.CommitMessageRegex))
		}
		if rule.CommitMessageBannedRe != nil && rule.CommitMessageBannedRe.MatchString(message) {
			return pushRuleError(fmt.Sprintf("commit %.10s: message matches the banned pattern %q", sha, rule.CommitMessageBannedRegex))
		}
		if checkAuthor && !allowedEmails[strings.ToLower(email)] {
			return pushRuleError(fmt.Sprintf("commit %.10s: author email %q is not a verified email of %s", sha, email, ctx.user.Name))
		}
	}
	if filesFact == nil {
		return nil
	}
	return ctx.checkPushRuleFiles(rule, *filesFact)
}

// checksAuthor reports whether the author rule applies: only to the pusher's own commits, not to deploy keys, Actions
// or PR merges.
func (ctx *preReceiveContext) checksAuthor(rule *git_model.PushRule) bool {
	return rule.RequireVerifiedAuthorEmail && ctx.opts.DeployKeyKeyID == 0 && ctx.opts.UserID != user_model.ActionsUserID && ctx.opts.PullRequestID == 0
}

// pushRuleFacts returns what the push rule needs to know about a branch update, nil for what it doesn't check.
//
// New commits are those not on any branch yet, so commits that only a tag or a pull request ref points to are checked
// when they enter a branch. Tips already checked in this request are excluded with their history.
func (ctx *preReceiveContext) pushRuleFacts(rule *git_model.PushRule, newCommitID string, checkedTips []string) (commits, files *git.PushFact) {
	checkFiles := rule.MaxFileSizeMB > 0 || len(rule.BannedFileGlobs) > 0
	if rule.CommitMessageRe == nil && rule.CommitMessageBannedRe == nil && !ctx.checksAuthor(rule) && !checkFiles {
		return nil, nil
	}
	tips := slices.Clone(checkedTips)
	commits = &git.PushFact{Kind: git.PushFactCommits, New: newCommitID, Not: tips, Max: PushRuleMaxCommits + 1}
	if checkFiles {
		files = &git.PushFact{Kind: git.PushFactFiles, New: newCommitID, Not: tips, Max: PushRuleMaxCommits, Sizes: rule.MaxFileSizeMB > 0}
	}
	return commits, files
}

type pushRuleFile struct{ commit, path string }

// checkPushRuleFiles checks the files added or modified by the new commits.
func (ctx *preReceiveContext) checkPushRuleFiles(rule *git_model.PushRule, fact git.PushFact) error {
	blobs := map[string]pushRuleFile{} // deduplicated by blob ID
	return ctx.readFact(fact, func(r io.Reader) error {
		rd := bufio.NewReader(r)
		if err := git.ReadDiffTree(rd, func(commit, filePath, blob string) error {
			ctx.pushRulePaths++
			if ctx.pushRulePaths > PushRuleMaxPaths {
				return pushRuleError(fmt.Sprintf("the push changes more than %d files, push it in smaller batches", PushRuleMaxPaths))
			}
			if rule.IsBannedFile(filePath) {
				return pushRuleError(fmt.Sprintf("commit %.10s: file %q matches a banned file pattern", commit, filePath))
			}
			if _, ok := blobs[blob]; !ok && blob != "" {
				blobs[blob] = pushRuleFile{commit, filePath}
			}
			return nil
		}); err != nil || !fact.Sizes {
			return err
		}

		maxSize := rule.MaxFileSizeMB << 20
		for {
			line, err := rd.ReadString('\n')
			if errors.Is(err, io.EOF) && line == "" {
				break
			} else if err != nil {
				return fmt.Errorf("unexpected git cat-file output: %w", err)
			}
			id, sizeStr, _ := strings.Cut(strings.TrimSuffix(line, "\n"), " ")
			size, err := strconv.ParseInt(sizeStr, 10, 64)
			if err != nil {
				return fmt.Errorf("unexpected git cat-file output %q", line)
			}
			if size > maxSize {
				f := blobs[id]
				return pushRuleError(fmt.Sprintf("commit %.10s: file %q is %.1f MB, larger than the %d MB limit", f.commit, f.path, float64(size)/(1<<20), rule.MaxFileSizeMB))
			}
			delete(blobs, id)
		}
		if len(blobs) > 0 {
			return fmt.Errorf("the size of %d files is missing", len(blobs))
		}
		return nil
	})
}
