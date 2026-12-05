package warp

import (
	"net"
	"strings"
	"sync"
	"syscall"
	"time"
)

func shouldProtectAddress(address string) bool {
	if address != "" {
		if host, _, err := net.SplitHostPort(address); err == nil {
			if ip := net.ParseIP(strings.TrimSpace(host)); ip != nil && ip.IsLoopback() {
				return false
			}
		}
	}
	return true
}

// ProtectControl 适配 net.ListenConfig.Control / mihomo DefaultSocketHook 签名，
// 让所有非回环 socket 在创建那一刻就被 VpnService.protect 排除出系统 VPN。
// 回环地址（127.0.0.1 / ::1）跳过 protect，确保本地代理与内核 API 不受影响。
func ProtectControl(_, address string, c syscall.RawConn) error {
	if !shouldProtectAddress(address) {
		return nil
	}
	return protectControl(c)
}

func protectControlFn(network, address string, c syscall.RawConn) error {
	return ProtectControl(network, address, c)
}

// socketProtector keeps one socket out of the VPN.
//
// It is the single most important Android-specific hook in this package: with
// the system VPN up, every packet the phone sends is routed into our own tun,
// including the encrypted UDP the tunnel uses to reach Cloudflare. Without
// exclude-the-tunnel-socket (VpnService.protect) the tunnel swallows its own
// transport and nothing can ever pass - the phone shows the VPN key, the app
// shows "connected", and no page loads.
//
// The engine injects the Android implementation; on desktop it stays nil and
// every call is a no-op.
type socketProtector interface {
	Protect(fd int) bool
}

var (
	protectMu sync.RWMutex
	protector socketProtector
)

// SetProtector installs (or with nil clears) the platform hook.
//
// Exported for the engine package, which adapts its gomobile-bound Protector
// interface to this one. The parameter type stays unexported on purpose: nothing
// outside this package should be able to name it, and Go lets a caller pass any
// value that satisfies it without naming it.
func SetProtector(p socketProtector) {
	protectMu.Lock()
	protector = p
	protectMu.Unlock()
}

func currentProtector() socketProtector {
	protectMu.RLock()
	defer protectMu.RUnlock()
	return protector
}

// ProtectedDialer returns a dialer whose every socket is excluded from the
// system VPN via VpnService.protect (a plain dialer on desktop). Subscription
// mode uses it to fetch subscription URLs while the VPN is already up: without
// protect the request would be routed straight back into our own tun.
func ProtectedDialer() *net.Dialer {
	return &net.Dialer{Timeout: 30 * time.Second, Control: protectControlFn}
}
