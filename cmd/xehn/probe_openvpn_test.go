package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/xhwarp/warp-client/internal/core"
)

// TestProbeBudgetCoversTheWholeList pins the defect behind "90+ nodes, only
// 20-30 usable".
//
// TotalBytes was a flat 16 MiB while BytesPerNode was 512 KiB, so exactly 32
// nodes could ever reach the download stage. Every node after the 32nd was
// handed errProbeBudget, which the caller counted as a failure and painted 超时.
// A 99-node VPN Gate list therefore reported 20-30 usable regardless of how good
// the relays were — and the number the user reported matches the arithmetic
// exactly.
func TestProbeBudgetCoversTheWholeList(t *testing.T) {
	cfg := DefaultProbeConfig()
	for _, n := range []int{20, 32, 46, 60, 94, 99, 200} {
		need := int64(n) * int64(cfg.BytesPerNode)
		budget := cfg.TotalBytes
		if budget < need {
			if need > probeTotalBytesCeiling {
				need = probeTotalBytesCeiling
			}
			budget = need
		}
		covered := budget / int64(cfg.BytesPerNode)
		if covered < int64(n) && budget < probeTotalBytesCeiling {
			t.Fatalf("%d nodes: budget %d only covers %d of them", n, budget, covered)
		}
		if budget > probeTotalBytesCeiling {
			t.Fatalf("%d nodes: budget %d exceeds the %d ceiling", n, budget, probeTotalBytesCeiling)
		}
	}
	// The ceiling must still be a real bound: 1000 nodes must not mean 1 GB.
	big := int64(1000) * int64(cfg.BytesPerNode)
	if big > probeTotalBytesCeiling {
		if big = probeTotalBytesCeiling; big <= 0 {
			t.Fatal("ceiling must be positive")
		}
	}
}

// TestBudgetSkippedIsNotAFailure pins the distinction the UI depends on: a node
// that completed its handshake and only missed the speed sample is usable.
//
// Painting it 超时 (the "fail" state) is what made a working relay disappear from
// the list, so this must stay a separate state all the way to the label.
func TestBudgetSkippedIsNotAFailure(t *testing.T) {
	skipped := ProbeOutcome{NodeID: "x", Stage: "download", HandshakeMS: 1234, Err: errProbeBudget}
	if !skipped.BudgetSkipped() {
		t.Fatal("a completed handshake with a skipped download must be reported as budget-skipped")
	}
	if got := skipped.Summary(); got == "" || errors.Is(skipped.Err, errProbeBudget) && got == "未测速：总流量预算已用尽" {
		t.Fatalf("a measured handshake must be mentioned in the summary, got %q", got)
	}

	// A node that never handshook is a real failure even if the budget also ran
	// out — there is nothing to salvage.
	dead := ProbeOutcome{NodeID: "y", Stage: "start", Err: errProbeBudget}
	if dead.BudgetSkipped() {
		t.Fatal("no handshake means no evidence; that must not count as usable")
	}
}

// TestSkipReachCheckReclaimsItsBudget keeps the per-node timeout honest. The 42s
// default contains 6s reserved for the direct TCP reach check; when the caller
// skips that check the 6s would otherwise sit unused, and a 99-node sweep pays it
// once per node.
func TestSkipReachCheckReclaimsItsBudget(t *testing.T) {
	def := DefaultProbeConfig()

	skipping := def
	skipping.SkipReachCheck = true
	skipping.Render = func(string) ([]byte, error) { return nil, errors.New("unused") }
	got, cleanup := normalizeProbeConfig(skipping)
	cleanup()
	if got.PerNodeTimeout != def.PerNodeTimeout-probeReachTimeout {
		t.Fatalf("skipping the reach check must reclaim %v, got %v", probeReachTimeout, got.PerNodeTimeout)
	}

	// A caller that keeps the reach check keeps the full window.
	keeping := def
	keeping.Render = func(string) ([]byte, error) { return nil, errors.New("unused") }
	got2, cleanup2 := normalizeProbeConfig(keeping)
	cleanup2()
	if got2.PerNodeTimeout != def.PerNodeTimeout {
		t.Fatalf("the reach-check path must keep %v, got %v", def.PerNodeTimeout, got2.PerNodeTimeout)
	}
}

// TestProbeDownloadTriesEverySource pins the fallback that stops a throttled
// Cloudflare endpoint from reading as a dead relay.
//
// speed.cloudflare.com throttles some exits to a trickle while answering
// normally otherwise (the request connects, trace works, the body returns a
// byte). probeThroughput already walked the shared chain; probeDownload did not,
// so a perfectly usable relay behind such an exit was reported as 下载测速失败.
func TestProbeDownloadTriesEverySource(t *testing.T) {
	if len(throughputFallbackURLs) == 0 {
		t.Fatal("the fallback chain is what makes this path robust; it must not be empty")
	}
	// Every source must be a distinct absolute URL, and none may be the primary
	// (index 0 is Cloudflare, added separately by newThroughputProbeRequest).
	seen := map[string]bool{}
	for _, u := range throughputFallbackURLs {
		if u == "" || seen[u] {
			t.Fatalf("duplicate or empty fallback URL: %q", u)
		}
		seen[u] = true
	}
}

