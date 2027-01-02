// Copyright 2017 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package hook

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"forgejo.org/modules/git"
	"forgejo.org/modules/git/packcache"
	"forgejo.org/modules/git/pushoptions"
	"forgejo.org/modules/log"
	"forgejo.org/modules/private"
	"forgejo.org/modules/setting"

	"github.com/urfave/cli/v3"
)

const (
	hookBatchSize = 30
)

// Command is the hook command of the main and the lean hook binary.
func Command() *cli.Command {
	return &cli.Command{
		Name:        "hook",
		Usage:       "(internal) Should only be called by Git",
		Description: "Delegate commands to corresponding Git hooks",
		Before:      PrepareConsoleLoggerLevel(log.FATAL),
		Commands: []*cli.Command{
			subcmdHookPreReceive(),
			subcmdHookUpdate(),
			subcmdHookPostReceive(),
			subcmdHookProcReceive(),
			subcmdHookPackObjects(),
			subcmdHookReferenceTransaction(),
		},
	}
}

func subcmdHookPreReceive() *cli.Command {
	return &cli.Command{
		Name:        "pre-receive",
		Usage:       "Delegate pre-receive Git hook",
		Description: "This command should only be called by Git",
		Action:      runHookPreReceive,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name: "debug",
			},
		},
	}
}

// subcmdHookReferenceTransaction runs for a push in a Git pod with blob storage (git.InstallBlobHook), when git is
// about to update its refs: it stores the push, and git gives it up when that fails.
func subcmdHookReferenceTransaction() *cli.Command {
	return &cli.Command{
		Name:        "reference-transaction",
		Usage:       "Store a push in blob storage",
		Description: "This command should only be called by Git",
		Action: func(ctx context.Context, _ *cli.Command) error {
			Setup(ctx, false, false)
			var updates []string
			scanner := bufio.NewScanner(os.Stdin)
			for scanner.Scan() {
				updates = append(updates, scanner.Text())
			}
			if err := scanner.Err(); err != nil {
				return Fail(ctx, "The push could not be stored", "read the ref updates: %v", err)
			}
			if extra := private.HookBlobCommit(ctx, os.Getenv(private.EnvBlobPush), updates); extra.HasError() {
				return Fail(ctx, extra.UserMsg, "HookBlobCommit: %v", extra.Error)
			}
			return nil
		},
	}
}

func subcmdHookUpdate() *cli.Command {
	return &cli.Command{
		Name:        "update",
		Usage:       "Delegate update Git hook",
		Description: "This command should only be called by Git",
		Action:      runHookUpdate,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name: "debug",
			},
		},
	}
}

func subcmdHookPostReceive() *cli.Command {
	return &cli.Command{
		Name:        "post-receive",
		Usage:       "Delegate post-receive Git hook",
		Description: "This command should only be called by Git",
		Action:      runHookPostReceive,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name: "debug",
			},
		},
	}
}

// Note: new hook since git 2.29
func subcmdHookProcReceive() *cli.Command {
	return &cli.Command{
		Name:        "proc-receive",
		Usage:       "Delegate proc-receive Git hook",
		Description: "This command should only be called by Git",
		Action:      runHookProcReceive,
		Flags: []cli.Flag{
			&cli.BoolFlag{
				Name: "debug",
			},
		},
	}
}

// subcmdHookPackObjects is git's uploadpack.packObjectsHook (modules/git.PackCacheEnv): it serves pack-objects from
// the pack cache. It reads no settings (the server passes them), so it never loads the config, whose failures could
// reach stdout; stdout is the pack, so its logger writes to stderr before anything else runs.
func subcmdHookPackObjects() *cli.Command {
	return &cli.Command{
		Name:            "pack-objects",
		Usage:           "Serve pack-objects from the pack cache",
		Description:     "This command should only be called by git upload-pack",
		SkipFlagParsing: true,
		Metadata:        map[string]any{noConfig: true},
		Before: func(ctx context.Context, _ *cli.Command) (context.Context, error) {
			SetupConsoleLogger(log.FATAL, false, os.Stderr)
			return ctx, nil
		},
		Action: runHookPackObjects,
	}
}

