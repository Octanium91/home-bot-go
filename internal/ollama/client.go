// Package ollama is a small client for the REST API of a local Ollama
// instance, the primary photo reader of the bot (ocr.Reader): it reads
// photos of utility receipts and utility meters with a vision model
// (qwen2.5vl, gemma3, llama3.2-vision, minicpm-v, ...).
//
// A Client created with an empty base URL reports Enabled() == false and
// every request returns domain.ErrFeatureDisabled.
//
// Read sends one image to POST {baseURL}/api/generate together with a JSON
// schema in the "format" field (Ollama structured outputs) and the prompt of
// package ocr. The model reply is parsed tolerantly (ocr.Parse) because
// smaller models occasionally wrap the JSON in Markdown fences, return
// numbers as strings with comma decimals or write dates as DD.MM.YYYY.
//
// Errors:
//
//   - domain.ErrFeatureDisabled: the client has no base URL.
//   - ErrModelNotFound / *ModelNotFoundError: Ollama does not have the
//     configured model (the user has to run "ollama pull <model>").
//   - *APIError: any other non-200 answer, carrying Ollama's error message.
//   - ErrUnavailable: the server could not be reached (connection refused,
//     DNS failure, ...).
//   - context.DeadlineExceeded / context.Canceled (wrapped): the request
//     exceeded the configured timeout or the caller's context ended.
//   - ErrInvalidResponse: the model answered with something that is not a
//     JSON object.
//
// The sentinels are those of package ocr, shared with the other readers.
package ollama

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
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

const (
	// DefaultModel is used when New receives an empty model name.
	DefaultModel = "qwen2.5vl"
	// DefaultURL is the Ollama of a home that set none: the Docker host
	// (docker-compose.yml maps host.docker.internal on Linux too).
	DefaultURL = "http://host.docker.internal:11434"
	// DefaultTimeout is used when New receives a non-positive timeout.
	// Vision models on CPU-only hosts can easily take a minute per image.
	DefaultTimeout = 120 * time.Second

	// maxResponseBytes bounds the size of an Ollama reply we are willing to
	// read into memory. Real replies are a few kilobytes.
	maxResponseBytes = 8 << 20
)

// Sentinel errors (those of package ocr). Test them with errors.Is.
var (
	// ErrModelNotFound is returned (wrapped in *ModelNotFoundError) when
	// Ollama reports that the configured model is not pulled.
	ErrModelNotFound = ocr.ErrModelNotFound
	// ErrUnavailable is returned when the Ollama server cannot be reached.
	ErrUnavailable = ocr.ErrUnavailable
	// ErrInvalidResponse is returned when the model reply contains no JSON
	// object that can be decoded into an Extraction.
	ErrInvalidResponse = ocr.ErrInvalidResponse
)

// ModelNotFoundError reports that Ollama has no model with the configured
// name. It unwraps to ErrModelNotFound so both errors.Is and errors.As work.
type ModelNotFoundError struct {
	// Model is the configured model name.
	Model string
	// Message is the error text returned by Ollama.
	Message string
}

// Error implements error.
func (e *ModelNotFoundError) Error() string {
	if e.Message == "" {
		return fmt.Sprintf("ollama: model %q not found (run: ollama pull %s)", e.Model, e.Model)
	}
	return fmt.Sprintf("ollama: model %q not found: %s (run: ollama pull %s)", e.Model, e.Message, e.Model)
}

// Unwrap makes errors.Is(err, ErrModelNotFound) true.
func (e *ModelNotFoundError) Unwrap() error { return ErrModelNotFound }

// APIError is a non-200 answer from the Ollama server.
type APIError struct {
	// StatusCode is the HTTP status.
	StatusCode int
	// Message is Ollama's "error" field or the raw body when it is not JSON.
	Message string
}

// Error implements error.
func (e *APIError) Error() string {
	return fmt.Sprintf("ollama: HTTP %d: %s", e.StatusCode, e.Message)
}

// Unwrap makes a 5xx answer (the runner crashed, too many requests queued)
// an ocr.ErrUnavailable, like an unreachable server.
func (e *APIError) Unwrap() error {
	if e.StatusCode >= 500 {
		return ocr.ErrUnavailable
	}
	return nil
}

// Client talks to one Ollama instance with one vision model. It is safe for
// concurrent use.
type Client struct {
	baseURL string
	model   string
	timeout time.Duration
	http    *http.Client
}

// New creates a Client for the Ollama instance at baseURL
// (DefaultURL, or "http://192.168.1.20:11434"). An empty baseURL disables the integration (see
// Enabled). An empty model falls back to DefaultModel and a non-positive
// timeout to DefaultTimeout. The timeout bounds every single request
// (including reading the reply); the caller's context may end sooner.
func New(baseURL, model string, timeout time.Duration) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	model = strings.TrimSpace(model)
	if model == "" {
		model = DefaultModel
	}
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Client{
		baseURL: baseURL,
		model:   model,
		timeout: timeout,
		// No http.Client.Timeout: the per-request deadline is applied through
		// the context so that timeouts surface as context.DeadlineExceeded.
		http: &http.Client{},
	}
}

