package warp

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

var (
	vpnGateHTTPAPI   = "http://www.vpngate.net/api/iphone/"
	vpnGateMirrorURL = "https://www.vpngate.net/en/mirror/"
	riseupCAURL      = "https://black.riseup.net/ca.crt"
	riseupEIPURL     = "https://api.black.riseup.net/3/config/eip-service.json"
	riseupCertURL    = "https://api.black.riseup.net/3/cert"
)

const (
	vpnGateMergeTTL      = 12 * time.Hour
	vpnGateMaxMirrorsTry = 2
)

var (
	hrefAttrRe = regexp.MustCompile(`(?is)href\s*=\s*["']([^"']+)["']`)
	// IP literal host match helps skip invalid links quickly when scanning mirror pages.
	mirrorIgnoreHosts = map[string]bool{
		"www.vpngate.net":  true,
		"vpngate.net":      true,
		"www.softether.org": true,
		"softether.org":    true,
		"github.com":       true,
		"twitter.com":      true,
		"x.com":            true,
		"www.facebook.com": true,
		"facebook.com":     true,
		"plus.google.com":  true,
		"www.youtube.com":  true,
		"youtube.com":      true,
	}
)

// parseVPNGateMirrorAPIs extracts candidate `<mirror>/api/iphone/` endpoints from
// VPN Gate's official mirror directory HTML page. Results are deduplicated and
// exclude the primary vpngate.net origin.
func parseVPNGateMirrorAPIs(html string) []string {
	matches := hrefAttrRe.FindAllStringSubmatch(html, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool, 8)
	var out []string
	for _, m := range matches {
		if len(m) < 2 {
			continue
		}
		raw := strings.TrimSpace(m[1])
		if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
			continue
		}
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" {
			continue
		}
		hostLower := strings.ToLower(u.Hostname())
		if mirrorIgnoreHosts[hostLower] || strings.HasSuffix(hostLower, ".vpngate.net") {
			continue
		}
		pathLower := strings.ToLower(strings.TrimRight(u.Path, "/"))
		origTrimmed := strings.TrimRight(u.Path, "/")
		// Only root, localized portal mirror links (/en, /cn, /ja or /<prefix>/en), or direct /api/iphone/.
		switch {
		case pathLower == "":
			// bare origin
		case pathLower == "/en" || pathLower == "/cn" || pathLower == "/ja":
			// root language path
		case strings.HasSuffix(pathLower, "/en") || strings.HasSuffix(pathLower, "/cn") || strings.HasSuffix(pathLower, "/ja"):
			// sub-path prefixed portal mirror (e.g. /m1/en/)
		case strings.HasSuffix(pathLower, "/api/iphone"):
			// direct api link
		default:
			continue
		}
		var prefix string
		for _, sfx := range []string{"/api/iphone", "/en", "/cn", "/ja"} {
			if strings.HasSuffix(pathLower, sfx) {
				prefix = strings.TrimRight(origTrimmed[:len(origTrimmed)-len(sfx)], "/")
				break
			}
		}
		apiURL := fmt.Sprintf("%s://%s%s/api/iphone/", strings.ToLower(u.Scheme), u.Host, prefix)
		if seen[apiURL] {
			continue
		}
		seen[apiURL] = true
		out = append(out, apiURL)
	}
	return out
}

func fetchBodyWithClient(ctx context.Context, client *http.Client, targetURL string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "xiaohe-vpn-android")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, limit))
}

// cloneClientWithPEM returns an HTTP client sharing client's Transport dialer/proxy
// while appending caPEM (if valid) to TLS RootCAs so private-CA LEAP endpoints succeed
// over the exact same WARP/SOCKS tunnel.
func cloneClientWithPEM(base *http.Client, caPEM []byte, timeout time.Duration) *http.Client {
	pool, err := x509.SystemCertPool()
	if err != nil || pool == nil {
		pool = x509.NewCertPool()
	}
	if len(caPEM) > 0 {
		pool.AppendCertsFromPEM(caPEM)
	}
	var tr *http.Transport
	if base != nil {
		if orig, ok := base.Transport.(*http.Transport); ok && orig != nil {
			tr = orig.Clone()
		}
	}
	if tr == nil {
		tr = &http.Transport{DisableKeepAlives: true}
	}
	if tr.TLSClientConfig == nil {
		tr.TLSClientConfig = &tls.Config{RootCAs: pool}
	} else {
		cfg := tr.TLSClientConfig.Clone()
		cfg.RootCAs = pool
		tr.TLSClientConfig = cfg
	}
	return &http.Client{Transport: tr, Timeout: timeout}
}