func runHookPackObjects(ctx context.Context, c *cli.Command) error {
	ctx, cancel := InstallSignals(ctx)
	defer cancel()
	// a client that went away ends this reader with a write error, which frees its share of the build
	signal.Ignore(syscall.SIGPIPE)

	repoID, _ := strconv.ParseInt(os.Getenv(private.EnvRepoID), 10, 64)
	exe, err := os.Executable()
	if err != nil {
		return cli.Exit("", 1)
	}
	if err := packcache.Main(ctx, []string{exe, "hook", "pack-objects"}, c.Args().Slice(), repoID); err != nil {
		reportPackObjectsError(os.Stderr, err)
		return cli.Exit("", 1)
	}
	return nil
}

// reportPackObjectsError writes err to stderr (the client's, or a builder's log), unless it is only pack-objects'
// exit status: pack-objects has written its own error there.
func reportPackObjectsError(w io.Writer, err error) {
	if _, ok := err.(*exec.ExitError); !ok { //nolint:errorlint // a wrapped one carries more, e.g. a write error
		_, _ = fmt.Fprintln(w, "pack-objects hook:", err)
	}
}

type delayWriter struct {
	internal io.Writer
	buf      *bytes.Buffer
	timer    *time.Timer
}

func newDelayWriter(internal io.Writer, delay time.Duration) *delayWriter {
	timer := time.NewTimer(delay)
	return &delayWriter{
		internal: internal,
		buf:      &bytes.Buffer{},
		timer:    timer,
	}
}

func (d *delayWriter) Write(p []byte) (n int, err error) {
	if d.buf != nil {
		select {
		case <-d.timer.C:
			_, err := d.internal.Write(d.buf.Bytes())
			if err != nil {
				return 0, err
			}
			d.buf = nil
			return d.internal.Write(p)
		default:
			return d.buf.Write(p)
		}
	}
	return d.internal.Write(p)
}

func (d *delayWriter) WriteString(s string) (n int, err error) {
	if d.buf != nil {
		select {
		case <-d.timer.C:
			_, err := d.internal.Write(d.buf.Bytes())
			if err != nil {
				return 0, err
			}
			d.buf = nil
			return d.internal.Write([]byte(s))
		default:
			return d.buf.WriteString(s)
		}
	}
	return d.internal.Write([]byte(s))
}

func (d *delayWriter) Close() error {
	if d.timer.Stop() {
		d.buf = nil
	}
	if d.buf == nil {
		return nil
	}
	_, err := d.internal.Write(d.buf.Bytes())
	d.buf = nil
	return err
}

type nilWriter struct{}

func (n *nilWriter) Write(p []byte) (int, error) {
	return len(p), nil
}

func (n *nilWriter) WriteString(s string) (int, error) {
	return len(s), nil
}

// hookRepoID returns the ID of the repository being pushed to. serv, the git HTTP handler and internal pushes set
// it; the hooks never look the repository up by its name, which a repository in a project shares with others.
func hookRepoID() (int64, error) {
	repoID, _ := strconv.ParseInt(os.Getenv(private.EnvRepoID), 10, 64)
	if repoID <= 0 {
		return 0, errors.New("missing repository ID")
	}
	return repoID, nil
}

func runHookPreReceive(ctx context.Context, c *cli.Command) error {
	push := os.Getenv(private.EnvBlobPush)
	if push == "" {
		return hookPreReceive(ctx, c, os.Stdin)
	}
	// a Git pod with blob storage: once the push is accepted, its objects are uploaded before git locks any ref
	in, err := io.ReadAll(os.Stdin)
	if err != nil {
		return Fail(ctx, "The push could not be stored, try again", "read the ref updates: %v", err)
	}
	if err := hookPreReceive(ctx, c, bytes.NewReader(in)); err != nil {
		return err
	}
	ctx, cancel := InstallSignals(ctx)
	defer cancel()
	Setup(ctx, false, false)
	opts := private.HookBlobPrepareOptions{Updates: strings.FieldsFunc(string(in), func(r rune) bool { return r == '\n' })}
	if q := os.Getenv(private.GitQuarantinePath); q != "" {
		if opts.Quarantine, err = filepath.Abs(q); err != nil { // relative to the repository, where git runs hooks
			return Fail(ctx, "The push could not be stored, try again", "quarantine: %v", err)
		}
	}
	if extra := private.HookBlobPrepare(ctx, push, opts); extra.HasError() {
		return Fail(ctx, extra.UserMsg, "HookBlobPrepare: %v", extra.Error)
	}
	return nil
}

