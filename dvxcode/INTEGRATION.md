# dvxcode in dvhub-gateway (staged, not wired in)

Self-contained Go module (`github.com/2E0LXY/dvxcode`). **Not imported** by the
gateway: root `go build/test/vet ./...` ignore it, and the gateway's fail-closed
hardware-AMBE policy is unchanged.

| Item | State |
|---|---|
| Root module, `gateway.go`, dashboard, `deploy/`, existing workflows | Untouched |
| CI | `.github/workflows/dvxcode.yml`, path-filtered to `dvxcode/**` |
| Golden vectors | Generated in CI from pinned mbelib/dsd/MMDVMHost commits |

## Integration options (when ready)

| Option | Effort | Notes |
|---|---|---|
| Run `dvxbridge` as its own systemd service | Low | `deploy/dvxbridge.ini`, `deploy/dvxbridge.service`; HomeBrew + DExtra |
| Import `xcode`/`ambe`/`mbe` into the gateway | Medium | `replace` directive or `go.work`; parametric D-STAR⇄AMBE+2 beside the DV30 pool |
| DV30 ground truth for D-STAR | Medium | Pitch-sweep calibration of the D-STAR pitch/V/UV tables (README "Known limits") |

Policy note: the gateway README states "no synthetic AMBE fallback". dvxcode
never synthesises PCM; it re-quantises decoded MBE parameters closed-loop.
Decide whether that meets the policy before wiring it in.

## Optional PCM codec backend (`vocoder`)

`vocoder/` wraps the third-party [dmr-vocoder](https://github.com/va3bpf/dmr-vocoder)
C library (AMBE+2 and D-STAR encoder/decoder, 8 kHz PCM, 9-byte frames). It is
**not vendored** and is compiled only with `-tags dmrvocoder`; without the tag
it returns `ErrUnavailable` and CI is unaffected.

| Path | Use |
|---|---|
| DMR / YSF / NXDN (all AMBE+2) | No transcode needed; re-frame only |
| D-STAR ⇄ DMR family | `xcode` (parameter domain, no PCM) |
| P25 IMBE, M17 Codec 2, AllStar/EchoLink PCM ⇄ AMBE+2 | `vocoder` (PCM unavoidable) |

Licence: BSD-style with a no-commercial-use clause; AMBE is DVSI patented
technology. Build and install on the host (`gcc -shared -fPIC` over
`c/ambe/*.c` to `libambe.so`), then
`CGO_CFLAGS=-I<dir> CGO_LDFLAGS=-L<dir> go build -tags dmrvocoder ./...`.
Policy: the gateway's "no synthetic AMBE fallback" rule needs an explicit
decision before the gateway calls this backend.

### `dvxvocoder`: software drop-in for the DV30 service

`cmd/dvxvocoder` (tag `dmrvocoder`) speaks the same UDP protocol as
`ambe-server` (0x61 encode, 0x63 decode, 0x70 health), so every gateway path
that uses the vocoder broker (DMR, YSF, NXDN, P25 and AllStar legs) can use it
by listing its address in `/etc/dvhub/vocoder-targets.txt`. It binds loopback or
private addresses only, enforces a source allowlist, keeps one encoder and one decoder (the gateway's channel byte is a rolling request id, not a stream id), restarts them after a 400 ms idle gap and primes the encoder so each request gets one reply (20 ms lag).
Unit: `deploy/dvxvocoder.service`. Health reports the product as software.
