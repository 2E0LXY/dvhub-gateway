//go:build dmrvocoder

package vocoder

/*
#cgo LDFLAGS: -lambe -lm
#include <stdlib.h>
#include <stdint.h>
#include "ambe.h"
static ambe_encoder *enc_new(int dstar){ambe_encoder*e=calloc(1,sizeof *e); if(e){ if(dstar) ambe_enc_init_dstar(e); else ambe_enc_init(e);} return e;}
static ambe_decoder *dec_new(void){ambe_decoder*d=calloc(1,sizeof *d); if(d) ambe_dec_init(d); return d;}
*/
import "C"

import (
	"errors"
	"unsafe"

	"github.com/2E0LXY/dvxcode/ambe"
)

const available = true

type encoderImpl struct{ p *C.ambe_encoder }
type decoderImpl struct {
	p     *C.ambe_decoder
	dstar bool
}

func newEncoder(m ambe.Mode) (encoderImpl, error) {
	d := 0
	if m == ambe.DStar {
		d = 1
	}
	p := C.enc_new(C.int(d))
	if p == nil {
		return encoderImpl{}, errors.New("vocoder: out of memory")
	}
	return encoderImpl{p}, nil
}

func newDecoder(m ambe.Mode) (decoderImpl, error) {
	p := C.dec_new()
	if p == nil {
		return decoderImpl{}, errors.New("vocoder: out of memory")
	}
	return decoderImpl{p, m == ambe.DStar}, nil
}

func (e encoderImpl) encode(pcm []int16) (f [9]byte, ok bool, err error) {
	if e.p == nil {
		return f, false, errors.New("vocoder: closed")
	}
	var out [9]C.uint8_t
	r := C.ambe_enc_frame(e.p, (*C.int16_t)(unsafe.Pointer(&pcm[0])), &out[0])
	for i := range f {
		f[i] = byte(out[i])
	}
	return f, r != 0, nil
}

func (d decoderImpl) decode(f [9]byte) (p [FrameSamples]int16, k byte) {
	if d.p == nil {
		return p, 'M'
	}
	var in [9]C.uint8_t
	for i := range f {
		in[i] = C.uint8_t(f[i])
	}
	var r C.int
	if d.dstar {
		r = C.ambe_dec_frame_dstar(d.p, &in[0], (*C.int16_t)(unsafe.Pointer(&p[0])))
	} else {
		r = C.ambe_dec_frame(d.p, &in[0], (*C.int16_t)(unsafe.Pointer(&p[0])))
	}
	return p, byte(r)
}

func (e encoderImpl) close() {
	if e.p != nil {
		C.free(unsafe.Pointer(e.p))
	}
}
func (d decoderImpl) close() {
	if d.p != nil {
		C.free(unsafe.Pointer(d.p))
	}
}
