// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

package ai

import (
	"context"
	"hash/fnv"
	"math"
	"strings"
	"sync"
	"unicode"
)

// fakeDimensions is the vector length of the fake provider.
const fakeDimensions = 64

// Fake is a provider for tests: it records every request and answers without a model. Its embedding of a text is the
// sum of a fixed vector per word (camelCase and snake_case split, lowercased), normalized, so texts that share words
// are near each other.
type Fake struct {
	Answer string // the chat answer; "" answers "fake answer"

	mu       sync.Mutex
	requests []*ChatRequest
	inputs   []string
}

var (
	_ ChatProvider      = (*Fake)(nil)
	_ EmbeddingProvider = (*Fake)(nil)
)

// Chat records the request and streams the answer word by word.
func (f *Fake) Chat(ctx context.Context, req *ChatRequest, onDelta func(string) error) (*ChatResult, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	f.mu.Unlock()
	answer := f.Answer
	if answer == "" {
		answer = "fake answer"
	}
	for _, w := range strings.SplitAfter(answer, " ") {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := onDelta(w); err != nil {
			return nil, err
		}
	}
	in := len(req.System)
	for _, m := range req.Messages {
		in += len(m.Text)
	}
	for _, d := range req.Documents {
		in += len(d.Title) + len(d.Text)
	}
	return &ChatResult{Usage: Usage{InputTokens: in / 4, OutputTokens: len(answer) / 4}}, nil
}

// Embed records the inputs and returns their vectors.
func (f *Fake) Embed(ctx context.Context, inputs []string, kind EmbedKind) (*EmbedResult, error) {
	f.mu.Lock()
	f.inputs = append(f.inputs, inputs...)
	f.mu.Unlock()
	res := &EmbedResult{Vectors: make([][]float32, len(inputs))}
	for i, s := range inputs {
		res.Vectors[i] = fakeVector(s)
		res.Usage.InputTokens += len(s) / 4
	}
	return res, ctx.Err()
}

// Dimensions is the length of the fake vectors.
func (f *Fake) Dimensions() int { return fakeDimensions }

// ModelID names the fake model.
func (f *Fake) ModelID() string { return "fake/fake-embedding/64" }

// Sent returns every text the fake was given: system prompts, messages, documents and embedded inputs.
func (f *Fake) Sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string(nil), f.inputs...)
	for _, r := range f.requests {
		out = append(out, r.System)
		for _, m := range r.Messages {
			out = append(out, m.Text)
		}
		for _, d := range r.Documents {
			out = append(out, d.Title, d.Text)
		}
	}
	return out
}

func fakeVector(s string) []float32 {
	v := make([]float32, fakeDimensions)
	for _, w := range fakeWords(s) {
		h := fnv.New64a()
		_, _ = h.Write([]byte(w))
		x := h.Sum64()
		for i := range 4 { // each word adds to four dimensions
			sign := float32(1)
			if x>>(8+i)&1 == 1 {
				sign = -1
			}
			v[(x>>(16*i))%fakeDimensions] += sign
		}
	}
	var n float64
	for _, x := range v {
		n += float64(x * x)
	}
	if n > 0 {
		for i := range v {
			v[i] /= float32(math.Sqrt(n))
		}
	}
	return v
}

// fakeWords splits s into lowercase words, also at camelCase boundaries.
func fakeWords(s string) []string {
	var words []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			words = append(words, strings.ToLower(string(cur)))
			cur = cur[:0]
		}
	}
	for i, r := range []rune(s) {
		switch {
		case !unicode.IsLetter(r) && !unicode.IsDigit(r):
			flush()
		case unicode.IsUpper(r) && i > 0 && len(cur) > 0 && unicode.IsLower(cur[len(cur)-1]):
			flush()
			cur = append(cur, r)
		default:
			cur = append(cur, r)
		}
	}
	flush()
	return words
}
