package main

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/xhwarp/warp-client/internal/core"
)

func TestWGAndAWGMihomoProxyEmitDefaultMTU(t *testing.T) {
	restoreAcct := saveTestAccountGlobals()
	defer restoreAcct()
	warpPrivateKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	warpPublicKey = "bmXOC+F1FxEMF9dyiK2H5/1SUtzH0JuVo51h2wPfgyo="
	warpAddress = "172.16.0.2/32"

	for _, proto := range []string{protoWG, protoAWG} {
		o := options{proto: proto, wgStackOK: true}
		p, err := mihomoProxy(o, "WARP", "162.159.192.1:2408", mustParseProto(proto), o.mtu, confDNSList(o))
		if err != nil {
			t.Fatalf("mihomoProxy(%s): %v", proto, err)
		}
		yaml := renderProxiesYAML([][]kv{p})
		if !strings.Contains(yaml, "mtu: 1280") {
			t.Fatalf("%s default proxy must emit mtu: 1280 to avoid PMTU fragmentation:\n%s", proto, yaml)
		}

		// Explicit MTU override must still be respected.
		oCustom := options{proto: proto, mtu: 1360, wgStackOK: true}
		pCustom, err := mihomoProxy(oCustom, "WARP", "162.159.192.1:2408", mustParseProto(proto), oCustom.mtu, nil)
		if err != nil {
			t.Fatalf("mihomoProxy(%s custom mtu): %v", proto, err)
		}
		if y2 := renderProxiesYAML([][]kv{pCustom}); !strings.Contains(y2, "mtu: 1360") {
			t.Fatalf("%s custom mtu 1360 not rendered:\n%s", proto, y2)
		}
	}

	if bin := os.Getenv("WARP_TEST_MIHOMO"); bin != "" {
		raw, err := renderClientConfig(options{mixedPort: 7890, apiPort: 9090, wgStackOK: true}, cachedEndpoint{Endpoint: "162.159.192.1:2408"}, mustParseProto(protoAWG))
		if err != nil {
			t.Fatalf("renderClientConfig: %v", err)
		}
		if err := core.TestConfig(bin, t.TempDir(), raw); err != nil {
			t.Fatalf("mihomo rejected AWG config with default mtu 1280: %v\n%s", err, string(raw))
		}
	}
}

func TestOpenVPNBatchProbeTuningAndChunking(t *testing.T) {
	if openVPNBatchTimeoutMS < 15000 {
		t.Fatalf("openVPNBatchTimeoutMS = %d, want >= 15000 to avoid false timeouts", openVPNBatchTimeoutMS)
	}
	if openVPNBatchHandshakeTO < 25 {
		t.Fatalf("openVPNBatchHandshakeTO = %d, want >= 25", openVPNBatchHandshakeTO)
	}
	if openVPNBatchMaxSize <= 0 || openVPNBatchMaxSize > 100 {
		t.Fatalf("openVPNBatchMaxSize = %d, want in 1..100", openVPNBatchMaxSize)
	}
	if openVPNBatchWarmupMS <= 5000 {
		t.Fatalf("openVPNBatchWarmupMS = %d, want > 5000ms for cold dial warmup", openVPNBatchWarmupMS)
	}

	// Verify chunking across > openVPNBatchMaxSize TCP nodes invokes BuildBatchYAML
	// in multiple waves of at most openVPNBatchMaxSize and marks UDP nodes up front.
	nodes := make([]ProbeNode, 0, openVPNBatchMaxSize+12)
	for i := 0; i < openVPNBatchMaxSize+10; i++ {
		nodes = append(nodes, ProbeNode{ID: "n", Region: "JP", Server: "203.0.113.7", Port: 443, Proto: "tcp", Profile: "x"})
	}
	nodes = append(nodes, ProbeNode{ID: "udp1", Region: "US", Server: "203.0.113.8", Port: 1194, Proto: "udp", Profile: "x"})

	var batchSizes []int
	cfg := DefaultProbeConfig()
	cfg.CoreBin = "nonexistent-mihomo-bin"
	cfg.WorkDir = t.TempDir()
	cfg.BuildBatchYAML = func(batch []ProbeNode, mixedPort, apiPort int) ([]byte, string, map[string]int, error) {
		batchSizes = append(batchSizes, len(batch))
		m := make(map[string]int, len(batch))
		for i := range batch {
			m[batch[i].ID] = i
		}
		return []byte("mixed-port: 0\n"), "WARP-FRONT", m, nil
	}
	out := RunOpenVPNProbe(context.Background(), cfg, nodes)
	if len(out) != len(nodes) {
		t.Fatalf("outcomes len = %d, want %d", len(out), len(nodes))
	}
	if out[len(nodes)-1].Stage != "handshake" || !strings.Contains(out[len(nodes)-1].Err.Error(), "UDP") {
		t.Fatalf("UDP node should fail fast before batch waves, got %+v", out[len(nodes)-1])
	}
	if len(batchSizes) != 2 || batchSizes[0] != openVPNBatchMaxSize || batchSizes[1] != 10 {
		t.Fatalf("expected 2 waves [%d, 10], got %v", openVPNBatchMaxSize, batchSizes)
	}
}

func saveTestAccountGlobals() func() {
	priv, pub, addr, v6, macct := warpPrivateKey, warpPublicKey, warpAddress, warpAddressV6, masqueAcct
	return func() {
		warpPrivateKey, warpPublicKey, warpAddress, warpAddressV6, masqueAcct = priv, pub, addr, v6, macct
	}
}
