// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package backup

import (
	"context"

	"forgejo.org/models/db"
	"forgejo.org/modules/timeutil"

	"xorm.io/builder"
)

// Delivery states.
const (
	DeliveryPending   = "pending"
	DeliverySending   = "sending"
	DeliveryRetrying  = "retrying"
	DeliverySucceeded = "succeeded"
	DeliveryFailed    = "failed"
)

// MaxTries is the most tries of a delivery; a test is tried once.
const MaxTries = 5

// eventTest is the event of a test delivery.
const eventTest = "test"

// Delivery is one event sent (or to be sent) to one channel. It keeps the event's data for retries, and of each
// try only a status code and a class ("status 5xx", "timeout", "smtp temporary", ...), never a response body or an
// error text, which could carry a secret.
type Delivery struct {
	ID          int64              `xorm:"pk autoincr"`
	ChannelID   int64              `xorm:"INDEX NOT NULL"`
	Event       string             `xorm:"VARCHAR(64) NOT NULL"`
	RefID       int64              `xorm:"NOT NULL DEFAULT 0"` // the run or restore job, 0 for a test
	Data        string             `xorm:"TEXT"`               // the event's JSON
	Status      string             `xorm:"VARCHAR(16) INDEX NOT NULL"`
	StatusCode  int                `xorm:"NOT NULL DEFAULT 0"`
	Class       string             `xorm:"VARCHAR(32) NOT NULL DEFAULT ''"`
	Tries       int                `xorm:"NOT NULL DEFAULT 0"`
	Sent        string             `xorm:"TEXT"` // of an email delivery, the recipients mailed already (hashes)
	NextUnix    timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"`
	CreatedUnix timeutil.TimeStamp `xorm:"INDEX NOT NULL DEFAULT 0"`
	UpdatedUnix timeutil.TimeStamp `xorm:"NOT NULL DEFAULT 0"` // set by hand: the claim compares it
}

// TableName is the table of the deliveries.
func (Delivery) TableName() string { return "backup_notification_delivery" }

// InsertDelivery adds a pending delivery, due now.
func InsertDelivery(ctx context.Context, d *Delivery) error {
	now := timeutil.TimeStampNow()
	d.Status, d.NextUnix, d.CreatedUnix, d.UpdatedUnix = DeliveryPending, now, now, now
	return db.Insert(ctx, d)
}

// GetDelivery gets a delivery by ID; nil when it doesn't exist.
func GetDelivery(ctx context.Context, id int64) (*Delivery, error) {
	d := &Delivery{}
	has, err := db.GetEngine(ctx).ID(id).Get(d)
	if err != nil || !has {
		return nil, err
	}
	return d, nil
}

// staleCond is a delivery left in "sending" since before staleBefore: its instance stopped during the try.
func staleCond(staleBefore timeutil.TimeStamp) builder.Cond {
	return builder.Eq{"status": DeliverySending}.And(builder.Lt{"updated_unix": staleBefore})
}

// spentCond is a delivery that may not be tried again.
func spentCond() builder.Cond {
	return builder.Gte{"tries": MaxTries}.Or(builder.Eq{"event": eventTest})
}

func dueCond(now, staleBefore timeutil.TimeStamp) builder.Cond {
	return builder.Or(
		builder.In("status", DeliveryPending, DeliveryRetrying).And(builder.Lte{"next_unix": now}),
		staleCond(staleBefore).And(builder.Not{spentCond()}),
	)
}

// FailStaleDeliveries ends the deliveries left in "sending" that have no try left, with the given class.
func FailStaleDeliveries(ctx context.Context, now, staleBefore timeutil.TimeStamp, class string) error {
	_, err := db.GetEngine(ctx).Where(staleCond(staleBefore).And(spentCond())).Cols("status", "class", "updated_unix").
		Update(&Delivery{Status: DeliveryFailed, Class: class, UpdatedUnix: now})
	return err
}

// DeleteFinishedDeliveries removes the deliveries that ended before the given time.
func DeleteFinishedDeliveries(ctx context.Context, before timeutil.TimeStamp) (int64, error) {
	return db.GetEngine(ctx).Where(builder.In("status", DeliverySucceeded, DeliveryFailed).And(builder.Lt{"updated_unix": before})).
		Delete(new(Delivery))
}

// ClaimDelivery takes a due delivery for one try: of several instances only one wins. A delivery left in "sending"
// since before staleBefore (its instance stopped during the try) is due again.
func ClaimDelivery(ctx context.Context, id int64, now, staleBefore timeutil.TimeStamp) (bool, error) {
	n, err := db.GetEngine(ctx).Where(builder.Eq{"id": id}.And(dueCond(now, staleBefore))).
		Incr("tries").Cols("status", "updated_unix").Update(&Delivery{Status: DeliverySending, UpdatedUnix: now})
	return n == 1, err
}

// FinishTry records the result of the try that claimed d (status, code, class, next time), unless another instance
// took the delivery over meanwhile.
func FinishTry(ctx context.Context, d *Delivery) error {
	d.UpdatedUnix = timeutil.TimeStampNow()
	_, err := db.GetEngine(ctx).Where(builder.Eq{"id": d.ID, "status": DeliverySending, "tries": d.Tries}).
		Cols("status", "status_code", "class", "sent", "next_unix", "updated_unix").Update(d)
	return err
}

// DueDeliveryIDs lists the deliveries due for a try, oldest first.
func DueDeliveryIDs(ctx context.Context, now, staleBefore timeutil.TimeStamp, limit int) ([]int64, error) {
	var ids []int64
	return ids, db.GetEngine(ctx).Table("backup_notification_delivery").Where(dueCond(now, staleBefore)).
		OrderBy("id").Limit(limit).Cols("id").Find(&ids)
}

// FindDeliveries lists the deliveries of a channel, newest first.
func FindDeliveries(ctx context.Context, channelID int64, opts db.ListOptions) ([]*Delivery, int64, error) {
	sess := db.GetEngine(ctx).Where("channel_id = ?", channelID).OrderBy("id DESC")
	if opts.PageSize > 0 {
		sess = db.SetSessionPagination(sess, &opts)
	}
	var list []*Delivery
	n, err := sess.FindAndCount(&list)
	return list, n, err
}