func hookPreReceive(ctx context.Context, c *cli.Command, stdin io.Reader) error {
	// decided by where the repository is, never by the environment, which a client may set for a repository push
	if inSnippetRepo() {
		ctx, cancel := InstallSignals(ctx)
		defer cancel()
		Setup(ctx, c.Bool("debug"), true)
		return snippetPreReceive(ctx, os.Getenv(private.EnvSnippetLimits), stdin)
	}
	// the server sets the limits only for a snippet: a snippet that isn't found where it should be is refused,
	// never pushed without its checks (a snippet push is an internal push, which returns below)
	if os.Getenv(private.EnvSnippetLimits) != "" {
		ctx, cancel := InstallSignals(ctx)
		defer cancel()
		Setup(ctx, c.Bool("debug"), true)
		return Fail(ctx, "Unable to check the push: this is not a snippet's repository", "")
	}
	if isInternal, _ := strconv.ParseBool(os.Getenv(private.EnvIsInternal)); isInternal {
		return nil
	}
	ctx, cancel := InstallSignals(ctx)
	defer cancel()

	Setup(ctx, c.Bool("debug"), true)

	if len(os.Getenv("SSH_ORIGINAL_COMMAND")) == 0 {
		if setting.OnlyAllowPushIfGiteaEnvironmentSet {
			return Fail(ctx, `Rejecting changes as Forgejo environment not set.
If you are pushing over SSH you must push with a key managed by
Forgejo or set your environment appropriately.`, "")
		}
		return nil
	}

	// the environment is set by serv command
	isWiki, _ := strconv.ParseBool(os.Getenv(private.EnvRepoIsWiki))
	repoID, err := hookRepoID()
	if err != nil {
		return Fail(ctx, err.Error(), "")
	}
	userID, _ := strconv.ParseInt(os.Getenv(private.EnvPusherID), 10, 64)
	prID, _ := strconv.ParseInt(os.Getenv(private.EnvPRID), 10, 64)
	mergeForwardPRID, _ := strconv.ParseInt(os.Getenv(private.EnvMergeForwardPRID), 10, 64)
	deployKeyKeyID, _ := strconv.ParseInt(os.Getenv(private.EnvDeployPublicKeyID), 10, 64)
	actionTaskID, _ := strconv.ParseInt(os.Getenv(private.EnvActionTaskID), 10, 64)

	hookOptions := private.HookOptions{
		UserID:                          userID,
		GitAlternativeObjectDirectories: os.Getenv(private.GitAlternativeObjectDirectories),
		GitObjectDirectory:              os.Getenv(private.GitObjectDirectory),
		GitQuarantinePath:               os.Getenv(private.GitQuarantinePath),
		GitPushOptions:                  pushoptions.New().ReadEnv().Map(),
		PullRequestID:                   prID,
		MergeForwardPRID:                mergeForwardPRID,
		DeployKeyKeyID:                  deployKeyKeyID,
		ActionTaskID:                    actionTaskID,
		PushTrigger:                     private.PushTrigger(os.Getenv(private.EnvPushTrigger)),
		SendsFacts:                      true,
	}
	setHookAudit(&hookOptions)

	scanner := bufio.NewScanner(stdin)

	oldCommitIDs := make([]string, hookBatchSize)
	newCommitIDs := make([]string, hookBatchSize)
	refFullNames := make([]git.RefName, hookBatchSize)
	count := 0
	total := 0
	lastline := 0

	var out io.Writer
	out = &nilWriter{}
	if setting.Git.VerbosePush {
		if setting.Git.VerbosePushDelay > 0 {
			dWriter := newDelayWriter(os.Stdout, setting.Git.VerbosePushDelay)
			defer dWriter.Close()
			out = dWriter
		} else {
			out = os.Stdout
		}
	}

	for scanner.Scan() {
		// TODO: support news feeds for wiki
		if isWiki {
			continue
		}

		fields := bytes.Split(scanner.Bytes(), []byte(" "))
		if len(fields) != 3 {
			continue
		}

		oldCommitID := string(fields[0])
		newCommitID := string(fields[1])
		refFullName := git.RefName(fields[2])
		total++
		lastline++

		// All references should be checked because permission check was delayed.
		oldCommitIDs[count] = oldCommitID
		newCommitIDs[count] = newCommitID
		refFullNames[count] = refFullName
		count++
		fmt.Fprint(out, "*")

		if count >= hookBatchSize {
			fmt.Fprintf(out, " Checking %d references\n", count)

			hookOptions.OldCommitIDs = oldCommitIDs
			hookOptions.NewCommitIDs = newCommitIDs
			hookOptions.RefFullNames = refFullNames
			extra := private.HookPreReceive(ctx, repoID, hookOptions)
			if extra.HasError() {
				return Fail(ctx, extra.UserMsg, "HookPreReceive(batch) failed: %v", extra.Error)
			}
			count = 0
			lastline = 0
		}
		if lastline >= hookBatchSize {
			fmt.Fprint(out, "\n")
			lastline = 0
		}
	}

	if count > 0 {
		hookOptions.OldCommitIDs = oldCommitIDs[:count]
		hookOptions.NewCommitIDs = newCommitIDs[:count]
		hookOptions.RefFullNames = refFullNames[:count]

		fmt.Fprintf(out, " Checking %d references\n", count)

		extra := private.HookPreReceive(ctx, repoID, hookOptions)
		if extra.HasError() {
			return Fail(ctx, extra.UserMsg, "HookPreReceive(last) failed: %v", extra.Error)
		}
	} else if lastline > 0 {
		fmt.Fprint(out, "\n")
	}

	fmt.Fprintf(out, "Checked %d references in total\n", total)
	return nil
}

