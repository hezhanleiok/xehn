package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/xhwarp/warp-client/internal/core"
)

func TestTUNMixedStackAndIPv4KeepsLeakGuardAddresses(t *testing.T) {
	v4Opts := options{mixedPort: 7890, apiPort: 9090, mtu: 1280, tunMode: true, family: famV4}
	ce := cachedEndpoint{Endpoint: "162.159.192.1:2408"}
	run := protoRun{kind: kindWG, name: protoWG}

	raw, err := renderClientConfig(v4Opts, ce, run)
	if err != nil {
		t.Fatalf("render v4 TUN: %v", err)
	}
	yaml := string(raw)
	if !strings.Contains(yaml, "stack: mixed") {
		t.Fatalf("expected TUN stack: mixed:\n%s", yaml)
	}
	if !strings.Contains(yaml, "inet4-address:") || !strings.Contains(yaml, "inet6-address:") {
		t.Fatalf("expected both inet4-address and inet6-address for IPv6 route guard:\n%s", yaml)
	}

	if bin := os.Getenv("WARP_TEST_MIHOMO"); bin != "" {
		if err := core.TestConfig(bin, t.TempDir(), raw); err != nil {
			t.Fatalf("mihomo rejected v4 mixed TUN config: %v\n%s", err, yaml)
		}
	}
}

func TestSubscriptionFrontsRespectsPinAndAuto(t *testing.T) {
	proxies := []ProxySpec{
		{Name: "Pinned", Type: "ss", DelayMS: 320},
		{Name: "Fastest", Type: "ss", DelayMS: 45},
		{Name: "Mid", Type: "ss", DelayMS: 120},
	}

	pinnedSet := clientSettings{
		ConnMode:      "subscription",
		SubAutoSelect: false,
		ActiveProxy:   "Pinned",
		CustomProxies: proxies,
	}
	gotPinned := subscriptionFronts(pinnedSet)
	if len(gotPinned) != 1 || gotPinned[0] != "Pinned" {
		t.Fatalf("pinned mode must return strictly [Pinned], got %v", gotPinned)
	}

	autoSet := clientSettings{
		ConnMode:      "subscription",
		SubAutoSelect: true,
		ActiveProxy:   "Pinned",
		CustomProxies: proxies,
	}
	gotAuto := subscriptionFronts(autoSet)
	if len(gotAuto) == 0 || gotAuto[0] != "Fastest" {
		t.Fatalf("auto mode must put Fastest first, got %v", gotAuto)
	}
}

func TestMasqueProxyUsesDoHANDTimeout10(t *testing.T) {
	prev := masqueAcct
	defer func() { masqueAcct = prev }()
	masqueAcct = &masqueAccount{
		PrivateKey:    "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",
		PeerPublicKey: "-----BEGIN PUBLIC KEY-----\nAAAA\n-----END PUBLIC KEY-----\n",
		IPv4:          "172.16.0.2",
	}
	run := mustParseProto(protoMASQUE)
	o := options{}
	p, err := mihomoProxy(o, "MASQUE H3 WARP", "162.159.198.1:443", run, 0, confDNSList(o))
	if err != nil {
		t.Fatalf("mihomoProxy: %v", err)
	}
	yaml := renderProxiesYAML([][]kv{p})
	if !strings.Contains(yaml, "https://1.1.1.1/dns-query") {
		t.Fatalf("expected DoH resolver on masque proxy:\n%s", yaml)
	}
	if !strings.Contains(yaml, "handshake-timeout: 10") {
		t.Fatalf("expected handshake-timeout: 10 on masque proxy:\n%s", yaml)
	}
}

func TestProbeOneSourceExtractsTraceLoc(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("fl=12f\nip=172.237.81.248\nloc=SG\ncolo=SIN\n"))
	}))
	defer srv.Close()

	res := probeOneSource(srv.Client(), srv.URL, 2*time.Second)
	if !res.reachable || res.state.ExitIP != "172.237.81.248" || res.state.Country != "SG" || res.state.Colo != "SIN" {
		t.Fatalf("unexpected trace parse result: %+v", res)
	}
}
