package warp

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestOrderFetchProtosKeepsFallbackEvenInStrictUserMode(t *testing.T) {
	t.Setenv("XEHN_ALLOW_PROTO_FALLBACK", "")
	// User-facing exit order remains strict single-proto.
	if got := orderUnderlayProtos(protoAWG, "", false); !slices.Equal(got, []string{protoAWG}) {
		t.Fatalf("orderUnderlayProtos must stay strict in default mode, got %v", got)
	}
	// List fetch fallback must still include wg / masque / masque-h2.
	got := orderFetchProtos(protoAWG, "", false)
	want := []string{protoAWG, protoWG, protoMASQUE, protoMASQUEH2}
	if !slices.Equal(got, want) {
		t.Fatalf("orderFetchProtos = %v, want %v", got, want)
	}
}

func TestCandidatesExcludesAllSkipListIPs(t *testing.T) {
	list, err := candidates(Options{
		Proto:      "awg",
		Prefer:     "8.35.211.2:2408",
		PreferList: []string{"8.35.211.2:2408", "8.6.112.93:2408", "162.159.193.10:2408"},
		Skip:       "8.6.112.93:2408",
		SkipList:   []string{"8.35.211.2:2408", "8.6.112.93:500"},
	})
	if err != nil {
		t.Fatalf("candidates err: %v", err)
	}
	if len(list) == 0 || list[0].String() != "162.159.193.10" {
		t.Fatalf("expected healthy 162.159.193.10 first, got %v", list)
	}
	for _, ip := range list {
		if ip.String() == "8.35.211.2" || ip.String() == "8.6.112.93" {
			t.Fatalf("skipped IP %s leaked back into candidates", ip)
		}
	}
}

func TestParseVPNGateMirrorAPIs(t *testing.T) {
	html := `
<html><body>
  <a href="https://www.vpngate.net/en/">Main</a>
  <a href="http://121.135.10.20:39241/en/">Mirror1</a>
  <a href="https://vg-mirror.example.org/ja/">Mirror2</a>
  <a href="https://vg-mirror.example.org/en/">Mirror2Dup</a>
  <a href="https://www.softether.org/">SoftEther</a>
  <a href="https://bad.example.org/assets/style.css">Asset</a>
</body></html>`
	got := parseVPNGateMirrorAPIs(html)
	want := []string{
		"http://121.135.10.20:39241/api/iphone/",
		"https://vg-mirror.example.org/api/iphone/",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("parseVPNGateMirrorAPIs = %v, want %v", got, want)
	}
}

func generateTestCAPEM(t *testing.T) (caPEM, certKeyPEM []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-riseup"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	caPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	certKeyPEM = append(slices.Clone(caPEM), keyPEM...)
	return caPEM, certKeyPEM
}

