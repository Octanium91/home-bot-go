// Package gemini reads photos of utility meters and receipts with the Gemini
// API (models.generateContent): the fallback photo reader of the bot
// (ocr.Reader) for when the local Ollama is off, unreachable or could not
// read the photo.
//
// Read sends the photo inline (base64) with the prompt of package ocr and
// asks for a JSON answer (responseMimeType application/json), which
// ocr.Parse decodes tolerantly. No JSON schema is sent: the prompt spells
// out every field, and the schema dialect accepted by the API has changed
// between model generations.
//
// The API key travels in the x-goog-api-key header, never in the URL, so
// transport errors (which quote the URL) cannot leak it.
//
// Errors wrap the sentinels of package ocr: ErrAuth (key missing, invalid
// or without access), ErrModelNotFound, ErrQuota (429), ErrUnavailable
// (network failures and 5xx answers), ErrInvalidResponse (no JSON object in
// the answer, a blocked prompt); context.DeadlineExceeded when the request
// exceeded the timeout.
package gemini

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

const (
	// DefaultModel is used when New receives an empty model name: the
	// stable (GA) Flash model.
	DefaultModel = "gemini-3.5-flash"
	// DefaultTimeout is used when New receives a non-positive timeout.
	DefaultTimeout = 90 * time.Second
	// DefaultBaseURL is the Gemini API endpoint.
	DefaultBaseURL = "https://generativelanguage.googleapis.com"

	// maxResponseBytes bounds the size of an answer read into memory.
	maxResponseBytes = 4 << 20
)

// APIError is a non-200 answer of the API. It unwraps to the ocr sentinel
// that matches the status (ocr.ErrAuth, ocr.ErrModelNotFound, ocr.ErrQuota,
// ocr.ErrUnavailable), or to nothing for other failures.
type APIError struct {
	// StatusCode is the HTTP status.
	StatusCode int
	// Status is the API status name ("INVALID_ARGUMENT"), when given.
	Status string
	// Message is the API's error message or the raw body.
	Message string
	// Delay is how long the API asked to wait before trying again
	// (google.rpc.RetryInfo), 0 when it did not say.
	Delay time.Duration
	kind  error
}

// RetryAfter is the wait the API asked for (llm.RetryAfter).
func (e *APIError) RetryAfter() time.Duration { return e.Delay }

// Error implements error.
func (e *APIError) Error() string {
	if e.Status != "" {
		return fmt.Sprintf("gemini: HTTP %d %s: %s", e.StatusCode, e.Status, e.Message)
	}
	return fmt.Sprintf("gemini: HTTP %d: %s", e.StatusCode, e.Message)
}

// Unwrap makes errors.Is work with the ocr sentinels.
func (e *APIError) Unwrap() error { return e.kind }

// Client reads photos with one Gemini model and one API key. It is safe for
// concurrent use.
type Client struct {
	key     string
	model   string
	baseURL string
	timeout time.Duration
	http    *http.Client
}

// Client is a photo reader.
var _ ocr.Reader = (*Client)(nil)