// runHookUpdate process the update hook: https://git-scm.com/docs/githooks#update
func runHookUpdate(ctx context.Context, c *cli.Command) error {
	return nil
}

func runHookPostReceive(ctx context.Context, c *cli.Command) error {
	ctx, cancel := InstallSignals(ctx)
	defer cancel()

	Setup(ctx, c.Bool("debug"), true)

	// First of all run update-server-info no matter what
	if _, _, err := git.NewCommand(ctx, "update-server-info").RunStdString(nil); err != nil {
		return fmt.Errorf("Failed to call 'git update-server-info': %w", err)
	}

	// Now if we're an internal don't do anything else
	if isInternal, _ := strconv.ParseBool(os.Getenv(private.EnvIsInternal)); isInternal {
		return nil
	}

	if len(os.Getenv("SSH_ORIGINAL_COMMAND")) == 0 {
		if setting.OnlyAllowPushIfGiteaEnvironmentSet {
			return Fail(ctx, `Rejecting changes as Forgejo environment not set.
If you are pushing over SSH you must push with a key managed by
Forgejo or set your environment appropriately.`, "")
		}
		return nil
	}

	var out io.Writer
	out = &nilWriter{}
	if setting.Git.VerbosePush {
		if setting.Git.VerbosePushDelay > 0 {
			dWriter := newDelayWriter(os.Stdout, setting.Git.VerbosePushDelay)
			defer dWriter.Close()
			out = dWriter
		} else {
			out = os.Stdout
		}
	}

	// the environment is set by serv command
	isWiki, _ := strconv.ParseBool(os.Getenv(private.EnvRepoIsWiki))
	repoID, err := hookRepoID()
	if err != nil {
		return Fail(ctx, err.Error(), "")
	}
	pusherID, _ := strconv.ParseInt(os.Getenv(private.EnvPusherID), 10, 64)
	prID, _ := strconv.ParseInt(os.Getenv(private.EnvPRID), 10, 64)
	pusherName := os.Getenv(private.EnvPusherName)
	// who really pushed: a deploy key or an Actions task pushes under another user's ID
	deployKeyKeyID, _ := strconv.ParseInt(os.Getenv(private.EnvDeployPublicKeyID), 10, 64)
	actionTaskID, _ := strconv.ParseInt(os.Getenv(private.EnvActionTaskID), 10, 64)

	hookOptions := private.HookOptions{
		UserName:                        pusherName,
		UserID:                          pusherID,
		DeployKeyKeyID:                  deployKeyKeyID,
		ActionTaskID:                    actionTaskID,
		GitAlternativeObjectDirectories: os.Getenv(private.GitAlternativeObjectDirectories),
		GitObjectDirectory:              os.Getenv(private.GitObjectDirectory),
		GitQuarantinePath:               os.Getenv(private.GitQuarantinePath),
		GitPushOptions:                  pushoptions.New().ReadEnv().Map(),
		PullRequestID:                   prID,
		PushTrigger:                     private.PushTrigger(os.Getenv(private.EnvPushTrigger)),
	}
	setHookAudit(&hookOptions)
	var pushed private.HookOptions // every ref, for the audit log
	oldCommitIDs := make([]string, hookBatchSize)
	newCommitIDs := make([]string, hookBatchSize)
	refFullNames := make([]git.RefName, hookBatchSize)
	count := 0
	total := 0
	wasEmpty := false
	notice := ""
	masterPushed := false
	results := make([]private.HookPostReceiveBranchResult, 0)

	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		fields := bytes.Split(scanner.Bytes(), []byte(" "))
		if len(fields) != 3 {
			continue
		}
		pushed.OldCommitIDs = append(pushed.OldCommitIDs, string(fields[0]))
		pushed.NewCommitIDs = append(pushed.NewCommitIDs, string(fields[1]))
		pushed.RefFullNames = append(pushed.RefFullNames, git.RefName(fields[2]))

		// TODO: support news feeds for wiki
		if isWiki {
			continue
		}

		fmt.Fprint(out, ".")
		oldCommitIDs[count] = string(fields[0])
		newCommitIDs[count] = string(fields[1])
		refFullNames[count] = git.RefName(fields[2])

		if refFullNames[count] == git.BranchPrefix+"master" && !git.IsEmptyCommitID(newCommitIDs[count], nil) && count == total {
			masterPushed = true
		}
		count++
		total++

		if count >= hookBatchSize {
			fmt.Fprintf(out, " Processing %d references\n", count)
			hookOptions.OldCommitIDs = oldCommitIDs
			hookOptions.NewCommitIDs = newCommitIDs
			hookOptions.RefFullNames = refFullNames
			resp, extra := private.HookPostReceive(ctx, repoID, hookOptions)
			if extra.HasError() {
				hookPrintResults(results)
				return Fail(ctx, extra.UserMsg, "HookPostReceive failed: %v", extra.Error)
			}
			wasEmpty = wasEmpty || resp.RepoWasEmpty
			results = append(results, resp.Results...)
			notice = cmp.Or(resp.Notice, notice)
			count = 0
		}
	}

	if len(pushed.RefFullNames) > 0 {
		audit := hookOptions
		audit.OldCommitIDs, audit.NewCommitIDs, audit.RefFullNames, audit.IsWiki = pushed.OldCommitIDs, pushed.NewCommitIDs, pushed.RefFullNames, isWiki
		audit.DeployKeyKeyID, _ = strconv.ParseInt(os.Getenv(private.EnvDeployPublicKeyID), 10, 64)
		audit.ActionTaskID, _ = strconv.ParseInt(os.Getenv(private.EnvActionTaskID), 10, 64)
		_ = private.HookPushAudit(ctx, repoID, audit) // the server logs a failure; the push has happened either way
	}

	if isWiki {
		// the server measures the wiki again and marks the repository for the secret digest, which needs one pushed
		// commit that isn't a deletion
		hookOptions.IsWiki = true
		if i := slices.IndexFunc(pushed.NewCommitIDs, func(id string) bool { return !git.IsEmptyCommitID(id, nil) }); i >= 0 {
			hookOptions.NewCommitIDs = pushed.NewCommitIDs[i : i+1]
		}
		if _, extra := private.HookPostReceive(ctx, repoID, hookOptions); extra.HasError() {
			return Fail(ctx, extra.UserMsg, "HookPostReceive failed: %v", extra.Error)
		}
		return nil
	}

	if count == 0 {
		if wasEmpty && masterPushed {
			// We need to tell the repo to reset the default branch to master
			extra := private.SetDefaultBranch(ctx, repoID, "master")
			if extra.HasError() {
				return Fail(ctx, extra.UserMsg, "SetDefaultBranch failed: %v", extra.Error)
			}
		}
		fmt.Fprintf(out, "Processed %d references in total\n", total)

		hookPrintResults(results)
		hookPrintNotice(notice)
		return nil
	}

	hookOptions.OldCommitIDs = oldCommitIDs[:count]
	hookOptions.NewCommitIDs = newCommitIDs[:count]
	hookOptions.RefFullNames = refFullNames[:count]

	fmt.Fprintf(out, " Processing %d references\n", count)

	resp, extra := private.HookPostReceive(ctx, repoID, hookOptions)
	if resp == nil {
		hookPrintResults(results)
		return Fail(ctx, extra.UserMsg, "HookPostReceive failed: %v", extra.Error)
	}
	wasEmpty = wasEmpty || resp.RepoWasEmpty
	results = append(results, resp.Results...)
	notice = cmp.Or(resp.Notice, notice)

	fmt.Fprintf(out, "Processed %d references in total\n", total)

	if wasEmpty && masterPushed {
		// We need to tell the repo to reset the default branch to master
		extra := private.SetDefaultBranch(ctx, repoID, "master")
		if extra.HasError() {
			return Fail(ctx, extra.UserMsg, "SetDefaultBranch failed: %v", extra.Error)
		}
	}

	hookPrintResults(results)
	hookPrintNotice(notice)
	return nil
}

