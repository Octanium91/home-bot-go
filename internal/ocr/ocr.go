// Package ocr reads photos of utility meters and receipts with vision
// models. It holds what every reader shares: the prompt and the JSON schema
// of the answer (prompt.go), the tolerant parsing of the model reply
// (parse.go), the Extraction it is turned into (extraction.go), the errors
// readers report and ReadChain, which asks the readers of a user in turn.
//
// The readers themselves live in their own packages: internal/ollama (a
// local Ollama server, the primary reader) and internal/gemini (the Gemini
// API, the fallback).
package ocr

import (
	"context"
	"errors"
	"strings"

	"github.com/Octanium91/home-bot-go/internal/domain"
)

// Reader names.
const (
	ReaderOllama = "ollama"
	ReaderGemini = "gemini"
)

// Errors every reader maps its failures to (wrapped, test with errors.Is),
// so the bot can tell the user what went wrong whatever the reader.
var (
	// ErrUnavailable: the server could not be reached or is overloaded.
	ErrUnavailable = errors.New("ocr: reader unavailable")
	// ErrModelNotFound: the configured model does not exist on the server.
	ErrModelNotFound = errors.New("ocr: model not found")
	// ErrAuth: the API key is missing, invalid or lacks access.
	ErrAuth = errors.New("ocr: access denied")
	// ErrQuota: the request limit of the API key is exhausted.
	ErrQuota = errors.New("ocr: quota exceeded")
	// ErrInvalidResponse: the model answered with something that is not a
	// JSON object (or nothing at all).
	ErrInvalidResponse = errors.New("ocr: invalid model response")
	// ErrNothingRead: the model answered but found nothing to save on the
	// photo (ReadChain records it for a reader whose answer is not usable).
	ErrNothingRead = errors.New("ocr: nothing read from the photo")
)

// Request is what to read: one photo, or the photos of an album (sent
// together as one message) to be read as one document.
type Request struct {
	// Images are the photos (JPEG / PNG bytes as downloaded from Telegram),
	// in the order they were sent.
	Images [][]byte
	// Meter tells the reader that the photo shows a utility meter.
	Meter bool
	// Meters are the meters of the home; a meter photo shows one of them.
	// Empty means any meter type.
	Meters []domain.MeterType
	// Receipt tells the reader that the photo shows the receipt of a
	// payment for home utilities (the sender said so): it is never a meter,
	// and whatever the reader calls it, it is read as a receipt.
	Receipt bool
}

// HasImages reports whether the request carries at least one image and no
// empty one.
func (r Request) HasImages() bool {
	if len(r.Images) == 0 {
		return false
	}
	for _, img := range r.Images {
		if len(img) == 0 {
			return false
		}
	}
	return true
}

// Reader reads photos with one vision model.
type Reader interface {
	// Name is ReaderOllama or ReaderGemini.
	Name() string
	// Model is the model the reader uses.
	Model() string
	// Read returns what the model saw on the photo. The Extraction is never
	// nil when err is nil, but it may hold nothing (KindUnknown).
	Read(ctx context.Context, req Request) (*Extraction, error)
	// Check verifies that the reader can work: the server answers and has
	// the model, or the API key is accepted.
	Check(ctx context.Context) error
}

// Failure is a reader that could not read the photo.
type Failure struct {
	Reader string
	Err    error
}

// Result is the outcome of ReadChain.
type Result struct {
	// Extraction is the first usable answer; nil when no reader produced
	// one.
	Extraction *Extraction
	// Reader and Model produced Extraction.
	Reader string
	Model  string
	// Last is the answer of the last reader that answered at all, usable or
	// not (its transcription helps when nothing was read); nil when every
	// reader failed.
	Last *Extraction
	// Failures lists the readers tried before (or instead of) the one that
	// succeeded, in order.
	Failures []Failure
	// Calls is every request sent to a reader, in order, with what it cost
	// (for the usage ledger).
	Calls []Call
	// Tried lists the names of every reader asked, in order.
	Tried []string
}

// ReadChain asks the readers in turn until one returns a usable answer
// (Extraction.Usable with req.Meter): a reader that fails or reads nothing
// hands the photo to the next one. Every reader applies its own timeout;
// ctx bounds the whole chain.
func ReadChain(ctx context.Context, readers []Reader, req Request) Result {
	return ReadChainNotify(ctx, readers, req, nil)
}

// Call is one request to a reader: who, which model, what it cost and
// whether it failed (a request with no answer costs nothing known).
type Call struct {
	Reader, Model              string
	PromptTokens, OutputTokens int
	Failed                     bool
}

// ReadChainNotify is ReadChain calling next (when not nil) with the name of
// every reader that takes over from one that failed or read nothing.
func ReadChainNotify(ctx context.Context, readers []Reader, req Request, next func(reader string)) Result {
	var res Result
	for i, r := range readers {
		if ctx.Err() != nil {
			res.Failures = append(res.Failures, Failure{Reader: r.Name(), Err: ctx.Err()})
			break
		}
		if i > 0 && next != nil {
			next(r.Name())
		}
		res.Tried = append(res.Tried, r.Name())
		ext, err := r.Read(ctx, req)
		if err != nil {
			res.Calls = append(res.Calls, Call{Reader: r.Name(), Model: r.Model(), Failed: true})
			res.Failures = append(res.Failures, Failure{Reader: r.Name(), Err: err})
			continue
		}
		call := Call{Reader: r.Name(), Model: ext.Model, PromptTokens: ext.PromptTokens, OutputTokens: ext.OutputTokens}
		if call.Model == "" {
			call.Model = r.Model()
		}
		res.Calls = append(res.Calls, call)
		res.Last = ext
		if req.Receipt {
			// What the photo is was said by its sender, not by the reader.
			if _, ok := ext.TotalMinor(); ok {
				ext.Kind = KindReceipt
			}
		}
		if !ext.Usable(req.Meter) || (req.Receipt && !ext.IsReceipt()) {
			res.Failures = append(res.Failures, Failure{Reader: r.Name(), Err: ErrNothingRead})
			continue
		}
		res.Extraction, res.Reader = ext, r.Name()
		res.Model = ext.Model
		if res.Model == "" {
			res.Model = r.Model()
		}
		return res
	}
	return res
}

// Reason classifies a reader failure for the user: "unavailable", "model",
// "auth", "quota", "timeout", "nothing", "invalid" or "failed".
func Reason(err error) string {
	switch {
	case errors.Is(err, ErrNothingRead):
		return "nothing"
	case errors.Is(err, ErrModelNotFound):
		return "model"
	case errors.Is(err, ErrAuth):
		return "auth"
	case errors.Is(err, ErrQuota):
		return "quota"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, ErrUnavailable):
		return "unavailable"
	case errors.Is(err, ErrInvalidResponse):
		return "invalid"
	default:
		return "failed"
	}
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
