package voice

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

// Encoding is an audio sample encoding. All encodings are mono.
type Encoding string

const (
	// PCM16 is signed 16-bit little-endian linear PCM.
	PCM16 Encoding = "pcm16"
	// MuLaw is G.711 mu-law, 8 kHz.
	MuLaw Encoding = "g711_ulaw"
	// ALaw is G.711 A-law, 8 kHz.
	ALaw Encoding = "g711_alaw"
)

// Format describes one audio stream: an encoding at a sample rate.
type Format struct {
	Encoding   Encoding
	SampleRate int
}

// PCM16Format is linear PCM at rate Hz (8000, 16000 and 24000 are the
// rates voice providers use).
func PCM16Format(rate int) Format { return Format{Encoding: PCM16, SampleRate: rate} }

// MuLawFormat is G.711 mu-law at 8 kHz, the classic telephony format.
func MuLawFormat() Format { return Format{Encoding: MuLaw, SampleRate: 8000} }

// ALawFormat is G.711 A-law at 8 kHz.
func ALawFormat() Format { return Format{Encoding: ALaw, SampleRate: 8000} }

// BytesPerSample is the encoded size of one sample.
func (f Format) BytesPerSample() int {
	if f.Encoding == PCM16 {
		return 2
	}
	return 1
}

// FrameBytes is the encoded size of milliseconds of audio.
func (f Format) FrameBytes(milliseconds int) int {
	return f.SampleRate * milliseconds / 1000 * f.BytesPerSample()
}

func (f Format) validate() error {
	switch f.Encoding {
	case PCM16:
		if f.SampleRate <= 0 {
			return errors.New("pcm16 sample rate must be positive")
		}
	case MuLaw, ALaw:
		if f.SampleRate != 8000 {
			return fmt.Errorf("%s sample rate must be 8000", f.Encoding)
		}
	default:
		return fmt.Errorf("unsupported encoding %q", f.Encoding)
	}
	return nil
}

// validateOptional allows the zero Format (provider default).
func (f Format) validateOptional() error {
	if f == (Format{}) {
		return nil
	}
	return f.validate()
}

// Convert transcodes audio between formats: G.711 decode/encode and
// PCM16 resampling (linear interpolation, adequate for speech at the
// 8/16/24 kHz rates providers use). Converting to the same format
// returns a copy.
func Convert(audio []byte, from, to Format) ([]byte, error) {
	if err := from.validate(); err != nil {
		return nil, fmt.Errorf("voice convert from: %w", err)
	}
	if err := to.validate(); err != nil {
		return nil, fmt.Errorf("voice convert to: %w", err)
	}
	if from.Encoding == PCM16 && len(audio)%2 != 0 {
		return nil, errors.New("voice pcm16 audio has odd byte count")
	}
	if from == to {
		return append([]byte(nil), audio...), nil
	}
	return encode(resample(decode(audio, from), from.SampleRate, to.SampleRate), to), nil
}

func decode(audio []byte, from Format) []int16 {
	switch from.Encoding {
	case PCM16:
		samples := make([]int16, len(audio)/2)
		for i := range samples {
			samples[i] = int16(binary.LittleEndian.Uint16(audio[2*i:]))
		}
		return samples
	case MuLaw:
		samples := make([]int16, len(audio))
		for i, b := range audio {
			samples[i] = muLawDecode(b)
		}
		return samples
	default: // ALaw, validated by caller
		samples := make([]int16, len(audio))
		for i, b := range audio {
			samples[i] = aLawDecode(b)
		}
		return samples
	}
}

func encode(samples []int16, to Format) []byte {
	switch to.Encoding {
	case PCM16:
		audio := make([]byte, 2*len(samples))
		for i, s := range samples {
			binary.LittleEndian.PutUint16(audio[2*i:], uint16(s))
		}
		return audio
	case MuLaw:
		audio := make([]byte, len(samples))
		for i, s := range samples {
			audio[i] = muLawEncode(s)
		}
		return audio
	default: // ALaw
		audio := make([]byte, len(samples))
		for i, s := range samples {
			audio[i] = aLawEncode(s)
		}
		return audio
	}
}

func resample(samples []int16, fromRate, toRate int) []int16 {
	if fromRate == toRate || len(samples) == 0 {
		return samples
	}
	outLen := len(samples) * toRate / fromRate
	out := make([]int16, outLen)
	for i := range out {
		pos := float64(i) * float64(fromRate) / float64(toRate)
		lo := int(pos)
		hi := lo + 1
		if hi >= len(samples) {
			hi = len(samples) - 1
		}
		frac := pos - float64(lo)
		value := float64(samples[lo])*(1-frac) + float64(samples[hi])*frac
		out[i] = int16(math.Round(value))
	}
	return out
}

// G.711 companding, ITU-T standard tables computed from the segment
// definitions so no lookup tables are carried.

func muLawDecode(b byte) int16 {
	b = ^b
	sign := int16(b & 0x80)
	exponent := (b >> 4) & 0x07
	mantissa := b & 0x0F
	sample := int16(((int(mantissa) << 3) + 0x84) << exponent)
	sample -= 0x84
	if sign != 0 {
		return -sample
	}
	return sample
}

func muLawEncode(sample int16) byte {
	const bias = 0x84
	const clip = 32635
	sign := byte(0)
	value := int(sample)
	if value < 0 {
		sign = 0x80
		value = -value
	}
	if value > clip {
		value = clip
	}
	value += bias
	exponent := 7
	for mask := 0x4000; exponent > 0 && value&mask == 0; mask >>= 1 {
		exponent--
	}
	mantissa := byte(value>>(exponent+3)) & 0x0F
	return ^(sign | byte(exponent<<4) | mantissa)
}

func aLawDecode(b byte) int16 {
	b ^= 0x55
	sign := b & 0x80
	exponent := (b >> 4) & 0x07
	mantissa := int(b & 0x0F)
	var sample int
	if exponent == 0 {
		sample = (mantissa << 4) + 8
	} else {
		sample = ((mantissa << 4) + 0x108) << (exponent - 1)
	}
	if sign == 0 {
		return int16(-sample)
	}
	return int16(sample)
}

func aLawEncode(sample int16) byte {
	value := int(sample)
	sign := byte(0x80)
	if value < 0 {
		sign = 0
		value = -value
	}
	if value > 32767 {
		value = 32767
	}
	var encoded byte
	if value < 256 {
		encoded = byte(value >> 4)
	} else {
		exponent := 1
		for v := value >> 9; v > 0 && exponent < 7; v >>= 1 {
			exponent++
		}
		mantissa := byte(value>>(exponent+3)) & 0x0F
		encoded = byte(exponent<<4) | mantissa
	}
	return (sign | encoded) ^ 0x55
}