func TestParseRiseupEIPProducesValidMultiProtoNodes(t *testing.T) {
	caPEM, clientPEM := generateTestCAPEM(t)
	eipJSON, _ := json.Marshal(map[string]any{
		"locations": map[string]any{
			"us-ny": map[string]any{"country_code": "US", "name": "New York, US"},
			"nl":    map[string]any{"country_code": "NL", "name": "Amsterdam, NL"},
		},
		"gateways": []map[string]any{
			{
				"host":       "ny1.black.riseup.net",
				"ip_address": "198.51.100.24",
				"location":   "us-ny",
				"capabilities": map[string]any{
					"transport": []map[string]any{
						{"type": "openvpn", "ports": []int{1194, 443}, "protocols": []string{"udp", "tcp"}},
						{"type": "obfs4", "ports": []int{4430}, "protocols": []string{"tcp"}},
					},
				},
			},
			{
				"host":       "nl1.black.riseup.net",
				"ip_address": "203.0.113.50",
				"location":   "nl",
				"capabilities": map[string]any{
					"transport": []map[string]any{
						{"type": "openvpn", "ports": []string{"443"}, "protocols": []string{"tcp"}},
					},
				},
			},
		},
		"openvpn_configuration": map[string]any{
			"cipher": "AES-256-GCM",
			"auth":   "SHA512",
		},
	})

	now := time.Now().UnixMilli()
	nodes := parseRiseupEIP(eipJSON, caPEM, clientPEM, now)
	if len(nodes) != 3 {
		t.Fatalf("expected 3 Riseup openvpn endpoints (ny udp+tcp, nl tcp), got %d", len(nodes))
	}
	for _, n := range nodes {
		if n.Source != "riseup" || n.Class != "datacenter" || n.Operator != "RiseupVPN" {
			t.Fatalf("unexpected riseup metadata: %+v", n)
		}
		cfg, err := ParseOpenVPNConfig(n.Config)
		if err != nil {
			t.Fatalf("Riseup config failed ParseOpenVPNConfig: %v", err)
		}
		if cfg.CA == "" || cfg.Cert == "" || cfg.Key == "" {
			t.Fatalf("Riseup config missing inline ca/cert/key: %+v", cfg)
		}
		if cfg.Cipher != "AES-256-GCM" || cfg.Auth != "SHA512" {
			t.Fatalf("unexpected cipher/auth: %s/%s", cfg.Cipher, cfg.Auth)
		}
	}
}

func TestMergeVPNGateNodesDeduplicatesAndPreservesCacheWithinTTL(t *testing.T) {
	now := time.Now().UnixMilli()
	threeHoursAgo := now - int64(3*time.Hour/time.Millisecond)
	twentyHoursAgo := now - int64(20*time.Hour/time.Millisecond)

	primary := []VPNGateNode{
		{Host: "gw-live", IP: "198.51.100.1", Port: 443, Proto: "tcp", CC: "JP", Class: "unknown", SpeedBps: 2000, Config: "cfg-live", Source: "vpngate", SeenAt: now},
	}
	mirror := []VPNGateNode{
		// Duplicate of primary IP:Port:Proto -> primary wins.
		{Host: "gw-dup", IP: "198.51.100.1", Port: 443, Proto: "tcp", CC: "JP", SpeedBps: 1000, Config: "cfg-dup", Source: "vpngate-mirror", SeenAt: now},
		// Same IP/port but UDP -> distinct endpoint, kept.
		{Host: "gw-udp", IP: "198.51.100.1", Port: 443, Proto: "udp", CC: "JP", SpeedBps: 3000, Config: "cfg-udp", Source: "vpngate-mirror", SeenAt: now},
	}
	existing := []VPNGateNode{
		// Same as primary, already classified via ipapi -> live node should inherit ipapi classification!
		{ID: "jp-198.51.100.1-443", Host: "gw-live", IP: "198.51.100.1", Port: 443, Proto: "tcp", CC: "JP", Class: "residential", ClassSource: "ipapi", ISP: "NTT", AS: "AS4713", Config: "cfg-old", SeenAt: threeHoursAgo},
		// Unseen recent healthy node -> merged and kept.
		{ID: "kr-203.0.113.10-1194", Host: "gw-kr", IP: "203.0.113.10", Port: 1194, Proto: "tcp", CC: "KR", Class: "residential", ClassSource: "ipwho", Config: "cfg-kr", SeenAt: threeHoursAgo},
		// Failed ID -> excluded.
		{ID: "us-203.0.113.20-1194", Host: "gw-dead", IP: "203.0.113.20", Port: 1194, Proto: "tcp", CC: "US", Config: "cfg-dead", SeenAt: threeHoursAgo},
		// Expired (20h > 12h TTL) -> evicted.
		{ID: "de-203.0.113.30-1194", Host: "gw-expired", IP: "203.0.113.30", Port: 1194, Proto: "tcp", CC: "DE", Config: "cfg-expired", SeenAt: twentyHoursAgo},
	}
	failed := map[string]bool{"us-203.0.113.20-1194": true}

	merged, liveCount, cacheCount := mergeVPNGateNodes(
		[][]VPNGateNode{primary, mirror},
		existing,
		threeHoursAgo,
		failed,
		now,
		100,
	)

	if liveCount != 2 || cacheCount != 1 || len(merged) != 3 {
		t.Fatalf("unexpected counts live=%d cache=%d total=%d", liveCount, cacheCount, len(merged))
	}
	if merged[0].Config != "cfg-live" || merged[0].Class != "residential" || merged[0].ISP != "NTT" {
		t.Fatalf("expected primary config + inherited ipapi metadata, got %+v", merged[0])
	}
	if merged[0].ID == merged[1].ID {
		t.Fatalf("tcp and udp nodes on same IP:Port must get distinct IDs, both=%q", merged[0].ID)
	}
	if merged[2].IP != "203.0.113.10" {
		t.Fatalf("expected unseen recent KR node preserved, got %+v", merged[2])
	}
}

