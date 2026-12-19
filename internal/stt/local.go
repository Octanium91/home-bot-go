package stt

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/llm"
)

// ProviderLocal names the local speech server in logs and the usage ledger.
const ProviderLocal = "local"

// DefaultLocalModel names the model of a local server that was given none
// (whisper.cpp serves the one it was started with) in the usage ledger.
const DefaultLocalModel = "whisper"

// Local is a speech server of the home with the OpenAI-style transcription
// API: whisper.cpp server (started with --inference-path
// /v1/audio/transcriptions and --convert, so that it takes Telegram's
// OGG/Opus as it is) or speaches. It is safe for concurrent use.
type Local struct {
	url     string
	model   string
	prompt  string
	timeout time.Duration
	http    *http.Client
}

// Local hears voice messages.
var _ llm.Transcriber = (*Local)(nil)

// NewLocal creates the client of the server at address: its base
// ("http://192.168.1.20:8178": the OpenAI-style path is added) or the whole
// address of its transcription path. model is sent when not empty (speaches
// needs it, whisper.cpp ignores it); a non-positive timeout is
// DefaultTimeout.
func NewLocal(address, model string, timeout time.Duration) *Local {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Local{url: Endpoint(address), model: strings.TrimSpace(model), timeout: timeout, http: &http.Client{}}
}

// Endpoint is the transcription address of a server from what the owner
// typed: a base address gets TranscriptionsPath, an address with a path of
// its own ("…/inference") is kept. "" stays "".
func Endpoint(address string) string {
	address = strings.TrimRight(strings.TrimSpace(address), "/")
	if address == "" {
		return ""
	}
	u, err := url.Parse(address)
	if err != nil {
		return address
	}
	switch {
	case u.Path == "":
		return address + TranscriptionsPath
	case strings.HasSuffix(u.Path, "/v1"):
		return address + strings.TrimPrefix(TranscriptionsPath, "/v1")
	}
	return address
}

// WithPrompt returns the client with a vocabulary hint: words the speaker
// is likely to say (Prompt), given to the model as the text before the
// audio.
func (l *Local) WithPrompt(prompt string) *Local {
	c := *l
	c.prompt = prompt
	return &c
}

// Name is the provider's name.
func (l *Local) Name() string { return ProviderLocal }

// Model is the model's name, DefaultLocalModel when the server picks it.
func (l *Local) Model() string {
	if l.model == "" {
		return DefaultLocalModel
	}
	return l.model
}

// Transcribe implements llm.Transcriber. The audio goes as it is (the
// server decodes it); language is a language code ("uk"), "" for the
// server's own choice (whisper.cpp: what it was started with, "-l auto").
// The tokens are those the server reports (whisper.cpp reports none).
func (l *Local) Transcribe(ctx context.Context, audio []byte, mime, language string) (string, llm.Usage, error) {
	if l.url == "" {
		return "", llm.Usage{}, fmt.Errorf("stt: local: no address: %w", domain.ErrFeatureDisabled)
	}
	if len(audio) == 0 {
		return "", llm.Usage{}, fmt.Errorf("%w: empty audio", domain.ErrValidation)
	}
	ctx, cancel := context.WithTimeout(ctx, l.timeout)
	defer cancel()
	name, contentType := fileOf(audio, mime)
	status, data, err := post(ctx, l.http, request{
		server: ProviderLocal, url: l.url, fileName: name, fileMime: contentType, audio: audio,
		fields: []field{{"model", l.model}, {"language", language}, {"prompt", l.prompt}, {"temperature", "0"}, {"response_format", "json"}},
	})
	if err != nil {
		return "", llm.Usage{}, err
	}
	if status != http.StatusOK {
		e := statusError(ProviderLocal, status, data)
		if status == http.StatusNotFound || status == http.StatusMethodNotAllowed {
			e.kind = ErrNoEndpoint
		}
		return "", llm.Usage{}, e
	}
	return parse(ProviderLocal, data)
}