// hookPrintNotice shows a notice of the server (a storage move runs) after the push.
func hookPrintNotice(notice string) {
	if notice == "" {
		return
	}
	fmt.Fprintf(os.Stderr, "\n%s\n\n", notice)
	_ = os.Stderr.Sync()
}

// setHookAudit sets who pushes, for the audit log, from the environment the server set for the push.
func setHookAudit(opts *private.HookOptions) {
	opts.AuditCredential = os.Getenv(private.EnvAuditCredential)
	opts.AuditIP = os.Getenv(private.EnvAuditIP)
	opts.AuditRequestID = os.Getenv(private.EnvAuditRequestID)
	opts.AuditSudoByID, _ = strconv.ParseInt(os.Getenv(private.EnvAuditSudoBy), 10, 64) // invalid: 0
}

func hookPrintResults(results []private.HookPostReceiveBranchResult) {
	for _, res := range results {
		if !res.Message {
			continue
		}

		fmt.Fprintln(os.Stderr, "")
		if res.Create {
			fmt.Fprintf(os.Stderr, "Create a new pull request for '%s':\n", res.Branch)
			fmt.Fprintf(os.Stderr, "  %s\n", res.CreateURL)
		}
		if len(res.PullURLS) != 0 {
			if len(res.PullURLS) >= 2 {
				fmt.Fprint(os.Stderr, "Visit the existing pull requests:\n")
			} else {
				fmt.Fprint(os.Stderr, "Visit the existing pull request:\n")
			}
			for _, url := range res.PullURLS {
				fmt.Fprintf(os.Stderr, "  %s\n", url)
			}
		}
		fmt.Fprintln(os.Stderr, "")
		_ = os.Stderr.Sync()
	}
}