// Client is a photo reader.
var _ ocr.Reader = (*Client)(nil)

// Enabled reports whether a base URL is configured. When false, Read,
// Check, Ping and Models return domain.ErrFeatureDisabled.
func (c *Client) Enabled() bool { return c != nil && c.baseURL != "" }

// Name implements ocr.Reader.
func (c *Client) Name() string { return ocr.ReaderOllama }

// Model returns the configured model name.
func (c *Client) Model() string { return c.model }

// BaseURL returns the configured base URL without a trailing slash ("" when
// disabled).
func (c *Client) BaseURL() string { return c.baseURL }

// Timeout returns the per-request timeout.
func (c *Client) Timeout() time.Duration { return c.timeout }

// Ping checks that the server answers GET /api/tags. It does not verify that
// the configured model is pulled; use HasModel for that.
func (c *Client) Ping(ctx context.Context) error {
	if !c.Enabled() {
		return domain.ErrFeatureDisabled
	}
	status, body, err := c.do(ctx, "ping", http.MethodGet, "/api/tags", nil)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		return &APIError{StatusCode: status, Message: errorMessage(status, body)}
	}
	return nil
}

// tagsResponse is the body of GET /api/tags.
type tagsResponse struct {
	Models []struct {
		Name  string `json:"name"`
		Model string `json:"model"`
	} `json:"models"`
}

// Models returns the names of the models available on the server
// ("qwen2.5vl:latest", "llama3.2-vision:11b", ...).
func (c *Client) Models(ctx context.Context) ([]string, error) {
	if !c.Enabled() {
		return nil, domain.ErrFeatureDisabled
	}
	status, body, err := c.do(ctx, "list models", http.MethodGet, "/api/tags", nil)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, &APIError{StatusCode: status, Message: errorMessage(status, body)}
	}
	var tags tagsResponse
	if err := json.Unmarshal(body, &tags); err != nil {
		return nil, fmt.Errorf("ollama: decode /api/tags: %w", err)
	}
	names := make([]string, 0, len(tags.Models))
	for _, m := range tags.Models {
		name := m.Name
		if name == "" {
			name = m.Model
		}
		if name != "" {
			names = append(names, name)
		}
	}
	return names, nil
}

// Check implements ocr.Reader: the server answers and has the model
// (*ModelNotFoundError otherwise).
func (c *Client) Check(ctx context.Context) error {
	ok, err := c.HasModel(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return &ModelNotFoundError{Model: c.model}
	}
	return nil
}

// HasModel reports whether the configured model is pulled on the server.
// A configured name without a tag ("qwen2.5vl") matches the ":latest" tag.
func (c *Client) HasModel(ctx context.Context) (bool, error) {
	names, err := c.Models(ctx)
	if err != nil {
		return false, err
	}
	for _, n := range names {
		if modelMatches(c.model, n) {
			return true, nil
		}
	}
	return false, nil
}

// modelMatches compares two Ollama model names, treating a missing tag as
// ":latest" ("qwen2.5vl" == "qwen2.5vl:latest").
func modelMatches(want, have string) bool {
	return withDefaultTag(want) == withDefaultTag(have)
}

// withDefaultTag appends ":latest" to a model name without a tag. Only the
// last path segment is inspected so registry paths ("hf.co/org/model") work.
func withDefaultTag(name string) string {
	name = strings.TrimSpace(name)
	last := name
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		last = name[i+1:]
	}
	if !strings.Contains(last, ":") {
		name += ":latest"
	}
	return name
}

// generateRequest is the body of POST /api/generate.
type generateRequest struct {
	Model  string   `json:"model"`
	Prompt string   `json:"prompt"`
	Images []string `json:"images"`
	// Stream must be false so that the whole reply arrives as one JSON
	// document (no omitempty: "stream":false has to be sent explicitly).
	Stream bool `json:"stream"`
	// Format is the JSON schema the model output must follow.
	Format any `json:"format,omitempty"`
	// Think must be false, and sent (no omitempty): Ollama lets a thinking
	// model (gemma4, qwen3, ...) think first when the field is left out, and
	// with a format the thoughts end up inside the JSON answer, a loop of
	// junk until the token cap.
	Think   bool            `json:"think"`
	Options generateOptions `json:"options"`
}

// generateOptions are the model sampling options.
type generateOptions struct {
	// Temperature 0 makes the extraction deterministic (no omitempty).
	Temperature float64 `json:"temperature"`
	// NumPredict caps the tokens of the answer, so a model looping in its
	// transcription stops instead of running until the timeout.
	NumPredict int `json:"num_predict,omitempty"`
}

// maxAnswerTokens bounds an answer: the transcription, up to maxItems
// services and the figures fit well within it.
const maxAnswerTokens = 2048

