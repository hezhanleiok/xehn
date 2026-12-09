package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestNoBuiltInAccountOrPrivateKeys(t *testing.T) {
	if warpPrivateKey != "" {
		t.Fatalf("warpPrivateKey must default to empty (no bundled account), got len=%d", len(warpPrivateKey))
	}
	if warpAddressV6 != "" {
		t.Fatalf("warpAddressV6 must default to empty (no bundled IPv6), got %q", warpAddressV6)
	}
	if masqueAcct != nil {
		t.Fatalf("masqueAcct must default to nil, got %+v", masqueAcct)
	}
	if err := validateAccountFor(options{}); err == nil {
		t.Fatal("validateAccountFor should reject connecting when no account has been registered")
	}

	prevKey, prevV6, prevMasque := warpPrivateKey, warpAddressV6, masqueAcct
	defer func() { warpPrivateKey, warpAddressV6, masqueAcct = prevKey, prevV6, prevMasque }()
	warpPrivateKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	warpAddressV6 = "2001:db8::1"
	masqueAcct = &masqueAccount{PrivateKey: "k", PeerPublicKey: "p", IPv4: "172.16.0.2", IPv6: ""}
	if err := validateAccountFor(options{proto: protoMASQUEH2, family: famV6}); err == nil {
		t.Fatal("validateAccountFor should reject MASQUE IPv6 when account has no masque IPv6 address")
	}
}

func TestIPv6RenderingAndDoHBrackets(t *testing.T) {
	privDER, pubDER, err := genECKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	prevKey, prevV6, prevMasque := warpPrivateKey, warpAddressV6, masqueAcct
	warpPrivateKey = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA="
	warpAddressV6 = "2001:db8::2"
	masqueAcct = &masqueAccount{
		PrivateKey:    base64.StdEncoding.EncodeToString(privDER),
		PeerPublicKey: pubPEM,
		IPv4:          "172.16.0.2",
		IPv6:          "2001:db8::3",
	}
	defer func() { warpPrivateKey, warpAddressV6, masqueAcct = prevKey, prevV6, prevMasque }()

	if got := foreignDoH(options{family: famV6, dns: "223.5.5.5"}, "WARP"); got != "https://[2606:4700:4700::1111]/dns-query#WARP" {
		t.Fatalf("foreignDoH(v6 fallback) = %q, want bracketed Cloudflare v6 DoH", got)
	}
	if got := foreignDoH(options{family: famV6}, "WARP"); got != "https://[2606:4700:4700::1111]/dns-query#WARP" {
		t.Fatalf("foreignDoH(v6 default) = %q, want bracketed DoH", got)
	}

	for _, fam := range []string{famV6, famBoth} {
		opts := options{
			mixedPort: 7890,
			apiPort:   9090,
			family:    fam,
			proxyMode: modeBypass,
			dnsLeak:   true,
			wgStackOK: true,
		}
		b, err := renderClientConfig(opts, cachedEndpoint{Endpoint: "162.159.192.1:2408"}, mustParseProto(protoAWG))
		if err != nil {
			t.Fatalf("renderClientConfig(%s): %v", fam, err)
		}
		cfg := string(b)
		for _, want := range []string{"ipv6: true", "ip-version: ipv6-prefer"} {
			if !strings.Contains(cfg, want) {
				t.Fatalf("config(%s) missing %q:\n%s", fam, want, cfg)
			}
		}
		if fam == famV6 {
			if !strings.Contains(cfg, "https://[2606:4700:4700::1111]/dns-query#WARP") {
				t.Fatalf("v6 config missing bracketed IPv6 DoH:\n%s", cfg)
			}
			if !strings.Contains(cfg, "IP-CIDR6,2606:4700:4700::1111/128,WARP") {
				t.Fatalf("v6 config missing IP-CIDR6 rule for DoH server:\n%s", cfg)
			}
		}
		validateConfigWithCoreIfPresent(t, cfg)
	}

	mOpts := options{mixedPort: 7890, apiPort: 9090, family: famV6, dnsLeak: true, proxyMode: modeCustom}
	mb, err := renderClientConfig(mOpts, cachedEndpoint{Endpoint: "162.159.198.2:443"}, mustParseProto(protoMASQUEH2))
	if err != nil {
		t.Fatalf("renderClientConfig(masque-h2 v6): %v", err)
	}
	mCfg := string(mb)
	for _, want := range []string{"ip-version: ipv6-prefer", "https://[2606:4700:4700::1111]/dns-query#WARP", "IP-CIDR6,2606:4700:4700::1111/128,WARP"} {
		if !strings.Contains(mCfg, want) {
			t.Fatalf("masque-h2 v6 missing %q:\n%s", want, mCfg)
		}
	}
	validateConfigWithCoreIfPresent(t, mCfg)
}

