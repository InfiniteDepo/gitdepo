// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ai

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"forgejo.org/modules/ai"
	"forgejo.org/modules/setting"
)

// ErrTestRateLimited is returned when a test request was sent to the provider a moment ago.
var ErrTestRateLimited = errors.New("a test request was sent a moment ago, try again in a few seconds")

var (
	testInterval = 5 * time.Second // per provider role, per instance
	testMu       sync.Mutex
	testLast     = map[string]time.Time{}
)

// TestResult is the outcome of a test request: the status code (0 if the provider wasn't reached) and a class of
// failure ("status 4xx", "status 5xx", "connection failed", "timeout", "redirect refused", "malformed answer",
// "invalid configuration"), never what the network or the provider said.
type TestResult struct {
	Status int
	Error  string
}

// Test sends one fixed request (a one-word chat or embedding, no repository content) to the saved provider of role,
// as userID, through the same provider code, client and limits as every other request.
func Test(ctx context.Context, userID int64, role string) (TestResult, error) {
	s := Load(ctx)
	if !provider(&s, role).Configured() {
		return TestResult{}, errors.New("no provider is configured")
	}
	testMu.Lock()
	if time.Since(testLast[role]) < testInterval {
		testMu.Unlock()
		return TestResult{}, ErrTestRateLimited
	}
	testLast[role] = time.Now()
	testMu.Unlock()

	held, release, err := acquire(ctx, userID)
	if err != nil {
		return TestResult{}, err
	}
	defer release()
	ctx, cancel := context.WithTimeout(held, 15*time.Second)
	defer cancel()
	err = send(ctx, s, role)
	var pe *ProviderError
	switch {
	case err == nil:
		return TestResult{Status: http.StatusOK}, nil
	case errors.As(err, &pe):
		return TestResult{Status: pe.Status, Error: fmt.Sprintf("status %dxx", pe.Status/100)}, nil
	case errors.Is(err, errInvalidConfig):
		return TestResult{Error: "invalid configuration"}, nil
	case errors.Is(err, errRedirect):
		return TestResult{Error: "redirect refused"}, nil
	case isTimeout(err), errors.Is(err, errStalled):
		return TestResult{Error: "timeout"}, nil
	case errors.Is(err, errMalformed), errors.Is(err, errStreamEnded), errors.Is(err, errTooLong):
		return TestResult{Error: "malformed answer"}, nil
	}
	return TestResult{Error: "connection failed"}, nil
}

var errInvalidConfig = errors.New("invalid configuration")

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// send sends the fixed test request of role: a one-word chat, or the embedding of one word.
func send(ctx context.Context, s setting.AIState, role string) error {
	if role == RoleEmbedding {
		p, err := embeddingProvider(s)
		if err != nil {
			return err
		}
		_, err = p.Embed(ctx, []string{"test"}, ai.EmbedQuery)
		return err
	}
	p, err := chatProvider(s)
	if err != nil {
		return err
	}
	req := &ai.ChatRequest{
		System:          "Answer with the single word OK.",
		Messages:        []ai.Message{{Role: ai.RoleUser, Text: "OK?"}},
		MaxOutputTokens: 16,
	}
	_, err = p.Chat(ctx, req, func(string) error { return nil })
	return err
}
