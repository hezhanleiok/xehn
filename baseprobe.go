package main

import (
	"context"
	"fmt"
	"time"
)

// probeBaseEndpoint proves a WARP base endpoint actually carries traffic.
//
// A dead WireGuard / AWG / MASQUE endpoint still "starts": the userspace tunnel
// comes up with no error, mihomo reports it healthy, WaitReady returns nil. But
// every dial through it dies — so an OpenVPN exit riding on it fails its
// handshake, the connect blames the relay, and the whole candidate list is spent
// on a base that was never going to work. Measured on the user's machine: the
// cached endpoint returned HTTP 502 for every request while the same relay
// carried 572 KB/s in subscription mode.
//
// The check is deliberately cheap: one throwaway core on private ports, one
// TCP dial through its SOCKS port. It runs only after a candidate already
// failed, so a healthy connect pays nothing.
//
// It must dial, not fetch. The first request on a fresh core is also the one
// that completes the tunnel's own handshake, and mihomo's inbound gives up on a
// dial after 5s while a cold AWG handshake measures 7.18s at worst. An HTTP
// request therefore reported 502 on healthy endpoints — every one of five, on a
// machine whose session had just carried traffic through the first of them —
// and the connect then blacklisted the lot with markEndpointDead. A SOCKS dial
// with its own deadline and a retry is what the underlay probe already does for
// exactly this reason.
func probeBaseEndpoint(ctx context.Context, o options, ce cachedEndpoint, run protoRun) error {
	var buildErr error
	err := withTempCore(ctx, "基础端点自检", func(mixedPort, apiPort int) []byte {
		cfg, e := probeCarrierOnlyConfig(o, ce, run, mixedPort, apiPort)
		if e != nil {
			buildErr = e
		}
		return cfg
	}, func(mixedPort, _ int) error {
		var last error
		for attempt := 0; attempt < 3; attempt++ {
			// IP literal, not a name: the tunnel is seconds old and its DNS is
			// not up yet, so a hostname would test resolution instead of
			// forwarding.
			conn, derr := socks5Dial(ctx, mixedPort, "1.1.1.1:80", 9*time.Second)
			if derr == nil {
				_ = conn.Close()
				return nil
			}
			last = derr
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		if last == nil {
			last = fmt.Errorf("无响应")
		}
		return fmt.Errorf("基础端点 %s 无法转发数据（%v）", ce.Endpoint, last)
	})
	if buildErr != nil {
		return buildErr
	}
	return err
}

// probeRelayThroughCarrier answers one question: can this relay's OpenVPN port
// be reached at all from the carrier that is currently up?
//
// Without it, an unreachable relay and a slow relay look identical to the
// connect: both fail the handshake after the full 32s window, six times over,
// because every base endpoint is tried against the same dead address. Measured
// on the user's machine, one such relay cost 44s per attempt and a pinned
// connect burned four and a half minutes before giving up.
//
// The check is one throwaway core plus a TCP connect through its SOCKS port —
// the same path the OpenVPN handshake takes, so it cannot disagree with it.
// Only reachability is judged: a relay that accepts the connection and then
// fails the OpenVPN exchange still gets its full handshake window.
func probeRelayThroughCarrier(ctx context.Context, o options, ce cachedEndpoint, run protoRun, relay string) error {
	var buildErr error
	err := withTempCore(ctx, "中继连通性自检", func(mixedPort, apiPort int) []byte {
		cfg, e := probeCarrierOnlyConfig(o, ce, run, mixedPort, apiPort)
		if e != nil {
			buildErr = e
		}
		return cfg
	}, func(mixedPort, _ int) error {
		var last error
		// Two rounds: the first SOCKS request on a fresh core is also the one
		// that completes the carrier's own handshake, so a single refusal is not
		// evidence (see the underlay probe's retry rule).
		for attempt := 0; attempt < 2; attempt++ {
			conn, derr := socks5Dial(ctx, mixedPort, relay, 8*time.Second)
			if derr == nil {
				_ = conn.Close()
				return nil
			}
			last = derr
			if ctx.Err() != nil {
				return ctx.Err()
			}
		}
		if last == nil {
			last = fmt.Errorf("无响应")
		}
		return fmt.Errorf("中继 %s 从底座拨不通（%v）", relay, last)
	})
	if buildErr != nil {
		return buildErr
	}
	return err
}