func TestDistinctExitIPv6(t *testing.T) {
	if got := distinctExitIPv6(clientState{ExitIP: "2a09::1", ExitIPv6: "2a09::1"}); got != "" {
		t.Fatalf("same v6 exit should not duplicate: got %q", got)
	}
	if got := distinctExitIPv6(clientState{ExitIP: "104.28.1.1", ExitIPv6: "2a09::1"}); got != "2a09::1" {
		t.Fatalf("dual-stack v6 exit = %q, want 2a09::1", got)
	}
}

func TestPsiphonUsesInPortNotInTypeSocks(t *testing.T) {
	t.Run("mode A", func(t *testing.T) {
		opts := options{
			mixedPort:        7890,
			apiPort:          9090,
			psiphonMode:      true,
			psiphonSocksPort: 43721,
			proxyMode:        modeBypass,
			dnsLeak:          true,
			tunMode:          true,
			tunDevice:        "XEHN-test",
		}
		b, err := renderClientConfig(opts, cachedEndpoint{Endpoint: "162.159.192.1:2408"}, protoRun{kind: kindWG, name: protoWG})
		if err != nil {
			t.Fatalf("renderClientConfig: %v", err)
		}
		cfg := string(b)
		if strings.Contains(cfg, "IN-TYPE,SOCKS") {
			t.Fatalf("mode A must not emit broad IN-TYPE,SOCKS rule:\n%s", cfg)
		}
		if !strings.Contains(cfg, "IN-PORT,7891,WARP") {
			t.Fatalf("mode A missing IN-PORT,7891,WARP rule:\n%s", cfg)
		}
		validateConfigWithCoreIfPresent(t, cfg)
	})

	t.Run("mode C subscription", func(t *testing.T) {
		opts := options{
			connMode:         "subscription",
			confType:         confTypeMihomo,
			mixedPort:        7890,
			apiPort:          9090,
			psiphonMode:      true,
			psiphonSocksPort: 43721,
			proxyMode:        modeCustom,
			dnsLeak:          true,
			tunMode:          true,
			tunDevice:        "XEHN-test",
			activeProxy:      "node-a",
			customProxies: []ProxySpec{{
				Name: "node-a",
				Type: "ss",
				Fields: map[string]any{
					"server":   "198.51.100.1",
					"port":     443,
					"cipher":   "aes-128-gcm",
					"password": "secret",
				},
			}},
		}
		b, err := renderSubscriptionConfig(opts)
		if err != nil {
			t.Fatalf("renderSubscriptionConfig: %v", err)
		}
		cfg := string(b)
		if strings.Contains(cfg, "IN-TYPE,SOCKS") {
			t.Fatalf("mode C must not emit broad IN-TYPE,SOCKS rule:\n%s", cfg)
		}
		for _, want := range []string{
			"find-process-mode: always",
			"IN-PORT,7891,SUB-BASE",
		} {
			if !strings.Contains(cfg, want) {
				t.Fatalf("mode C config missing %q:\n%s", want, cfg)
			}
		}
		validateConfigWithCoreIfPresent(t, cfg)
	})
}

func TestBuildPsiphonConfigDeduplicatesUpstreamKey(t *testing.T) {
	basePath := filepath.Join(t.TempDir(), "client.config")
	raw := `{"SponsorId":"abc","PropagationChannelId":"def","UpstreamProxyUrl":"socks5://127.0.0.1:53886","UpstreamProxyURL":"socks5://127.0.0.1:53886"}`
	if err := os.WriteFile(basePath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := buildPsiphonConfig(psiphonLaunch{
		BaseConfigPath: basePath,
		DataDir:        t.TempDir(),
		Upstream:       "socks5://127.0.0.1:7891",
		SocksPort:      43721,
	})
	if err != nil {
		t.Fatalf("buildPsiphonConfig: %v", err)
	}
	if _, legacyExists := cfg["UpstreamProxyUrl"]; legacyExists {
		t.Fatalf("legacy UpstreamProxyUrl key should be removed: %+v", cfg)
	}
	if got, _ := cfg["UpstreamProxyURL"].(string); got != "socks5://127.0.0.1:7891" {
		t.Fatalf("UpstreamProxyURL = %q, want socks5://127.0.0.1:7891", got)
	}
	encoded, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if _, dup := decoded["UpstreamProxyUrl"]; dup {
		t.Fatalf("marshaled config still has duplicate key: %s", string(encoded))
	}
}

func TestDNSServerRulesPinDoHAndBootstrapAndTunSniffer(t *testing.T) {
	opts := options{
		mixedPort: 7890,
		apiPort:   9090,
		proxyMode: modeBlacklist,
		dns:       "https://dns.google/dns-query, tls://1.1.1.1:853",
		dnsLeak:   true,
		tunMode:   true,
		tunDevice: "XEHN-test",
	}
	b, err := renderClientConfig(opts, cachedEndpoint{Endpoint: "162.159.192.1:2408"}, protoRun{kind: kindWG, name: protoWG})
	if err != nil {
		t.Fatalf("renderClientConfig: %v", err)
	}
	cfg := string(b)
	for _, want := range []string{
		"default-nameserver:",
		"DOMAIN,dns.google,WARP",
		"IP-CIDR,1.1.1.1/32,WARP",
		"sniffer:\n  enable: true",
		"override-destination: false",
	} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("config missing %q:\n%s", want, cfg)
		}
	}
	validateConfigWithCoreIfPresent(t, cfg)

	bypassRules := strings.Join(dnsServerRules(options{
		proxyMode: modeBypass,
		dns:       "https://dns.alidns.com/dns-query, https://dns.google/dns-query",
		dnsLeak:   true,
	}, "WARP"), "\n")
	if !strings.Contains(bypassRules, "DOMAIN,dns.alidns.com,DIRECT") {
		t.Fatalf("domestic DoH host should go DIRECT in bypass mode:\n%s", bypassRules)
	}
	if !strings.Contains(bypassRules, "DOMAIN,dns.google,WARP") {
		t.Fatalf("foreign DoH host must stay pinned to egress:\n%s", bypassRules)
	}
}

