package stt

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"time"
)

const (
	// speechRate is the sample rate speech models work at.
	speechRate = 16000
	// The format tags of a WAV file: PCM, IEEE float and "see the
	// sub-format" (WAVE_FORMAT_EXTENSIBLE).
	wavPCM        = 1
	wavExtensible = 0xFFFE
)

// errNotWAV: the bytes are not 16-bit PCM WAV.
var errNotWAV = errors.New("stt: not a 16-bit PCM WAV")

// encodeWAV writes 16-bit PCM samples (interleaved by channel) as a WAV
// file with a plain 44-byte header.
func encodeWAV(pcm []byte, rate, channels int) []byte {
	out := make([]byte, 44, 44+len(pcm))
	copy(out[0:], "RIFF")
	binary.LittleEndian.PutUint32(out[4:], uint32(36+len(pcm)))
	copy(out[8:], "WAVEfmt ")
	binary.LittleEndian.PutUint32(out[16:], 16)
	binary.LittleEndian.PutUint16(out[20:], wavPCM)
	binary.LittleEndian.PutUint16(out[22:], uint16(channels))
	binary.LittleEndian.PutUint32(out[24:], uint32(rate))
	binary.LittleEndian.PutUint32(out[28:], uint32(rate*channels*2))
	binary.LittleEndian.PutUint16(out[32:], uint16(channels*2))
	binary.LittleEndian.PutUint16(out[34:], 16)
	copy(out[36:], "data")
	binary.LittleEndian.PutUint32(out[40:], uint32(len(pcm)))
	return append(out, pcm...)
}

// normalizeWAV makes the WAV a decoder wrote into a pipe a plain file: a
// decoder that cannot seek back leaves the sizes of the header unknown
// (0, 0x7fffffff, 0xffffffff), which a strict reader refuses. The sound is
// kept, two channels are mixed into one, the header is written anew.
func normalizeWAV(data []byte) ([]byte, error) {
	if !isWAV(data) {
		return nil, errNotWAV
	}
	var (
		rate, channels int
		found          bool
	)
	for pos := 12; pos+8 <= len(data); {
		id := string(data[pos : pos+4])
		size := int(binary.LittleEndian.Uint32(data[pos+4:]))
		body := pos + 8
		if id == "data" {
			if !found {
				return nil, fmt.Errorf("%w: no format before the sound", errNotWAV)
			}
			end := len(data)
			if size > 0 && body+size <= len(data) {
				end = body + size
			}
			pcm := data[body:end]
			pcm = pcm[:len(pcm)-len(pcm)%(2*channels)]
			if channels == 2 {
				pcm, channels = downmix(pcm), 1
			}
			return encodeWAV(pcm, rate, channels), nil
		}
		if size < 0 || body+size > len(data) {
			break
		}
		if id == "fmt " {
			if size < 16 {
				break
			}
			f := data[body : body+size]
			tag := int(binary.LittleEndian.Uint16(f[0:]))
			if tag == wavExtensible && size >= 26 {
				tag = int(binary.LittleEndian.Uint16(f[24:]))
			}
			channels = int(binary.LittleEndian.Uint16(f[2:]))
			rate = int(binary.LittleEndian.Uint32(f[4:]))
			bits := int(binary.LittleEndian.Uint16(f[14:]))
			if tag != wavPCM || bits != 16 || channels < 1 || channels > 2 || rate <= 0 {
				return nil, fmt.Errorf("%w: format %d, %d bit, %d channels", errNotWAV, tag, bits, channels)
			}
			found = true
		}
		pos = body + size + size%2
	}
	return nil, fmt.Errorf("%w: no sound in it", errNotWAV)
}

// downmix mixes interleaved 16-bit stereo into mono.
func downmix(stereo []byte) []byte {
	mono := make([]byte, len(stereo)/2)
	for i := 0; i+3 < len(stereo); i += 4 {
		l := int32(int16(binary.LittleEndian.Uint16(stereo[i:])))
		r := int32(int16(binary.LittleEndian.Uint16(stereo[i+2:])))
		binary.LittleEndian.PutUint16(mono[i/2:], uint16(int16((l+r)/2)))
	}
	return mono
}

// TestClip is the sound the settings' check sends to a speech server: one
// second of a quiet 440 Hz tone, WAV, 16 kHz mono. It is made here, so no
// recording of a voice is kept with the bot; a model hears no words in it.
func TestClip() []byte { return tone(time.Second, 440) }

// tone is a sine of the frequency, a tenth of the full scale.
func tone(d time.Duration, hz float64) []byte {
	n := int(d.Seconds() * speechRate)
	pcm := make([]byte, 2*n)
	for i := 0; i < n; i++ {
		v := math.Sin(2*math.Pi*hz*float64(i)/speechRate) * 0.1 * math.MaxInt16
		binary.LittleEndian.PutUint16(pcm[2*i:], uint16(int16(v)))
	}
	return encodeWAV(pcm, speechRate, 1)
}
