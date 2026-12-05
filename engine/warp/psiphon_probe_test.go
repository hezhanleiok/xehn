package warp

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func startTestSOCKS5Proxy(t *testing.T, onConnect func()) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen socks5: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handleTestSOCKS5Conn(c, onConnect)
		}
	}()
	return ln.Addr().String()
}

func handleTestSOCKS5Conn(c net.Conn, onConnect func()) {
	defer c.Close()
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c, hdr); err != nil || hdr[0] != 0x05 {
		return
	}
	methods := make([]byte, int(hdr[1]))
	if _, err := io.ReadFull(c, methods); err != nil {
		return
	}
	if _, err := c.Write([]byte{0x05, 0x00}); err != nil {
		return
	}

	req := make([]byte, 4)
	if _, err := io.ReadFull(c, req); err != nil || req[0] != 0x05 || req[1] != 0x01 {
		return
	}
	var host string
	switch req[3] {
	case 0x01:
		addr := make([]byte, 4)
		if _, err := io.ReadFull(c, addr); err != nil {
			return
		}
		host = net.IP(addr).String()
	case 0x03:
		l := make([]byte, 1)
		if _, err := io.ReadFull(c, l); err != nil {
			return
		}
		dom := make([]byte, int(l[0]))
		if _, err := io.ReadFull(c, dom); err != nil {
			return
		}
		host = string(dom)
	case 0x04:
		addr := make([]byte, 16)
		if _, err := io.ReadFull(c, addr); err != nil {
			return
		}
		host = net.IP(addr).String()
	default:
		return
	}
	portBuf := make([]byte, 2)
	if _, err := io.ReadFull(c, portBuf); err != nil {
		return
	}
	port := binary.BigEndian.Uint16(portBuf)
	if onConnect != nil {
		onConnect()
	}

	up, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(int(port))), 2*time.Second)
	if err != nil {
		_, _ = c.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
		return
	}
	defer up.Close()
	if _, err := c.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	cp := func(dst io.Writer, src io.Reader) {
		_, _ = io.Copy(dst, src)
		done <- struct{}{}
	}
	go cp(up, c)
	go cp(c, up)
	<-done
}

func TestProbeExitViaSocksRoundTrip(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ip=203.0.113.88\nloc=SG\n")
	}))
	defer srv.Close()

	var connects atomic.Int32
	socksAddr := startTestSOCKS5Proxy(t, func() {
		connects.Add(1)
	})

	prev := socksProbeURLsOverride
	socksProbeURLsOverride = []string{srv.URL + "/cdn-cgi/trace"}
	t.Cleanup(func() { socksProbeURLsOverride = prev })

	ip, country, ok := ProbeExitViaSocks(context.Background(), socksAddr, 3*time.Second)
	if !ok {
		t.Fatalf("ProbeExitViaSocks should succeed through working SOCKS5 tunnel")
	}
	if ip != "203.0.113.88" || country != "SG" {
		t.Fatalf("unexpected probe result: ip=%q country=%q", ip, country)
	}
	if connects.Load() == 0 {
		t.Fatalf("expected request to traverse SOCKS5 proxy, got 0 connects")
	}
}

func TestProbeExitViaSocksErrorsAndFallback(t *testing.T) {
	if _, _, ok := ProbeExitViaSocks(context.Background(), "", time.Second); ok {
		t.Fatalf("empty socksAddr must return ok=false")
	}

	// Reserve and close a port so dial fails immediately.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := ln.Addr().String()
	_ = ln.Close()
	if _, _, ok := ProbeExitViaSocks(context.Background(), deadAddr, time.Second); ok {
		t.Fatalf("unreachable socks5 must return ok=false")
	}

	// First URL returns 503; second succeeds.
	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer badSrv.Close()
	goodSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"clientIp":"198.51.100.7","country":"JP"}`)
	}))
	defer goodSrv.Close()

	socksAddr := startTestSOCKS5Proxy(t, nil)
	prev := socksProbeURLsOverride
	socksProbeURLsOverride = []string{badSrv.URL, goodSrv.URL}
	t.Cleanup(func() { socksProbeURLsOverride = prev })

	ip, country, ok := ProbeExitViaSocks(context.Background(), socksAddr, 3*time.Second)
	if !ok || ip != "198.51.100.7" || country != "JP" {
		t.Fatalf("expected fallback URL to succeed: ok=%v ip=%q country=%q", ok, ip, country)
	}
}

func TestSessionPsiphonSocksAccessor(t *testing.T) {
	var nilSess *Session
	if got := nilSess.PsiphonSocks(); got != "" {
		t.Fatalf("nil session PsiphonSocks=%q, want empty", got)
	}
	if got := (&Session{}).PsiphonSocks(); got != "" {
		t.Fatalf("empty session PsiphonSocks=%q, want empty", got)
	}
	ex := &psiphonExit{}
	ex.socksPort.Store(41234)
	s := &Session{psiphon: ex}
	if got := s.PsiphonSocks(); got != "127.0.0.1:41234" {
		t.Fatalf("PsiphonSocks=%q, want 127.0.0.1:41234", got)
	}
}