func runHookProcReceive(ctx context.Context, c *cli.Command) error {
	ctx, cancel := InstallSignals(ctx)
	defer cancel()

	Setup(ctx, c.Bool("debug"), true)

	if len(os.Getenv("SSH_ORIGINAL_COMMAND")) == 0 {
		if setting.OnlyAllowPushIfGiteaEnvironmentSet {
			return Fail(ctx, `Rejecting changes as Forgejo environment not set.
If you are pushing over SSH you must push with a key managed by
Forgejo or set your environment appropriately.`, "")
		}
		return nil
	}

	reader := bufio.NewReader(os.Stdin)
	repoID, err := hookRepoID()
	if err != nil {
		return Fail(ctx, err.Error(), "")
	}
	pusherID, _ := strconv.ParseInt(os.Getenv(private.EnvPusherID), 10, 64)
	pusherName := os.Getenv(private.EnvPusherName)

	// 1. Version and features negotiation.
	// S: PKT-LINE(version=1\0push-options atomic...) / PKT-LINE(version=1\n)
	// S: flush-pkt
	// H: PKT-LINE(version=1\0push-options...)
	// H: flush-pkt

	rs, err := readPktLine(ctx, reader, pktLineTypeData)
	if err != nil {
		return err
	}

	const VersionHead string = "version=1"

	var (
		hasPushOptions bool
		response       = []byte(VersionHead)
		requestOptions []string
	)

	index := bytes.IndexByte(rs.Data, byte(0))
	if index >= len(rs.Data) {
		return Fail(ctx, "Protocol: format error", "pkt-line: format error %s", rs.Data)
	}

	if index < 0 {
		if len(rs.Data) == 10 && rs.Data[9] == '\n' {
			index = 9
		} else {
			return Fail(ctx, "Protocol: format error", "pkt-line: format error %s", rs.Data)
		}
	}

	if string(rs.Data[0:index]) != VersionHead {
		return Fail(ctx, "Protocol: version error", "Received unsupported version: %s", string(rs.Data[0:index]))
	}
	requestOptions = strings.Split(string(rs.Data[index+1:]), " ")

	for _, option := range requestOptions {
		if strings.HasPrefix(option, "push-options") {
			response = append(response, byte(0))
			response = append(response, []byte("push-options")...)
			hasPushOptions = true
		}
	}
	response = append(response, '\n')

	_, err = readPktLine(ctx, reader, pktLineTypeFlush)
	if err != nil {
		return err
	}

	err = writeDataPktLine(ctx, os.Stdout, response)
	if err != nil {
		return err
	}

	err = writeFlushPktLine(ctx, os.Stdout)
	if err != nil {
		return err
	}

	// 2. receive commands from server.
	// S: PKT-LINE(<old-oid> <new-oid> <ref>)
	// S: ... ...
	// S: flush-pkt
	// # [receive push-options]
	// S: PKT-LINE(push-option)
	// S: ... ...
	// S: flush-pkt
	hookOptions := private.HookOptions{
		UserName: pusherName,
		UserID:   pusherID,
	}
	setHookAudit(&hookOptions)
	hookOptions.OldCommitIDs = make([]string, 0, hookBatchSize)
	hookOptions.NewCommitIDs = make([]string, 0, hookBatchSize)
	hookOptions.RefFullNames = make([]git.RefName, 0, hookBatchSize)

	for {
		// note: pktLineTypeUnknown means pktLineTypeFlush and pktLineTypeData all allowed
		rs, err = readPktLine(ctx, reader, pktLineTypeUnknown)
		if err != nil {
			return err
		}

		if rs.Type == pktLineTypeFlush {
			break
		}
		t := strings.SplitN(string(rs.Data), " ", 3)
		if len(t) != 3 {
			continue
		}
		hookOptions.OldCommitIDs = append(hookOptions.OldCommitIDs, t[0])
		hookOptions.NewCommitIDs = append(hookOptions.NewCommitIDs, t[1])
		hookOptions.RefFullNames = append(hookOptions.RefFullNames, git.RefName(t[2]))
	}

	hookOptions.GitPushOptions = make(map[string]string)

	if hasPushOptions {
		pushOptions := pushoptions.NewFromMap(&hookOptions.GitPushOptions)
		for {
			rs, err = readPktLine(ctx, reader, pktLineTypeUnknown)
			if err != nil {
				return err
			}

			if rs.Type == pktLineTypeFlush {
				break
			}
			pushOptions.Parse(string(rs.Data))
		}
	}

	// 3. run hook
	resp, extra := private.HookProcReceive(ctx, repoID, hookOptions)
	if extra.HasError() {
		return Fail(ctx, extra.UserMsg, "HookProcReceive failed: %v", extra.Error)
	}

	// 4. response result to service
	// # a. OK, but has an alternate reference.  The alternate reference name
	// # and other status can be given in option directives.
	// H: PKT-LINE(ok <ref>)
	// H: PKT-LINE(option refname <refname>)
	// H: PKT-LINE(option old-oid <old-oid>)
	// H: PKT-LINE(option new-oid <new-oid>)
	// H: PKT-LINE(option forced-update)
	// H: ... ...
	// H: flush-pkt
	// # b. NO, I reject it.
	// H: PKT-LINE(ng <ref> <reason>)
	// # c. Fall through, let 'receive-pack' to execute it.
	// H: PKT-LINE(ok <ref>)
	// H: PKT-LINE(option fall-through)

	for _, rs := range resp.Results {
		if len(rs.Err) > 0 {
			err = writeDataPktLine(ctx, os.Stdout, []byte("ng "+rs.OriginalRef.String()+" "+rs.Err))
			if err != nil {
				return err
			}
			continue
		}

		if rs.IsNotMatched {
			err = writeDataPktLine(ctx, os.Stdout, []byte("ok "+rs.OriginalRef.String()))
			if err != nil {
				return err
			}
			err = writeDataPktLine(ctx, os.Stdout, []byte("option fall-through"))
			if err != nil {
				return err
			}
			continue
		}

		err = writeDataPktLine(ctx, os.Stdout, []byte("ok "+rs.OriginalRef))
		if err != nil {
			return err
		}
		err = writeDataPktLine(ctx, os.Stdout, []byte("option refname "+rs.Ref))
		if err != nil {
			return err
		}
		if !git.IsEmptyCommitID(rs.OldOID, nil) {
			err = writeDataPktLine(ctx, os.Stdout, []byte("option old-oid "+rs.OldOID))
			if err != nil {
				return err
			}
		}
		err = writeDataPktLine(ctx, os.Stdout, []byte("option new-oid "+rs.NewOID))
		if err != nil {
			return err
		}
		if rs.IsForcePush {
			err = writeDataPktLine(ctx, os.Stdout, []byte("option forced-update"))
			if err != nil {
				return err
			}
		}
	}
	err = writeFlushPktLine(ctx, os.Stdout)

	return err
}

