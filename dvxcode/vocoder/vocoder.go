// Package vocoder is an optional PCM <-> AMBE+2 / AMBE codec backend using the
// third-party dmr-vocoder C library (github.com/va3bpf/dmr-vocoder, BSD-style
// licence with a no-commercial-use clause; AMBE is DVSI patented technology).
//
// It is NOT vendored. Build with `-tags dmrvocoder` and cgo, pointing the
// compiler at an installed copy:
//
//	CGO_CFLAGS=-I/usr/local/include/dmr-vocoder \
//	CGO_LDFLAGS="-L/usr/local/lib/dmr-vocoder -lambe" \
//	go build -tags dmrvocoder ./...
//
// Without the tag every constructor returns ErrUnavailable, so the rest of the
// module (and CI) builds unchanged. Use it only where PCM is unavoidable
// (P25 IMBE, M17/Codec 2, AllStar/analogue legs). DMR, YSF and NXDN share
// AMBE+2 and D-STAR is handled in the parameter domain by package xcode.
package vocoder

import (
	"errors"

	"github.com/2E0LXY/dvxcode/ambe"
)

// FrameSamples is the PCM frame size: 20 ms at 8 kHz.
const FrameSamples = 160

// ErrUnavailable is returned when built without the dmrvocoder tag.
var ErrUnavailable = errors.New("vocoder: built without -tags dmrvocoder")

// Available reports whether the C backend is compiled in.
func Available() bool { return available }

// Encoder turns 8 kHz mono PCM into 9-byte AMBE frames. The encoder lags its
// input by one frame: the first call returns ok=false. Not concurrency safe;
// use one per stream and Close when done.
type Encoder struct{ impl encoderImpl }

// Decoder turns 9-byte AMBE frames into 8 kHz mono PCM. Not concurrency safe.
type Decoder struct{ impl decoderImpl }

// NewEncoder returns an encoder for DMR-family (AMBE+2) or D-STAR frames.
func NewEncoder(m ambe.Mode) (*Encoder, error) {
	i, err := newEncoder(m)
	if err != nil {
		return nil, err
	}
	return &Encoder{i}, nil
}

// NewDecoder returns a decoder for DMR-family (AMBE+2) or D-STAR frames.
func NewDecoder(m ambe.Mode) (*Decoder, error) {
	i, err := newDecoder(m)
	if err != nil {
		return nil, err
	}
	return &Decoder{i}, nil
}

// Encode consumes exactly FrameSamples samples.
func (e *Encoder) Encode(pcm []int16) (frame [9]byte, ok bool, err error) {
	if len(pcm) != FrameSamples {
		return frame, false, errors.New("vocoder: need 160 samples")
	}
	return e.impl.encode(pcm)
}

// Decode returns FrameSamples samples and the frame kind: 'V' voice,
// 'R' repeat, 'E' erasure, 'T' tone, 'M' muted.
func (d *Decoder) Decode(frame [9]byte) (pcm [FrameSamples]int16, kind byte) {
	return d.impl.decode(frame)
}

// Close releases C memory. Safe to call twice.
func (e *Encoder) Close() { e.impl.close(); e.impl = encoderImpl{} }

// Close releases C memory. Safe to call twice.
func (d *Decoder) Close() { d.impl.close(); d.impl = decoderImpl{} }
