package stt

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/Octanium91/home-bot-go/internal/domain"
	"github.com/Octanium91/home-bot-go/internal/ocr"
)

// heard is one transcription request a fake server got.
type heard struct {
	path     string
	fields   map[string]string
	fileName string
	fileMime string
	file     []byte
}

// speechServer is a fake OpenAI-style server: it keeps what it was asked
// and answers with answer (the status and the body).
type speechServer struct {
	*httptest.Server
	got    []heard
	status int
	body   string
	delay  time.Duration
}

func newSpeechServer(t *testing.T, status int, body string) *speechServer {
	t.Helper()
	s := &speechServer{status: status, body: body}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/show" {
			var req struct {
				Model string `json:"model"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Model == "missing:1b" {
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"error":"model 'missing:1b' not found"}`))
				return
			}
			caps := `["completion","vision"]`
			if strings.HasPrefix(req.Model, "gemma4") {
				caps = `["completion","vision","audio"]`
			}
			_, _ = w.Write([]byte(`{"capabilities":` + caps + `}`))
			return
		}
		h := heard{path: r.URL.Path, fields: map[string]string{}}
		if err := r.ParseMultipartForm(8 << 20); err != nil {
			t.Errorf("not a multipart request: %v", err)
		} else {
			for k, v := range r.MultipartForm.Value {
				h.fields[k] = v[0]
			}
			if f := r.MultipartForm.File["file"]; len(f) == 1 {
				h.fileName, h.fileMime = f[0].Filename, f[0].Header.Get("Content-Type")
				fh, _ := f[0].Open()
				h.file, _ = io.ReadAll(fh)
				fh.Close()
			}
		}
		s.got = append(s.got, h)
		if s.delay > 0 {
			select {
			case <-time.After(s.delay):
			case <-r.Context().Done():
				return
			}
		}
		w.WriteHeader(s.status)
		_, _ = w.Write([]byte(s.body))
	}))
	t.Cleanup(s.Close)
	return s
}

// ogg is what a Telegram voice message starts with.
var ogg = []byte("OggS\x00\x02 synthetic opus")

func TestLocalSendsTheVoiceAsItIs(t *testing.T) {
	srv := newSpeechServer(t, 200, `{"text":" Купи молоко і хліб. "}`)
	l := NewLocal(srv.URL, "", 0).WithPrompt("Список покупок, молоко.")
	text, usage, err := l.Transcribe(context.Background(), ogg, "audio/ogg", "uk")
	if err != nil || text != "Купи молоко і хліб." || usage.PromptTokens != 0 || usage.OutputTokens != 0 {
		t.Fatalf("text %q, usage %+v, err %v", text, usage, err)
	}
	h := srv.got[0]
	if h.path != TranscriptionsPath || h.fileName != "voice.ogg" || h.fileMime != "audio/ogg" || !bytes.Equal(h.file, ogg) {
		t.Errorf("request = %+v", h)
	}
	want := map[string]string{"language": "uk", "prompt": "Список покупок, молоко.", "temperature": "0", "response_format": "json"}
	if len(h.fields) != len(want) {
		t.Errorf("fields = %v", h.fields)
	}
	for k, v := range want {
		if h.fields[k] != v {
			t.Errorf("field %s = %q, want %q", k, h.fields[k], v)
		}
	}
	if l.Model() != DefaultLocalModel || l.Name() != ProviderLocal {
		t.Errorf("model %q, name %q", l.Model(), l.Name())
	}

	// No language: the server's own choice; a model when it was named; the
	// tokens a server counts; plain text from a server that ignores the
	// format.
	srv.body = `{"text":"ok","usage":{"type":"tokens","input_tokens":14,"output_tokens":3}}`
	l = NewLocal(srv.URL+"/v1/", "Systran/faster-whisper-small", time.Minute)
	if text, usage, err = l.Transcribe(context.Background(), ogg, "", ""); err != nil || text != "ok" || usage.PromptTokens != 14 || usage.OutputTokens != 3 {
		t.Errorf("text %q, usage %+v, err %v", text, usage, err)
	}
	h = srv.got[1]
	if _, has := h.fields["language"]; has || h.fields["model"] != "Systran/faster-whisper-small" || h.path != TranscriptionsPath {
		t.Errorf("request = %+v", h)
	}
	if _, has := h.fields["prompt"]; has {
		t.Errorf("an empty prompt is sent: %v", h.fields)
	}
	srv.body = "  plain words\n"
	if text, _, err = l.Transcribe(context.Background(), TestClip(), "", ""); err != nil || text != "plain words" || srv.got[2].fileName != "voice.wav" {
		t.Errorf("plain text %q, %v, file %q", text, err, srv.got[2].fileName)
	}
	// Nobody speaks: no words, no error.
	srv.body = `{"text":""}`
	if text, _, err = l.Transcribe(context.Background(), ogg, "audio/ogg", "uk"); err != nil || text != "" {
		t.Errorf("silence: %q, %v", text, err)
	}
}