type riseupEIPDoc struct {
	Locations map[string]struct {
		CountryCode string `json:"country_code"`
		Name        string `json:"name"`
	} `json:"locations"`
	Gateways []struct {
		Host         string `json:"host"`
		IPAddress    string `json:"ip_address"`
		Location     string `json:"location"`
		Capabilities struct {
			Transport []struct {
				Type      string   `json:"type"`
				Ports     []any    `json:"ports"`
				Protocols []string `json:"protocols"`
			} `json:"transport"`
		} `json:"capabilities"`
	} `json:"gateways"`
	OpenVPNConfig map[string]any `json:"openvpn_configuration"`
}

func splitPEMCertAndKey(raw []byte) (certPEM, keyPEM string) {
	var certs, keys bytes.Buffer
	rest := raw
	for len(rest) > 0 {
		var blk *pem.Block
		blk, rest = pem.Decode(rest)
		if blk == nil {
			break
		}
		encoded := pem.EncodeToMemory(blk)
		t := strings.ToUpper(blk.Type)
		switch {
		case strings.Contains(t, "CERT"):
			certs.Write(encoded)
		case strings.Contains(t, "KEY"):
			keys.Write(encoded)
		}
	}
	return strings.TrimSpace(certs.String()), strings.TrimSpace(keys.String())
}

