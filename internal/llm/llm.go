// Package llm holds the provider-neutral types of a chat with a language
// model that calls tools: the messages of the conversation, the tools it may
// call and the reply. The local Ollama (internal/ollama) and the Gemini API
// (internal/gemini) implement Chatter; the assistant (internal/assistant)
// runs the conversation. The package imports nothing of the project.
//
// Errors of a Chatter wrap the sentinels of package ocr, shared by both
// clients: ocr.ErrUnavailable, ocr.ErrAuth, ocr.ErrQuota,
// ocr.ErrModelNotFound, ocr.ErrInvalidResponse, and context.DeadlineExceeded
// when the request ran out of time.
package llm

import (
	"context"
	"errors"
	"time"
)

// Role is the author of a message.
type Role string

// The roles of a conversation.
const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	// RoleTool carries the result of one tool call (ToolName, ToolCallID).
	RoleTool Role = "tool"
)

// Message is one message of the conversation.
type Message struct {
	Role    Role
	Content string
	// ToolCalls are the calls the model asks for (RoleAssistant).
	ToolCalls []ToolCall
	// ToolName and ToolCallID name the call a RoleTool message answers.
	ToolName   string
	ToolCallID string
}

// ToolCall is one call of a tool the model asks for.
type ToolCall struct {
	// ID is the provider's id of the call, when it gives one.
	ID   string
	Name string
	// Args are the arguments as the model wrote them (JSON values).
	Args map[string]any
	// Signature is opaque provider state that must travel back with the
	// call in the next request (Gemini's thoughtSignature).
	Signature string
}

// Tool describes a tool the model may call.
type Tool struct {
	Name        string
	Description string
	// Parameters is the JSON schema of the arguments (an "object").
	Parameters map[string]any
}

// Options tune one request.
type Options struct {
	// Temperature of the sampling (0: deterministic).
	Temperature float64
	// ContextTokens is the context window to ask for (Ollama's num_ctx);
	// 0 leaves the server's default.
	ContextTokens int
	// MaxTokens caps the tokens of the answer; 0 leaves the default.
	MaxTokens int
	// Thinking is how much a thinking model may think before it answers
	// (Gemini's thinkingLevel: "minimal", "low", "medium", "high"); ""
	// leaves the model's default. Ollama never thinks (think: false).
	Thinking string
	// Search lets the model look things up on the web (Gemini's Google
	// Search grounding); a model without it ignores it.
	Search bool
	// URLContext lets the model fetch the pages whose addresses are in the
	// request (Gemini's URL context); a model without it ignores it.
	URLContext bool
}

// Usage counts the tokens of one request.
type Usage struct {
	PromptTokens int
	OutputTokens int
}

// Reply is the model's answer to one request: text, tool calls or both.
type Reply struct {
	Message Message
	Usage   Usage
	// Model is the model that answered, as the provider names it.
	Model string
	// FinishReason is the provider's reason the answer ended ("stop",
	// "length", "STOP", "MAX_TOKENS", ...).
	FinishReason string
	// URLFailed tells that a page the model was to fetch (URLContext) was
	// not retrieved.
	URLFailed bool
}

// Chatter is a model that answers a conversation and may call tools.
type Chatter interface {
	// Name is the provider (ocr.ReaderOllama, ocr.ReaderGemini).
	Name() string
	// Model is the configured model.
	Model() string
	// Chat sends the conversation (a RoleSystem message first, when any)
	// and returns the next message of the model.
	Chat(ctx context.Context, messages []Message, tools []Tool, opts Options) (*Reply, error)
}

// RetryAfter tells how long the provider asked to wait before trying again
// (a 429 with Gemini's RetryInfo), when it said.
func RetryAfter(err error) (time.Duration, bool) {
	var r interface{ RetryAfter() time.Duration }
	if errors.As(err, &r) && r.RetryAfter() > 0 {
		return r.RetryAfter(), true
	}
	return 0, false
}

// Transcriber turns a voice message into text (Gemini).
type Transcriber interface {
	// Transcribe returns the words of the audio (mime: "audio/ogg", ...) in
	// their own language, "" when nobody speaks; languages names the
	// languages the speaker most likely speaks ("Ukrainian or Russian"),
	// "" for no hint.
	Transcribe(ctx context.Context, audio []byte, mime, languages string) (string, Usage, error)
}
