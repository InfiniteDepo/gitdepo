// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ai

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"forgejo.org/modules/json"
)

var (
	// streamIdle is how long a stream may stay silent, streamTotal how long it may run, embedTotal how long one
	// embedding batch may take.
	streamIdle  = 60 * time.Second
	streamTotal = 5 * time.Minute
	embedTotal  = 2 * time.Minute

	// maxStreamBytes caps what a stream may send in all, maxAnswerBytes the text of an answer, maxSSELine one line.
	maxStreamBytes int64 = 4 << 20
	maxAnswerBytes       = 1 << 20
	maxSSELine           = 256 << 10
	maxErrorBody   int64 = 64 << 10
)

var (
	errMalformed   = errors.New("the provider's answer is malformed")
	errStreamEnded = errors.New("the provider's answer ended early")
	errTooLong     = errors.New("the provider's answer is too long")
	errStalled     = errors.New("the provider stopped answering")
)

// ProviderError is a provider's error answer. It holds the status only: the provider's text can carry anything
// (the request, addresses), so it is read and dropped, never shown or logged.
type ProviderError struct{ Status int }

func (e *ProviderError) Error() string {
	return fmt.Sprintf("the provider answered with status %dxx", e.Status/100)
}

// checkStatus turns an answer that isn't 2xx into a ProviderError, after draining a bounded part of its body.
func checkStatus(resp *http.Response) error {
	if resp.StatusCode/100 == 2 {
		return nil
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBody))
	return &ProviderError{Status: resp.StatusCode}
}

// postJSON sends body as JSON to url with the provider's headers; the caller closes the answer.
func postJSON(ctx context.Context, p *providerConfig, url string, body any) (*http.Response, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return nil, errInvalidConfig
	}
	req.Header.Set("Content-Type", "application/json")
	p.authorize(req)
	resp, err := do(req)
	if err != nil {
		return nil, err
	}
	if err := checkStatus(resp); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}

// idleReader cancels the request when no byte arrived for streamIdle.
type idleReader struct {
	r     io.Reader
	timer *time.Timer
}

func (ir *idleReader) Read(b []byte) (int, error) {
	n, err := ir.r.Read(b)
	if n > 0 {
		ir.timer.Reset(streamIdle)
	}
	return n, err
}

// readSSE reads the server-sent events of body and passes each data field to onData with its event name, until
// onData returns done. It fails on a line longer than maxSSELine, more than maxStreamBytes, a stall of streamIdle
// and an end before done.
func readSSE(ctx context.Context, cancel context.CancelFunc, body io.Reader, onData func(event, data string) (done bool, err error)) error {
	var stalled atomic.Bool
	timer := time.AfterFunc(streamIdle, func() { stalled.Store(true); cancel() })
	defer timer.Stop()
	sc := bufio.NewScanner(&idleReader{io.LimitReader(body, maxStreamBytes+1), timer})
	sc.Buffer(make([]byte, 0, 4096), maxSSELine)
	var read int64
	event, data := "", []string{}
	for sc.Scan() {
		line := sc.Text()
		if read += int64(len(line)) + 1; read > maxStreamBytes {
			return errTooLong
		}
		switch {
		case line == "":
			if len(data) > 0 {
				done, err := onData(event, strings.Join(data, "\n"))
				if err != nil || done {
					return err
				}
			}
			event, data = "", data[:0]
		case strings.HasPrefix(line, ":"): // a comment (keep-alive)
		case strings.HasPrefix(line, "event:"):
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	err := sc.Err()
	switch {
	case stalled.Load():
		return errStalled
	case ctx.Err() != nil:
		return ctx.Err()
	case errors.Is(err, bufio.ErrTooLong):
		return errTooLong
	case err != nil:
		return err
	}
	return errStreamEnded
}

// streamChat posts a streaming request and reads its events with the stream limits; deltas pass through a cap on
// the answer's length.
func streamChat(ctx context.Context, p *providerConfig, url string, body any, onDelta func(string) error, onData func(event, data string, emit func(string) error) (bool, error)) error {
	ctx, cancel := context.WithTimeout(ctx, streamTotal)
	defer cancel()
	resp, err := postJSON(ctx, p, url, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	total := 0
	emit := func(s string) error {
		if total += len(s); total > maxAnswerBytes {
			return errTooLong
		}
		return onDelta(s)
	}
	return readSSE(ctx, cancel, resp.Body, func(event, data string) (bool, error) { return onData(event, data, emit) })
}

// decodeEvent parses one event's JSON.
func decodeEvent(data string, v any) error {
	if err := json.Unmarshal([]byte(data), v); err != nil {
		return errMalformed
	}
	return nil
}