// git PKT-Line api
// pktLineType message type of pkt-line
type pktLineType int64

const (
	// Unknown type
	pktLineTypeUnknown pktLineType = 0
	// flush-pkt "0000"
	pktLineTypeFlush pktLineType = iota
	// data line
	pktLineTypeData
)

// gitPktLine pkt-line api
type gitPktLine struct {
	Type   pktLineType
	Length uint64
	Data   []byte
}

// Reads an Pkt-Line from `in`. If requestType is not unknown, it will a
func readPktLine(ctx context.Context, in *bufio.Reader, requestType pktLineType) (*gitPktLine, error) {
	// Read length prefix
	lengthBytes := make([]byte, 4)
	if n, err := in.Read(lengthBytes); n != 4 || err != nil {
		return nil, Fail(ctx, "Protocol: stdin error", "Pkt-Line: read stdin failed : %v", err)
	}

	var err error
	r := &gitPktLine{}
	r.Length, err = strconv.ParseUint(string(lengthBytes), 16, 32)
	if err != nil {
		return nil, Fail(ctx, "Protocol: format parse error", "Pkt-Line format is wrong :%v", err)
	}

	if r.Length == 0 {
		if requestType == pktLineTypeData {
			return nil, Fail(ctx, "Protocol: format data error", "Pkt-Line format is wrong")
		}
		r.Type = pktLineTypeFlush
		return r, nil
	}

	if r.Length <= 4 || r.Length > 65520 || requestType == pktLineTypeFlush {
		return nil, Fail(ctx, "Protocol: format length error", "Pkt-Line format is wrong")
	}

	r.Data = make([]byte, r.Length-4)
	if n, err := io.ReadFull(in, r.Data); uint64(n) != r.Length-4 || err != nil {
		return nil, Fail(ctx, "Protocol: stdin error", "Pkt-Line: read stdin failed : %v", err)
	}

	r.Type = pktLineTypeData

	return r, nil
}

