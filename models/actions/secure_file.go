// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package actions

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"

	audit_model "forgejo.org/models/audit"
	"forgejo.org/models/db"
	repo_model "forgejo.org/models/repo"
	secret_model "forgejo.org/models/secret"
	"forgejo.org/modules/container"
	"forgejo.org/modules/keying"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// ActionSecureFile is a file (certificate, keystore, provisioning profile, ...) that the jobs of a repository can
// download with their job token. Its content is encrypted at rest and never shown after upload.
//
// It belongs to a repository (OwnerID 0, RepoID set) or an organization (OwnerID set, RepoID 0), never both.
type ActionSecureFile struct {
	ID          int64  `xorm:"pk autoincr"`
	OwnerID     int64  `xorm:"UNIQUE(owner_repo_name) NOT NULL DEFAULT 0"`
	RepoID      int64  `xorm:"INDEX UNIQUE(owner_repo_name) NOT NULL DEFAULT 0"`
	Name        string `xorm:"UNIQUE(owner_repo_name) NOT NULL"`
	Description string `xorm:"TEXT"`
	Size        int64  `xorm:"NOT NULL DEFAULT 0"`
	SHA256      string `xorm:"'sha256' VARCHAR(64) NOT NULL DEFAULT ''"`
	// Maskable is a text file small enough to be masked in the job logs like a secret (see SecureFileMasks)
	Maskable     bool               `xorm:"NOT NULL DEFAULT false"`
	Data         []byte             `xorm:"LONGBLOB"` // encrypted content
	UploadedByID int64              `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix  timeutil.TimeStamp `xorm:"created NOT NULL"`
	UpdatedUnix  timeutil.TimeStamp `xorm:"updated NOT NULL"`
	LastUsedUnix timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
}

func init() {
	db.RegisterModel(new(ActionSecureFile))
}

var (
	secureFileNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

	ErrSecureFileInvalidName = util.NewInvalidArgumentErrorf("invalid secure file name: use up to 100 letters, digits, '.', '_' or '-', starting with a letter or digit")
	ErrSecureFileEmpty       = util.NewInvalidArgumentErrorf("the secure file is empty")
	ErrSecureFileTooLarge    = util.NewInvalidArgumentErrorf("the secure file is too large")
	ErrSecureFilesFull       = util.NewInvalidArgumentErrorf("too many secure files")
	ErrSecureFileNotFound    = util.NewNotExistErrorf("secure file does not exist")
)

// secureFileBeforeWrite runs between reading a file and changing it, for tests.
var secureFileBeforeWrite = func(context.Context, *ActionSecureFile) {}

// maxSecureFileDescription is the longest description, in characters.
const maxSecureFileDescription = 1024

// ValidateSecureFileName refuses a name that is not a plain file name.
func ValidateSecureFileName(name string) error {
	if !secureFileNamePattern.MatchString(name) {
		return ErrSecureFileInvalidName
	}
	return nil
}

func secureFileScope(ownerID, repoID int64) builder.Cond {
	if repoID != 0 {
		return builder.Eq{"owner_id": 0, "repo_id": repoID}
	}
	return builder.Eq{"owner_id": ownerID, "repo_id": 0}
}

func checkSecureFileScope(ownerID, repoID int64) error {
	if (ownerID == 0) == (repoID == 0) {
		return fmt.Errorf("%w: a secure file belongs to exactly one repository or organization", util.ErrInvalidArgument)
	}
	return nil
}

// FindSecureFiles lists the files of a repository (ownerID 0) or an organization (repoID 0) by name, without their
// content.
func FindSecureFiles(ctx context.Context, ownerID, repoID int64, opts db.ListOptions) ([]*ActionSecureFile, int64, error) {
	if err := checkSecureFileScope(ownerID, repoID); err != nil {
		return nil, 0, err
	}
	sess := db.GetEngine(ctx).Where(secureFileScope(ownerID, repoID)).Omit("data").OrderBy("name, id")
	if opts.PageSize > 0 {
		opts.SetDefaultValues()
		sess = db.SetSessionPagination(sess, &opts)
	}
	files := make([]*ActionSecureFile, 0, 10)
	count, err := sess.FindAndCount(&files)
	return files, count, err
}

// GetSecureFile returns the file of that name of a repository (ownerID 0) or an organization (repoID 0); withData
// also loads its encrypted content.
func GetSecureFile(ctx context.Context, ownerID, repoID int64, name string, withData bool) (*ActionSecureFile, error) {
	if err := checkSecureFileScope(ownerID, repoID); err != nil {
		return nil, err
	}
	sess := db.GetEngine(ctx).Where(secureFileScope(ownerID, repoID)).And("name = ?", name)
	if !withData {
		sess = sess.Omit("data")
	}
	f := new(ActionSecureFile)
	if has, err := sess.Get(f); err != nil {
		return nil, err
	} else if !has {
		return nil, ErrSecureFileNotFound
	}
	return f, nil
}

// lockSecureFile locks the row of the file name (a no-op UPDATE: a row lock, the write lock on SQLite), so that a
// replace and a delete of it run one after the other, and returns it without its content.
func lockSecureFile(ctx context.Context, ownerID, repoID int64, name string) (*ActionSecureFile, error) {
	if repoID != 0 {
		ownerID = 0 // secureFileScope
	}
	if _, err := db.GetEngine(ctx).Exec("UPDATE action_secure_file SET maskable = maskable WHERE owner_id = ? AND repo_id = ? AND name = ?", ownerID, repoID, name); err != nil {
		return nil, err
	}
	return GetSecureFile(ctx, ownerID, repoID, name, false)
}

// recordSecureFile records action for the file's level, with its name and size, never its content or its digest (a
// short file could be guessed from it).
func recordSecureFile(ctx context.Context, actions audit_model.LevelActions, f *ActionSecureFile, data map[string]any) error {
	if data == nil {
		data = map[string]any{}
	}
	data["name"] = f.Name
	data["size"] = f.Size
	return repo_model.RecordScoped(ctx, actions, f.OwnerID, 0, f.RepoID, audit_model.Event{
		TargetType: "actions_secure_file", TargetID: f.ID, TargetName: f.Name, Data: data,
	})
}

// PutSecureFile uploads the file name of a repository (ownerID 0) or an organization (repoID 0), or replaces its
// content and description, as doer. It reports whether the file is new.
func PutSecureFile(ctx context.Context, ownerID, repoID int64, name, description string, content []byte, doerID int64) (*ActionSecureFile, bool, error) {
	if err := checkSecureFileScope(ownerID, repoID); err != nil {
		return nil, false, err
	}
	if err := ValidateSecureFileName(name); err != nil {
		return nil, false, err
	}
	if len(content) == 0 {
		return nil, false, ErrSecureFileEmpty
	}
	if int64(len(content)) > setting.Actions.SecureFileMaxSize {
		return nil, false, ErrSecureFileTooLarge
	}
	description = util.TruncateRunes(strings.TrimSpace(description), maxSecureFileDescription)
	sum := sha256.Sum256(content)

	var f *ActionSecureFile
	var created, inserting bool
	put := func(ctx context.Context) error {
		var err error
		f, err = lockSecureFile(ctx, ownerID, repoID, name)
		if err != nil && !errors.Is(err, ErrSecureFileNotFound) {
			return err
		}
		e := db.GetEngine(ctx)
		if f != nil {
			secureFileBeforeWrite(ctx, f)
		}
		if f == nil {
			// count-then-insert: a soft cap, concurrent uploads can pass it together
			n, err := e.Where(secureFileScope(ownerID, repoID)).Count(new(ActionSecureFile))
			if err != nil {
				return err
			}
			if n >= setting.Actions.SecureFilesMaxPerScope {
				return ErrSecureFilesFull
			}
			f = &ActionSecureFile{OwnerID: ownerID, RepoID: repoID, Name: name}
			inserting = true
			if err := db.Insert(ctx, f); err != nil {
				return err
			}
			inserting, created = false, true
		}
		f.Description = description
		f.Size = int64(len(content))
		f.SHA256 = hex.EncodeToString(sum[:])
		f.Maskable = isMaskable(content)
		f.UploadedByID = doerID
		f.Data = keying.ActionSecureFile.Encrypt(content, keying.ColumnAndID("data", f.ID))
		if n, err := e.ID(f.ID).Cols("description", "size", "sha256", "maskable", "uploaded_by_id", "data").Update(f); err != nil {
			return err
		} else if n != 1 {
			return ErrSecureFileNotFound // deleted meanwhile
		}
		f.Data = nil
		if created {
			return recordSecureFile(ctx, audit_model.LevelActions{Repo: "repo.actions_secure_file.created", Org: "org.actions_secure_file.created"}, f, nil)
		}
		return recordSecureFile(ctx, audit_model.LevelActions{Repo: "repo.actions_secure_file.updated", Org: "org.actions_secure_file.updated"}, f, nil)
	}
	err := db.WithTx(ctx, put)
	if err != nil && inserting {
		// a concurrent upload of the same name won the unique key: replace its content instead
		if exists, _ := db.GetEngine(ctx).Where(secureFileScope(ownerID, repoID)).And("name = ?", name).Exist(new(ActionSecureFile)); exists {
			f, created, inserting = nil, false, false
			err = db.WithTx(ctx, put)
		}
	}
	if err != nil {
		return nil, false, err
	}
	return f, created, nil
}

// DeleteSecureFile deletes the file name of a repository (ownerID 0) or an organization (repoID 0).
func DeleteSecureFile(ctx context.Context, ownerID, repoID int64, name string) error {
	return db.WithTx(ctx, func(ctx context.Context) error {
		f, err := lockSecureFile(ctx, ownerID, repoID, name)
		if err != nil {
			return err
		}
		secureFileBeforeWrite(ctx, f)
		if n, err := db.DeleteByID[ActionSecureFile](ctx, f.ID); err != nil {
			return err
		} else if n != 1 {
			return ErrSecureFileNotFound // deleted meanwhile
		}
		return recordSecureFile(ctx, audit_model.LevelActions{Repo: "repo.actions_secure_file.deleted", Org: "org.actions_secure_file.deleted"}, f, nil)
	})
}

// Content decrypts the file's content; f must have been loaded with its data.
func (f *ActionSecureFile) Content() ([]byte, error) {
	v, err := keying.ActionSecureFile.Decrypt(f.Data, keying.ColumnAndID("data", f.ID))
	if err != nil {
		return nil, fmt.Errorf("unable to decrypt secure file[id=%d]: %w", f.ID, err)
	}
	return v, nil
}

// GetSecureFileForRepo returns the file a job of repo gets by that name, with its data: the repository's own, else
// its owner's.
func GetSecureFileForRepo(ctx context.Context, repo *repo_model.Repository, name string) (*ActionSecureFile, error) {
	f, err := GetSecureFile(ctx, 0, repo.ID, name, true)
	if errors.Is(err, ErrSecureFileNotFound) {
		return GetSecureFile(ctx, repo.OwnerID, 0, name, true)
	}
	return f, err
}

// RecordSecureFileDownload records that the job of task in repo downloaded f, aggregated per file and task (a job may
// download a file many times), and sets its last use. Like any activity it fails open.
func RecordSecureFileDownload(ctx context.Context, repo *repo_model.Repository, f *ActionSecureFile, task *ActionTask) error {
	if _, err := db.GetEngine(ctx).Exec("UPDATE action_secure_file SET last_used_unix = ? WHERE id = ?", timeutil.TimeStampNow(), f.ID); err != nil {
		return err
	}
	ev := audit_model.Event{
		Action: "org.actions_secure_file.downloaded", Result: audit_model.ResultSuccess, OwnerID: f.OwnerID,
		TargetType: "actions_secure_file", TargetID: f.ID, TargetName: f.Name,
		Data: map[string]any{"name": f.Name, "size": f.Size, "task_id": task.ID, "job_id": task.JobID, "repo_id": task.RepoID},
	}
	if f.RepoID != 0 {
		ev.Action, ev.OwnerID, ev.GroupID, ev.RepoID = "repo.actions_secure_file.downloaded", repo.OwnerID, repo.GroupID, repo.ID
	}
	audit_model.RecordAggregated(ctx, ev, fmt.Sprintf("%d|%d", f.ID, task.ID))
	return nil
}

// isMaskable reports whether content is text the runner can mask: valid UTF-8 without NUL, at most the size of a
// secret.
func isMaskable(content []byte) bool {
	return len(content) <= secret_model.MaxValueSize && utf8.Valid(content) && !bytes.ContainsRune(content, 0)
}

// SecureFileMaskPrefix starts the key of a secure file's content in a task's secrets: no secret name holds ':', so it
// never replaces a secret.
const SecureFileMaskPrefix = "secure_file:"

// SecureFileMaskBudget is the most content, in bytes, of the secure files a task gets as masks.
var SecureFileMaskBudget int64 = 1 << 20

// SecureFileMasks returns the content of the maskable files a job of repo can download, keyed by
// SecureFileMaskPrefix and the file's ID, for the task's secrets: the runner masks every secret value in the logs, and
// the job can read them from the secrets context. An owner's file that a repository's file of the same name shadows
// is left out (the job can't download it). The repository's files come first, then the owner's, by name, until
// SecureFileMaskBudget; the IDs of the files left out over it are returned in skipped. Binary files are not masked
// (they don't reach a log as they are).
func SecureFileMasks(ctx context.Context, repo *repo_model.Repository) (masks map[string]string, ids, skipped []int64, err error) {
	files := make([]*ActionSecureFile, 0, 4)
	if err := db.GetEngine(ctx).Where(builder.Or(secureFileScope(0, repo.ID), secureFileScope(repo.OwnerID, 0))).
		Cols("id", "owner_id", "repo_id", "name", "size", "maskable").OrderBy("repo_id DESC, name, id").Find(&files); err != nil {
		return nil, nil, nil, err
	}
	shadowed := make(container.Set[string], len(files))
	budget := SecureFileMaskBudget
	for _, f := range files {
		if f.RepoID != 0 {
			shadowed.Add(f.Name)
		} else if shadowed.Contains(f.Name) {
			continue
		}
		if !f.Maskable {
			continue
		}
		if f.Size > budget {
			skipped = append(skipped, f.ID)
			continue
		}
		budget -= f.Size
		ids = append(ids, f.ID)
	}
	masks = make(map[string]string, len(ids))
	if len(ids) == 0 {
		return masks, nil, skipped, nil
	}
	files = files[:0]
	if err := db.GetEngine(ctx).In("id", ids).Find(&files); err != nil {
		return nil, nil, nil, err
	}
	for _, f := range files {
		content, err := f.Content()
		if err != nil {
			return nil, nil, nil, err
		}
		// a trailing line break would make the runner wait for an empty log line after the content
		if s := strings.TrimRight(string(content), "\r\n"); s != "" {
			masks[fmt.Sprintf("%s%d", SecureFileMaskPrefix, f.ID)] = s
		}
	}
	return masks, ids, skipped, nil
}

// RecordSecureFileMasks records that the job of task got the files ids (and not skipped, over the budget) as masks,
// which it can read from the secrets context. It fails closed like a download: the task is not handed out.
func RecordSecureFileMasks(ctx context.Context, task *ActionTask, ids, skipped []int64) error {
	data := map[string]any{"task_id": task.ID, "job_id": task.JobID, "file_ids": ids}
	if len(skipped) > 0 {
		data["skipped_ids"] = skipped
	}
	return repo_model.RecordScoped(ctx, audit_model.LevelActions{Repo: "repo.actions_secure_file.masked"}, 0, 0, task.RepoID, audit_model.Event{
		TargetType: "actions_secure_file", Data: data,
	})
}
