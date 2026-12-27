//go:build dmrvocoder

package main

import (
	"encoding/binary"
	"math"
	"net"
	"testing"
	"time"

	"github.com/2E0LXY/dvxcode/ambe"
)

func newSrv() *server {
	_, n, _ := net.ParseCIDR("127.0.0.1/32")
	return &server{mode: ambe.DMR, allow: []*net.IPNet{n}, sessions: map[byte]*session{}, started: time.Now()}
}

func TestProtocol(t *testing.T) {
	s := newSrv()
	lo := net.ParseIP("127.0.0.1")
	if r := s.handle([]byte{opHealth}, lo); len(r) < 10 || r[0] != opHealthReply {
		t.Fatalf("health %v", r)
	}
	if r := s.handle([]byte{opHealth}, net.ParseIP("10.0.0.9")); r != nil {
		t.Fatal("non-allowed source must get no reply")
	}
	if r := s.handle([]byte{opEncode, 1, 2, 3}, lo); r[0] != opError {
		t.Fatal("short encode must be an error")
	}
	var rms float64
	for i := 0; i < 60; i++ {
		req := make([]byte, 322)
		req[0], req[1] = opEncode, 7
		for k := 0; k < 160; k++ {
			v := 8000 * math.Sin(2*math.Pi*180*float64(i*160+k)/8000)
			binary.LittleEndian.PutUint16(req[2+2*k:], uint16(int16(v)))
		}
		e := s.handle(req, lo)
		if len(e) != 11 || e[0] != opEncodeReply || e[1] != 7 {
			t.Fatalf("encode reply %v", e)
		}
		d := s.handle(append([]byte{opDecode, 7}, e[2:]...), lo)
		if len(d) != 322 || d[0] != opDecodeReply {
			t.Fatalf("decode reply len %d", len(d))
		}
		if i > 10 {
			for k := 0; k < 160; k++ {
				v := float64(int16(binary.LittleEndian.Uint16(d[2+2*k:])))
				rms += v * v
			}
		}
	}
	if r := math.Sqrt(rms / (49 * 160)); r < 500 {
		t.Fatalf("decoded rms %.0f", r)
	}
	if s.encoded != 60 || s.decoded != 60 {
		t.Fatal("counters")
	}
	s.sessions[7].seen = time.Now().Add(-time.Hour)
	s.reap(time.Minute)
	if len(s.sessions) != 0 {
		t.Fatal("idle session not reaped")
	}
}