func parseFlexiblePorts(raw []any) []int {
	var out []int
	seen := map[int]bool{}
	for _, v := range raw {
		var p int
		switch x := v.(type) {
		case float64:
			p = int(x)
		case int:
			p = x
		case string:
			p, _ = strconv.Atoi(strings.TrimSpace(x))
		}
		if p > 0 && p <= 65535 && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func pickRiseupPort(ports []int, proto string) int {
	if len(ports) == 0 {
		return 0
	}
	preferred := []int{1194, 443, 80, 53}
	if proto == "tcp" {
		preferred = []int{443, 80, 1194, 53}
	}
	for _, want := range preferred {
		for _, p := range ports {
			if p == want {
				return p
			}
		}
	}
	return ports[0]
}

// parseRiseupEIP converts RiseupVPN's LEAP eip-service.json + CA/client cert-key PEMs
// into standard VPNGateNode entries that parse and validate under ParseOpenVPNConfig.
func parseRiseupEIP(eipJSON, caRaw, clientPEMRaw []byte, nowMS int64) []VPNGateNode {
	var doc riseupEIPDoc
	if json.Unmarshal(eipJSON, &doc) != nil || len(doc.Gateways) == 0 {
		return nil
	}
	caPEM := strings.TrimSpace(string(caRaw))
	certPEM, keyPEM := splitPEMCertAndKey(clientPEMRaw)
	if caPEM == "" || certPEM == "" || keyPEM == "" {
		return nil
	}
	cipherName := "AES-256-GCM"
	authName := "SHA512"
	if s, ok := doc.OpenVPNConfig["cipher"].(string); ok && strings.TrimSpace(s) != "" {
		cipherName = strings.ToUpper(strings.TrimSpace(s))
	}
	if s, ok := doc.OpenVPNConfig["auth"].(string); ok && strings.TrimSpace(s) != "" {
		authName = strings.ToUpper(strings.TrimSpace(s))
	}

	var out []VPNGateNode
	seen := make(map[string]bool)
	for _, gw := range doc.Gateways {
		ip := strings.TrimSpace(gw.IPAddress)
		if net.ParseIP(ip) == nil {
			ip = strings.TrimSpace(gw.Host)
		}
		if ip == "" {
			continue
		}
		loc := doc.Locations[gw.Location]
		cc := strings.ToUpper(strings.TrimSpace(loc.CountryCode))
		if len(cc) != 2 {
			continue
		}
		country := strings.TrimSpace(loc.Name)
		if country == "" {
			country = cc
		}
		host := strings.TrimSpace(gw.Host)
		if host == "" {
			host = "riseup-" + ip
		}
		for _, tr := range gw.Capabilities.Transport {
			if !strings.EqualFold(tr.Type, "openvpn") {
				continue
			}
			ports := parseFlexiblePorts(tr.Ports)
			if len(ports) == 0 {
				continue
			}
			for _, p := range tr.Protocols {
				proto := normalizeGateProto(p)
				if proto != "udp" && proto != "tcp" {
					continue
				}
				port := pickRiseupPort(ports, proto)
				if port <= 0 {
					continue
				}
				protoLine := proto
				if proto == "tcp" {
					protoLine = "tcp-client"
				}
				ovpnCfg := fmt.Sprintf(
					"client\ndev tun\nproto %s\nremote %s %d\ncipher %s\nauth %s\nnobind\npersist-key\npersist-tun\nping 10\nping-restart 60\n<ca>\n%s\n</ca>\n<cert>\n%s\n</cert>\n<key>\n%s\n</key>\n",
					protoLine, ip, port, cipherName, authName, caPEM, certPEM, keyPEM,
				)
				if _, err := ParseOpenVPNConfig(ovpnCfg); err != nil {
					continue
				}
				node := VPNGateNode{
					Host:        host,
					IP:          ip,
					Port:        port,
					Proto:       proto,
					CC:          cc,
					Country:     country,
					Operator:    "RiseupVPN",
					SpeedBps:    100_000_000,
					Class:       "datacenter",
					ClassSource: "riseup",
					Shared:      true,
					ISP:         "Riseup Networks (LEAP)",
					Source:      "riseup",
					SeenAt:      nowMS,
					Config:      ovpnCfg,
				}
				k := vpnGateDedupKey(node)
				if seen[k] {
					continue
				}
				seen[k] = true
				out = append(out, node)
			}
		}
	}
	return out
}

// fetchRiseupNodes fetches RiseupVPN's anonymous OpenVPN gateways best-effort using
// the caller's tunneled/proxied HTTP client. Failures never block VPNGate results.
func fetchRiseupNodes(ctx context.Context, baseClient *http.Client) ([]VPNGateNode, error) {
	if baseClient == nil {
		return nil, nil
	}
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	caPEM, err := fetchBodyWithClient(rctx, baseClient, riseupCAURL, 64<<10)
	if err != nil {
		return nil, err
	}
	leapClient := cloneClientWithPEM(baseClient, caPEM, 10*time.Second)

	var eipRaw, certRaw []byte
	var eipErr, certErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		eipRaw, eipErr = fetchBodyWithClient(rctx, leapClient, riseupEIPURL, 2<<20)
	}()
	go func() {
		defer wg.Done()
		certRaw, certErr = fetchBodyWithClient(rctx, leapClient, riseupCertURL, 256<<10)
	}()
	wg.Wait()
	if eipErr != nil {
		return nil, eipErr
	}
	if certErr != nil {
		return nil, certErr
	}
	return parseRiseupEIP(eipRaw, caPEM, certRaw, time.Now().UnixMilli()), nil
}

// fetchMirrorSupplement discovers official VPNGate mirrors from /en/mirror/ and
// fetches up to vpnGateMaxMirrorsTry additional /api/iphone/ feeds concurrently.
func fetchMirrorSupplement(ctx context.Context, client *http.Client, report func(string)) []VPNGateNode {
	if client == nil {
		return nil
	}
	mctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	html, err := fetchBodyWithClient(mctx, client, vpnGateMirrorURL, 512<<10)
	if err != nil {
		return nil
	}
	mirrors := parseVPNGateMirrorAPIs(string(html))
	if len(mirrors) == 0 {
		return nil
	}
	if len(mirrors) > vpnGateMaxMirrorsTry {
		mirrors = mirrors[:vpnGateMaxMirrorsTry]
	}

	var mu sync.Mutex
	var extra []VPNGateNode
	var wg sync.WaitGroup
	hitMirrors := 0
	for _, u := range mirrors {
		wg.Add(1)
		go func(apiURL string) {
			defer wg.Done()
			raw, err := fetchBodyWithClient(mctx, client, apiURL, 8<<20)
			if err != nil || len(raw) == 0 {
				return
			}
			parsed := ParseVPNGateCSV(string(raw))
			if len(parsed) == 0 {
				return
			}
			now := time.Now().UnixMilli()
			for i := range parsed {
				parsed[i].Source = "vpngate-mirror"
				if parsed[i].SeenAt == 0 {
					parsed[i].SeenAt = now
				}
			}
			mu.Lock()
			extra = append(extra, parsed...)
			hitMirrors++
			mu.Unlock()
		}(u)
	}
	wg.Wait()
	if hitMirrors > 0 && report != nil {
		report(fmt.Sprintf("VPN Gate 镜像补充：%d 个镜像返回 %d 条原始记录", hitMirrors, len(extra)))
	}
	return extra
}

func normalizeGateProto(proto string) string {
	p := strings.ToLower(strings.TrimSpace(proto))
	switch {
	case strings.HasPrefix(p, "tcp"):
		return "tcp"
	case strings.HasPrefix(p, "udp"), p == "":
		return "udp"
	default:
		return p
	}
}

func vpnGateDedupKey(n VPNGateNode) string {
	return strings.ToLower(fmt.Sprintf("%s:%d:%s",
		strings.TrimSpace(n.IP), n.Port, normalizeGateProto(n.Proto)))
}

// mergeVPNGateNodes combines newly fetched live nodes with non-expired historical cached
// nodes, deduplicates by IP:Port:Proto, preserves prior IP enrichment when applicable,
// excludes explicitly failed IDs, assigns collision-free IDs, and caps at maxNodes.
func mergeVPNGateNodes(
	liveBatches [][]VPNGateNode,
	existing []VPNGateNode,
	existingFetchedAt int64,
	failedIDs map[string]bool,
	nowMS int64,
	maxNodes int,
) (merged []VPNGateNode, liveUnique int, cacheKept int) {
	if maxNodes <= 0 {
		maxNodes = vpnGateMaxNodes
	}
	byKey := make(map[string]VPNGateNode, 256)
	isFresh := make(map[string]bool, 256)
	var liveKeys, cacheKeys []string

	for _, batch := range liveBatches {
		for _, n := range batch {
			if strings.TrimSpace(n.IP) == "" || n.Port <= 0 || strings.TrimSpace(n.Config) == "" {
				continue
			}
			if n.SeenAt == 0 {
				n.SeenAt = nowMS
			}
			if n.Source == "" {
				n.Source = "vpngate"
			}
			k := vpnGateDedupKey(n)
			if _, exists := byKey[k]; !exists {
				byKey[k] = n
				isFresh[k] = true
				liveKeys = append(liveKeys, k)
			}
		}
	}
	liveUnique = len(liveKeys)

	// Index existing nodes by dedup key so live nodes can preserve non-heuristic
	// IP enrichment while still keeping fresh metrics and configs.
	existingByKey := make(map[string]VPNGateNode, len(existing))
	cutoffMS := nowMS - int64(vpnGateMergeTTL/time.Millisecond)
	for _, old := range existing {
		if strings.TrimSpace(old.IP) == "" || old.Port <= 0 || strings.TrimSpace(old.Config) == "" {
			continue
		}
		seen := old.SeenAt
		if seen == 0 {
			seen = existingFetchedAt
		}
		if seen <= 0 || seen < cutoffMS {
			continue
		}
		old.SeenAt = seen
		k := vpnGateDedupKey(old)
		if _, dup := existingByKey[k]; !dup {
			existingByKey[k] = old
		}
	}

	for _, k := range liveKeys {
		cur := byKey[k]
		if old, ok := existingByKey[k]; ok {
			if (cur.Class == "" || cur.Class == "unknown") && old.Class != "" && old.Class != "unknown" && old.ClassSource != "heur" {
				cur.Class = old.Class
				cur.ClassSource = old.ClassSource
				cur.Shared = old.Shared
			}
			if cur.ISP == "" && old.ISP != "" {
				cur.ISP = old.ISP
			}
			if cur.AS == "" && old.AS != "" {
				cur.AS = old.AS
			}
			byKey[k] = cur
		}
	}

	var keptOld []VPNGateNode
	for k, old := range existingByKey {
		if isFresh[k] {
			continue
		}
		if failedIDs[old.ID] {
			continue
		}
		if old.Source == "" {
			old.Source = "cache"
		}
		keptOld = append(keptOld, old)
	}
	// When merging older unseen nodes, keep freshest/fastest ones first.
	sort.SliceStable(keptOld, func(i, j int) bool {
		if keptOld[i].SeenAt != keptOld[j].SeenAt {
			return keptOld[i].SeenAt > keptOld[j].SeenAt
		}
		return keptOld[i].SpeedBps > keptOld[j].SpeedBps
	})
	for _, old := range keptOld {
		k := vpnGateDedupKey(old)
		byKey[k] = old
		cacheKeys = append(cacheKeys, k)
	}

	totalLimit := maxNodes
	merged = make([]VPNGateNode, 0, minInt(totalLimit, len(liveKeys)+len(cacheKeys)))
	for _, k := range liveKeys {
		if len(merged) >= totalLimit {
			break
		}
		merged = append(merged, byKey[k])
	}
	for _, k := range cacheKeys {
		if len(merged) >= totalLimit {
			break
		}
		merged = append(merged, byKey[k])
		cacheKept++
	}
	assignUniqueVPNGateIDs(merged)
	return merged, liveUnique, cacheKept
}

func assignUniqueVPNGateIDs(nodes []VPNGateNode) {
	used := make(map[string]bool, len(nodes))
	for i := range nodes {
		base := strings.ToLower(fmt.Sprintf("%s-%s-%d", nodes[i].CC, nodes[i].IP, nodes[i].Port))
		if !used[base] {
			nodes[i].ID = base
			used[base] = true
			continue
		}
		protoID := strings.ToLower(fmt.Sprintf("%s-%s-%d-%s",
			nodes[i].CC, nodes[i].IP, nodes[i].Port, normalizeGateProto(nodes[i].Proto)))
		if !used[protoID] {
			nodes[i].ID = protoID
			used[protoID] = true
			continue
		}
		nodes[i].ID = fmt.Sprintf("%s-%d", protoID, i)
		used[nodes[i].ID] = true
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
