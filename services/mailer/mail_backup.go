// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package mailer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"slices"

	user_model "forgejo.org/models/user"
	"forgejo.org/modules/base"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/translation"
)

const tplBackupNotification base.TplName = "backup/notification"

// maxBackupFailuresListed is the most failed repositories one mail lists; the rest are counted.
const maxBackupFailuresListed = 20

// BackupMail is what a backup notification mail says (services/backup/notify fills it from its event).
type BackupMail struct {
	Event, Instance, Policy, Status, RunURL, StartedAt, FinishedAt string
	ReposTotal, ReposSucceeded, ReposFailed                        int64
	Failures                                                       []BackupMailFailure
}

// BackupMailFailure is one repository that failed.
type BackupMailFailure struct{ Repo, Stage, Error string }

// SendSync sends one message now and returns the sender's error, which keeps its type: a temporary SMTP error is a
// *textproto.Error with a 4xx code. Mockable.
var SendSync = func(msg *Message) error {
	if setting.MailService == nil || Sender == nil {
		return errors.New("the mail service is not enabled")
	}
	return Sender.Send(setting.MailService.FromEmail, []string{msg.To}, msg.ToMessage())
}

// FilterBackupRecipients keeps the users whose mail settings take backup notifications (NotifyEventBackup).
func FilterBackupRecipients(ctx context.Context, users []*user_model.User) ([]*user_model.User, error) {
	ids := make([]int64, 0, len(users))
	for _, u := range users {
		ids = append(ids, u.ID)
	}
	f, err := newEmailFilter(ctx, 0, ids...)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(users), func(u *user_model.User) bool {
		return !f.ShouldEmail(u, user_model.NotifyEventBackup)
	}), nil
}

// SendBackupNotification mails one backup notification to one address and waits for the result.
func SendBackupNotification(to string, m BackupMail) error {
	msg, err := backupNotificationMessage(to, m)
	if err != nil {
		return err
	}
	return SendSync(msg)
}

func backupNotificationMessage(to string, m BackupMail) (*Message, error) {
	locale := translation.NewLocale("en-US")
	subject := html.UnescapeString(locale.TrString("mail.backup.subject", m.Event, m.Policy))
	failures := m.Failures[:min(len(m.Failures), maxBackupFailuresListed)]
	data := map[string]any{
		"locale":   locale,
		"Language": locale.Language(),
		"Title":    subject,
		"Mail":     m,
		"Failures": failures,
	}
	if more := len(m.Failures) - len(failures); more > 0 {
		data["More"] = more
	}
	var content bytes.Buffer
	if err := bodyTemplates.ExecuteTemplate(&content, string(tplBackupNotification), data); err != nil {
		return nil, fmt.Errorf("ExecuteTemplate: %w", err)
	}
	msg := NewMessage(to, subject, content.String())
	msg.Info = "Backup notification: " + m.Event
	return msg, nil
}