func TestFetchVPNGateTextWithFallbackTracksMultiAttemptSkipsAndUsesActiveProxyFirst(t *testing.T) {
	var dialed []VPNGateFetchOptions

	opts := VPNGateFetchOptions{
		UseActiveSocks:     "127.0.0.1:1",
		UnderlayProto:      "awg",
		UnderlayPrefer:     "8.35.211.2:2408",
		UnderlayPreferList: []string{"8.35.211.2:2408", "8.6.112.93:2408", "162.159.193.10:2408"},
		Timeout:            2 * time.Second,
		dialUnderlayFn: func(ctx context.Context, o VPNGateFetchOptions) (*Session, error) {
			dialed = append(dialed, o)
			switch len(dialed) {
			case 1:
				return &Session{Endpoint: "8.35.211.2:2408", UnderlayProto: protoAWG}, nil
			case 2:
				return &Session{Endpoint: "8.6.112.93:2408", UnderlayProto: protoAWG}, nil
			default:
				return &Session{Endpoint: "162.159.193.10:2408", UnderlayProto: protoWG}, nil
			}
		},
		fetchTextFn: func(ctx context.Context, sess *Session, o VPNGateFetchOptions) (string, error) {
			if sess.Endpoint != "162.159.193.10:2408" {
				return "", errors.New("timeout fetching csv")
			}
			return "ok-3rd-attempt", nil
		},
	}

	text, sess, usedSocks, err := fetchVPNGateTextWithFallback(context.Background(), opts)
	if err != nil {
		t.Fatalf("expected 3rd attempt to succeed, got %v", err)
	}
	if text != "ok-3rd-attempt" || usedSocks != "" || sess == nil || sess.Endpoint != "162.159.193.10:2408" {
		t.Fatalf("unexpected fallback result: text=%q usedSocks=%q sess=%+v", text, usedSocks, sess)
	}
	if len(dialed) != 3 {
		t.Fatalf("expected 3 attempts, got %d", len(dialed))
	}
	third := dialed[2]
	if len(third.UnderlaySkips) != 2 || third.UnderlaySkips[0] != "8.35.211.2:2408" || third.UnderlaySkips[1] != "8.6.112.93:2408" {
		t.Fatalf("3rd attempt must carry all previously failed endpoints in UnderlaySkips, got %v", third.UnderlaySkips)
	}
	if !slices.Equal(third.UnderlayPreferList, []string{"162.159.193.10:2408"}) {
		t.Fatalf("3rd attempt PreferList should have stripped both failed endpoints, got %v", third.UnderlayPreferList)
	}
}