// New creates a client for the API key. An empty model falls back to
// DefaultModel ("models/" prefixes are accepted) and a non-positive timeout
// to DefaultTimeout; the timeout bounds every single request.
func New(key, model string, timeout time.Duration) *Client {
	model = strings.TrimPrefix(strings.TrimSpace(model), "models/")
	if model == "" {
		model = DefaultModel
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		key:     strings.TrimSpace(key),
		model:   model,
		baseURL: DefaultBaseURL,
		timeout: timeout,
		// The deadline is applied through the context so that it surfaces
		// as context.DeadlineExceeded. Redirects are refused: Go would
		// forward the x-goog-api-key header to wherever they point.
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
}

// WithBaseURL returns a copy of the client that talks to baseURL (tests).
func (c *Client) WithBaseURL(baseURL string) *Client {
	cp := *c
	cp.baseURL = strings.TrimRight(baseURL, "/")
	return &cp
}

// Name implements ocr.Reader.
func (c *Client) Name() string { return ocr.ReaderGemini }

// Model implements ocr.Reader.
func (c *Client) Model() string { return c.model }

// part is one part of a content: text or inline data.
type part struct {
	Text       string      `json:"text,omitempty"`
	InlineData *inlineData `json:"inlineData,omitempty"`
}

type inlineData struct {
	MimeType string `json:"mimeType"`
	Data     string `json:"data"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

type generationConfig struct {
	ResponseMimeType string `json:"responseMimeType"`
}

// generateRequest is the body of POST models/{model}:generateContent.
type generateRequest struct {
	Contents         []content        `json:"contents"`
	GenerationConfig generationConfig `json:"generationConfig"`
}

// generateResponse is the part of the answer the client reads.
type generateResponse struct {
	Candidates []struct {
		Content struct {
			Parts []struct {
				Text string `json:"text"`
				// Thought marks a thought summary (only sent when asked for).
				Thought bool `json:"thought"`
			} `json:"parts"`
		} `json:"content"`
		FinishReason string `json:"finishReason"`
	} `json:"candidates"`
	PromptFeedback *struct {
		BlockReason string `json:"blockReason"`
	} `json:"promptFeedback"`
	ModelVersion  string `json:"modelVersion"`
	UsageMetadata struct {
		PromptTokenCount     int `json:"promptTokenCount"`
		CandidatesTokenCount int `json:"candidatesTokenCount"`
		ThoughtsTokenCount   int `json:"thoughtsTokenCount"`
	} `json:"usageMetadata"`
}

// Read implements ocr.Reader.
func (c *Client) Read(ctx context.Context, r ocr.Request) (*ocr.Extraction, error) {
	if c.key == "" {
		return nil, fmt.Errorf("gemini: no API key: %w", ocr.ErrAuth)
	}
	if !r.HasImages() {
		return nil, fmt.Errorf("%w: empty image", domain.ErrValidation)
	}
	// The photos first, in order, then the instructions.
	parts := make([]part, 0, len(r.Images)+1)
	for _, img := range r.Images {
		parts = append(parts, part{InlineData: &inlineData{MimeType: imageType(img), Data: base64.StdEncoding.EncodeToString(img)}})
	}
	parts = append(parts, part{Text: ocr.Prompt(r)})
	body := generateRequest{
		Contents:         []content{{Role: "user", Parts: parts}},
		GenerationConfig: generationConfig{ResponseMimeType: "application/json"},
	}
	start := time.Now()
	status, data, err := c.do(ctx, "generate", http.MethodPost, c.modelPath()+":generateContent", body)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, apiError(status, data)
	}
	var gr generateResponse
	if err := json.Unmarshal(data, &gr); err != nil {
		return nil, fmt.Errorf("gemini: decode response: %w: %w", ocr.ErrInvalidResponse, err)
	}
	if gr.PromptFeedback != nil && gr.PromptFeedback.BlockReason != "" {
		return nil, fmt.Errorf("gemini: prompt blocked (%s): %w", gr.PromptFeedback.BlockReason, ocr.ErrInvalidResponse)
	}
	if len(gr.Candidates) == 0 {
		return nil, fmt.Errorf("gemini: no candidates: %w", ocr.ErrInvalidResponse)
	}
	var text strings.Builder
	for _, p := range gr.Candidates[0].Content.Parts {
		if !p.Thought {
			text.WriteString(p.Text)
		}
	}
	ext, err := ocr.Parse(text.String())
	if err != nil {
		if reason := gr.Candidates[0].FinishReason; reason != "" && reason != "STOP" {
			return nil, fmt.Errorf("gemini: finish reason %s: %w", reason, err)
		}
		return nil, err
	}
	ext.Model = gr.ModelVersion
	if ext.Model == "" {
		ext.Model = c.model
	}
	ext.Elapsed = time.Since(start)
	ext.PromptTokens = gr.UsageMetadata.PromptTokenCount
	ext.OutputTokens = gr.UsageMetadata.CandidatesTokenCount + gr.UsageMetadata.ThoughtsTokenCount
	slog.Debug("gemini: extraction finished", "model", ext.Model, "elapsed", ext.Elapsed,
		"kind", ext.Kind, "confidence", ext.Confidence, "finish_reason", gr.Candidates[0].FinishReason)
	return ext, nil
}

// Check implements ocr.Reader: the key is accepted and the model exists
// (GET models/{model}).
func (c *Client) Check(ctx context.Context) error {
	if c.key == "" {
		return fmt.Errorf("gemini: no API key: %w", ocr.ErrAuth)
	}
	status, data, err := c.do(ctx, "get model", http.MethodGet, c.modelPath(), nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return apiError(status, data)
	}
	return nil
}

// modelPath is the API path of the model.
func (c *Client) modelPath() string {
	return "/v1beta/models/" + url.PathEscape(c.model)
}

// do performs one call under the client timeout and returns the status and
// the body.
func (c *Client) do(ctx context.Context, op, method, path string, payload any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, fmt.Errorf("gemini: %s: encode request: %w", op, err)
		}
		body = bytes.NewReader(b)
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return 0, nil, fmt.Errorf("gemini: %s: build request: %w", op, err)
	}
	req.Header.Set("x-goog-api-key", c.key)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, nil, c.transportError(ctx, op, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return resp.StatusCode, nil, c.transportError(ctx, op, err)
	}
	if len(data) > maxResponseBytes {
		return resp.StatusCode, nil, fmt.Errorf("gemini: %s: response larger than %d bytes", op, maxResponseBytes)
	}
	return resp.StatusCode, data, nil
}

// transportError wraps a failed round trip: the context error when the
// deadline passed or the caller gave up, ocr.ErrUnavailable otherwise.
func (c *Client) transportError(ctx context.Context, op string, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		if errors.Is(cerr, context.DeadlineExceeded) {
			return fmt.Errorf("gemini: %s timed out after %s: %w", op, c.timeout, cerr)
		}
		return fmt.Errorf("gemini: %s: %w", op, cerr)
	}
	return fmt.Errorf("gemini: %s: %w: %w", op, ocr.ErrUnavailable, err)
}

// apiError decodes the {"error": {...}} body of a failed call and classifies
// it by status: 401/403 and an invalid key (400) are ErrAuth, 404 is
// ErrModelNotFound, 429 ErrQuota and 5xx ErrUnavailable.
func apiError(status int, body []byte) error {
	e := &APIError{StatusCode: status}
	var b struct {
		Error struct {
			Message string `json:"message"`
			Status  string `json:"status"`
			Details []struct {
				Type       string `json:"@type"`
				RetryDelay string `json:"retryDelay"`
			} `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(body, &b); err == nil && b.Error.Message != "" {
		e.Message, e.Status = b.Error.Message, b.Error.Status
		for _, d := range b.Error.Details {
			if strings.HasSuffix(d.Type, "google.rpc.RetryInfo") {
				if delay, err := time.ParseDuration(d.RetryDelay); err == nil && delay > 0 {
					e.Delay = delay
				}
			}
		}
	} else if msg := strings.TrimSpace(string(body)); msg != "" {
		e.Message = snippet(msg, 300)
	} else {
		e.Message = http.StatusText(status)
	}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.kind = ocr.ErrAuth
	case status == http.StatusBadRequest && strings.Contains(strings.ToLower(e.Message), "api key"):
		e.kind = ocr.ErrAuth
	case status == http.StatusNotFound:
		e.kind = ocr.ErrModelNotFound
	case status == http.StatusTooManyRequests:
		e.kind = ocr.ErrQuota
	case status >= 500:
		e.kind = ocr.ErrUnavailable
	}
	return e
}

// imageType returns the MIME type of the photo (JPEG unless it looks like
// another image format).
func imageType(image []byte) string {
	if t := http.DetectContentType(image); strings.HasPrefix(t, "image/") {
		return t
	}
	return "image/jpeg"
}

// snippet shortens s to at most n runes.
func snippet(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
