// Copyright 2023 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package queue

import (
	"context"
	"time"
)

var pushBlockTime = 5 * time.Second

type baseQueue interface {
	PushItem(ctx context.Context, data []byte) error
	PopItem(ctx context.Context) ([]byte, error)
	HasItem(ctx context.Context, data []byte) (bool, error)
	Len(ctx context.Context) (int, error)
	Close() error
	RemoveAll(ctx context.Context) error
}

// ackQueue is a base queue that keeps every item it pops until the item is acknowledged, so that an item whose
// process dies while handling it is not lost: after a deadline, any process puts it back (redis).
type ackQueue interface {
	// popItemAck pops an item like PopItem; ack identifies it for ackItems.
	popItemAck(ctx context.Context) (data []byte, ack string, err error)
	// ackItems forgets the popped items: they were handled or queued again.
	ackItems(ctx context.Context, acks ...string) error
	// renewItems moves the deadline of popped items that are still being handled.
	renewItems(ctx context.Context, acks ...string) error
	// itemTimeout is how long a popped item is kept without a renewal.
	itemTimeout() time.Duration
}

// poppedItem is an item popped from a base queue, with its ack ("" when the base queue doesn't keep popped items).
type poppedItem struct {
	data []byte
	ack  string
}

func popItemByChan(ctx context.Context, popItemFn func(ctx context.Context) ([]byte, string, error)) (chanItem chan poppedItem, chanErr chan error) {
	chanItem = make(chan poppedItem)
	chanErr = make(chan error)
	go func() {
		for {
			it, ack, err := popItemFn(ctx)
			if err != nil {
				close(chanItem)
				chanErr <- err
				return
			}
			if it == nil {
				close(chanItem)
				close(chanErr)
				return
			}
			chanItem <- poppedItem{data: it, ack: ack}
		}
	}()
	return chanItem, chanErr
}