func TestFetchVPNGateTextFallsBackToHTTPAndMirrors(t *testing.T) {
	origHTTPS, origHTTP, origMirror := vpnGateAPI, vpnGateHTTPAPI, vpnGateMirrorURL
	t.Cleanup(func() {
		vpnGateAPI, vpnGateHTTPAPI, vpnGateMirrorURL = origHTTPS, origHTTP, origMirror
	})

	csvBody := "*\n#HostName,IP,Score,Ping,Speed,CountryLong,CountryShort,NumVpnSessions,Uptime,TotalUsers,TotalTraffic,LogType,Operator,Message,OpenVPN_ConfigData_Base64\n" +
		vpnGateLine("public-vpn-1", "203.0.113.10", "JP", "TestOp", sampleVPNGateConfig) + "\n"

	mirrorSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/m1/api/iphone/" {
			_, _ = w.Write([]byte(csvBody))
			return
		}
		http.NotFound(w, r)
	}))
	defer mirrorSrv.Close()

	badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/en/mirror/":
			_, _ = w.Write([]byte(`<a href="` + mirrorSrv.URL + `/m1/en/">Mirror1</a>`))
		default:
			http.Error(w, "blocked", http.StatusServiceUnavailable)
		}
	}))
	defer badSrv.Close()

	vpnGateAPI = badSrv.URL + "/bad1"
	vpnGateHTTPAPI = badSrv.URL + "/bad2"
	vpnGateMirrorURL = badSrv.URL + "/en/mirror/"

	text, err := fetchVPNGateText(context.Background(), nil, VPNGateFetchOptions{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("expected mirror fallback fetchVPNGateText to succeed, got %v", err)
	}
	if len(ParseVPNGateCSV(text)) != 1 {
		t.Fatalf("expected 1 parsed mirror node from %q", text)
	}
}

func TestFetchRiseupNodesEndToEndWithPrivateTLS(t *testing.T) {
	origCA, origEIP, origCert := riseupCAURL, riseupEIPURL, riseupCertURL
	t.Cleanup(func() {
		riseupCAURL, riseupEIPURL, riseupCertURL = origCA, origEIP, origCert
	})

	_, clientPEM := generateTestCAPEM(t)
	var tlsSrv *httptest.Server
	var caSrv *httptest.Server

	tlsSrv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/3/config/eip-service.json":
			_, _ = w.Write([]byte(`{
				"locations":{"us-ny":{"country_code":"US","name":"New York"}},
				"gateways":[{"host":"ny1.black.riseup.net","ip_address":"198.51.100.24","location":"us-ny","capabilities":{"transport":[{"type":"openvpn","ports":[1194,443],"protocols":["udp","tcp"]}]}}],
				"openvpn_configuration":{"cipher":"AES-256-GCM","auth":"SHA512"}
			}`))
		case "/3/cert":
			_, _ = w.Write(clientPEM)
		default:
			http.NotFound(w, r)
		}
	}))
	defer tlsSrv.Close()

	srvCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: tlsSrv.Certificate().Raw})
	caSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(srvCertPEM)
	}))
	defer caSrv.Close()

	riseupCAURL = caSrv.URL + "/ca.crt"
	riseupEIPURL = tlsSrv.URL + "/3/config/eip-service.json"
	riseupCertURL = tlsSrv.URL + "/3/cert"

	nodes, err := fetchRiseupNodes(context.Background(), &http.Client{Timeout: 5 * time.Second})
	if err != nil {
		t.Fatalf("fetchRiseupNodes failed: %v", err)
	}
	if len(nodes) != 2 {
		t.Fatalf("expected 2 Riseup nodes, got %d", len(nodes))
	}
}

func TestCloneClientWithPEMTrustsPrivateCA(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("ok-tls"))
	}))
	defer srv.Close()

	srvCert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	cli := cloneClientWithPEM(&http.Client{Transport: &http.Transport{}}, srvCert, 3*time.Second)
	body, err := fetchBodyWithClient(context.Background(), cli, srv.URL, 1024)
	if err != nil || !strings.Contains(string(body), "ok-tls") {
		t.Fatalf("cloned PEM client failed against custom CA server: body=%q err=%v", string(body), err)
	}
}
