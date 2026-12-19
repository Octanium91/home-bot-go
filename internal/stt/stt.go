// Package stt turns speech into text with the home's own servers: a speech
// server with the OpenAI-style transcription API (Local: whisper.cpp server,
// speaches) and an audio model of Ollama (Ollama). Both implement
// llm.Transcriber, like Google's model (gemini.Client), so the chat picks
// one by the home's settings (domain.VoiceSettings).
//
// The package also holds what the bot does itself around a transcription:
// the vocabulary hint (Prompt), the filter of what Whisper models make up
// on silence (Clean), the synthetic clip of the settings' check (TestClip)
// and the decoder of Telegram's OGG/Opus into WAV for Ollama (Decoder).
//
// Errors wrap the sentinels of package ocr, shared by the clients of the
// models (ocr.ErrUnavailable, ocr.ErrModelNotFound, ocr.ErrAuth,
// ocr.ErrInvalidResponse, context.DeadlineExceeded), and those of this
// package: ErrNoAudio, ErrNoEndpoint, ErrNoDecoder.
package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

const (
	// DefaultTimeout bounds one transcription by a server of the home: a
	// large Whisper model on a CPU takes tens of seconds for a long message.
	DefaultTimeout = 2 * time.Minute
	// TranscriptionsPath is the OpenAI-style path of both servers.
	TranscriptionsPath = "/v1/audio/transcriptions"
	// maxResponseBytes bounds a reply read into memory (a few kilobytes).
	maxResponseBytes = 1 << 20
)

// The failures of this package. Test them with errors.Is.
var (
	// ErrNoAudio: the model does not take sound (Ollama answers so for a
	// model without the "audio" capability).
	ErrNoAudio = errors.New("stt: the model does not take audio")
	// ErrNoEndpoint: the server has no transcription API at the address (an
	// Ollama from before it, a wrong address of the local server).
	ErrNoEndpoint = errors.New("stt: the server has no transcription API")
	// ErrNoDecoder: the audio must be decoded into WAV and this build has
	// no decoder (opusdec or ffmpeg).
	ErrNoDecoder = errors.New("stt: this build has no audio decoder")
)

// Reason classifies a failure for the person: "no_audio", "no_endpoint",
// "no_decoder", or a reason of ocr.Reason ("unavailable", "model", "auth",
// "quota", "timeout", "invalid", "failed").
func Reason(err error) string {
	switch {
	case errors.Is(err, ErrNoAudio):
		return "no_audio"
	case errors.Is(err, ErrNoEndpoint):
		return "no_endpoint"
	case errors.Is(err, ErrNoDecoder):
		return "no_decoder"
	}
	return ocr.Reason(err)
}

// APIError is an answer of a speech server that is not a transcription.
type APIError struct {
	// Server names the server ("local", "ollama").
	Server     string
	StatusCode int
	// Message is the server's error text, shortened.
	Message string
	// kind is the sentinel the answer means, nil for none.
	kind error
}

// Error implements error.
func (e *APIError) Error() string {
	return fmt.Sprintf("stt: %s: HTTP %d: %s", e.Server, e.StatusCode, e.Message)
}

// Unwrap makes errors.Is find what the answer means.
func (e *APIError) Unwrap() error { return e.kind }

// field is one text field of the multipart form.
type field struct{ name, value string }

// request is one transcription request to an OpenAI-style server.
type request struct {
	server   string
	url      string
	fields   []field
	fileName string
	fileMime string
	audio    []byte
}