func writeFlushPktLine(ctx context.Context, out io.Writer) error {
	l, err := out.Write([]byte("0000"))
	if err != nil || l != 4 {
		return Fail(ctx, "Protocol: write error", "Pkt-Line response failed: %v", err)
	}
	return nil
}

// Write an Pkt-Line based on `data` to `out` according to the specification.
// https://git-scm.com/docs/protocol-common
func writeDataPktLine(ctx context.Context, out io.Writer, data []byte) error {
	// Implementations SHOULD NOT send an empty pkt-line ("0004").
	if len(data) == 0 {
		return Fail(ctx, "Protocol: write error", "Not allowed to write empty Pkt-Line")
	}

	length := uint64(len(data) + 4)

	// The maximum length of a pkt-line’s data component is 65516 bytes.
	// Implementations MUST NOT send pkt-line whose length exceeds 65520 (65516 bytes of payload + 4 bytes of length data).
	if length > 65520 {
		return Fail(ctx, "Protocol: write error", "Pkt-Line exceeds maximum of 65520 bytes")
	}

	lr, err := fmt.Fprintf(out, "%04x", length)
	if err != nil || lr != 4 {
		return Fail(ctx, "Protocol: write error", "Pkt-Line response failed: %v", err)
	}

	lr, err = out.Write(data)
	if err != nil || int(length-4) != lr {
		return Fail(ctx, "Protocol: write error", "Pkt-Line response failed: %v", err)
	}

	return nil
}
