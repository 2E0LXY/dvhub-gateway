//go:build !dmrvocoder

package vocoder

import "github.com/2E0LXY/dvxcode/ambe"

const available = false

type encoderImpl struct{}
type decoderImpl struct{}

func newEncoder(ambe.Mode) (encoderImpl, error) { return encoderImpl{}, ErrUnavailable }
func newDecoder(ambe.Mode) (decoderImpl, error) { return decoderImpl{}, ErrUnavailable }

func (encoderImpl) encode([]int16) (f [9]byte, ok bool, err error) { return f, false, ErrUnavailable }
func (decoderImpl) decode([9]byte) (p [FrameSamples]int16, k byte) { return p, 'M' }
func (encoderImpl) close()                                         {}
func (decoderImpl) close()                                         {}