// generateResponse is the body of a non-streaming POST /api/generate.
type generateResponse struct {
	Model         string `json:"model"`
	Response      string `json:"response"`
	Done          bool   `json:"done"`
	DoneReason    string `json:"done_reason"`
	TotalDuration int64  `json:"total_duration"`
	// PromptEvalCount and EvalCount are the tokens read and written.
	PromptEvalCount int `json:"prompt_eval_count"`
	EvalCount       int `json:"eval_count"`
	// Error is set by some Ollama versions even with a 200 status.
	Error string `json:"error"`
}

// Read implements ocr.Reader: it sends the images (JPEG/PNG bytes as
// downloaded from Telegram: one photo, or the photos of an album) to the
// vision model and returns the structured result. The returned Extraction is never nil when err is nil, but every
// field may be empty when the model could not read the photo
// (Kind == ocr.KindUnknown).
func (c *Client) Read(ctx context.Context, r ocr.Request) (*ocr.Extraction, error) {
	if !c.Enabled() {
		return nil, domain.ErrFeatureDisabled
	}
	if !r.HasImages() {
		return nil, fmt.Errorf("%w: empty image", domain.ErrValidation)
	}
	images := make([]string, len(r.Images))
	for i, img := range r.Images {
		images[i] = base64.StdEncoding.EncodeToString(img)
	}

	req := generateRequest{
		Model:   c.model,
		Prompt:  ocr.Prompt(r),
		Images:  images,
		Stream:  false,
		Format:  ocr.Schema,
		Think:   false,
		Options: generateOptions{Temperature: 0, NumPredict: maxAnswerTokens},
	}

	start := time.Now()
	status, body, err := c.do(ctx, "generate", http.MethodPost, "/api/generate", req)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, c.apiError(status, errorMessage(status, body))
	}

	var gr generateResponse
	if err := json.Unmarshal(body, &gr); err != nil {
		return nil, fmt.Errorf("ollama: decode generate response: %w: %w", ErrInvalidResponse, err)
	}
	if gr.Error != "" {
		return nil, c.apiError(status, gr.Error)
	}

	ext, err := ocr.Parse(gr.Response)
	if err != nil {
		return nil, err
	}
	ext.Model = gr.Model
	if ext.Model == "" {
		ext.Model = c.model
	}
	ext.PromptTokens, ext.OutputTokens = gr.PromptEvalCount, gr.EvalCount
	ext.Elapsed = time.Since(start)

	slog.Debug("ollama: extraction finished",
		"model", ext.Model,
		"elapsed", ext.Elapsed,
		"kind", ext.Kind,
		"confidence", ext.Confidence,
		"done_reason", gr.DoneReason,
	)
	return ext, nil
}

// apiError maps a failed generate call to a typed error. A 404 status or a
// message containing "not found" means the model is not pulled: Ollama
// answers {"error":"model 'x' not found, try pulling it first"}.
func (c *Client) apiError(status int, msg string) error {
	if status == http.StatusNotFound || strings.Contains(strings.ToLower(msg), "not found") {
		return &ModelNotFoundError{Model: c.model, Message: msg}
	}
	return &APIError{StatusCode: status, Message: msg}
}

// errorMessage extracts Ollama's {"error": "..."} text from a failed reply,
// falling back to the (trimmed) raw body or the HTTP status text.
func errorMessage(status int, body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err == nil && e.Error != "" {
		return e.Error
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		return http.StatusText(status)
	}
	return snippet(msg, 300)
}

// do performs one HTTP call under the client timeout and returns the status
// and body. Transport failures are classified into wrapped
// context.DeadlineExceeded / context.Canceled or ErrUnavailable.
func (c *Client) do(ctx context.Context, op, method, path string, payload any) (int, []byte, error) {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return 0, nil, fmt.Errorf("ollama: %s: encode request: %w", op, err)
		}
		body = bytes.NewReader(b)
	}

	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return 0, nil, fmt.Errorf("ollama: %s: build request: %w", op, err)
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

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
		return resp.StatusCode, nil, fmt.Errorf("ollama: %s: response larger than %d bytes", op, maxResponseBytes)
	}
	return resp.StatusCode, data, nil
}

// transportError wraps a failed HTTP round trip. When the context ended the
// context error is what the caller gets (errors.Is works for both
// context.DeadlineExceeded and context.Canceled); anything else means the
// server is unreachable.
func (c *Client) transportError(ctx context.Context, op string, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		if errors.Is(cerr, context.DeadlineExceeded) {
			return fmt.Errorf("ollama: %s timed out after %s: %w", op, c.timeout, cerr)
		}
		return fmt.Errorf("ollama: %s: %w", op, cerr)
	}
	return fmt.Errorf("ollama: %s: %w: %w", op, ErrUnavailable, err)
}

// snippet shortens s to at most n runes for error messages and logs.
func snippet(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