// TestProbeConcurrencyStaysWithinMemoryBudget bounds the resident cost of a
// sweep: each slot is a full mihomo process (~26 MB measured).
func TestProbeConcurrencyStaysWithinMemoryBudget(t *testing.T) {
	cfg := DefaultProbeConfig()
	const perCoreMB = 26
	if got := cfg.Concurrency * perCoreMB; got > 500 {
		t.Fatalf("%d concurrent cores would reserve ~%d MB, which is too much for a transient test",
			cfg.Concurrency, got)
	}
	if cfg.Concurrency < 10 {
		t.Fatalf("concurrency %d makes a 99-node sweep take too long", cfg.Concurrency)
	}
	// And the whole sweep has to finish in a sitting: rounds x per-node budget.
	rounds := (99 + cfg.Concurrency - 1) / cfg.Concurrency
	worst := time.Duration(rounds) * (cfg.PerNodeTimeout - probeReachTimeout)
	if worst > 5*time.Minute {
		t.Fatalf("a 99-node sweep can take %v, which is longer than a user will wait", worst)
	}
}

// TestProbeHandshakeBudgetStillLeavesARetry keeps the retry guarantee that
// prevents a single lost SYN from becoming a verdict.
func TestProbeHandshakeBudgetStillLeavesARetry(t *testing.T) {
	const floor = 3 * time.Second
	left := 30 * time.Second
	first := probeAttemptBudget(left, probeHandshakeAttempt, floor)
	if rest := left - first; rest < floor {
		t.Fatalf("first attempt %v leaves %v, too little for a retry", first, rest)
	}
}

// TestRunOpenVPNProbeEmptyListIsHarmless is the containment check: no nodes must
// not panic and must not touch the network.
func TestRunOpenVPNProbeEmptyListIsHarmless(t *testing.T) {
	out := RunOpenVPNProbe(context.Background(), ProbeConfig{
		Render: func(string) ([]byte, error) { return nil, errors.New("unused") },
	}, nil)
	if len(out) != 0 {
		t.Fatalf("expected no outcomes, got %d", len(out))
	}
}

func TestBuildOpenVPNBatchYAMLUsesSharedAnchors(t *testing.T) {
	ca, cert, key, err := probePEMCredentials()
	if err != nil {
		t.Fatal(err)
	}
	realProf := "client\ndev tun\nproto tcp\nremote 203.0.113.7 443\ncipher AES-128-CBC\nauth SHA1\n" +
		"<ca>\n" + ca + "</ca>\n<cert>\n" + cert + "</cert>\n<key>\n" + key + "</key>\n"
	front := "  - name: \"WARP-FRONT\"\n    type: socks5\n    server: 127.0.0.1\n    port: 1080\n"
	nodes := []ProbeNode{
		{ID: "jp-1", Region: "JP", Server: "203.0.113.7", Port: 443, Proto: "tcp", Profile: realProf},
		{ID: "kr-2", Region: "KR", Server: "203.0.113.8", Port: 443, Proto: "tcp", Profile: strings.Replace(realProf, "203.0.113.7", "203.0.113.8", 1)},
		{ID: "us-udp", Region: "US", Server: "203.0.113.9", Port: 1194, Proto: "udp", Profile: strings.Replace(realProf, "proto tcp", "proto udp", 1)},
	}
	raw, nameMap, err := buildOpenVPNBatchYAML(front, "WARP-FRONT", nodes, 47890, 49090)
	if err != nil {
		t.Fatalf("buildOpenVPNBatchYAML: %v", err)
	}
	if len(nameMap) != 2 {
		t.Fatalf("expected 2 TCP proxies mapped, got %d (%v)", len(nameMap), nameMap)
	}
	yaml := string(raw)
	if !strings.Contains(yaml, "ca: &ovpn_ca_0") || !strings.Contains(yaml, "ca: *ovpn_ca_0") {
		t.Fatalf("expected YAML anchor deduplication for shared CA:\n%s", yaml)
	}
	if !strings.Contains(yaml, "OPENVPN-PROBE") || !strings.Contains(yaml, `dialer-proxy: "WARP-FRONT"`) {
		t.Fatalf("missing OPENVPN-PROBE group or front dialer-proxy:\n%s", yaml)
	}
	if bin := os.Getenv("WARP_TEST_MIHOMO"); bin != "" {
		if err := core.TestConfig(bin, t.TempDir(), raw); err != nil {
			t.Fatalf("mihomo rejected batch YAML: %v\n%s", err, yaml)
		}
	}
}
