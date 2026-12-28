// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	backup_model "forgejo.org/models/backup"
	"forgejo.org/models/db"
	"forgejo.org/models/organization"
	user_model "forgejo.org/models/user"
	"forgejo.org/modules/graceful"
	"forgejo.org/modules/json"
	"forgejo.org/modules/log"
	"forgejo.org/modules/queue"
	"forgejo.org/modules/setting"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"
	"forgejo.org/services/mailer"
	"forgejo.org/services/webhook"
)

// Retry policy: MaxTries tries, waiting 2, 4, 8 and 16 minutes between them (about 30 minutes in all).
const (
	MaxTries     = backup_model.MaxTries
	firstBackoff = 2 * time.Minute
	// staleSending is how long a try may take before another instance takes the delivery over
	staleSending = 10 * time.Minute
	pollInterval = 30 * time.Second
	pollBatch    = 100
)

// Classes of a try's result, as stored in the delivery history.
const (
	ClassOK              = "ok"
	ClassStatus3xx       = "status 3xx"
	ClassStatus4xx       = "status 4xx"
	ClassStatus429       = "status 429"
	ClassStatus5xx       = "status 5xx"
	ClassTimeout         = "timeout"
	ClassConnection      = "connection failed"
	ClassRefused         = "host not allowed"
	ClassTemplate        = "template error"
	ClassConfig          = "config error"
	ClassNoRecipients    = "no recipients"
	ClassMailDisabled    = "mail disabled"
	ClassSMTPTemporary   = "smtp temporary"
	ClassSMTPPermanent   = "smtp permanent"
	ClassChannelInactive = "channel inactive"
	ClassChannelMissing  = "channel missing"
	ClassInterrupted     = "interrupted"
)

// result is what one try gave: the class, a status code (HTTP or SMTP) and whether to try again.
type result struct {
	class string
	code  int
	retry bool
}

var deliveryQueue *queue.WorkerPoolQueue[int64]

// Init starts the delivery queue and the poller that tries due deliveries again.
func Init() error {
	deliveryQueue = queue.CreateUniqueQueue(graceful.GetManager().ShutdownContext(), "backup_notification", handle)
	if deliveryQueue == nil {
		return errors.New("unable to create backup_notification queue")
	}
	go graceful.GetManager().RunWithCancel(deliveryQueue)
	go graceful.GetManager().RunWithShutdownContext(poll)
	return nil
}

func handle(ids ...int64) []int64 {
	ctx := graceful.GetManager().ShutdownContext()
	for _, id := range ids {
		if err := deliver(ctx, id); err != nil {
			log.Error("backup notification delivery %d: %v", id, err) // the poller tries it again
		}
	}
	return nil
}

func push(id int64) {
	if deliveryQueue == nil {
		return // not started (CLI, tests): the poller of the server finds it
	}
	if err := deliveryQueue.Push(id); err != nil && !errors.Is(err, queue.ErrAlreadyInQueue) {
		log.Error("backup notification delivery %d: push: %v", id, err)
	}
}

