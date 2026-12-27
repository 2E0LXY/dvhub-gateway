//go:build dmrvocoder

// Command dvxvocoder is a software drop-in for the DV30/DV3000 UDP service
// (ambe-server): the same compact protocol, backed by the open dmr-vocoder
// library. Build with -tags dmrvocoder. Licence and patent notes: see
// ../../vocoder/vocoder.go. Bind it to loopback or a private address only; the
// protocol has no authentication.
//
//	0x61 ch + 320 B PCM16LE (8 kHz, 160 samples)  -> 0x62 ch + 9 B AMBE
//	0x63 ch + 9 B AMBE                            -> 0x64 ch + 320 B PCM16LE
//	0x70                                          -> 0x71 + JSON health
//	any failure                                   -> 0x7F ch + message
package main

import (
	"encoding/binary"
	"encoding/json"
	"flag"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/2E0LXY/dvxcode/ambe"
	"github.com/2E0LXY/dvxcode/vocoder"
)

const (
	opEncode, opEncodeReply = 0x61, 0x62
	opDecode, opDecodeReply = 0x63, 0x64
	opHealth, opHealthReply = 0x70, 0x71
	opError                 = 0x7F
)

// lane is one direction's codec state. The gateway's channel byte is a rolling
// request id, not a stream id, so (like a hardware DV30) the service keeps ONE
// encoder and ONE decoder and starts them afresh after an idle gap.
type lane struct {
	enc  *vocoder.Encoder
	dec  *vocoder.Decoder
	seen time.Time
}

type server struct {
	mode                             ambe.Mode
	allow                            []*net.IPNet
	gap                              time.Duration // idle time that ends a transmission
	encL, decL                       lane
	started                          time.Time
	encoded, decoded, denied, errors uint64
	lastMs                           float64
}

func (s *server) encoder() (*vocoder.Encoder, error) {
	if s.encL.enc != nil && time.Since(s.encL.seen) > s.gap {
		s.encL.enc.Close()
		s.encL.enc = nil
	}
	if s.encL.enc == nil {
		e, err := vocoder.NewEncoder(s.mode)
		if err != nil {
			return nil, err
		}
		// The encoder lags its input by one frame: feed one silent frame so
		// every later request returns the previous frame.
		e.Encode(make([]int16, vocoder.FrameSamples))
		s.encL.enc = e
	}
	s.encL.seen = time.Now()
	return s.encL.enc, nil
}

func (s *server) decoder() (*vocoder.Decoder, error) {
	if s.decL.dec != nil && time.Since(s.decL.seen) > s.gap {
		s.decL.dec.Close()
		s.decL.dec = nil
	}
	if s.decL.dec == nil {
		d, err := vocoder.NewDecoder(s.mode)
		if err != nil {
			return nil, err
		}
		s.decL.dec = d
	}
	s.decL.seen = time.Now()
	return s.decL.dec, nil
}

func (s *server) allowed(ip net.IP) bool {
	for _, n := range s.allow {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func (s *server) handle(p []byte, ip net.IP) []byte {
	if !s.allowed(ip) {
		s.denied++
		return nil
	}
	if len(p) == 0 {
		return nil
	}
	var ch byte
	if len(p) > 1 {
		ch = p[1]
	}
	t0 := time.Now()
	out, err := func() ([]byte, error) {
		switch {
		case p[0] == opEncode && len(p) == 322:
			enc, err := s.encoder()
			if err != nil {
				return nil, err
			}
			pcm := make([]int16, vocoder.FrameSamples)
			for i := range pcm {
				pcm[i] = int16(binary.LittleEndian.Uint16(p[2+2*i:]))
			}
			f, ok, err := enc.Encode(pcm)
			if err != nil || !ok {
				return nil, errOr(err, "encoder returned no frame")
			}
			s.encoded++
			return append([]byte{opEncodeReply, ch}, f[:]...), nil
		case p[0] == opDecode && len(p) == 11:
			dec, err := s.decoder()
			if err != nil {
				return nil, err
			}
			var f [9]byte
			copy(f[:], p[2:])
			pcm, _ := dec.Decode(f)
			o := make([]byte, 2+2*vocoder.FrameSamples)
			o[0], o[1] = opDecodeReply, ch
			for i, v := range pcm {
				binary.LittleEndian.PutUint16(o[2+2*i:], uint16(v))
			}
			s.decoded++
			return o, nil
		case p[0] == opHealth:
			b, _ := json.Marshal(map[string]any{
				"status": "ok", "product": "DVHub open vocoder (software)", "version": "dmr-vocoder",
				"uptime_seconds": int(time.Since(s.started).Seconds()), "encoded": s.encoded, "decoded": s.decoded,
				"denied": s.denied, "errors": s.errors, "last_latency_ms": s.lastMs,
			})
			return append([]byte{opHealthReply}, b...), nil
		}
		return nil, errOr(nil, "invalid request")
	}()
	if err != nil {
		s.errors++
		m := err.Error()
		if len(m) > 120 {
			m = m[:120]
		}
		return append([]byte{opError, ch}, m...)
	}
	s.lastMs = float64(time.Since(t0).Microseconds()) / 1000
	return out
}

type strErr string

func (e strErr) Error() string { return string(e) }
func errOr(err error, m string) error {
	if err != nil {
		return err
	}
	return strErr(m)
}

func main() {
	listen := flag.String("listen", "127.0.0.1:2469", "UDP listen address (loopback or private only)")
	allow := flag.String("allow", "127.0.0.1/32", "comma-separated CIDRs allowed to send requests")
	mode := flag.String("mode", "dmr", "frame flavour: dmr (AMBE+2: DMR/YSF/NXDN) or dstar")
	gap := flag.Duration("gap", 400*time.Millisecond, "idle time after which codec state restarts (a new transmission)")
	flag.Parse()
	if !vocoder.Available() {
		slog.Error("built without the dmrvocoder tag")
		os.Exit(1)
	}
	s := &server{mode: ambe.DMR, gap: *gap, started: time.Now()}
	if *mode == "dstar" {
		s.mode = ambe.DStar
	}
	for _, c := range strings.Split(*allow, ",") {
		_, n, err := net.ParseCIDR(strings.TrimSpace(c))
		if err != nil {
			slog.Error("bad -allow", "value", c, "err", err)
			os.Exit(2)
		}
		s.allow = append(s.allow, n)
	}
	addr, err := net.ResolveUDPAddr("udp", *listen)
	if err != nil {
		slog.Error("bad -listen", "err", err)
		os.Exit(2)
	}
	if !addr.IP.IsLoopback() && !addr.IP.IsPrivate() && !(addr.IP.To4() == nil && addr.IP.IsLinkLocalUnicast()) {
		slog.Error("refusing to bind a public address: the protocol is unauthenticated", "addr", addr.String())
		os.Exit(2)
	}
	c, err := net.ListenUDP("udp", addr)
	if err != nil {
		slog.Error("listen", "err", err)
		os.Exit(1)
	}
	slog.Info("dvxvocoder listening", "addr", c.LocalAddr().String(), "mode", *mode)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM)
	go func() { <-sig; c.Close() }()
	buf := make([]byte, 2048)
	for {
		n, ra, err := c.ReadFromUDP(buf)
		if err != nil {
			return
		}
		if r := s.handle(buf[:n], ra.IP); r != nil {
			c.WriteToUDP(r, ra)
		}
	}
}
