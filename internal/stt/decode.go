package stt

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
)

// Decoder turns compressed audio (the OGG/Opus of a Telegram voice
// message) into WAV for a server that takes nothing else.
type Decoder interface {
	// WAV returns the audio as 16-bit PCM WAV, mono; ErrNoDecoder when
	// there is nothing to decode with.
	WAV(ctx context.Context, audio []byte) ([]byte, error)
}

// maxDecodedBytes bounds the WAV of one message: 90 s of 16 kHz mono are
// under 3 MB, a decoder that runs away is cut off.
const maxDecodedBytes = 64 << 20

// decoderTool is a program that decodes its standard input into WAV on its
// standard output.
type decoderTool struct {
	name string
	args []string
}

// decoderTools are tried in order. opusdec (opus-tools, about a megabyte
// with its libraries) is what the image of the bot carries; ffmpeg is used
// where the bot runs beside one.
var decoderTools = []decoderTool{
	{"opusdec", []string{"--quiet", "--rate", "16000", "--force-wav", "-", "-"}},
	{"ffmpeg", []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-i", "pipe:0", "-ac", "1", "-ar", "16000", "-f", "wav", "pipe:1"}},
}

// ExecDecoder decodes with a program of the machine (decoderTools), found
// anew at every call: no program, no decoding, and never a crash.
type ExecDecoder struct {
	// look finds a program (exec.LookPath); run runs it with stdin and
	// returns its stdout. Tests replace both.
	look func(name string) (string, error)
	run  func(ctx context.Context, path string, args []string, stdin []byte) ([]byte, error)
}

// NewDecoder creates the decoder of this machine.
func NewDecoder() *ExecDecoder { return &ExecDecoder{look: exec.LookPath, run: runTool} }

// Tool names the program that would decode, false when there is none.
func (d *ExecDecoder) Tool() (string, bool) {
	t, _, ok := d.find()
	return t.name, ok
}

func (d *ExecDecoder) find() (decoderTool, string, bool) {
	for _, t := range decoderTools {
		if path, err := d.look(t.name); err == nil {
			return t, path, true
		}
	}
	return decoderTool{}, "", false
}

// WAV implements Decoder.
func (d *ExecDecoder) WAV(ctx context.Context, audio []byte) ([]byte, error) {
	t, path, ok := d.find()
	if !ok {
		return nil, ErrNoDecoder
	}
	out, err := d.run(ctx, path, t.args, audio)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("stt: %s: %w", t.name, ctx.Err())
		}
		return nil, fmt.Errorf("stt: %s: decode the audio: %w", t.name, err)
	}
	wav, err := normalizeWAV(out)
	if err != nil {
		return nil, fmt.Errorf("stt: %s: %w", t.name, err)
	}
	return wav, nil
}

// runTool runs a decoder; its complaints (stderr) go into the error.
func runTool(ctx context.Context, path string, args []string, stdin []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var out limitedBuffer
	var complaints bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &complaints
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(complaints.String())
		if r := []rune(msg); len(r) > 200 {
			msg = string(r[:200]) + "…"
		}
		if msg == "" {
			return nil, err
		}
		return nil, fmt.Errorf("%w: %s", err, msg)
	}
	return out.Bytes(), nil
}

// limitedBuffer keeps the first maxDecodedBytes written to it and refuses
// the rest, which stops the program that writes.
type limitedBuffer struct{ bytes.Buffer }

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > maxDecodedBytes {
		return 0, fmt.Errorf("stt: more than %d bytes of sound", maxDecodedBytes)
	}
	return b.Buffer.Write(p)
}