// poll pushes the due deliveries: retries whose time came, those left by a stopped instance and, at start, those
// queued before a restart. The database row is what counts; the queue only carries IDs.
func poll(ctx context.Context) {
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		PushDue(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// PushDue queues every delivery that is due now, and ends those an instance left with no try left.
func PushDue(ctx context.Context) {
	now := timeutil.TimeStampNow()
	stale := now.Add(-int64(staleSending.Seconds()))
	if err := backup_model.FailStaleDeliveries(ctx, now, stale, ClassInterrupted); err != nil {
		log.Error("backup notification: stale deliveries: %v", err)
	}
	ids, err := backup_model.DueDeliveryIDs(ctx, now, stale, pollBatch)
	if err != nil {
		log.Error("backup notification: due deliveries: %v", err)
		return
	}
	for _, id := range ids {
		push(id)
	}
}

// Notify sends the event to each channel: one delivery per channel, in the history and queued. ref is the run or
// restore job. It never waits for a delivery; a channel that doesn't exist is an error, and nothing is sent.
func Notify(ctx context.Context, channelIDs []int64, ev Event) error {
	data, err := ev.encode()
	if err != nil {
		return err
	}
	ids := slices.Compact(slices.Sorted(slices.Values(channelIDs)))
	for _, id := range ids {
		if _, err := backup_model.GetChannel(ctx, id); err != nil {
			return err
		}
	}
	for _, id := range ids {
		d := &backup_model.Delivery{ChannelID: id, Event: ev.Event, RefID: ev.Run.ID, Data: data}
		if err := backup_model.InsertDelivery(ctx, d); err != nil {
			return err
		}
		db.AfterTx(ctx, func() { push(d.ID) })
	}
	return nil
}

// SendTest sends a test notification to the channel now and waits for the try. The delivery is in the history like
// any other; a test is tried only once. It is recorded in the audit log before it is sent.
func SendTest(ctx context.Context, channelID int64) (*backup_model.Delivery, error) {
	ch, err := backup_model.GetChannel(ctx, channelID)
	if err != nil {
		return nil, err
	}
	cfg, err := ch.ParseConfig()
	if err != nil {
		return nil, err
	}
	if err := recordChannel(ctx, "admin.backup_channel.tested", ch, cfg, nil); err != nil {
		return nil, err
	}
	ev := sampleEvent(EventTest)
	ev.Policy.Name = ch.Name
	data, err := ev.encode()
	if err != nil {
		return nil, err
	}
	d := &backup_model.Delivery{ChannelID: ch.ID, Event: EventTest, Data: data}
	if err := backup_model.InsertDelivery(ctx, d); err != nil {
		return nil, err
	}
	if err := deliver(ctx, d.ID); err != nil {
		return nil, err
	}
	return backup_model.GetDelivery(ctx, d.ID)
}

// backoff is the wait after the given number of tries.
func backoff(tries int) time.Duration {
	return firstBackoff << max(tries-1, 0)
}

// deliver makes one try of a due delivery, if this instance wins its claim.
func deliver(ctx context.Context, id int64) error {
	now := timeutil.TimeStampNow()
	ok, err := backup_model.ClaimDelivery(ctx, id, now, now.Add(-int64(staleSending.Seconds())))
	if err != nil || !ok {
		return err
	}
	d, err := backup_model.GetDelivery(ctx, id)
	if err != nil || d == nil {
		return err
	}
	// the result is stored even when the caller goes away (a test request whose client disconnects)
	finishCtx := context.WithoutCancel(ctx)
	ch, err := backup_model.GetChannel(ctx, d.ChannelID)
	if errors.Is(err, util.ErrNotExist) {
		d.Status, d.Class, d.StatusCode = backup_model.DeliveryFailed, ClassChannelMissing, 0
		return backup_model.FinishTry(finishCtx, d)
	} else if err != nil {
		return err
	}
	res := send(ctx, ch, d)
	d.Class, d.StatusCode = res.class, res.code
	switch {
	case res.class == ClassOK:
		d.Status = backup_model.DeliverySucceeded
	case res.retry && d.Tries < MaxTries && d.Event != EventTest:
		d.Status = backup_model.DeliveryRetrying
		d.NextUnix = timeutil.TimeStampNow().Add(int64(backoff(d.Tries).Seconds()))
	default:
		d.Status = backup_model.DeliveryFailed
	}
	if d.Status != backup_model.DeliverySucceeded {
		// the class only: an error text can hold the URL, a header or a secret
		log.Warn("backup notification %d (%s) to channel %q: %s, try %d, %s", d.ID, d.Event, ch.Name, res.class, d.Tries, d.Status)
	}
	return backup_model.FinishTry(finishCtx, d)
}

func send(ctx context.Context, ch *backup_model.Channel, d *backup_model.Delivery) result {
	if !ch.IsActive {
		return result{class: ClassChannelInactive}
	}
	cfg, err := ch.ParseConfig()
	if err != nil {
		return result{class: ClassConfig}
	}
	ev := &Event{}
	if err := json.Unmarshal([]byte(d.Data), ev); err != nil {
		return result{class: ClassConfig}
	}
	if ch.Type == backup_model.ChannelEmail {
		return sendEmail(ctx, ch, cfg, d, ev)
	}
	return sendHTTP(ctx, cfg, d, ev)
}

func sendHTTP(ctx context.Context, cfg *backup_model.ChannelConfig, d *backup_model.Delivery, ev *Event) result {
	secrets := make(map[string]string, len(cfg.Secrets))
	for _, s := range cfg.Secrets {
		v, err := decrypt(s.ValueEnc)
		if err != nil {
			return result{class: ClassConfig}
		}
		secrets[s.Name] = v
	}
	body, err := payload(cfg.Template, cfg.ContentType, ev, secrets)
	if err != nil {
		return result{class: ClassTemplate}
	}
	target, err := decrypt(cfg.URLEnc)
	if err != nil {
		return result{class: ClassConfig}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return result{class: ClassConfig}
	}
	for _, h := range cfg.Headers {
		v, err := decrypt(h.ValueEnc)
		if err != nil {
			return result{class: ClassConfig}
		}
		req.Header.Set(h.Name, v)
	}
	req.Header.Set("Content-Type", cfg.ContentType)
	req.Header.Set("X-Backup-Event", ev.Event)
	req.Header.Set("X-Backup-Delivery", strconv.FormatInt(d.ID, 10))
	if cfg.SigningSecretEnc != "" {
		key, err := decrypt(cfg.SigningSecretEnc)
		if err != nil {
			return result{class: ClassConfig}
		}
		req.Header.Set("X-Hub-Signature-256", "sha256="+Sign([]byte(key), body))
		// with the time signed too, a receiver can refuse a replayed request
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		req.Header.Set("X-Backup-Timestamp", ts)
		req.Header.Set("X-Backup-Signature-256", "sha256="+Sign([]byte(key), append([]byte(ts+"."), body...)))
	}

	transport := webhook.OutboundTransport()
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   time.Duration(setting.Webhook.DeliverTimeout) * time.Second,
		Transport: transport,
		// a redirect would take the headers to another place
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return classifyHTTPError(err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // never stored
	return classifyStatus(resp.StatusCode)
}

// Sign is the HMAC-SHA256 signature of the body, hex encoded, as sent in X-Hub-Signature-256 after "sha256=".
func Sign(key, body []byte) string {
	m := hmac.New(sha256.New, key)
	_, _ = m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

func classifyStatus(code int) result {
	switch {
	case code >= 200 && code < 300:
		return result{class: ClassOK, code: code}
	case code == http.StatusTooManyRequests:
		return result{class: ClassStatus429, code: code, retry: true}
	case code >= 500:
		return result{class: ClassStatus5xx, code: code, retry: true}
	case code >= 400:
		return result{class: ClassStatus4xx, code: code} // a configuration error: trying again won't help
	default:
		return result{class: ClassStatus3xx, code: code}
	}
}

func classifyHTTPError(err error) result {
	var netErr net.Error
	switch {
	case strings.Contains(err.Error(), "can only call allowed HTTP servers"), strings.Contains(err.Error(), "can not call blocked HTTP servers"):
		return result{class: ClassRefused}
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return result{class: ClassTimeout, retry: true}
	default:
		return result{class: ClassConnection, retry: true}
	}
}

func sendEmail(ctx context.Context, ch *backup_model.Channel, cfg *backup_model.ChannelConfig, d *backup_model.Delivery, ev *Event) result {
	if setting.MailService == nil {
		return result{class: ClassMailDisabled}
	}
	to, err := recipients(ctx, ch, cfg)
	if err != nil {
		return result{class: ClassConfig, retry: true}
	}
	if len(to) == 0 {
		return result{class: ClassNoRecipients}
	}
	m := mailer.BackupMail{
		Event: ev.Event, Instance: ev.Instance, Policy: ev.Policy.Name, Status: ev.Run.Status, RunURL: ev.Run.URL,
		StartedAt: formatTime(ev.Run.StartedAt), FinishedAt: formatTime(ev.Run.FinishedAt),
		ReposTotal: ev.Summary.ReposTotal, ReposSucceeded: ev.Summary.ReposSucceeded, ReposFailed: ev.Summary.ReposFailed,
	}
	for _, f := range ev.Failures {
		m.Failures = append(m.Failures, mailer.BackupMailFailure{Repo: f.Repo, Stage: f.Stage, Error: f.Error})
	}
	// a temporary error stops this try; the next one mails only the recipients not mailed yet
	var sent []string
	_ = json.Unmarshal([]byte(d.Sent), &sent)
	defer func() {
		b, _ := json.Marshal(sent)
		d.Sent = string(b)
	}()
	for _, addr := range to {
		h := addressHash(d.ID, addr)
		if slices.Contains(sent, h) {
			continue
		}
		if err := sendMail(addr, m); err != nil {
			return classifyMailError(err)
		}
		sent = append(sent, h)
	}
	return result{class: ClassOK}
}

// sendMail mails one notification; mockable.
var sendMail = mailer.SendBackupNotification

// addressHash names a recipient in the delivery row without storing the address. It is keyed by the instance's
// secret key and the delivery, so that neither a list of addresses nor another delivery's row gives it back.
func addressHash(deliveryID int64, addr string) string {
	m := hmac.New(sha256.New, []byte(setting.SecretKey))
	_, _ = fmt.Fprintf(m, "backup notification %d %s", deliveryID, strings.ToLower(addr))
	return hex.EncodeToString(m.Sum(nil)[:8])
}

func classifyMailError(err error) result {
	if tpErr, ok := errors.AsType[*textproto.Error](err); ok {
		if tpErr.Code >= 400 && tpErr.Code < 500 {
			return result{class: ClassSMTPTemporary, code: tpErr.Code, retry: true}
		}
		return result{class: ClassSMTPPermanent, code: tpErr.Code}
	}
	if strings.HasPrefix(err.Error(), "ExecuteTemplate") {
		return result{class: ClassTemplate}
	}
	return result{class: ClassSMTPTemporary, retry: true} // a connection or sendmail failure
}

func formatTime(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func usable(u *user_model.User) bool {
	return u.IsActive && !u.ProhibitLogin && u.Email != ""
}

// actingOwners are the owners of the organization who can see it: none while it is in the trash, and not those its
// two-factor requirement blocks.
func actingOwners(ctx context.Context, org *organization.Organization) ([]*user_model.User, error) {
	if org.TrashedUnix != 0 {
		return nil, nil
	}
	team, err := organization.GetTeam(ctx, org.ID, organization.OwnerTeamName)
	if err != nil {
		return nil, fmt.Errorf("owner team: %w", err)
	}
	if err := team.LoadMembers(ctx); err != nil {
		return nil, err
	}
	var owners []*user_model.User
	for _, u := range team.Members {
		if blocked, err := u.TwoFactorBlocked(ctx, org.AsUser()); err != nil {
			return nil, err
		} else if !blocked {
			owners = append(owners, u)
		}
	}
	return owners, nil
}

// recipients are the channel's addresses, and the usable site admins and acting owners of the channel's
// organization who want backup mail: an owner who can't see the organization's repositories gets no mail naming
// them.
func recipients(ctx context.Context, ch *backup_model.Channel, cfg *backup_model.ChannelConfig) ([]string, error) {
	to := slices.Clone(cfg.Addresses)
	var users []*user_model.User
	if cfg.SiteAdmins {
		admins, err := user_model.GetAllAdmins(ctx)
		if err != nil {
			return nil, err
		}
		users = append(users, admins...)
	}
	if cfg.OrgOwners && ch.OwnerID != 0 {
		// an organization whose row is gone has no owners; the others still get the mail
		org, err := organization.GetOrgByIDIncludingTrashed(ctx, ch.OwnerID)
		if err != nil && !user_model.IsErrUserNotExist(err) {
			return nil, err
		}
		if err == nil {
			owners, err := actingOwners(ctx, org)
			if err != nil {
				return nil, err
			}
			users = append(users, owners...)
		}
	}
	users = slices.DeleteFunc(users, func(u *user_model.User) bool { return !usable(u) })
	users, err := mailer.FilterBackupRecipients(ctx, users)
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		if !slices.ContainsFunc(to, func(a string) bool { return strings.EqualFold(a, u.Email) }) {
			to = append(to, u.Email)
		}
	}
	return to, nil
}
