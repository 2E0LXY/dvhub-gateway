//go:build dmrvocoder

package vocoder

import (
	"math"
	"testing"

	"github.com/2E0LXY/dvxcode/ambe"
)

func tone(n int, f, a float64) []int16 {
	x := make([]int16, n)
	for i := range x {
		x[i] = int16(a * math.Sin(2*math.Pi*f*float64(i)/8000) * (0.6 + 0.4*math.Sin(2*math.Pi*3*float64(i)/8000)))
	}
	return x
}

func TestRoundTrip(t *testing.T) {
	for _, m := range []ambe.Mode{ambe.DMR, ambe.DStar} {
		e, err := NewEncoder(m)
		if err != nil {
			t.Fatal(err)
		}
		d, _ := NewDecoder(m)
		x := tone(FrameSamples*100, 180, 8000)
		frames, rms := 0, 0.0
		for i := 0; i+FrameSamples <= len(x); i += FrameSamples {
			f, ok, err := e.Encode(x[i : i+FrameSamples])
			if err != nil {
				t.Fatal(err)
			}
			if i == 0 && ok {
				t.Error("first frame should be withheld (look-ahead)")
			}
			if !ok {
				continue
			}
			frames++
			pcm, k := d.Decode(f)
			if k == 'M' {
				t.Errorf("%v: muted frame", m)
			}
			if frames > 10 {
				for _, v := range pcm {
					rms += float64(v) * float64(v)
				}
			}
		}
		if frames != 99 {
			t.Errorf("%v: frames=%d want 99", m, frames)
		}
		if r := math.Sqrt(rms / float64((frames-10)*FrameSamples)); r < 500 {
			t.Errorf("%v: decoded rms %.0f too low", m, r)
		}
		e.Close()
		e.Close()
		d.Close()
	}
}

func TestBadLength(t *testing.T) {
	e, _ := NewEncoder(ambe.DMR)
	defer e.Close()
	if _, _, err := e.Encode(make([]int16, 10)); err == nil {
		t.Error("want error")
	}
}

func BenchmarkEncode(b *testing.B) {
	e, _ := NewEncoder(ambe.DMR)
	defer e.Close()
	x := tone(FrameSamples, 200, 8000)
	for i := 0; i < b.N; i++ {
		e.Encode(x)
	}
}
