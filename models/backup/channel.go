// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package backup holds the backup notification channels and their delivery history.
package backup

import (
	"context"
	"fmt"

	"forgejo.org/models/db"
	"forgejo.org/modules/json"
	"forgejo.org/modules/timeutil"
	"forgejo.org/modules/util"

	"xorm.io/builder"
)

// Channel types.
const (
	ChannelEmail = "email"
	ChannelHTTP  = "http"
)

// Channel is a place backup and restore events are sent to. OwnerID 0 is an instance channel, else the organization
// whose policies may use it.
type Channel struct {
	ID          int64              `xorm:"pk autoincr"`
	OwnerID     int64              `xorm:"UNIQUE(s) NOT NULL DEFAULT 0"`
	Name        string             `xorm:"UNIQUE(s) VARCHAR(64) NOT NULL"`
	Type        string             `xorm:"VARCHAR(8) NOT NULL"`
	Config      string             `xorm:"TEXT"` // JSON of ChannelConfig
	IsActive    bool               `xorm:"NOT NULL DEFAULT true"`
	CreatedUnix timeutil.TimeStamp `xorm:"created"`
	UpdatedUnix timeutil.TimeStamp `xorm:"updated"`
}

// TableName is the table of the channels.
func (Channel) TableName() string { return "backup_notification_channel" }

func init() {
	db.RegisterModel(new(Channel))
	db.RegisterModel(new(Delivery))
}

// NamedValue is a header or a named secret; the value is encrypted (modules/secret) and never shown again.
type NamedValue struct {
	Name     string `json:"name"`
	ValueEnc string `json:"value_enc"`
}

// ChannelConfig is the configuration of a channel. Every *Enc field holds a value encrypted with the instance's
// secret key.
type ChannelConfig struct {
	// email
	Addresses  []string `json:"addresses,omitempty"`
	SiteAdmins bool     `json:"site_admins,omitempty"`
	OrgOwners  bool     `json:"org_owners,omitempty"` // owners of the channel's organization
	// http
	URLEnc           string       `json:"url_enc,omitempty"` // a path or query can hold a token
	ContentType      string       `json:"content_type,omitempty"`
	Headers          []NamedValue `json:"headers,omitempty"`
	SigningSecretEnc string       `json:"signing_secret_enc,omitempty"`
	Template         string       `json:"template,omitempty"`
	Secrets          []NamedValue `json:"secrets,omitempty"`
}

// ParseConfig reads the channel's configuration.
func (c *Channel) ParseConfig() (*ChannelConfig, error) {
	cfg := &ChannelConfig{}
	if c.Config == "" {
		return cfg, nil
	}
	if err := json.Unmarshal([]byte(c.Config), cfg); err != nil {
		return nil, fmt.Errorf("channel %d config: %w", c.ID, err)
	}
	return cfg, nil
}

// SetConfig stores cfg in the channel.
func (c *Channel) SetConfig(cfg *ChannelConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	c.Config = string(b)
	return nil
}

// ErrChannelNotExist is returned for a channel that doesn't exist.
type ErrChannelNotExist struct{ ID int64 }

func (e ErrChannelNotExist) Error() string {
	return fmt.Sprintf("backup notification channel %d does not exist", e.ID)
}

func (ErrChannelNotExist) Unwrap() error { return util.ErrNotExist }

// GetChannel gets a channel by ID.
func GetChannel(ctx context.Context, id int64) (*Channel, error) {
	c := &Channel{}
	has, err := db.GetEngine(ctx).ID(id).Get(c)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, ErrChannelNotExist{ID: id}
	}
	return c, nil
}

// GetChannelByName gets a channel of the owner (0 = instance) by name.
func GetChannelByName(ctx context.Context, ownerID int64, name string) (*Channel, error) {
	c := &Channel{}
	has, err := db.GetEngine(ctx).Where(builder.Eq{"owner_id": ownerID, "name": name}).Get(c)
	if err != nil {
		return nil, err
	} else if !has {
		return nil, ErrChannelNotExist{}
	}
	return c, nil
}

// FindChannels lists the channels, instance channels first, then by owner and name.
func FindChannels(ctx context.Context) ([]*Channel, error) {
	var list []*Channel
	return list, db.GetEngine(ctx).OrderBy("owner_id, name").Find(&list)
}

// IsChannelNameUsed reports whether another channel (not id) of the owner has the name.
func IsChannelNameUsed(ctx context.Context, ownerID int64, name string, id int64) (bool, error) {
	return db.GetEngine(ctx).Where(builder.Eq{"owner_id": ownerID, "name": name}.And(builder.Neq{"id": id})).Exist(new(Channel))
}

// InsertChannel adds a channel.
func InsertChannel(ctx context.Context, c *Channel) error {
	return db.Insert(ctx, c)
}

// UpdateChannel writes the name, configuration and state of the channel.
func UpdateChannel(ctx context.Context, c *Channel) error {
	_, err := db.GetEngine(ctx).ID(c.ID).Cols("name", "config", "is_active").Update(c)
	return err
}

// DeleteChannel removes a channel and its delivery history.
func DeleteChannel(ctx context.Context, id int64) error {
	if _, err := db.GetEngine(ctx).Where("channel_id = ?", id).Delete(new(Delivery)); err != nil {
		return err
	}
	_, err := db.GetEngine(ctx).ID(id).Delete(new(Channel))
	return err
}

// DeleteOwnerChannels removes the channels of a deleted organization and their delivery history.
func DeleteOwnerChannels(ctx context.Context, ownerID int64) error {
	if ownerID == 0 {
		return nil // never the instance channels
	}
	ids := builder.Select("id").From("backup_notification_channel").Where(builder.Eq{"owner_id": ownerID})
	if _, err := db.GetEngine(ctx).Where(builder.In("channel_id", ids)).Delete(new(Delivery)); err != nil {
		return err
	}
	_, err := db.GetEngine(ctx).Where(builder.Eq{"owner_id": ownerID}).Delete(new(Channel))
	return err
}
