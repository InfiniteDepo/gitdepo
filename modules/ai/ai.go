// Copyright 2026 The gitdepo contributors. All rights reserved.
// SPDX-License-Identifier: GPL-3.0-or-later

// Package ai holds the interfaces of the chat and embedding providers an admin configures, their request and
// result types, and a fake provider for tests. It has no settings and no database, so indexers and tests can use it.
package ai

import "context"

// Role is who wrote a message.
type Role string

// The roles of a chat.
const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// Message is one turn of a chat.
type Message struct {
	Role Role
	Text string
}

// Document is a piece of context sent with a request (a snippet of a search result). It is kept apart from the
// messages, so that the audit and the citations know what was sent.
type Document struct {
	ID    string // the citation key, set by the server
	Title string // path or title
	Text  string
}

// ChatRequest is one request for an answer. It has no tools: the model can only write text.
type ChatRequest struct {
	System          string
	Messages        []Message
	Documents       []Document
	MaxOutputTokens int
}

// Usage is the token counts a provider reported.
type Usage struct {
	InputTokens, OutputTokens int
}

// ChatResult is the outcome of a chat request; the text itself went to onDelta.
type ChatResult struct {
	Usage Usage
}

// ChatProvider answers chat requests.
type ChatProvider interface {
	// Chat streams the answer to onDelta as it arrives; an error from onDelta stops the request.
	Chat(ctx context.Context, req *ChatRequest, onDelta func(string) error) (*ChatResult, error)
}

// EmbedKind says whether a text is a document or a query; some models embed them differently.
type EmbedKind int

// The kinds of embedded text.
const (
	EmbedDocument EmbedKind = iota
	EmbedQuery
)

// EmbedResult is one vector per input, in order.
type EmbedResult struct {
	Vectors [][]float32
	Usage   Usage
}

// EmbeddingProvider turns texts into vectors.
type EmbeddingProvider interface {
	Embed(ctx context.Context, inputs []string, kind EmbedKind) (*EmbedResult, error)
	// Dimensions is the length of every vector.
	Dimensions() int
	// ModelID names provider, model and dimensions: vectors of another ModelID are never compared.
	ModelID() string
}