// post sends the request and returns the status and the body; a server
// that is not reached is ocr.ErrUnavailable, a deadline stays
// context.DeadlineExceeded.
func post(ctx context.Context, hc *http.Client, r request) (int, []byte, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, r.fileName))
	h.Set("Content-Type", r.fileMime)
	part, err := w.CreatePart(h)
	if err == nil {
		_, err = part.Write(r.audio)
	}
	for _, f := range r.fields {
		if err == nil && f.value != "" {
			err = w.WriteField(f.name, f.value)
		}
	}
	if err == nil {
		err = w.Close()
	}
	if err != nil {
		return 0, nil, fmt.Errorf("stt: %s: build the request: %w", r.server, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.url, &body)
	if err != nil {
		return 0, nil, fmt.Errorf("stt: %s: build the request: %w", r.server, err)
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Accept", "application/json")
	return do(ctx, hc, r.server, req)
}

// do runs req and reads the reply.
func do(ctx context.Context, hc *http.Client, server string, req *http.Request) (int, []byte, error) {
	resp, err := hc.Do(req)
	if err != nil {
		return 0, nil, transportError(ctx, server, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return 0, nil, transportError(ctx, server, err)
	}
	return resp.StatusCode, data, nil
}

// transportError tells a deadline from a server that is not reached.
func transportError(ctx context.Context, server string, err error) error {
	if ctx.Err() != nil {
		return fmt.Errorf("stt: %s: %w", server, ctx.Err())
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("stt: %s: %w", server, context.DeadlineExceeded)
	}
	return fmt.Errorf("stt: %s: %w: %v", server, ocr.ErrUnavailable, err)
}

// transcription is the reply of an OpenAI-style server: {"text": "..."},
// with the tokens when the server counts them.
type transcription struct {
	Text  *string         `json:"text"`
	Error json.RawMessage `json:"error"`
	Usage struct {
		InputTokens      int `json:"input_tokens"`
		OutputTokens     int `json:"output_tokens"`
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// parse reads the words and the tokens of a 200 answer: the JSON of
// response_format=json, or plain text from a server that ignores it.
func parse(server string, data []byte) (string, llm.Usage, error) {
	body := strings.TrimSpace(string(data))
	if !strings.HasPrefix(body, "{") {
		return body, llm.Usage{}, nil
	}
	var t transcription
	if err := json.Unmarshal([]byte(body), &t); err != nil {
		return "", llm.Usage{}, fmt.Errorf("stt: %s: decode the transcription: %w: %v", server, ocr.ErrInvalidResponse, err)
	}
	if t.Text == nil {
		// whisper.cpp answers a failure with 200 and {"error": "..."} too.
		msg := errorMessage(data)
		if msg == "" {
			msg = "no text in the answer"
		}
		return "", llm.Usage{}, fmt.Errorf("stt: %s: %s: %w", server, msg, ocr.ErrInvalidResponse)
	}
	usage := llm.Usage{PromptTokens: t.Usage.InputTokens + t.Usage.PromptTokens, OutputTokens: t.Usage.OutputTokens + t.Usage.CompletionTokens}
	return strings.TrimSpace(*t.Text), usage, nil
}

// errorMessage is the error text of an answer: {"error": "..."} of
// whisper.cpp and Ollama, {"error": {"message": "..."}} of the OpenAI
// style, else the body itself; shortened.
func errorMessage(data []byte) string {
	var e struct {
		Error json.RawMessage `json:"error"`
	}
	msg := strings.TrimSpace(string(data))
	if json.Unmarshal(data, &e) == nil && len(e.Error) > 0 {
		var s string
		var o struct {
			Message string `json:"message"`
		}
		switch {
		case json.Unmarshal(e.Error, &s) == nil:
			msg = s
		case json.Unmarshal(e.Error, &o) == nil && o.Message != "":
			msg = o.Message
		}
	}
	if r := []rune(msg); len(r) > 200 {
		msg = string(r[:200]) + "…"
	}
	return msg
}

// statusError is the failure a non-200 answer means for any server: the
// key refused, the server overloaded or broken.
func statusError(server string, status int, data []byte) *APIError {
	e := &APIError{Server: server, StatusCode: status, Message: errorMessage(data)}
	switch {
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		e.kind = ocr.ErrAuth
	case status == http.StatusTooManyRequests || status >= 500:
		e.kind = ocr.ErrUnavailable
	}
	return e
}

// isWAV reports whether audio is a RIFF/WAVE file.
func isWAV(audio []byte) bool {
	return len(audio) >= 12 && string(audio[:4]) == "RIFF" && string(audio[8:12]) == "WAVE"
}

// fileOf names the uploaded file by what it holds: servers pick the
// decoder by the extension.
func fileOf(audio []byte, mime string) (name, contentType string) {
	switch {
	case isWAV(audio):
		return "voice.wav", "audio/wav"
	case len(audio) >= 4 && string(audio[:4]) == "OggS", strings.Contains(mime, "ogg"), strings.Contains(mime, "opus"):
		return "voice.ogg", "audio/ogg"
	case strings.Contains(mime, "mpeg"), strings.Contains(mime, "mp3"):
		return "voice.mp3", "audio/mpeg"
	case strings.Contains(mime, "mp4"), strings.Contains(mime, "m4a"), strings.Contains(mime, "aac"):
		return "voice.m4a", "audio/mp4"
	}
	return "voice.ogg", "audio/ogg"
}