func TestCloudflareSpeedRequestIncludesReferer(t *testing.T) {
	req, err := newCloudflareSpeedRequest(1024)
	if err != nil {
		t.Fatalf("newCloudflareSpeedRequest: %v", err)
	}
	if got := req.Header.Get("Referer"); got != metaReferer {
		t.Fatalf("Referer = %q, want %q", got, metaReferer)
	}
}

func TestOpenVPNAndWGDefaultMTUAndTuning(t *testing.T) {
	if got := nestedOpenVPNMTU(0); got != 1160 {
		t.Fatalf("nestedOpenVPNMTU(0) = %d, want 1160", got)
	}
	if got := nestedOpenVPNMTU(1408); got != 1288 {
		t.Fatalf("nestedOpenVPNMTU(1408) = %d, want 1288", got)
	}

	// OpenVPN UDP over WARP/subscription uses the nested OpenVPN MTU budget.
	ovpnUDP := strings.Replace(testOVPNProfile, "proto tcp", "proto udp", 1)
	prof, err := parseOVPNProfile(ovpnUDP)
	if err != nil {
		t.Fatal(err)
	}
	out := renderProxiesYAML([][]kv{mihomoOpenVPNProxy(prof, nestedOpenVPNMTU(0))})
	if !strings.Contains(out, "mtu: 1160") {
		t.Fatalf("OpenVPN UDP relay should receive nestedOpenVPNMTU 1160:\n%s", out)
	}

	// Legacy core fallback: wgStackOK=false keeps ip-stack omitted.
	legacy, err := renderClientConfig(options{mixedPort: 7890, apiPort: 9090},
		cachedEndpoint{Endpoint: "162.159.192.1:2408"}, protoRun{kind: kindWG, name: protoWG})
	if err != nil {
		t.Fatalf("legacy render: %v", err)
	}
	if strings.Contains(string(legacy), "ip-stack:") {
		t.Fatalf("legacy wg render unexpectedly emitted ip-stack:\n%s", string(legacy))
	}

	// Capable core: wgStackOK=true emits ip-stack with mips + bbr on WG/AWG/WWarp.
	opts := options{mixedPort: 7890, apiPort: 9090, wgStackOK: true}
	for _, proto := range []string{protoAWG, protoWWarp} {
		cfgBytes, err := renderClientConfig(opts, cachedEndpoint{Endpoint: "162.159.192.1:2408"}, mustParseProto(proto))
		if err != nil {
			t.Fatalf("wg bbr render (%s): %v", proto, err)
		}
		cfg := string(cfgBytes)
		for _, want := range []string{"ip-stack:", "mode: mips", "congestion-controller: bbr"} {
			if !strings.Contains(cfg, want) {
				t.Fatalf("wg render (%s) missing %q:\n%s", proto, want, cfg)
			}
		}
		validateConfigWithCoreIfPresent(t, cfg)
	}

	bin := filepath.Join("core", "mihomo.exe")
	if _, err := os.Stat(bin); err == nil {
		resetTuningCacheForTest()
		resolved := options{}
		resolveTuning(&resolved, bin, t.TempDir())
		if !resolved.wgStackOK {
			t.Fatalf("expected resolveTuning to enable wgStackOK on bundled %s", bin)
		}
	}
}

func resetTuningCacheForTest() {
	tuneMu.Lock()
	tuneKey = coreFileKey{}
	tuneGlobalsSeen = false
	tuneStackCC = map[string]bool{}
	tuneWGStackCC = map[string]bool{}
	tuneMu.Unlock()
}

