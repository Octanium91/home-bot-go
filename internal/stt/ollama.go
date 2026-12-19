package stt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// ProviderOllama names Ollama in logs and the usage ledger (ocr.ReaderOllama).
const ProviderOllama = ocr.ReaderOllama

// CapabilityAudio is what /api/show lists for a model that takes sound.
const CapabilityAudio = "audio"

// ExampleAudioModel is an Ollama model that takes sound, named where a
// model that does not is refused.
const ExampleAudioModel = "gemma4:e4b"

// Ollama is an audio model of an Ollama server, asked through its
// OpenAI-style transcription API. That API takes WAV only, so anything else
// (Telegram's OGG/Opus) is decoded first (Decoder). It is safe for
// concurrent use.
type Ollama struct {
	base    string
	model   string
	prompt  string
	timeout time.Duration
	decoder Decoder
	http    *http.Client
}

// Ollama hears voice messages.
var _ llm.Transcriber = (*Ollama)(nil)

// NewOllama creates the client of model on the Ollama at base
// ("http://192.168.1.20:11434"); decoder turns other audio into WAV (nil:
// only WAV is taken). A non-positive timeout is DefaultTimeout.
func NewOllama(base, model string, decoder Decoder, timeout time.Duration) *Ollama {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Ollama{
		base: strings.TrimRight(strings.TrimSpace(base), "/"), model: strings.TrimSpace(model),
		timeout: timeout, decoder: decoder, http: &http.Client{},
	}
}

// WithPrompt returns the client with a vocabulary hint (Prompt).
func (o *Ollama) WithPrompt(prompt string) *Ollama {
	c := *o
	c.prompt = prompt
	return &c
}

// Name is the provider's name.
func (o *Ollama) Name() string { return ProviderOllama }

// Model is the model's name.
func (o *Ollama) Model() string { return o.model }

// Transcribe implements llm.Transcriber: the audio as WAV (decoded when it
// is something else; ErrNoDecoder when that cannot be done); language is a
// language code ("uk"), "" to let the model detect it. An Ollama without
// the API is ErrNoEndpoint, a model that is not pulled
// ocr.ErrModelNotFound, one that takes no sound ErrNoAudio.
func (o *Ollama) Transcribe(ctx context.Context, audio []byte, _ string, language string) (string, llm.Usage, error) {
	switch {
	case o.base == "":
		return "", llm.Usage{}, fmt.Errorf("stt: ollama: no address: %w", domain.ErrFeatureDisabled)
	case o.model == "":
		return "", llm.Usage{}, fmt.Errorf("stt: ollama: no model: %w", ocr.ErrModelNotFound)
	case len(audio) == 0:
		return "", llm.Usage{}, fmt.Errorf("%w: empty audio", domain.ErrValidation)
	}
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	if !isWAV(audio) {
		if o.decoder == nil {
			return "", llm.Usage{}, ErrNoDecoder
		}
		wav, err := o.decoder.WAV(ctx, audio)
		if err != nil {
			return "", llm.Usage{}, err
		}
		audio = wav
	}
	status, data, err := post(ctx, o.http, request{
		server: ProviderOllama, url: o.base + TranscriptionsPath, fileName: "voice.wav", fileMime: "audio/wav", audio: audio,
		fields: []field{{"model", o.model}, {"language", language}, {"prompt", o.prompt}, {"temperature", "0"}, {"response_format", "json"}},
	})
	if err != nil {
		return "", llm.Usage{}, err
	}
	if status != http.StatusOK {
		return "", llm.Usage{}, o.statusError(status, data)
	}
	return parse(ProviderOllama, data)
}

// statusError reads what a refusal of Ollama means.
func (o *Ollama) statusError(status int, data []byte) error {
	e := statusError(ProviderOllama, status, data)
	msg := strings.ToLower(e.Message)
	switch {
	case status == http.StatusNotFound && strings.Contains(msg, "model") && strings.Contains(string(bytes.TrimSpace(data)), "{"):
		// {"error": {"message": "model \"x\" not found, try pulling it first"}}
		e.kind = ocr.ErrModelNotFound
	case status == http.StatusNotFound || status == http.StatusMethodNotAllowed:
		// "404 page not found": an Ollama from before the API.
		e.kind = ErrNoEndpoint
	case status == http.StatusBadRequest && strings.Contains(msg, "audio"):
		// "x" does not support audio input
		e.kind = ErrNoAudio
	}
	return e
}

// Capabilities asks Ollama what the model can do (/api/show: "completion",
// "vision", "audio", ...); a model that is not pulled is
// ocr.ErrModelNotFound.
func (o *Ollama) Capabilities(ctx context.Context) ([]string, error) {
	if o.base == "" {
		return nil, fmt.Errorf("stt: ollama: no address: %w", domain.ErrFeatureDisabled)
	}
	if o.model == "" {
		return nil, fmt.Errorf("stt: ollama: no model: %w", ocr.ErrModelNotFound)
	}
	body, err := json.Marshal(map[string]string{"model": o.model})
	if err != nil {
		return nil, fmt.Errorf("stt: ollama: build the request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.base+"/api/show", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("stt: ollama: build the request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	status, data, err := do(ctx, o.http, ProviderOllama, req)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		e := statusError(ProviderOllama, status, data)
		if status == http.StatusNotFound {
			e.kind = ocr.ErrModelNotFound
		}
		return nil, e
	}
	var show struct {
		Capabilities []string `json:"capabilities"`
	}
	if err := json.Unmarshal(data, &show); err != nil {
		return nil, fmt.Errorf("stt: ollama: decode the model: %w: %v", ocr.ErrInvalidResponse, err)
	}
	return show.Capabilities, nil
}

// HearsAudio reports whether the capabilities of a model include sound.
func HearsAudio(capabilities []string) bool { return slices.Contains(capabilities, CapabilityAudio) }