func TestEndpoint(t *testing.T) {
	for in, want := range map[string]string{
		"":                                     "",
		"http://whisper:8080":                  "http://whisper:8080/v1/audio/transcriptions",
		"http://whisper:8080/":                 "http://whisper:8080/v1/audio/transcriptions",
		"http://192.168.1.20:8000/v1":          "http://192.168.1.20:8000/v1/audio/transcriptions",
		"http://whisper:8080/inference":        "http://whisper:8080/inference",
		" http://h:1/v1/audio/transcriptions ": "http://h:1/v1/audio/transcriptions",
	} {
		if got := Endpoint(in); got != want {
			t.Errorf("Endpoint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLocalFailures(t *testing.T) {
	ctx := context.Background()
	srv := newSpeechServer(t, 500, `{"error":"failed to read audio data"}`)
	l := NewLocal(srv.URL, "", 0)
	_, _, err := l.Transcribe(ctx, ogg, "audio/ogg", "")
	var api *APIError
	if !errors.Is(err, ocr.ErrUnavailable) || !errors.As(err, &api) || api.StatusCode != 500 || api.Message != "failed to read audio data" || Reason(err) != "unavailable" {
		t.Errorf("500: %v", err)
	}
	srv.status, srv.body = 404, "File Not Found (/v1/audio/transcriptions)"
	if _, _, err = l.Transcribe(ctx, ogg, "", ""); !errors.Is(err, ErrNoEndpoint) || Reason(err) != "no_endpoint" {
		t.Errorf("404: %v", err)
	}
	srv.status, srv.body = 401, `{"error":{"message":"bad key"}}`
	if _, _, err = l.Transcribe(ctx, ogg, "", ""); !errors.Is(err, ocr.ErrAuth) || !strings.Contains(err.Error(), "bad key") {
		t.Errorf("401: %v", err)
	}
	// 200 with an error and no text (whisper.cpp), and nonsense.
	srv.status, srv.body = 200, `{"error":"no audio"}`
	if _, _, err = l.Transcribe(ctx, ogg, "", ""); !errors.Is(err, ocr.ErrInvalidResponse) || !strings.Contains(err.Error(), "no audio") {
		t.Errorf("200 with an error: %v", err)
	}
	srv.body = `{"text":`
	if _, _, err = l.Transcribe(ctx, ogg, "", ""); !errors.Is(err, ocr.ErrInvalidResponse) {
		t.Errorf("broken JSON: %v", err)
	}
	// A server that takes too long, and one that is not there.
	srv.body, srv.delay = `{"text":"late"}`, 2*time.Second
	slow := NewLocal(srv.URL, "", 50*time.Millisecond)
	if _, _, err = slow.Transcribe(ctx, ogg, "", ""); !errors.Is(err, context.DeadlineExceeded) || Reason(err) != "timeout" {
		t.Errorf("timeout: %v", err)
	}
	srv.Close()
	if _, _, err = l.Transcribe(ctx, ogg, "", ""); !errors.Is(err, ocr.ErrUnavailable) {
		t.Errorf("no server: %v", err)
	}
	// No address, no audio.
	if _, _, err = NewLocal("", "", 0).Transcribe(ctx, ogg, "", ""); !errors.Is(err, domain.ErrFeatureDisabled) {
		t.Errorf("no address: %v", err)
	}
	if _, _, err = l.Transcribe(ctx, nil, "", ""); !errors.Is(err, domain.ErrValidation) {
		t.Errorf("no audio: %v", err)
	}
}

// fakeDecoder returns a WAV for anything, or fails.
type fakeDecoder struct {
	wav []byte
	err error
	got []byte
}

func (d *fakeDecoder) WAV(_ context.Context, audio []byte) ([]byte, error) {
	d.got = audio
	return d.wav, d.err
}

func TestOllamaTakesWAVOnly(t *testing.T) {
	ctx := context.Background()
	srv := newSpeechServer(t, 200, `{"text":"Додай хліб до списку"}`)
	dec := &fakeDecoder{wav: TestClip()}
	o := NewOllama(srv.URL+"/", "gemma4:e4b", dec, 0).WithPrompt("хліб")
	text, _, err := o.Transcribe(ctx, ogg, "audio/ogg", "uk")
	if err != nil || text != "Додай хліб до списку" {
		t.Fatalf("text %q, err %v", text, err)
	}
	h := srv.got[0]
	if h.path != "/v1/audio/transcriptions" || h.fileName != "voice.wav" || h.fileMime != "audio/wav" || !bytes.Equal(h.file, TestClip()) ||
		!bytes.Equal(dec.got, ogg) || h.fields["model"] != "gemma4:e4b" || h.fields["language"] != "uk" || h.fields["prompt"] != "хліб" ||
		h.fields["response_format"] != "json" {
		t.Errorf("request = %+v", h.fields)
	}
	// A WAV goes as it is, without the decoder.
	dec.got = nil
	if _, _, err = o.Transcribe(ctx, TestClip(), "audio/wav", ""); err != nil || dec.got != nil {
		t.Errorf("WAV: %v, decoded %v", err, dec.got != nil)
	}
	if _, has := srv.got[1].fields["language"]; has {
		t.Errorf("no language is sent as one: %v", srv.got[1].fields)
	}

	// No decoder: said clearly, nothing sent.
	n := len(srv.got)
	if _, _, err = NewOllama(srv.URL, "gemma4:e4b", nil, 0).Transcribe(ctx, ogg, "audio/ogg", ""); !errors.Is(err, ErrNoDecoder) || Reason(err) != "no_decoder" {
		t.Errorf("no decoder: %v", err)
	}
	if _, _, err = NewOllama(srv.URL, "gemma4:e4b", &fakeDecoder{err: ErrNoDecoder}, 0).Transcribe(ctx, ogg, "", ""); !errors.Is(err, ErrNoDecoder) || len(srv.got) != n {
		t.Errorf("decoder without a tool: %v, requests %d", err, len(srv.got)-n)
	}
	// No model.
	if _, _, err = NewOllama(srv.URL, "", dec, 0).Transcribe(ctx, ogg, "", ""); !errors.Is(err, ocr.ErrModelNotFound) {
		t.Errorf("no model: %v", err)
	}
}

func TestOllamaRefusals(t *testing.T) {
	ctx := context.Background()
	srv := newSpeechServer(t, 400, `{"error":{"message":"\"qwen2.5vl\" does not support audio input","type":"invalid_request_error"}}`)
	o := NewOllama(srv.URL, "qwen2.5vl", &fakeDecoder{wav: TestClip()}, 0)
	_, _, err := o.Transcribe(ctx, ogg, "", "")
	if !errors.Is(err, ErrNoAudio) || Reason(err) != "no_audio" || !strings.Contains(err.Error(), "does not support audio input") {
		t.Errorf("400: %v", err)
	}
	// An Ollama from before the API.
	srv.status, srv.body = 404, "404 page not found"
	if _, _, err = o.Transcribe(ctx, ogg, "", ""); !errors.Is(err, ErrNoEndpoint) {
		t.Errorf("404 of the path: %v", err)
	}
	// A model that is not pulled.
	srv.body = `{"error":{"message":"model \"qwen2.5vl\" not found, try pulling it first","type":"api_error"}}`
	if _, _, err = o.Transcribe(ctx, ogg, "", ""); !errors.Is(err, ocr.ErrModelNotFound) || Reason(err) != "model" {
		t.Errorf("404 of the model: %v", err)
	}
	srv.status, srv.body = 503, `{"error":"server busy"}`
	if _, _, err = o.Transcribe(ctx, ogg, "", ""); !errors.Is(err, ocr.ErrUnavailable) {
		t.Errorf("503: %v", err)
	}
	srv.status, srv.body, srv.delay = 200, `{"text":"late"}`, 2*time.Second
	if _, _, err = NewOllama(srv.URL, "gemma4:e4b", nil, 50*time.Millisecond).Transcribe(ctx, TestClip(), "", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("timeout: %v", err)
	}
}

func TestOllamaCapabilities(t *testing.T) {
	ctx := context.Background()
	srv := newSpeechServer(t, 200, "")
	caps, err := NewOllama(srv.URL, "gemma4:e4b", nil, 0).Capabilities(ctx)
	if err != nil || !HearsAudio(caps) {
		t.Errorf("gemma4: %v, %v", caps, err)
	}
	caps, err = NewOllama(srv.URL, "qwen2.5vl", nil, 0).Capabilities(ctx)
	if err != nil || HearsAudio(caps) || len(caps) != 2 {
		t.Errorf("qwen: %v, %v", caps, err)
	}
	if _, err = NewOllama(srv.URL, "missing:1b", nil, 0).Capabilities(ctx); !errors.Is(err, ocr.ErrModelNotFound) {
		t.Errorf("missing: %v", err)
	}
	srv.Close()
	if _, err = NewOllama(srv.URL, "gemma4:e4b", nil, 0).Capabilities(ctx); !errors.Is(err, ocr.ErrUnavailable) {
		t.Errorf("no server: %v", err)
	}
}

func TestCleanDropsWhatModelsMakeUp(t *testing.T) {
	for _, s := range []string{
		"", "  ", "...", "Дякую за перегляд!", " дякую за перегляд. ", "Субтитры сделал Nickname", "Субтитры создавал Nickname.",
		"Thanks for watching!", "Thank you for watching.", "Спасибо за просмотр!", "Продолжение следует...", "[BLANK_AUDIO]",
		"(music)", "*sighs*", "[Музыка] ♪", "Редактор субтитров И.Имярек Корректор субтитров И.Имярек", "Subtitles by the Amara.org community", "you",
	} {
		if got := Clean(s); got != "" {
			t.Errorf("Clean(%q) = %q, want nothing", s, got)
		}
	}
	for _, s := range []string{
		"Купи молоко і хліб.", "Спасибо, добавь ещё сыр", "Thanks for watching the oven, add flour to the list", "Музика о сьомій у суботу",
		"Показания газа 1234 (кухня)", "скільки буде 2 * 3",
	} {
		if got := Clean("  " + s + " "); got != s {
			t.Errorf("Clean(%q) = %q", s, got)
		}
	}
}

func TestPrompt(t *testing.T) {
	if got := Prompt([]string{" Список покупок ", "молоко", "Молоко.", "", "хліб  білий"}); got != "Список покупок, молоко, хліб білий." {
		t.Errorf("Prompt = %q", got)
	}
	if got := Prompt(nil); got != "" {
		t.Errorf("no words: %q", got)
	}
	var many []string
	for i := 0; i < 200; i++ {
		many = append(many, "слово"+strings.Repeat("а", i%7)+string(rune('а'+i%30))+string(rune('а'+i/30)))
	}
	got := Prompt(many)
	if n := len([]rune(got)); n > maxPromptRunes+1 || n < maxPromptRunes/2 || !strings.HasPrefix(got, many[0]+", ") {
		t.Errorf("a long vocabulary: %d runes: %q", n, got)
	}
}

// pipedWAV is what a decoder writes into a pipe: sizes it could not go
// back to fill in, an extensible format, a chunk before the sound.
func pipedWAV(channels int, pcm []byte, extensible bool) []byte {
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(0xFFFFFFFF))
	b.WriteString("WAVEfmt ")
	tag, size := uint16(wavPCM), uint32(16)
	if extensible {
		tag, size = wavExtensible, 40
	}
	_ = binary.Write(&b, binary.LittleEndian, size)
	_ = binary.Write(&b, binary.LittleEndian, tag)
	_ = binary.Write(&b, binary.LittleEndian, uint16(channels))
	_ = binary.Write(&b, binary.LittleEndian, uint32(speechRate))
	_ = binary.Write(&b, binary.LittleEndian, uint32(speechRate*channels*2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(channels*2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(16))
	if extensible {
		_ = binary.Write(&b, binary.LittleEndian, uint16(22))
		_ = binary.Write(&b, binary.LittleEndian, uint16(16))
		_ = binary.Write(&b, binary.LittleEndian, uint32(4))
		_ = binary.Write(&b, binary.LittleEndian, uint16(wavPCM))
		b.Write(make([]byte, 14))
	}
	b.WriteString("LIST")
	_ = binary.Write(&b, binary.LittleEndian, uint32(5))
	b.WriteString("INFOx\x00")
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(0x7FFFFFFF))
	b.Write(pcm)
	return b.Bytes()
}

func TestNormalizeWAV(t *testing.T) {
	mono := []byte{1, 0, 2, 0, 3, 0, 4, 0}
	for name, in := range map[string][]byte{
		"plain": encodeWAV(mono, speechRate, 1), "piped": pipedWAV(1, mono, false), "extensible": pipedWAV(1, mono, true),
		"odd tail": pipedWAV(1, append(append([]byte{}, mono...), 9), false),
	} {
		out, err := normalizeWAV(in)
		if err != nil || !bytes.Equal(out, encodeWAV(mono, speechRate, 1)) {
			t.Errorf("%s: %v\n%v", name, err, out)
		}
	}
	// Two channels become one: (100+300)/2, (-50+50)/2.
	stereo := make([]byte, 8)
	for i, v := range []int16{100, 300, -50, 50} {
		binary.LittleEndian.PutUint16(stereo[2*i:], uint16(v))
	}
	out, err := normalizeWAV(pipedWAV(2, stereo, false))
	if err != nil || len(out) != 48 || binary.LittleEndian.Uint16(out[22:]) != 1 || int16(binary.LittleEndian.Uint16(out[44:])) != 200 || binary.LittleEndian.Uint16(out[46:]) != 0 {
		t.Errorf("stereo: %v, %v", err, out)
	}
	for name, in := range map[string][]byte{
		"not a WAV": ogg, "no sound": encodeWAV(nil, speechRate, 1)[:36], "empty": nil,
	} {
		if _, err := normalizeWAV(in); !errors.Is(err, errNotWAV) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// The clip of the check is a second of 16 kHz mono.
	clip := TestClip()
	if !isWAV(clip) || len(clip) != 44+2*speechRate || binary.LittleEndian.Uint32(clip[24:]) != speechRate {
		t.Errorf("clip: %d bytes", len(clip))
	}
}

func TestExecDecoder(t *testing.T) {
	ctx := context.Background()
	var ran []string
	d := &ExecDecoder{
		look: func(name string) (string, error) {
			if name == "ffmpeg" {
				return "/usr/bin/ffmpeg", nil
			}
			return "", exec.ErrNotFound
		},
		run: func(_ context.Context, path string, args []string, stdin []byte) ([]byte, error) {
			ran = append(ran, path+" "+strings.Join(args, " "))
			if !bytes.Equal(stdin, ogg) {
				t.Errorf("stdin = %q", stdin)
			}
			return pipedWAV(1, []byte{1, 0, 2, 0}, false), nil
		},
	}
	wav, err := d.WAV(ctx, ogg)
	if err != nil || !bytes.Equal(wav, encodeWAV([]byte{1, 0, 2, 0}, speechRate, 1)) || len(ran) != 1 || !strings.HasPrefix(ran[0], "/usr/bin/ffmpeg ") || !strings.HasSuffix(ran[0], "-f wav pipe:1") {
		t.Errorf("ffmpeg: %v, ran %v", err, ran)
	}
	if name, ok := d.Tool(); !ok || name != "ffmpeg" {
		t.Errorf("tool = %q, %v", name, ok)
	}
	// opusdec comes first when it is there.
	d.look = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	if _, err = d.WAV(ctx, ogg); err != nil || ran[1] != "/usr/bin/opusdec --quiet --rate 16000 --force-wav - -" {
		t.Errorf("opusdec: %v, ran %v", err, ran)
	}
	// A decoder that fails, one that writes nonsense, and none at all.
	d.run = func(context.Context, string, []string, []byte) ([]byte, error) {
		return nil, errors.New("exit status 1: bad stream")
	}
	if _, err = d.WAV(ctx, ogg); err == nil || !strings.Contains(err.Error(), "bad stream") || errors.Is(err, ErrNoDecoder) {
		t.Errorf("failed run: %v", err)
	}
	d.run = func(context.Context, string, []string, []byte) ([]byte, error) { return []byte("nonsense"), nil }
	if _, err = d.WAV(ctx, ogg); !errors.Is(err, errNotWAV) {
		t.Errorf("nonsense: %v", err)
	}
	d.look = func(string) (string, error) { return "", exec.ErrNotFound }
	if _, err = d.WAV(ctx, ogg); !errors.Is(err, ErrNoDecoder) {
		t.Errorf("no tool: %v", err)
	}
	if _, ok := d.Tool(); ok {
		t.Error("a tool out of nowhere")
	}
}

// TestDecodeARealVoice decodes a synthetic OGG/Opus (a tone, encoded here
// by ffmpeg the way Telegram encodes a voice message) with every decoder
// this machine has. It is skipped where there is no ffmpeg to make the file.
func TestDecodeARealVoice(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg to encode a synthetic voice message")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	voice, err := runTool(ctx, ffmpeg, []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-f", "wav", "-i", "pipe:0",
		"-c:a", "libopus", "-b:a", "16k", "-ac", "1", "-application", "voip", "-f", "ogg", "pipe:1"}, tone(2*time.Second, 440))
	if err != nil || len(voice) < 4 || string(voice[:4]) != "OggS" {
		t.Skipf("this ffmpeg does not encode Opus: %v", err)
	}
	real := NewDecoder()
	for _, tool := range decoderTools {
		if _, err := exec.LookPath(tool.name); err != nil {
			t.Logf("%s: not on this machine", tool.name)
			continue
		}
		d := &ExecDecoder{run: real.run, look: func(name string) (string, error) {
			if name != tool.name {
				return "", exec.ErrNotFound
			}
			return exec.LookPath(name)
		}}
		wav, err := d.WAV(ctx, voice)
		if err != nil {
			t.Errorf("%s: %v", tool.name, err)
			continue
		}
		seconds := float64(len(wav)-44) / (2 * speechRate)
		if !isWAV(wav) || binary.LittleEndian.Uint16(wav[22:]) != 1 || binary.LittleEndian.Uint32(wav[24:]) != speechRate ||
			int(binary.LittleEndian.Uint32(wav[40:])) != len(wav)-44 || seconds < 1.9 || seconds > 2.2 {
			t.Errorf("%s: %d bytes, %.2f s", tool.name, len(wav), seconds)
		}
	}
}