func validateConfigWithCoreIfPresent(t *testing.T, cfgYAML string) {
	t.Helper()
	bin := filepath.Join("core", "mihomo.exe")
	if _, err := os.Stat(bin); err != nil {
		return
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(cfgYAML), 0o644); err != nil {
		t.Fatal(err)
	}
	absCore, err := filepath.Abs("core")
	if err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(bin, "-t", "-f", path, "-d", absCore).CombinedOutput()
	if err != nil {
		t.Fatalf("mihomo -t rejected rendered config: %v\n%s\n---CONFIG---\n%s", err, string(out), cfgYAML)
	}
}

func TestPsiphonTunMultiDoHGuardBlockAndQUICWithoutGeo(t *testing.T) {
	// Point LOCALAPPDATA to an empty dir so geoDataReady() is false, matching
	// bundled installs before optional geodata is downloaded.
	empty := t.TempDir()
	t.Setenv("LOCALAPPDATA", empty)

	opts := options{
		mixedPort:   7890,
		apiPort:     9090,
		mtu:         1280,
		tunMode:     true,
		tunDevice:   "XEHN-test",
		proxyMode:   modeCustom,
		psiphonMode: true,
		dnsLeak:     true,
	}
	b, err := renderClientConfig(opts, cachedEndpoint{}, protoRun{kind: kindWG, name: protoWG})
	if err != nil {
		t.Fatalf("renderClientConfig: %v", err)
	}
	cfg := string(b)
	for _, want := range []string{
		"https://8.8.8.8/dns-query#PSIPHON",
		"https://1.1.1.1/dns-query#PSIPHON",
		"https://1.0.0.1/dns-query#PSIPHON",
		"IP-CIDR,8.8.8.8/32,PSIPHON",
		"IP-CIDR,1.1.1.1/32,PSIPHON",
		"IP-CIDR,1.0.0.1/32,PSIPHON",
		quicBlockRuleAll,
		"IP-CIDR,223.5.5.5/32,no-resolve",
		"IP-CIDR,119.29.29.29/32,no-resolve",
		"(DST-PORT,443),(DST-PORT,853)),REJECT",
	} {
		if !strings.Contains(cfg, want) {
			t.Fatalf("psiphon TUN config missing %q:\n%s", want, cfg)
		}
	}
	validateConfigWithCoreIfPresent(t, cfg)
}

func TestProbeThroughputFallbackPayload(t *testing.T) {
	prevPrimary := throughputPrimaryFmt
	prevFallbacks := throughputFallbackURLs
	t.Cleanup(func() {
		throughputPrimaryFmt = prevPrimary
		throughputFallbackURLs = prevFallbacks
	})

	const wantBytes = 128 * 1024
	payload := bytes.Repeat([]byte("A"), wantBytes)

	primaryHits := 0
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		primaryHits++
		w.WriteHeader(http.StatusForbidden)
	}))
	defer primary.Close()

	var gotRange string
	secondary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(payload[:len(payload)/2])
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		time.Sleep(20 * time.Millisecond)
		_, _ = w.Write(payload[len(payload)/2:])
	}))
	defer secondary.Close()

	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxySrv.Close()

	pu, err := url.Parse(proxySrv.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(pu.Port())
	if err != nil {
		t.Fatal(err)
	}

	throughputPrimaryFmt = primary.URL + "/__down?bytes=%d"
	throughputFallbackURLs = []string{secondary.URL + "/three.min.js"}

	bps, err := probeThroughput(port, wantBytes, 5*time.Second)
	if err != nil {
		t.Fatalf("probeThroughput should succeed on fallback 206 payload, got err=%v", err)
	}
	if bps <= 0 {
		t.Fatalf("expected positive throughput, got %d", bps)
	}
	if primaryHits != 1 {
		t.Fatalf("expected primary to be tried once before fallback, hits=%d", primaryHits)
	}
	if gotRange != "bytes=0-131071" {
		t.Fatalf("expected Range header bytes=0-131071, got %q", gotRange)
	}
}

func TestMASQUERankingAndSpeedFloorDefaults(t *testing.T) {
	if def := defaultSettings(); def.EndpointRank != rankSpeed {
		t.Fatalf("expected defaultSettings().EndpointRank=%q, got %q", rankSpeed, def.EndpointRank)
	}
	if warpMinBps < 256*1024 {
		t.Fatalf("warpMinBps too low to filter throttled MASQUE ports: %d", warpMinBps)
	}
	if warpSpeedRetries < 2 {
		t.Fatalf("warpSpeedRetries too small: %d", warpSpeedRetries)
	}
	if masqueRankProbeCount <= endpointRankProbeCount {
		t.Fatalf("expected masqueRankProbeCount (%d) > endpointRankProbeCount (%d)", masqueRankProbeCount, endpointRankProbeCount)
	}
}
