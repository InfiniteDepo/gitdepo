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

	"forgejo.org/modules/setting"
)

// ErrTestRateLimited is returned when a test request was sent to the provider a moment ago.
var ErrTestRateLimited = errors.New("a test request was sent a moment ago, try again in a few seconds")

var (
	testInterval = 5 * time.Second // per provider role, per instance
	testMu       sync.Mutex
	testLast     = map[string]time.Time{}
)

// ErrNoProvider is returned when the role has no provider.
var ErrNoProvider = errors.New("no provider is configured")

// TestResult is the outcome of a test request: the status code (0 if the provider wasn't reached) and a class of
// failure ("status 4xx", "status 5xx", "connection failed", "timeout", "redirect refused", "invalid configuration"),
// never what the network or the provider said.
type TestResult struct {
	Status int
	Error  string
}

// Test sends one fixed request (the provider's model list, no content) to the saved provider of role, as userID,
// with the same client and limits as every other request.
func Test(ctx context.Context, userID int64, role string) (TestResult, error) {
	p := *provider(new(LoadFresh(ctx)), role)
	if !p.Configured() {
		return TestResult{}, ErrNoProvider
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
	code, err := probe(ctx, p)
	switch {
	case errors.Is(err, errInvalidConfig):
		return TestResult{Error: "invalid configuration"}, nil
	case errors.Is(err, errRedirect):
		return TestResult{Error: "redirect refused"}, nil
	case isTimeout(err):
		return TestResult{Error: "timeout"}, nil
	case err != nil:
		return TestResult{Error: "connection failed"}, nil
	case code/100 != 2:
		return TestResult{Status: code, Error: fmt.Sprintf("status %dxx", code/100)}, nil
	}
	return TestResult{Status: code}, nil
}

var errInvalidConfig = errors.New("invalid configuration")

func isTimeout(err error) bool {
	var ne net.Error
	return errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout())
}

// probe sends the provider's model list request.
func probe(ctx context.Context, p setting.AIProvider) (int, error) {
	if p.Type == setting.AIProviderFake {
		return http.StatusOK, nil
	}
	k, err := key(p)
	if err != nil {
		return 0, errInvalidConfig
	}
	path := "models"
	if p.Type == setting.AIProviderAnthropic {
		path = "v1/models"
	}
	u, err := joinURL(p.BaseURL, path)
	if err != nil {
		return 0, errInvalidConfig
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return 0, errInvalidConfig
	}
	switch {
	case p.Type == setting.AIProviderAnthropic:
		req.Header.Set("anthropic-version", "2023-06-01")
		if k != "" {
			req.Header.Set("x-api-key", k)
		}
	case k != "":
		req.Header.Set("Authorization", "Bearer "+k)
	}
	resp, err := do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = readLimited(resp.Body, 1<<20)
	return resp.StatusCode, nil
}
