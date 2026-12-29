package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xhwarp/warp-client/internal/cache"
	"github.com/xhwarp/warp-client/internal/core"
)

// geoIPTrusted records whether geoip.metadb could actually be parsed.
//
// It starts true on purpose: every shipped package carries databases that were
// validated at build time, and assuming "broken" before any check would drop
// GEOIP rules for everybody. validateGeoOnStart flips it to false only when the
// core itself refuses the file — the state that produces "分流只坏了一半"
// (GEOSITE keeps working, GEOIP matches nothing, mainland IPs get proxied).
var geoIPTrusted atomic.Bool

func init() { geoIPTrusted.Store(true) }

// ---------------------------------------------------------------------------
// The client layer: a thin state machine on top of the warpscout engine
// (register + scan) and the embedded mihomo core. It is what the upcoming GUI
// will drive, so everything here is written against the cache and core packages
// rather than the terminal.
// ---------------------------------------------------------------------------

const (
	// appName is the program's identity on disk and on the wire: the log file,
	// the %APPDATA% fallback folder and the User-Agent all use it, so it stays
	// lower case and free of spaces.
	appName = "xehn"
	// productName is what the user reads — About page, diagnostics header.
	productName = "XEHN"
	coreDirName = "core"
	stateName   = "state.json"
	// scanTTL is how long a scan result stays "fresh" before a connect re-scans.
	scanTTL = 6 * time.Hour
)

// appDir returns the client's working directory (created on demand).
//
// It honours the WARP_CLIENT_HOME environment variable first, so the client can
// run portably (e.g. from a USB stick or alongside the binary) and so tests can
// point it at a sandbox-writable path. With it unset it falls back to the OS
// config dir: %APPDATA%\xehn on Windows.
func appDir() (string, error) {
	if home := os.Getenv("WARP_CLIENT_HOME"); home != "" {
		if err := os.MkdirAll(home, 0o755); err != nil {
			return "", err
		}
		return home, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	d := filepath.Join(dir, appName)
	if err := os.MkdirAll(d, 0o755); err != nil {
		return "", err
	}
	return d, nil
}

func accountPath() (string, error) {
	d, err := appDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, "warpscout-account.json"), nil
}

// accountBackupPath is a version-independent copy of the device identity.
//
// The live account sits next to the exe (the portable layout), so extracting a
// new release into a new folder leaves it behind and the next connect decides
// "not registered yet". Registration then has to reach the Cloudflare API,
// which is exactly what a censored link cannot do - the account was never the
// problem, its location was. Keeping a second copy under %APPDATA%\xehn makes
// an upgrade find the identity again.
func accountBackupPath() string {
	dir, err := os.UserConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, appName, "warpscout-account.json")
}

// samePath compares two paths the way Windows does: case-insensitively, after
// cleaning. A backup that resolves to the live file must never be copied onto
// itself.
func samePath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
}

func writeAccountFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// mirrorAccount refreshes the version-independent copy. Best effort: a failed
// mirror must never fail the connect or the registration that just succeeded.
func mirrorAccount(path string) {
	dst := accountBackupPath()
	if dst == "" || samePath(dst, path) {
		return
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) == 0 {
		return
	}
	if err := writeAccountFile(dst, data); err != nil {
		log.Printf("account: cannot mirror %s -> %s: %v", path, dst, err)
	}
}

// siblingAccount looks for another extracted copy next to this one, which is
// what an upgrade looks like on disk: D:\下载\XEHN.1.1.38\XEHN\ sitting beside
// D:\下载\XEHN.1.1.39\XEHN\. The newest match wins, so the most recently used
// identity is the one adopted.
func siblingAccount(path string) string {
	install := filepath.Dir(path) // <downloads>\XEHN.1.1.39\XEHN
	// Two roots, because the depth depends on the layout: a plain install sits
	// at <dir>\XEHN (siblings under <dir>), while an extracted release sits at
	// <downloads>\XEHN.1.1.39\XEHN (siblings under <downloads>, one level above
	// <dir>). Searching only the immediate parent misses every real upgrade.
	roots := []string{filepath.Dir(install)}
	if strings.EqualFold(filepath.Base(install), "XEHN") {
		roots = append(roots, filepath.Dir(filepath.Dir(install)))
	}
	var best string
	var bestMod time.Time
	consider := func(p string) {
		if samePath(p, path) {
			return
		}
		st, err := os.Stat(p)
		if err != nil || st.IsDir() || st.Size() == 0 {
			return
		}
		if best == "" || st.ModTime().After(bestMod) {
			best, bestMod = p, st.ModTime()
		}
	}
	for _, root := range roots {
		if root == "" || root == "." || root == string(filepath.Separator) {
			continue
		}
		for _, pat := range []string{
			filepath.Join(root, "*", "XEHN", defaultAccount),
			filepath.Join(root, "*", defaultAccount),
			filepath.Join(root, defaultAccount),
		} {
			matches, err := filepath.Glob(pat)
			if err != nil {
				continue
			}
			for _, m := range matches {
				consider(m)
			}
		}
	}
	return best
}

// adoptAccount restores a missing account from the backup copy, or from a
// sibling install when no backup exists yet. It returns the source it used so
// the caller can log where the identity came from - "silently found an account"
// is as hard to debug as "silently lost one".
func adoptAccount(path string) string {
	if _, err := os.Stat(path); err == nil {
		return ""
	}
	candidates := []string{accountBackupPath(), siblingAccount(path)}
	for _, src := range candidates {
		if src == "" || samePath(src, path) {
			continue
		}
		data, err := os.ReadFile(src)
		if err != nil || len(data) == 0 {
			continue
		}
		// A file that does not parse is not an identity worth adopting: copying
		// it would replace "not registered" with "incomplete account".
		var probe account
		if json.Unmarshal(data, &probe) != nil || probe.PrivateKey == "" || probe.PeerPublicKey == "" {
			continue
		}
		if err := writeAccountFile(path, data); err != nil {
			continue
		}
		mirrorAccount(path)
		return src
	}
	return ""
}

func coreDir() (string, error) {
	d, err := appDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, coreDirName), nil
}

func statePath() (string, error) {
	d, err := appDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(d, stateName), nil
}

// clientState is persisted between invocations so status can report the active
// endpoint and the disconnect can restore the exact prior system-proxy state.
type clientState struct {
	Proto     string `json:"proto"`
	Endpoint  string `json:"endpoint"`
	ExitIP    string `json:"exit_ip,omitempty"`
	ExitIPv6  string `json:"exit_ipv6,omitempty"`
	Country   string `json:"country,omitempty"`
	Colo      string `json:"colo,omitempty"`
	NodeCity  string `json:"node_city,omitempty"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	TunLatMS  int64  `json:"tun_latency_ms,omitempty"`
	LossPct   string `json:"loss,omitempty"`
	Connected bool   `json:"connected"`
	MixedPort int    `json:"mixed_port"`
	APIPort   int    `json:"api_port"`
	CorePID   int    `json:"core_pid,omitempty"`
	TUN       bool   `json:"tun"`
	AllowLan  bool   `json:"allow_lan,omitempty"`
	Family    string `json:"family,omitempty"`
	StartedAt string `json:"started_at,omitempty"`
	ProxySnap []byte `json:"proxy_snapshot,omitempty"`
	// ProxyWarn records why the WinINET proxy edit failed while the tunnel
	// itself is verified working (e.g. antivirus proxy-hijack heuristics
	// blocking the registry write). Empty means the proxy was set normally.
	ProxyWarn string `json:"proxy_warn,omitempty"`
	// NoProxy records that -no-proxy deliberately left the host's own proxy
	// alone. The health guard must not read "the system proxy is not ours" as
	// "the session was taken over" for such a session — it never was ours.
	NoProxy bool `json:"no_proxy,omitempty"`
	// Routing and DNS belong to the session, not to the process that started
	// it: the health guard rebuilds a session from state.json alone, and
	// without these a repair quietly fell back to "everything proxied" and
	// dropped DNS leak protection — the browser kept working, the split
	// tunnelling and the tunnelled resolver did not.
	ProxyMode    string `json:"proxy_mode,omitempty"`
	DNS          string `json:"dns,omitempty"`
	DNSLeak      bool   `json:"dns_leak,omitempty"`
	DomainDirect string `json:"domain_direct,omitempty"`
	DomainProxy  string `json:"domain_proxy,omitempty"`
	// Psiphon exit mode (V1): recorded so disconnect can stop the external
	// Psiphon process and the status loop can surface its state.
	PsiphonMode      bool `json:"psiphon_mode,omitempty"`
	PsiphonPID       int  `json:"psiphon_pid,omitempty"`
	PsiphonSocksPort int  `json:"psiphon_socks_port,omitempty"`
	// PsiphonRegion is the egress region this session's Psiphon was launched
	// with ("" = automatic), so a guard restart rebuilds the same exit.
	PsiphonRegion string `json:"psiphon_region,omitempty"`
	// OpenVPN exit (V2): the relay this session exits through. The node carries
	// its whole profile, so a guard repair can re-render the same tunnel even
	// if the VPN Gate cache has rotated since the connect.
	OpenVPNMode   bool         `json:"openvpn_mode,omitempty"`
	OpenVPNRegion string       `json:"openvpn_region,omitempty"`
	OpenVPNNode   *vpnGateNode `json:"openvpn_node,omitempty"`
	// SubMode marks a subscription (mode B) session. A repair rebuilds the
	// session from state.json alone, and without this flag it would render a
	// WARP config for a session whose whole point is not using WARP.
	SubMode bool `json:"sub_mode,omitempty"`
	// MeasuredBps is the connect-time throughput of this session's exit. It is
	// runtime-only: state.json must not carry a stale speed into a later status
	// read, and the cross-connect speed memory lives in vpngate-speeds.json.
	MeasuredBps int64 `json:"-"`
}

// geoProxyAddr returns the live session's mixed port as "127.0.0.1:PORT", or ""
// when nothing is connected.
//
// Geo downloads ride it whenever it exists. This is the whole reason the UI can
// say "connect first, then update": github.com is unreachable from many
// mainland links, and a windowsgui process has no HTTP_PROXY in its environment,
// so without this the download ignored the running tunnel entirely and failed
// while the browser was working fine.
func geoProxyAddr() string {
	st, err := loadState()
	if err != nil || !st.Connected || st.MixedPort == 0 {
		return ""
	}
	return "127.0.0.1:" + strconv.Itoa(st.MixedPort)
}

// geoNeedConnectionHint is the one instruction that helps when every download
// route failed. Any protocol works — the point is only to have a tunnel.
const geoNeedConnectionHint = "规则数据下载失败：所有下载源都不可达。\n\n" +
	"请先连接任意协议（WARP / 订阅 / Psiphon 均可），连接成功后回到\n" +
	"「设置 → 分流」，重新选择一次「绕过大陆」——下载会自动走当前代理完成。\n\n" +
	"（已内置 jsDelivr 等 CDN 镜像，通常不需要这一步；出现这个提示说明\n" +
	"当前网络对全部下载源都不通。）"

func loadState() (clientState, error) {
	var s clientState
	p, err := statePath()
	if err != nil {
		return s, err
	}
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return s, nil
		}
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, err
	}
	return s, nil
}

func saveState(s clientState) error {
	p, err := statePath()
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	// Write-then-rename: the GUI reads this file every two seconds, and a
	// truncate-then-write briefly exposes an empty/partial file. A parse error
	// there used to blank the connected state for a whole poll (tile fell back
	// to the LAN address, flag to the local region).
	tmp, err := os.CreateTemp(filepath.Dir(p), ".state-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	_ = tmp.Chmod(0o600)
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, p)
}

// ensureAccount loads the cached account, or registers a fresh one when none
// exists or the caller asks to rotate. Loading means applying: the connect
// pipeline renders configs from the package globals (warpPrivateKey and
// friends), so an account that is merely validated but never applied leaves the
// process with no device identity at all — this build ships none, so every
// "warm" connect would otherwise render an empty key.
func ensureAccount(ctx context.Context, opts options) error {
	path, err := accountPath()
	if err != nil {
		return err
	}
	opts.accountPath = path
	// An upgrade into a new folder loses the account, and re-registering is
	// impossible wherever the Cloudflare API is blocked. Restore it before the
	// "not registered yet" branch turns a moved file into a network mystery.
	if src := adoptAccount(path); src != "" {
		log.Printf("account: adopted %s -> %s", src, path)
	}
	if opts.freshAccount {
		if err := runRegisterCmd(ctx, opts); err != nil {
			return err
		}
		return validateAccountFor(opts)
	}
	if a, err := loadAccount(path); err == nil {
		applyAccount(a)
		mirrorAccount(path)
		return validateAccountFor(opts)
	}
	if err := runRegisterCmd(ctx, opts); err != nil {
		return err
	}
	return validateAccountFor(opts)
}

// validateAccountFor refuses to continue without a real device identity.
//
// There is no built-in fallback identity on purpose: an empty private key
// renders a tunnel that can never handshake, and a bundled one belongs to
// whoever built the binary. Either way the failure is silent — a config that
// looks valid and passes nothing — so it is caught here, before any core starts.
// IPv6 is per device too: asking for it without an address must not fall back to
// someone else's.
func validateAccountFor(opts options) error {
	// Subscription mode renders only the imported proxies plus an OpenVPN exit
	// chained to one of them; no WARP device is involved, so an account is not
	// required there (a user who only ever uses subscriptions never needs one).
	if opts.connMode == "subscription" {
		return nil
	}
	if warpPrivateKey == "" {
		return fmt.Errorf("尚未注册 WARP 账号：首次连接会自动注册；若一直失败请检查网络后重试，或运行 xehn register。旧版本目录里的 warpscout-account.json 可以直接复制到本目录")
	}
	if opts.ipFamily() != famV4 {
		if opts.proto == protoMASQUE || opts.proto == protoMASQUEH2 {
			if masqueAcct == nil || masqueAcct.IPv6 == "" {
				return fmt.Errorf("当前账号缺少 MASQUE IPv6 地址：请在设置里改用 IPv4，或运行 xehn register 重新注册")
			}
		} else if warpAddressV6 == "" {
			return fmt.Errorf("当前账号没有 IPv6 地址：请在设置里改用 IPv4，或运行 xehn register 重新注册")
		}
	}
	return nil
}

// scanResult is the cacheable projection of a scan we keep for reconnect.
type cachedEndpoint struct {
	Endpoint  string  `json:"endpoint"`
	IP        string  `json:"ip"`
	Country   string  `json:"country"`
	Colo      string  `json:"colo"`
	NodeCity  string  `json:"node_city"`
	NodeISO   string  `json:"node_iso"`
	EpPingMS  int64   `json:"endpoint_ping_ms"`
	TunPingMS int64   `json:"tun_ping_ms"`
	Loss      float32 `json:"loss"`
	Speed     float64 `json:"speed_mbps"`
	Working   bool    `json:"working"`
}

type cachedScan struct {
	Proto   string           `json:"proto"`
	IPv6    bool             `json:"ipv6"`
	At      time.Time        `json:"at"`
	Results []cachedEndpoint `json:"results"`
}

func scanCacheKey(proto string, ipv6 bool) string {
	fam := "v4"
	if ipv6 {
		fam = "v6"
	}
	return "scan-" + proto + "-" + fam
}

// scanKeyFor is the cache identity of a scan: the plain protocol for ordinary
// runs, but "wwarp" for any chained scan (-through set), because the numbers
// mean something different there — endpoints measured from inside the outer
// tunnel, not from the host. Sharing one key would let a chained scan overwrite
// the plain cache (and a plain connect then dial endpoints it never measured
// the way it uses them).
func scanKeyFor(opts options) string {
	if opts.through == "" {
		return opts.proto
	}
	if opts.innerProto == protoMASQUE && (opts.outerProto == "" || opts.outerProto == protoMASQUE) {
		return protoMASQUEMASQUE
	}
	if (opts.innerProto == "" || opts.innerProto == protoWG || opts.innerProto == protoAWG) &&
		(opts.outerProto == "" || opts.outerProto == protoWG || opts.outerProto == protoAWG) {
		return protoWWarp
	}
	return "chain-" + opts.outerProto + "-" + opts.innerProto
}

// runCachedScan returns endpoints from a fresh cache, or scans and caches them.
// The returned run is the run the *connect config* renders: the inner protocol
// for a chain (the outer half comes from the `outer` nest), the protocol
// itself otherwise.
func runCachedScan(ctx context.Context, opts options) ([]cachedEndpoint, protoRun, error) {
	endpointRankMode = normalizeRank(opts.endpointRank)
	store, err := cache.Open(cache.Options{TTL: scanTTL})
	if err != nil {
		return nil, protoRun{}, err
	}
	key := scanCacheKey(scanKeyFor(opts), scanFamilyV6())
	if !opts.scanNow {
		expectedProto := scanKeyFor(opts)
		if raw, ok := store.Get(key); ok {
			var cs cachedScan
			if json.Unmarshal(raw, &cs) == nil && cs.Proto == expectedProto {
				if opts.through != "" {
					stageMsg(fmt.Sprintf("[%s] 使用缓存端点（%d 个，扫描于 %s）",
						protoLabel(opts.proto), len(cs.Results), cs.At.Format("01-02 15:04")))
					return cs.Results, mustParseProto(opts.innerProto), nil
				}
				stageMsg(fmt.Sprintf("[%s] 使用缓存端点（%d 个，扫描于 %s）",
					protoLabel(opts.proto), len(cs.Results), cs.At.Format("01-02 15:04")))
				run := mustParseProto(opts.proto)
				ranked, changed := rankEndpointsBySpeed(ctx, opts, run, cs.Results)
				if changed {
					writeSpeedCache(opts, ranked)
				}
				return ranked, run, nil
			}
		}
	}

	results, run, err := doScan(ctx, opts)
	if err != nil {
		return nil, run, err
	}
	results, _ = rankEndpointsBySpeed(ctx, opts, run, results)
	stageMsg(fmt.Sprintf("[%s] 端点扫描完成（%d 个结果）", protoLabel(opts.proto), len(results)))
	// The cache's Proto records the user-facing protocol the scan ran under
	// ("wwarp" for chains) so a later read can tell the two apart.
	cs := cachedScan{Proto: scanKeyFor(opts), IPv6: scanFamilyV6(), At: time.Now(), Results: results}
	if raw, err := json.Marshal(cs); err == nil {
		_ = store.Put(key, raw)
	}
	return results, run, nil
}

func mustParseProto(p string) protoRun {
	r, err := parseProto(p)
	if err != nil {
		return protoRuns[0]
	}
	return r
}

// doScan runs the existing warpscout scan headlessly and projects the working
// endpoints into cachedEndpoint records.
func doScan(ctx context.Context, opts options) ([]cachedEndpoint, protoRun, error) {
	if err := ensureAccount(ctx, opts); err != nil {
		return nil, protoRun{}, err
	}
	run, ips, err := setupScan(opts)
	if err != nil {
		return nil, run, err
	}
	if run.isMASQUE() && masqueAcct == nil {
		return nil, run, fmt.Errorf("%s holds no MASQUE device: run \"register\" again", opts.accountPath)
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if opts.through != "" {
		n, err := dialOuter(ctx, opts, time.Duration(opts.timeoutSec)*time.Second)
		if err != nil {
			return nil, run, err
		}
		defer func() {
			n.tunnel.Close()
			// A closed nest must not capture later dials in this process:
			// newWGTunnel routes through the `outer` global when set, so a
			// stale one makes the next chained scan bind inside a torn
			// netstack ("bind udp 172.16.0.2:0: bad local address").
			outer = nil
		}()
		outer = n
	}

	ph, err := runScan(ctx, opts, run, ips, time.Duration(opts.timeoutSec)*time.Second, plainEmit)
	if err != nil {
		return nil, run, err
	}
	if filtered(opts) {
		ph = applyFilters(ph, opts)
	}

	return projectCacheEndpoints(ph), run, nil
}

// projectCacheEndpoints projects a finished scan into the cacheable records
// connect consumes, best endpoint first — the order connect tries them in.
// Shared by the connect pipeline's internal scan and the standalone scan
// command so both write identical entries.
func projectCacheEndpoints(ph phaseResult) []cachedEndpoint {
	working := workingSorted(ph.results)
	out := make([]cachedEndpoint, 0, len(working))
	for _, r := range working {
		out = append(out, cachedEndpoint{
			Endpoint:  r.endpoint,
			IP:        r.ip.String(),
			Country:   exitRegion(r.exit),
			Colo:      exitColo(r.exit),
			NodeCity:  r.exit.coloCity,
			NodeISO:   r.exit.coloISO,
			EpPingMS:  r.epPing.Milliseconds(),
			TunPingMS: r.tunPing.Milliseconds(),
			Loss:      r.loss,
			Speed:     r.speed,
			Working:   r.ok,
		})
	}
	return out
}

// rankEndpointsBySpeed is the S1-1 ranking probe. When endpoint_rank=speed it
// measures the steady-state throughput of the top few ping-ranked working
// candidates (inside the scan's own netstack — no mihomo restart per endpoint),
// writes the result onto each record, and re-orders the set by throughput tier.
// It returns whether anything was newly measured so the caller knows to persist
// the cache. Chains are left alone: a candidate measured here would not ride the
// outer tunnel, so its number would describe the wrong path.
func rankEndpointsBySpeed(ctx context.Context, opts options, run protoRun, results []cachedEndpoint) ([]cachedEndpoint, bool) {
	if normalizeRank(opts.endpointRank) != rankSpeed || opts.through != "" {
		return results, false
	}
	probeCap := endpointRankProbeCount
	if run.isMASQUE() && !run.isH2() {
		probeCap = masqueRankProbeCount
	}
	var idx []int
	for i := range results {
		if results[i].Working && results[i].Endpoint != "" && results[i].Speed <= 0 {
			if run.isMASQUE() && len(idx) >= 2 && results[idx[1]].EpPingMS > 0 && results[idx[1]].EpPingMS < 350 && results[i].EpPingMS > 450 {
				continue
			}
			idx = append(idx, i)
			if len(idx) >= probeCap {
				break
			}
		}
	}
	if len(idx) == 0 {
		// Already measured (a cached scan that ran the probe before): just apply
		// the tier ordering, no network work.
		sortCachedByRank(results)
		return results, false
	}
	if err := ensureAccount(ctx, opts); err != nil {
		return results, false
	}
	timeout := time.Duration(opts.timeoutSec) * time.Second
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	workers := len(idx)
	maxWorkers := 4
	if run.isMASQUE() && !run.isH2() {
		maxWorkers = masqueRankProbeCount
	}
	if workers > maxWorkers {
		workers = maxWorkers
	}
	jobs := make(chan int)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		measured bool
	)
	for w := 0; w < workers; w++ {
		tn, err := newTunnel(run)
		if err != nil {
			if w == 0 {
				return results, false
			}
			break
		}
		wg.Add(1)
		go func(tn tunnel) {
			defer wg.Done()
			defer closeAfterDrain(tn)
			for i := range jobs {
				if ctx.Err() != nil {
					return
				}
				ce := results[i]
				if !tn.handshake(ctx, ce.Endpoint, timeout) {
					continue
				}
				if mbps, ok := tn.stack().speedTestMulti(ctx, rankStreams); ok {
					mu.Lock()
					results[i].Speed = mbps
					measured = true
					mu.Unlock()
					stageMsg(fmt.Sprintf("[%s] 端点 %s 稳态吞吐 %.1f Mbps", protoLabel(opts.proto), ce.Endpoint, mbps))
				}
			}
		}(tn)
	}
	go func() {
		defer close(jobs)
		for _, i := range idx {
			select {
			case <-ctx.Done():
				return
			case jobs <- i:
			}
		}
	}()
	wg.Wait()
	sortCachedByRank(results)
	return results, measured
}

// sortCachedByRank orders working endpoints first, then by the active ranking
// comparator (latency, or throughput tier when speed is opted in). Stable so
// equal candidates keep their scanned order.
func sortCachedByRank(results []cachedEndpoint) {
	sort.SliceStable(results, func(i, j int) bool {
		a, b := results[i], results[j]
		if a.Working != b.Working {
			return a.Working
		}
		if !a.Working {
			return false
		}
		return betterEndpoint(a, b)
	})
}

// writeSpeedCache persists freshly measured throughput back into the scan cache
// so later connects reuse it instead of re-probing. The TTL refresh is intended:
// a speed number is only worth keeping while it is recent.
func writeSpeedCache(opts options, results []cachedEndpoint) {
	store, err := cache.Open(cache.Options{TTL: scanTTL})
	if err != nil {
		return
	}
	cs := cachedScan{Proto: scanKeyFor(opts), IPv6: scanFamilyV6(), At: time.Now(), Results: results}
	if raw, err := json.Marshal(cs); err == nil {
		_ = store.Put(scanCacheKey(scanKeyFor(opts), scanFamilyV6()), raw)
	}
}

// ---------------------------------------------------------------------------
// Full mihomo config rendering. warpscout already renders the `proxies:` block
// for a single endpoint; a running client needs mixed-port, proxy-groups,
// rules, dns and optionally a tun block around it.
// ---------------------------------------------------------------------------

// renderClientConfig builds a complete config.yaml from the selected endpoint.
func renderClientConfig(opts options, ce cachedEndpoint, run protoRun) ([]byte, error) {
	// Mode B is a separate pipeline: imported Clash proxies become the base
	// outbound and no WARP endpoint is touched. Mode A below stays unchanged.
	if opts.connMode == "subscription" {
		return renderSubscriptionConfig(opts)
	}
	if opts.mixedPort == 0 {
		opts.mixedPort = core.DefaultMixedPort
	}
	if opts.apiPort == 0 {
		opts.apiPort = core.DefaultAPIPort
	}

	// Reuse warpscout's proxy renderer for one endpoint by rebuilding an
	// options struct with the endpoint pinned and mihomo type selected.
	renderOpts := opts
	renderOpts.confType = confTypeMihomo

	var (
		proxyBody  string
		egressName string
		// baseName is non-empty exactly when the two-axis shape is rendered:
		// Psiphon/OpenVPN ride ON this base-protocol outbound, which carries
		// their own dials. Empty means the legacy endpoint-less render.
		baseName string
	)
	switch {
	case opts.openvpnMode:
		// V2 OpenVPN exit: the final egress is a VPN Gate relay rendered as
		// mihomo's native openvpn outbound, dialled through the base protocol.
		// A chain would need a third outbound and none of the VPN Gate relays
		// is worth that complexity; the connect path refuses it, and this guard
		// keeps a stale chain from producing an unparsable config.
		if outer != nil {
			return nil, fmt.Errorf("OpenVPN 出口不支持嵌套协议")
		}
		if opts.openvpnNode == nil {
			return nil, fmt.Errorf("OpenVPN 出口缺少节点")
		}
		profile, perr := parseOVPNProfile(opts.openvpnNode.Profile)
		if perr != nil {
			return nil, fmt.Errorf("OpenVPN 节点配置无效: %w", perr)
		}
		endpoint := ce.Endpoint
		if _, _, err := net.SplitHostPort(endpoint); err != nil {
			endpoint = net.JoinHostPort(endpoint, strconv.Itoa(primaryWarpPorts[0]))
		}
		baseName = mihomoName(run)
		base, err := mihomoProxy(renderOpts, baseName, endpoint, run, opts.mtu, confDNSList(opts))
		if err != nil {
			return nil, err
		}
		// Dialled through the carrier on purpose. A direct dial was measured on
		// this network and is not usable: the relay's port answered a SYN in
		// 64ms and the first request completed in 0.63s, then the flow died with
		// "connected host has failed to respond" and every later dial timed out
		// — the OpenVPN handshake is what DPI fingerprints, so the TCP connect
		// succeeding proves nothing about whether the tunnel can stay up.
		exit := append(mihomoOpenVPNProxy(profile, nestedOpenVPNMTU(opts.mtu)), kv{"dialer-proxy", quoted(baseName)})
		proxyBody = renderProxiesYAML([][]kv{base, exit})
		egressName = mihomoOpenVPNName
	case opts.psiphonMode:
		// V1 Psiphon exit: the client's egress is Psiphon's localhost socks5,
		// rendered alongside the base protocol that Psiphon dials its own
		// servers through (without it Psiphon is a direct dial, which the
		// networks V1 targets block outright).
		endpoint := ""
		if ce.Endpoint != "" {
			endpoint = ce.Endpoint
			if _, _, err := net.SplitHostPort(endpoint); err != nil {
				endpoint = net.JoinHostPort(endpoint, strconv.Itoa(primaryWarpPorts[0]))
			}
		}
		proxies, err := mihomoProxies(renderOpts, endpoint, run)
		if err != nil {
			return nil, err
		}
		proxyBody = renderProxiesYAML(proxies)
		egressName = mihomoPsiphonName
		if endpoint != "" {
			baseName = mihomoInnerName(run, outer)
		}
	default:
		endpoint := ce.Endpoint
		if _, _, err := net.SplitHostPort(endpoint); err != nil {
			endpoint = net.JoinHostPort(endpoint, strconv.Itoa(primaryWarpPorts[0]))
		}
		proxYAML, err := renderMihomoConf(renderOpts, endpoint, run)
		if err != nil {
			return nil, err
		}
		proxyBody = strings.TrimPrefix(string(proxYAML), "proxies:\n")
		egressName = mihomoInnerName(run, outer)
	}

	var b strings.Builder
	b.WriteString("# generated by xehn (" + appName + ")\n")
	fmt.Fprintf(&b, "mixed-port: %d\n", opts.mixedPort)
	if opts.psiphonMode && baseName != "" {
		// Dedicated inbound for Psiphon's upstream. Routing by inbound is a
		// deterministic loop guard (Psiphon never reaches itself), independent
		// of whether mihomo can resolve the connecting process on this host.
		fmt.Fprintf(&b, "socks-port: %d\n", underlaySocksPort(opts.mixedPort))
	}
	writeLanBlock(&b, opts)
	fmt.Fprintf(&b, "mode: %s\n", mihomoMode(opts))
	b.WriteString("log-level: info\n")
	if opts.psiphonMode {
		// PROCESS-NAME,psiphon.exe is how the sidecar's own dials reach the
		// underlay. Without process matching they fall through to MATCH,PSIPHON
		// and loop straight back into the sidecar.
		b.WriteString("find-process-mode: always\n")
	}
	fmt.Fprintf(&b, "ipv6: %t\n", opts.ipFamily() != famV4)
	fmt.Fprintf(&b, "external-controller: 127.0.0.1:%d\n", opts.apiPort)
	// Additive core tunings (S1-4): parallel TCP dials and unified delay
	// accounting. Rendered only when the connect's capability gate confirmed the
	// running core parses them; subscription mode ships the same pair.
	if opts.tuningsOK {
		b.WriteString("tcp-concurrent: true\nunified-delay: true\n")
	}
	writeDNSAndTun(&b, opts, dnsEgressGroup(opts))

	b.WriteString("proxies:\n")
	b.WriteString(proxyBody)
	b.WriteString("\nproxy-groups:\n")
	if opts.openvpnMode {
		fmt.Fprintf(&b, "  - name: %s\n    type: select\n    proxies:\n      - %s\n", mihomoOpenVPNGroup, egressName)
		b.WriteString("rules:\n")
		for _, r := range routeRules(opts, mihomoOpenVPNGroup) {
			fmt.Fprintf(&b, "  - %s\n", r)
		}
		fmt.Fprintf(&b, "  - MATCH,%s\n", routingFallback(opts, mihomoOpenVPNGroup))
		return []byte(b.String()), nil
	}
	if opts.psiphonMode {
		if baseName != "" {
			fmt.Fprintf(&b, "  - name: %s\n    type: select\n    proxies:\n      - %s\n      - DIRECT\n", mihomoBaseGroup, baseName)
		}
		fmt.Fprintf(&b, "  - name: %s\n    type: select\n    proxies:\n      - %s\n", mihomoExitGroup, egressName)
		b.WriteString("rules:\n")
		if baseName != "" {
			// Psiphon's own dials (its dedicated inbound) go to the base
			// protocol; everything else — client traffic — exits via Psiphon.
			// Match the dedicated underlay port rather than IN-TYPE,SOCKS so
			// user SOCKS5 connections on mixed-port do not match and bypass
			// Psiphon and split routing rules.
			fmt.Fprintf(&b, "  - IN-PORT,%d,%s\n", underlaySocksPort(opts.mixedPort), mihomoBaseGroup)
			fmt.Fprintf(&b, "  - PROCESS-NAME,psiphon.exe,%s\n", mihomoBaseGroup)
		}
		for _, r := range routeRules(opts, mihomoExitGroup) {
			fmt.Fprintf(&b, "  - %s\n", r)
		}
		fmt.Fprintf(&b, "  - MATCH,%s\n", routingFallback(opts, mihomoExitGroup))
		return []byte(b.String()), nil
	}
	fmt.Fprintf(&b, "  - name: WARP\n    type: select\n    proxies:\n      - %s\n      - DIRECT\n", egressName)
	autoGroup := "  - name: auto\n    type: url-test\n    url: http://www.gstatic.com/generate_204\n    interval: 300\n    tolerance: 50\n"
	if opts.tuningsOK {
		// Lazy health-check with a bounded probe timeout (S1-4): the group only
		// tests when used, and a dark member cannot hold the scheduler hostage.
		autoGroup += "    lazy: true\n    timeout: 3000\n"
	}
	autoGroup += fmt.Sprintf("    proxies:\n      - %s\n", egressName)
	b.WriteString(autoGroup)
	b.WriteString("rules:\n")
	for _, r := range routeRules(opts, "WARP") {
		fmt.Fprintf(&b, "  - %s\n", r)
	}
	fmt.Fprintf(&b, "  - MATCH,%s\n", routingFallback(opts, "WARP"))
	return []byte(b.String()), nil
}

// mihomoMode is the core's routing mode. "Direct" is the only value the core
// needs to be told: it bypasses the proxy entirely. Everything else runs as
// "rule", where the rules below — and, when there are none, the MATCH fallback
// — send traffic to the exit. Global is deliberately NOT the core's `global`
// mode: that mode routes through mihomo's own GLOBAL selector, whose default
// pick is the first proxy in the file, which for a Psiphon session is the
// underlay rather than the exit.
func mihomoMode(o options) string {
	if o.proxyMode == modeDirect {
		return "direct"
	}
	return "rule"
}

// writeDNSAndTun emits the resolver and TUN blocks shared by both session
// renderers (WARP and subscription). Subscription mode used to omit them
// entirely, which left TUN capture with no device and DNS protection inert;
// one function keeps the two modes honest about the same guarantees.
func writeDNSAndTun(b *strings.Builder, opts options, egress string) {
	dns := confDNSList(opts)
	if len(dns) > 0 {
		b.WriteString("dns:\n  enable: true\n")
		fmt.Fprintf(b, "  ipv6: %t\n", opts.ipFamily() != famV4)
		// Bypass mode resolves in two places at once: mainland names must be
		// answered by a mainland resolver, everything else from the exit. The
		// shipped list is 8.8.8.8/1.1.1.1 over plain UDP, and on a mainland link
		// that is either blackholed (a stall per lookup before the next resolver
		// is tried) or answered by the local ISP — which is both the "domestic
		// sites are slow" symptom and the DNS leak a test reports. Splitting is
		// therefore not an optimisation here, it is the fix.
		split := opts.proxyMode == modeBypass && geoDataReady()
		var cn []string
		if split {
			cn = domesticDNSList(opts)
		}
		haveCN := len(cn) > 0
		// defaultList is what mihomo asks for an ordinary lookup. In split mode
		// the mainland resolver is the WRONG default: nameserver-policy only
		// splits geosite:cn and geosite:geolocation-!cn, so every name in
		// neither category falls through to this list. Measured in 1.1.45 with
		// AWG single-layer: whoami.ds.akahelp.net (a plain Akamai domain, in
		// neither category) was resolved by 223.5.5.5 DIRECT, and Akamai's own
		// authoritative answer reported ecs 171.11.145.0/24 — the home line —
		// while the session exit was 104.28.245.200. That is a leak with the
		// exit IP hidden.
		//
		// In split mode the default therefore becomes the encrypted foreign
		// resolver, and the mainland half is the policy's job. Everywhere else
		// the configured list stays exactly as written.
		defaultList := cn
		if split && dnsLeakProtected(opts) {
			if intl := foreignDoHList(opts, egress); len(intl) > 0 {
				defaultList = intl
			}
		}
		if len(defaultList) == 0 {
			defaultList = dns
		}
		// A plaintext resolver cannot be reached through a TCP-only exit, and plain
		// IPv6 UDP DNS inside v6-only WARP frequently fails/drops AAAA answers.
		// Left alone, mihomo either falls back to DIRECT or fails domain resolution.
		if dnsLeakProtected(opts) && !split && (!egressCarriesUDP(opts) || opts.ipFamily() == famV6 || (opts.dns == "" && (opts.proto == protoMASQUE || opts.proto == protoMASQUEH2))) {
			if intl := foreignDoHList(opts, egress); len(intl) > 0 {
				defaultList = intl
			}
		}
		if dnsLeakProtected(opts) {
			// Resolver queries follow the rule set, and the resolvers used to
			// reach the proxy servers are declared separately. Without this,
			// mihomo answers upstream directly even while traffic is proxied.
			b.WriteString("  respect-rules: true\n")
			// default-nameserver only accepts plain IPs and only exists to
			// resolve a DoH host before it can be dialled. Declare it when the
			// split has a domestic resolver, or when the default became a DoH
			// whose host is a name rather than an IP literal.
			if boot := dnsBootstrapList(opts, egress, cn); len(boot) > 0 {
				b.WriteString("  default-nameserver:\n")
				for _, s := range boot {
					fmt.Fprintf(b, "    - %s\n", s)
				}
			}
			b.WriteString("  proxy-server-nameserver:\n")
			// This list dials directly — mihomo parses it with respectRules
			// false on purpose, because it exists to resolve a proxy server
			// before that server can be used. So it can never be a foreign
			// resolver: that is a query leaving from the ISP's address for a
			// name that has no reason to leave. A domestic resolver answers
			// the handful of proxy hostnames that are not IP literals, and in
			// the UDP-less-exit case it replaces the foreign list entirely.
			psn := cn
			if len(psn) == 0 {
				if !egressCarriesUDP(opts) && opts.proxyMode != modeDirect {
					psn = defaultDomesticDNS
				} else {
					psn = dns
				}
			}
			// The rule above is the invariant, not a hint: proxy-server-nameserver
			// is parsed with respectRules OFF, so every entry in it is a plaintext
			// query that leaves straight from this machine. Measured in
			// subscription mode, whose resolver list is foreign-only: 8.8.8.8:53
			// and 1.1.1.1:53 were each dialled DIRECT from the host, i.e. the
			// exit IP was hidden and the queries still went out with the ISP's
			// source address. Fall back to the domestic pair whenever the
			// selected list carries nothing resolvable in-country.
			if !hasDomesticResolver(psn) {
				psn = defaultDomesticDNS
			}
			for _, s := range psn {
				fmt.Fprintf(b, "    - %s\n", s)
			}
		}
		b.WriteString("  nameserver:\n")
		for _, s := range defaultList {
			fmt.Fprintf(b, "    - %s\n", s)
		}
		if split {
			// The foreign half is emitted even when the user configured only
			// foreign resolvers: their choice is honoured as the default
			// resolver, but a lookup for a proxied domain still has to leave
			// through the exit rather than from this machine.
			b.WriteString("  nameserver-policy:\n")
			if haveCN {
				fmt.Fprintf(b, "    \"geosite:cn\": %s\n", cn[0])
			}
			if intl := foreignDoH(opts, egress); intl != "" {
				fmt.Fprintf(b, "    \"geosite:geolocation-!cn\": %q\n", intl)
			}
		}
		// An external DNS listener is only useful for TUN-mode hijack, and a
		// fixed 5353 bind fails outright on hosts with reserved port ranges —
		// mihomo's internal resolver works without it.
		if opts.tunMode {
			b.WriteString("  listen: 127.0.0.1:1053\n")
		}
	}
	if opts.tunMode {
		// mihomo's sing-tun falls back to MTU 9000 when the line is omitted,
		// while the WARP/MASQUE outbound's gVisor stack carries 1280. A 9000
		// byte frame cannot cross that link: it is fragmented or dropped,
		// which is exactly the "connected but downloads crawl" symptom.
		// Pin the TUN to the MTU the tunnel actually carries (or the user's
		// explicit setting), matching the scan and capability probe configs.
		tunMTU := opts.mtu
		if tunMTU <= 0 {
			tunMTU = tunnelMTU
		}
		// mixed uses Windows kernel TCP + gVisor UDP so local TUN throughput
		// is not capped by userspace TCP buffering/windowing.
		tunStack := "mixed"
		if v := strings.ToLower(strings.TrimSpace(os.Getenv("WARP_TUN_STACK"))); v == "gvisor" || v == "system" || v == "mixed" {
			tunStack = v
		}
		fmt.Fprintf(b, "tun:\n  enable: true\n  stack: %s\n  mtu: %d\n  auto-route: true\n  auto-detect-interface: true\n  inet4-address: [%s]\n  inet6-address: [%s]\n", tunStack, tunMTU, tunPrefixIPv4, tunPrefixIPv6)
		if opts.tunDevice != "" {
			// Stable name, so sessions reuse one wintun device instead of
			// creating a new one per connect. sing-tun turns this into the
			// device GUID (MD5), so a crashed session leaves a phantom node
			// that would make the next CreateAdapter fail with "Cannot create
			// a file when that file already exists" — the connect path sweeps
			// that orphan first (core.CleanStaleWintun).
			fmt.Fprintf(b, "  device: %q\n", opts.tunDevice)
		}
		if dnsLeakProtected(opts) {
			// Covers applications that ignore the system resolver: their port
			// 53 traffic enters the tunnel and is answered by mihomo instead
			// of escaping to the local network's DNS.
			b.WriteString("  dns-hijack:\n    - any:53\n")
		}
		if opts.proxyMode != modeDirect {
			// Reclaim domain metadata for cached/DoH-resolved TCP TLS/HTTP
			// flows entering TUN while preserving the original destination IP.
			// QUIC is sniffed too, and it is not cosmetic. The bypass preset
			// blocks UDP/443 for every name that is NOT geosite:cn, so a QUIC
			// flow with no domain attached falls into `NOT GEOSITE,cn` and gets
			// rejected even when the destination is mainland — the core log
			// shows 220.181.174.98:443 (Baidu) REJECTed. Adding the sniffer lets
			// the rule see the SNI and leave domestic QUIC alone.
			b.WriteString("sniffer:\n  enable: true\n  force-dns-mapping: true\n  parse-pure-ip: true\n  override-destination: false\n  sniff:\n    HTTP:\n      ports: [80, 8080-8880]\n    TLS:\n      ports: [443, 8443]\n    QUIC:\n      ports: [443]\n")
		}
	}
}

// dnsBootstrapList is what goes into default-nameserver: a plaintext resolver
// used only to resolve a DoH endpoint's hostname before it can be dialled.
// mihomo accepts plain IPs there, so a DoH whose host is already an IP literal
// (`https://8.8.8.8/...`) needs none. In bypass mode the domestic resolver is
// preferred: it answers a CN-side DoH host without a tunnel round-trip.
// dnsBootstrapList returns the plaintext resolvers used to resolve a DoH
// server's hostname before that server can be dialled.
//
// mihomo accepts only plain IPs here, and a bootstrap that is itself DoH is a
// contradiction. The mainland list is now encrypted DoH (see
// defaultDomesticDNS), so its entries must NOT be copied in wholesale — that
// produced a `default-nameserver` of DoH URLs, which cannot bootstrap anything.
// Only the plain IPs among them qualify, and when every entry is an IP literal
// (as the built-in AliDNS/DNSPod pair is) nothing needs bootstrapping at all.
func dnsBootstrapList(o options, egress string, cn []string) []string {
	if plain := plainIPsOf(cn); len(plain) > 0 {
		return plain
	}
	// Only the exit-pinned DoH case reaches here. Keep it plaintext: the
	// bootstrap is what makes the DoH dialable, so it cannot itself be DoH.
	if !egressCarriesUDP(o) && o.proxyMode != modeDirect {
		if intl := foreignDoH(o, egress); intl != "" {
			if _, err := netip.ParseAddr(dohHost(intl)); err == nil {
				// An IP literal resolves on its own; nothing to bootstrap.
				return nil
			}
			return plainDomesticBootstrap
		}
	}
	for _, s := range confDNSList(o) {
		if _, err := netip.ParseAddr(strings.SplitN(s, "#", 2)[0]); err == nil {
			continue
		}
		if host := dohHost(s); host != "" {
			if _, err := netip.ParseAddr(host); err != nil {
				return plainDomesticBootstrap
			}
		}
	}
	return nil
}

// plainIPsOf keeps only the entries that are bare IP literals, dropping any DoH
// URL. default-nameserver takes IPs only.
func plainIPsOf(list []string) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		addr := strings.SplitN(s, "#", 2)[0]
		if _, err := netip.ParseAddr(addr); err == nil {
			out = append(out, addr)
		}
	}
	return out
}

// dohHost extracts the hostname from a mihomo DoH server string, dropping the
// `#proxy` fragment and any query so the result is a bare host.
func dohHost(server string) string {
	if i := strings.IndexByte(server, '#'); i >= 0 {
		server = server[:i]
	}
	if i := strings.IndexByte(server, '?'); i >= 0 {
		server = server[:i]
	}
	u, err := url.Parse(strings.TrimSpace(server))
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// dnsLeakProtected is the precondition for the DNS hardening block: there has
// to be a resolver to send and a proxy path for it to follow.
func dnsLeakProtected(o options) bool {
	return o.dnsLeak && !o.noDNS && o.proxyMode != modeDirect
}

// egressCarriesUDP reports whether the exit the session lands on can forward
// UDP at all. Only the Psiphon sidecar cannot: it is a local socks5 listener,
// and the outbound that names it is rendered without `udp: true`, so mihomo
// treats it as a TCP-only proxy.
//
// The distinction is load-bearing for DNS. tunnel.go's matcher does
//
//	if metadata.NetWork == C.UDP && !adapter.SupportUDP() { continue }
//
// inside its rule loop. `continue` moves to the *next rule*, not to the next
// candidate, so once the resolver's own IP-CIDR rule matches a UDP-only query
// and the target proxy refuses UDP, every remaining rule is skipped and match()
// returns its final `proxies["DIRECT"]`. The query is then answered by whatever
// resolver the ISP provides — silently, because mihomo logs that as an ordinary
// DIRECT flow rather than as an error.
//
// The WARP outbounds declare `udp: true` and honour it. The OpenVPN outbound
// declares it too, but its transport is TCP-only — third_party/mihomo/openvpn
// dials TCP and has no datagram path at all. So the declaration lies, SupportUDP
// answers true, the resolver's IP-CIDR rule matches, the datagram goes nowhere,
// and the rule loop falls through to DIRECT. Measured on 1.1.61, subscription
// + OpenVPN + TUN, global preset:
//
//	CORE [UDP] mihomo --> 8.8.8.8:53 match Match using SUB-EXIT[OpenVPN Exit]
//
// with the exit in Japan, while ipspot reported the resolvers as
// 219.150.188.233 / .17 / .29 — China Telecom, Henan. The exit was hidden and
// every lookup still left from the ISP's address. Exactly the Psiphon failure
// below, through a different lie.
//
// Order matters. Psiphon is checked first because it can be layered on a
// subscription: `connMode == "subscription"` says the *carrier* is a user node,
// but the exit is still the sidecar's TCP-only socks5. Measured on 1.1.51 with
// subscription+Psiphon: the rendered config kept the plaintext resolver list
// (8.8.8.8/1.1.1.1), the IP-CIDR rule pointed at SUB-EXIT, and the core logged
// `[UDP] mihomo --> 8.8.8.8:53 doesn't match any rule using DIRECT` on a loop
// while the TCP flows beside it went through the exit. That is a DNS leak with
// the exit IP hidden — the exact failure this function exists to prevent.
//
// OpenVPN is checked next and before the subscription branch, because the exit
// is what decides: WARP+OpenVPN and subscription+OpenVPN leak identically, and
// only the carrier differs.
func egressCarriesUDP(o options) bool {
	if o.psiphonMode {
		return false
	}
	if o.openvpnMode {
		return false
	}
	if o.connMode == "subscription" {
		if p, ok := activeSubscriptionProxy(o); ok {
			return proxyCarriesUDP(p)
		}
		return true
	}
	return true
}

func activeSubscriptionProxy(o options) (ProxySpec, bool) {
	if len(o.customProxies) == 0 {
		return ProxySpec{}, false
	}
	for _, p := range o.customProxies {
		if p.Name == o.activeProxy {
			return p, true
		}
	}
	return o.customProxies[0], true
}

// proxyCarriesUDP reports whether an imported subscription proxy actually carries
// UDP DNS cleanly inside mihomo. Proxies without udp:true have SupportUDP()=false
// in mihomo (which makes tunnel.go skip rule matches and leak UDP/53 DIRECT), and
// HTTP-framed transports (ws/h2/http/grpc) commonly run over CDNs that drop UDP.
func proxyCarriesUDP(p ProxySpec) bool {
	if p.Fields != nil {
		if udp, ok := p.Fields["udp"].(bool); ok && !udp {
			return false
		}
	}
	switch strings.ToLower(strings.TrimSpace(p.Type)) {
	case "hysteria", "hysteria2", "tuic", "wireguard":
		return true
	}
	if p.Fields == nil {
		return false
	}
	udp, _ := p.Fields["udp"].(bool)
	if !udp {
		return false
	}
	if netType, ok := p.Fields["network"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(netType)) {
		case "", "tcp":
		default:
			return false
		}
	}
	return true
}

// routeRules renders the rules the selected preset describes. The order is
// DNS-server routes, proxy domains, direct domains, then the region split;
// blacklisted-only mode is the one preset whose fallback is DIRECT.
// quicBlockRule drops QUIC (HTTP/3) for everything that is not a mainland
// destination. A UDP flow cannot be matched by domain, so HTTP/3 either slips
// past the rule set or performs badly over the tunnel; the CN exclusion keeps
// HTTP/3 working for the sites where it is actually an improvement (Bilibili
// and friends). This is the rule the community configs ship, and v2rayN blocks
// udp/443 in every preset.
//
// REJECT-DROP, not REJECT. A plain REJECT answers the QUIC attempt with an
// ICMP/RST-style failure, and Chrome surfaces that to the page as
// ERR_CONNECTION_CLOSED instead of quietly falling back — measured on
// www.speedtest.net (which advertises h3 via Alt-Svc). Dropping the datagram
// silently lets Chrome's QUIC probe time out in ~300ms and retry over TCP,
// which is the behaviour this rule was always meant to produce.
const quicBlockRule = "AND,(AND,(DST-PORT,443),(NETWORK,UDP)),(NOT,((GEOSITE,cn))),REJECT-DROP"

// quicBlockRuleAll is the version without the CN exclusion, for global mode:
// there is no geo rule set to ask, and everything not local belongs in the
// tunnel anyway.
const quicBlockRuleAll = "AND,(AND,(DST-PORT,443),(NETWORK,UDP)),REJECT-DROP"

// privateRules keep the LAN local. A router page, a NAS or a printer does not
// exist at the exit, and routing them through it is the difference between
// "works" and "works until you open 192.168.1.1". Explicit CIDRs rather than
// GEOIP,private: no dependency on a database, and the list is short enough to
// read.
func privateRules() []string {
	return []string{
		"IP-CIDR,10.0.0.0/8,DIRECT,no-resolve",
		"IP-CIDR,172.16.0.0/12,DIRECT,no-resolve",
		"IP-CIDR,192.168.0.0/16,DIRECT,no-resolve",
		"IP-CIDR,100.64.0.0/10,DIRECT,no-resolve",
		"IP-CIDR,127.0.0.0/8,DIRECT,no-resolve",
		"IP-CIDR6,fc00::/7,DIRECT,no-resolve",
		"IP-CIDR6,fe80::/10,DIRECT,no-resolve",
		"DOMAIN-SUFFIX,local,DIRECT",
		"DOMAIN-SUFFIX,lan,DIRECT",
		"DOMAIN-SUFFIX,home.arpa,DIRECT",
	}
}

// cnDNSDomains are the DoH/DoT hostnames of the public DNS services in mainland
// China. They have to be reached directly for the same reason their IPs do:
// resolving the resolver through the tunnel defeats the split.
var cnDNSDomains = []string{"alidns.com", "doh.pub", "dot.pub", "360.cn", "onedns.net"}

func routeRules(o options, egress string) []string {
	if o.proxyMode == modeDirect {
		// The core bypasses every rule in direct mode: no rule set of its own.
		return nil
	}
	geo := geoDataReady()
	// GEOIP needs a database the core can actually parse. A truncated
	// geoip.metadb passes the size floor, loads without error, and then matches
	// NOTHING — every mainland IP falls through to the exit while GEOSITE keeps
	// working, which reads as "分流只坏了一半". The startup check records the
	// verdict (see validateGeoOnStart); until it runs, trust the files.
	geoIP := geo && geoIPTrusted.Load()
	var rules []string
	if o.proxyMode == modeGlobal {
		// Global keeps the LAN, guarded DoH block and the QUIC block; the MATCH
		// fallback sends everything else to the exit.
		rules = append(rules, quicBlockRuleAll)
		rules = append(rules, dnsGuardDoHBlockRules(o)...)
		return append(rules, privateRules()...)
	}
	if geo {
		rules = append(rules, quicBlockRule)
	} else {
		// Without geodata we cannot isolate domestic QUIC, so block all UDP/443
		// to force TCP/TLS through the tunnel rather than stalling UDP-less exits.
		rules = append(rules, quicBlockRuleAll)
	}
	rules = append(rules, dnsGuardDoHBlockRules(o)...)
	if dnsLeakProtected(o) {
		rules = append(rules, dnsServerRules(o, egress)...)
	}
	rules = append(rules, privateRules()...)
	for _, d := range o.domainProxy {
		rules = append(rules, "DOMAIN-SUFFIX,"+d+","+egress)
	}
	if o.proxyMode != modeBlacklist {
		// Blacklist mode's fallback is already DIRECT, so a direct-domain rule
		// would be dead weight there; the field is disabled to match.
		for _, d := range o.domainDirect {
			rules = append(rules, "DOMAIN-SUFFIX,"+d+",DIRECT")
		}
	}
	if o.proxyMode == modeBypass && geo {
		// The whitelist v2rayN ships, in mihomo syntax: Google first (some of
		// its domains live in CN categories), then the CN DNS endpoints, then
		// mainland domains and IPs, then everything else through the exit.
		// Emitted only when the data is on disk: mihomo tries to download
		// geosite.dat when it is missing and then refuses the whole config,
		// which would read as "the client is broken".
		rules = append(rules, "GEOSITE,google,"+egress)
		for _, d := range cnDNSDomains {
			rules = append(rules, "DOMAIN-SUFFIX,"+d+",DIRECT")
		}
		rules = append(rules,
			"GEOSITE,cn,DIRECT")
		if geoIP {
			rules = append(rules,
				// no-resolve: without it mihomo resolves the target just to test
				// GeoIP, and that lookup travels through the tunnel — the exact
				// per-domain round trip this preset is supposed to avoid.
				// GEOSITE already covers CN domains; this rule is for literal IPs.
				"GEOIP,CN,DIRECT,no-resolve")
		}
		rules = append(rules, "GEOSITE,geolocation-!cn,"+egress)
	}
	return rules
}

// routingFallback is where unmatched traffic goes for each preset.
func routingFallback(o options, egress string) string {
	if o.proxyMode == modeBlacklist || o.proxyMode == modeDirect {
		return "DIRECT"
	}
	return egress
}

// dnsGuardDoHBlockRules prevents browsers (e.g. Chrome/Windows 11 opportunistic
// DoH) from silently upgrading our host DNS guard resolvers (223.5.5.5,
// 119.29.29.29, etc.) to port 443/853 and bypassing mihomo's UDP/53 dns-hijack.
// Rejecting 443/853 to those IPs forces the browser back to port 53 so mihomo
// resolves all lookups according to nameserver / nameserver-policy without leaking
// or hammering 223.5.5.5:443 through an exit tunnel.
func dnsGuardDoHBlockRules(o options) []string {
	if !o.tunMode || !dnsLeakProtected(o) {
		return nil
	}
	explicitTLS := map[string]bool{}
	// Every resolver the render will actually use, not just the user's list.
	//
	// The mainland half is now encrypted DoH (defaultDomesticDNS), so the block
	// must exempt exactly those endpoints — otherwise the client rejects its own
	// resolver. Measured before this fix: `223.5.5.5:443 ... using REJECT` in the
	// core log and every mainland name returning an empty answer.
	scan := append([]string{}, confDNSList(o)...)
	scan = append(scan, domesticDNSList(o)...)
	for _, s := range scan {
		if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "tls://") {
			if u, err := url.Parse(s); err == nil {
				explicitTLS[u.Hostname()] = true
			}
		}
	}
	var cidrParts []string
	for _, ip := range []string{"223.5.5.5", "119.29.29.29", "2400:3200::1", "2402:4e00::"} {
		if explicitTLS[ip] {
			continue
		}
		if strings.Contains(ip, ":") {
			cidrParts = append(cidrParts, "(IP-CIDR6,"+ip+"/128,no-resolve)")
		} else {
			cidrParts = append(cidrParts, "(IP-CIDR,"+ip+"/32,no-resolve)")
		}
	}
	if len(cidrParts) == 0 {
		return nil
	}
	ipExpr := cidrParts[0]
	if len(cidrParts) > 1 {
		ipExpr = "(OR," + strings.Join(cidrParts, ",") + ")"
	}
	return []string{
		"AND," + ipExpr + ",(OR,(DST-PORT,443),(DST-PORT,853)),REJECT",
	}
}

// dnsServerRules pins the configured resolvers' own addresses to the tunnel.
// respect-rules only routes the DNS *connection* by rules, so in blacklist mode
// the MATCH,DIRECT fallback would otherwise send upstream queries out directly
// and defeat the leak protection. Private resolvers stay direct - a LAN DNS box
// is not reachable from the exit.
func dnsServerRules(o options, egress string) []string {
	var rules []string
	seen := map[string]bool{}
	add := func(entry string) {
		raw, _, _ := strings.Cut(strings.TrimSpace(entry), "#")
		if raw == "" {
			return
		}
		host := raw
		addr, err := netip.ParseAddr(raw)
		if err != nil {
			host = dohHost(raw)
			if host == "" {
				return
			}
			addr, err = netip.ParseAddr(host)
		}
		var rule string
		if err == nil {
			target := egress
			if addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsUnspecified() {
				target = "DIRECT"
			}
			// A domestic resolver has to stay reachable directly: bypass mode asks it
			// for CN domains, and tunnelling that query is the slowness the preset
			// exists to avoid.
			if o.proxyMode == modeBypass && isDomesticResolver(addr.String()) {
				target = "DIRECT"
			}
			if addr.Is6() {
				rule = "IP-CIDR6," + addr.String() + "/128," + target
			} else {
				rule = "IP-CIDR," + addr.String() + "/32," + target
			}
		} else {
			target := egress
			if o.proxyMode == modeBypass && isDomesticDNSDomain(host) {
				target = "DIRECT"
			}
			rule = "DOMAIN," + host + "," + target
		}
		if !seen[rule] {
			seen[rule] = true
			rules = append(rules, rule)
		}
	}
	for _, s := range confDNSList(o) {
		add(s)
	}
	if (o.proxyMode == modeBypass && geoDataReady()) || !egressCarriesUDP(o) || o.ipFamily() == famV6 {
		for _, intl := range foreignDoHList(o, egress) {
			add(intl)
		}
	}
	return rules
}

func isDomesticDNSDomain(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	for _, d := range cnDNSDomains {
		if h == d || strings.HasSuffix(h, "."+d) {
			return true
		}
	}
	return false
}

// domesticResolvers are the public DNS services inside mainland China. Only
// these are trusted to answer CN lookups directly; everything else keeps
// following the tunnel so foreign answers stay unpoisoned.
var domesticResolvers = map[string]bool{
	"223.5.5.5":         true,
	"223.6.6.6":         true,
	"119.29.29.29":      true,
	"182.254.116.116":   true,
	"114.114.114.114":   true,
	"114.114.115.115":   true,
	"180.76.76.76":      true,
	"2400:3200::1":      true,
	"2400:3200:baba::1": true,
}

func isDomesticResolver(s string) bool { return domesticResolvers[s] }

// hasDomesticResolver reports whether a resolver list holds at least one
// mainland resolver. proxy-server-nameserver needs one: it dials directly, so a
// list made only of foreign resolvers turns every proxy-hostname lookup into a
// plaintext query sent from this machine's own address.
func hasDomesticResolver(list []string) bool {
	for _, s := range list {
		if domesticResolvers[s] {
			return true
		}
	}
	return false
}

// defaultDomesticDNS is what a bypass session resolves mainland names with when
// the user never configured a resolver of their own.
//
// DoH, not plaintext. The shipped default list is 8.8.8.8/1.1.1.1/1.0.0.1, and
// none of those may answer a mainland name — plain UDP to them is blackholed or
// answered by the local ISP.
//
// The mainland pair used to be plain IPs (`223.5.5.5`, `119.29.29.29`), which is
// the same problem one step closer: every mainland lookup left as plaintext
// UDP/53, and mainland ISPs intercept ALL UDP/53 regardless of destination. A
// DNS-leak test then reported the ISP's own resolver — measured on the user's
// line: `123.161.62.177` and `36.99.143.37`, both Henan Telecom, while the
// session exit was in Japan and Singapore. That is a genuine leak: the ISP sees
// every mainland name resolved even though the traffic itself is tunnelled.
//
// Encrypted DNS to the SAME providers keeps the mainland geolocation (the whole
// point of splitting) and removes the interception. IP-literal URLs are used on
// purpose: they need no bootstrap lookup, so this list works before any
// resolver exists.
var defaultDomesticDNS = []string{
	// The SECONDARY addresses of each provider, on purpose.
	//
	// The primary pair (223.5.5.5 / 119.29.29.29) is what the host DNS guard
	// points the adapters at, and dnsGuardDoHBlockRules rejects 443/853 to those
	// exact IPs so a browser cannot silently upgrade them to DoH and bypass the
	// port-53 hijack. Reusing them here would make the client reject its own
	// resolver — measured: `223.5.5.5:443 ... using REJECT` and every mainland
	// name answering empty.
	//
	// These secondaries serve the same DoH with certificates that cover the IP,
	// so no bootstrap lookup is needed and the block rules stay intact.
	"https://223.6.6.6/dns-query",  // AliDNS secondary
	"https://1.12.12.12/dns-query", // DNSPod secondary
}

// plainDomesticBootstrap is the plaintext pair used ONLY to bootstrap a DoH
// server whose host is a name. It never answers user queries, so it cannot leak
// a browsing history — at most it reveals that this client uses AliDNS/DNSPod,
// and only when the DoH endpoints are given by name rather than by IP.
var plainDomesticBootstrap = []string{"223.5.5.5", "119.29.29.29"}

// domesticDNSList returns every mainland resolver the user configured. Only when
// nothing was configured at all — so the list in play is our own default — does
// it supply the built-in pair: that default is 8.8.8.8/1.1.1.1, which cannot
// answer a mainland name, and resolving baidu.com abroad is the bug this split
// exists to fix. An explicit custom list is left alone, even if it has no
// domestic entry.
func domesticDNSList(o options) []string {
	var out []string
	for _, s := range confDNSList(o) {
		if domesticResolvers[s] {
			out = append(out, s)
		}
	}
	// "No list configured" and "the mode filled in its own default" are the same
	// case for this decision: neither is a user asking to resolve mainland names
	// abroad. Missing the second one is what silently dropped
	// `nameserver-policy: "geosite:cn"` from subscription mode and made every
	// mainland site resolve through the exit (measured: 大陆站点连通 6%).
	if len(out) == 0 && (o.dns == "" || o.dns == o.dnsForeignDefault) {
		return defaultDomesticDNS
	}
	return out
}

// dnsEgressGroup names the group a foreign lookup has to leave through. Pinning
// the resolver to it is what turns "resolve abroad" into "resolve abroad, from
// there"; without a tag mihomo dials the resolver from this machine, which is
// precisely the leak a DNS test reports.
func dnsEgressGroup(o options) string {
	if o.connMode == "subscription" {
		return subExitGroup
	}
	switch {
	case o.openvpnMode:
		return mihomoOpenVPNGroup
	case o.psiphonMode:
		return mihomoExitGroup
	}
	return mihomoBaseGroup
}

// foreignDoH is the resolver for the domains this preset sends through the
// tunnel. Plain UDP cannot be used for it: it either leaks to the local resolver
// or is dropped outright, and a SOCKS5 exit generally has no UDP ASSOCIATE, so
// DoH over the exit's TCP is the one form that both leaves the country and comes
// back with an answer. A dead exit then fails the lookup instead of quietly
// answering from the ISP, which is the behaviour a leak test should see.
func foreignDoH(o options, egress string) string {
	list := foreignDoHList(o, egress)
	if len(list) == 0 {
		return ""
	}
	return list[0]
}

// foreignDoHList returns all configured non-domestic resolvers (upgraded to DoH
// when given as plain IPs) followed by redundant public DoH fallbacks so one
// rate-limited or unreachable resolver cannot stall TUN DNS lookups.
func foreignDoHList(o options, egress string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(base string) {
		if base == "" || seen[base] {
			return
		}
		seen[base] = true
		if egress == "" {
			out = append(out, base)
		} else {
			out = append(out, base+"#"+egress)
		}
	}
	for _, s := range confDNSList(o) {
		if domesticResolvers[s] {
			continue
		}
		// An endpoint the user already encrypted is kept as written; a plain
		// address is upgraded, because that is the form that cannot leak.
		if strings.HasPrefix(s, "https://") || strings.HasPrefix(s, "tls://") {
			add(s)
			continue
		}
		if addr, err := netip.ParseAddr(s); err == nil &&
			!addr.IsPrivate() && !addr.IsLoopback() && !addr.IsLinkLocalUnicast() {
			if addr.Is6() {
				add("https://[" + addr.String() + "]/dns-query")
			} else {
				add("https://" + addr.String() + "/dns-query")
			}
		}
	}
	if o.ipFamily() == famV6 {
		add("https://[2606:4700:4700::1111]/dns-query")
		add("https://[2606:4700:4700::1001]/dns-query")
		add("https://[2001:4860:4860::8888]/dns-query")
	} else {
		add("https://8.8.8.8/dns-query")
		add("https://1.1.1.1/dns-query")
		add("https://1.0.0.1/dns-query")
	}
	return out
}

// foreignDNS is the mirror image: the first configured resolver outside
// mainland China, used for the domains this preset sends through the tunnel. A
// CN resolver answers those with CN-optimised (and sometimes poisoned) results,
// so the lookup has to travel with the traffic.
func foreignDNS(o options) string {
	for _, s := range confDNSList(o) {
		addr, err := netip.ParseAddr(s)
		if err != nil {
			continue
		}
		if domesticResolvers[s] || addr.IsPrivate() || addr.IsLoopback() || addr.IsLinkLocalUnicast() {
			continue
		}
		return s
	}
	return ""
}

// geoDataReady reports whether the geo databases the rules need are on disk.
// GEOSITE and GEOIP are separate files; requiring both is what keeps a half
// installed database from failing the whole config at load time.
//
// The size floor matters: a failed download leaves a truncated file, and a
// present-but-empty database fails the config exactly like a missing one —
// only later, at connect time, with a much worse error message.
func geoDataReady() bool {
	dir, err := coreDir()
	if err != nil {
		return false
	}
	if core.GeoDataReady(dir) {
		return true
	}
	// Older installs may carry the legacy geoip.dat instead of geoip.metadb.
	const floor = 512 * 1024
	bigEnough := func(name string) bool {
		fi, err := os.Stat(filepath.Join(dir, name))
		return err == nil && fi.Size() >= floor
	}
	return bigEnough("geosite.dat") && bigEnough("geoip.dat")
}

// validateGeoOnStart parses the databases once, off the connect path, and
// records the verdict for routeRules.
//
// Why it is needed at all: GeoDataReady only checks size, and a truncated
// geoip.metadb passes that floor. mihomo then loads it without complaining and
// GEOIP,CN silently matches nothing — the split still "works" for domains
// (GEOSITE) while every mainland IP takes the exit, and the home page's country
// tile falls back to "—" because nothing resolves the exit IP either. That is
// exactly the 1.1.56 report. Dropping the GEOIP rule is a graceful half-split;
// keeping it against broken data is a silent total failure.
func validateGeoOnStart() {
	dir, err := coreDir()
	if err != nil || !core.GeoDataReady(dir) {
		return
	}
	if verr := core.GeoDataValidCached(dir); verr != nil {
		geoIPTrusted.Store(false)
		log.Printf("geo: geoip.metadb 无法被内核解析（%v），本次分流只用域名规则，并安排重新下载", verr)
		return
	}
	geoIPTrusted.Store(true)
}

// dataPlaneSources are the URLs a data-plane probe proves itself with, tried in
// order until one answers. Every one is a hostname, so a completed request
// through the mixed port exercises DNS + TCP + TLS + HTTP inside the tunnel in
// one round-trip - the only kind of evidence that distinguishes a live tunnel
// from one whose handshake succeeded and whose packets then went nowhere.
//
// Three of them because each can refuse a given egress for reasons that have
// nothing to do with the tunnel: Cloudflare 403s some CN exits, and an echo
// service can simply be down. One answered request is proof; three refusals
// are not proof of anything, which is why all three failing is a failure.
var dataPlaneSources = []string{
	"https://speed.cloudflare.com/meta",
	// The IP echo sits before Cloudflare's trace on purpose: VPN Gate exits
	// intermittently cannot reach Cloudflare at all, and the probe budget used
	// to be spent entirely on the two Cloudflare sources before this one was
	// tried. The echo answers with the exit IP, which is what the home tile
	// needs; the trace only adds colo/city when Cloudflare is reachable.
	//
	// This used to be api.ipify.org, which is a false-failure generator: that
	// hostname resets the TLS handshake from mainland China on *every* attempt
	// (measured without any tunnel: curl exit 35, "Recv failure: Connection was
	// reset", HTTP 000). A three-source probe that spends its budget on a
	// source that can never answer reports a healthy exit as dead — exactly
	// the "connected, then red errors a moment later" report on an OpenVPN
	// session whose relay was fine. Only use echoes verified reachable from
	// the host the probe runs on.
	"https://api64.ipify.org",
	"https://www.cloudflare.com/cdn-cgi/trace",
	// Last resort for exits that blackhole Cloudflare altogether. amazonaws is
	// an anycast endpoint with no China presence to speak of, so it is a
	// genuinely independent fourth opinion rather than another Cloudflare path.
	"https://checkip.amazonaws.com",
	// A source that carries NO exit IP on purpose, as a reachability backstop.
	//
	// Measured on 1.1.52: a subscription exit that sustained 364 KB/s answered
	// speed.cloudflare.com with a 2xx and an empty body, and timed out on the
	// three IP echoes. Every source that could name the exit failed while the
	// tunnel forwarded bytes perfectly — the probe declared a working session
	// dead and the guard restarted it. A static CDN object proves the one thing
	// that matters here (bytes cross the tunnel) and is served from infrastructure
	// the exits above do not share.
	"https://cdn.jsdelivr.net/npm/three@0.160.0/build/three.min.js",
}

// probeTimeout bounds one source's round-trip. Deliberately short: with a dead
// endpoint the attempt hangs for the whole timeout, and a probe that walks
// three sources is otherwise long enough to look like a stalled connect.
const probeTimeout = 5 * time.Second

// probeBudget caps one whole probe regardless of how many sources it walks. A
// healthy tunnel answers the first source in well under a second, so the budget
// only ever bites on the failing path - and there it is what decides how soon a
// torn-down endpoint is noticed: every second of extra per-probe time is a
// second of "connected" over a browser that loads nothing.
//
// It has to be wide enough to actually reach the sources it claims to try.
// probeBudget was 9s while probeTimeout was 5s, so a probe could only ever
// attempt two of the four sources: the first burned 5s, the second got the
// remaining 4s, and the budget was gone. The two that never ran are precisely
// the two that rescue a filtered egress - cloudflare trace and amazonaws - so a
// Psiphon exit that blocks ipify looked dead on every single check. Measured on
// 1.1.51: `数据面探测失败 (3/3): Get "https://api64.ipify.org": context deadline
// exceeded`, three times in a row, followed by a needless Psiphon restart. Three
// sources at the full per-source ceiling is the minimum that keeps the promise
// the source list makes.
const probeBudget = 3*probeTimeout + time.Second

// fetchExitProbe queries the live tunnel's exit metadata (IP, colo, country)
// through the local mixed port, so status reflects the running connection.
//
// It answers exactly one question: does a real request through this proxy
// complete? Every mihomo state short of that - a black-holed tunnel answering
// the CONNECT with its own 502/504, an edge 403ing this egress, a resolver that
// cannot resolve - is a failure here, never a "connected" whose payload is a
// browser that cannot load a page. Returning without an error means at least
// one source answered 2xx through the tunnel.
// exitProbeClients caches one client per mixed port. The status loop probes the
// exit every 2 seconds; building a fresh Transport on each poll leaked a
// connection pool plus its reader goroutines every time, which is the
// handle/working-set climb visible while connected (~45 handles and ~2.5MB per
// minute). Caching also lets the probe reuse its TCP+TLS connection, so it costs
// less than it did.
var (
	exitProbeMu      sync.Mutex
	exitProbeClients = map[int]*http.Client{}
)

func exitProbeClient(mixedPort int) *http.Client {
	// The cache is keyed by port only. The client carries no Timeout: each
	// request gets its own deadline from fetchExitProbe, which lets one probe
	// use a wider ceiling for a cold lazy-dialled tunnel while the 2s status
	// poll keeps the short one — and it keeps the shared connection pool free
	// of a mutated field two goroutines would otherwise race on.
	exitProbeMu.Lock()
	defer exitProbeMu.Unlock()
	if c, ok := exitProbeClients[mixedPort]; ok {
		return c
	}
	c := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(mustParseURL("http://127.0.0.1:" + strconv.Itoa(mixedPort))),
		},
	}
	exitProbeClients[mixedPort] = c
	return c
}

// probeSourceResult is one source's answer to "does a request complete?".
type probeSourceResult struct {
	state clientState
	code  int
	err   error
	// reachable is true for any 2xx, even one that carries no exit IP (a static
	// CDN object). It proves the tunnel forwards bytes, which is the question.
	reachable bool
}

// probeOneSource asks a single URL through the proxy and classifies the answer.
func probeOneSource(client *http.Client, u string, timeout time.Duration) probeSourceResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return probeSourceResult{err: err}
	}
	// speed.cloudflare.com/meta answers 403 (or an empty {}) without a Referer;
	// every other /meta caller (fetchMeta, the speed test) sets metaReferer.
	// Without it the primary source always refuses, so the probe could never
	// populate colo/country/city from a live tunnel.
	if strings.HasPrefix(u, "https://speed.cloudflare.com") {
		req.Header.Set("Referer", metaReferer)
	}
	resp, err := client.Do(req)
	if err != nil {
		return probeSourceResult{err: err}
	}
	body := make([]byte, 4096)
	n, _ := resp.Body.Read(body)
	resp.Body.Close()
	raw := string(body[:n])
	var out clientState
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Not evidence. 502/504 is mihomo reporting that its own dial through
		// the tunnel timed out — the canonical dark tunnel — and a 4xx is an
		// edge refusing this exit.
		return probeSourceResult{code: resp.StatusCode}
	}
	m := parseMeta(raw)
	if m.colo != "" || m.loc != "" {
		out.Country, out.Colo, out.NodeCity = m.loc, m.colo, m.coloCity
	}
	if m.ip != "" {
		out.ExitIP = m.ip
	}
	if out.ExitIP == "" {
		if ip := traceField(raw, "ip"); ip != "" {
			out.ExitIP = ip
		}
	}
	if out.Country == "" {
		if loc := traceField(raw, "loc"); len(loc) == 2 {
			out.Country = strings.ToUpper(loc)
		}
	}
	if out.Colo == "" {
		if colo := traceField(raw, "colo"); colo != "" {
			out.Colo = colo
		}
	}
	if out.ExitIP == "" {
		// ipify answers with the bare address as the whole body.
		if ip := strings.TrimSpace(raw); net.ParseIP(ip) != nil {
			out.ExitIP = ip
		}
	}
	if out.ExitIP != "" && out.Country == "" {
		out.Country = lookupCountryMMDB(out.ExitIP)
	}
	return probeSourceResult{state: out, code: resp.StatusCode, reachable: true}
}

// fetchExitProbe answers "does a real request complete through this proxy?".
// A zero sourceTimeout/budget means the steady-state values (probeTimeout,
// probeBudget); the connect gate passes a wider pair for its first probe on a
// lazily-dialled protocol, where the very request it sends is also the one that
// triggers the tunnel's dial.
//
// All sources are asked AT ONCE, first success wins.
//
// They used to be walked in sequence under a shared budget, which made the
// verdict depend on which source happened to be slow rather than on whether the
// tunnel worked. Measured on 1.1.52 against a subscription exit that carries
// 364 KB/s perfectly well: speed.cloudflare.com returned a 2xx with an EMPTY
// body (its /__down is throttled for some exits), the request still burned the
// per-source ceiling, and the probe spent its whole budget before reaching the
// sources that would have answered. The health guard then saw three consecutive
// failures and tore a working session down — the "connects, then drops and
// reconnects" report.
//
// Racing them fixes both halves: a slow source no longer spends the budget the
// others needed, and every source gets a chance on every probe.
func fetchExitProbe(mixedPort int, sourceTimeout, budget time.Duration) (clientState, error) {
	if sourceTimeout <= 0 {
		sourceTimeout = probeTimeout
	}
	if budget <= 0 {
		budget = probeBudget
	}
	client := exitProbeClient(mixedPort)

	// Per-source ceiling is capped by the whole-probe budget, so one source can
	// never outlive the probe.
	timeout := sourceTimeout
	if budget < timeout {
		timeout = budget
	}

	results := make(chan probeSourceResult, len(dataPlaneSources))
	for _, u := range dataPlaneSources {
		go func(u string) {
			results <- probeOneSource(client, u, timeout)
		}(u)
	}

	var (
		out      clientState
		proven   bool
		lastErr  error
		lastCode int
		geoGrace <-chan time.Time
	)
	pending := len(dataPlaneSources)
collect:
	for pending > 0 {
		select {
		case r := <-results:
			pending--
			if r.reachable {
				if !proven {
					proven = true
					out = r.state
				}
				if r.state.ExitIP != "" {
					if r.state.Country != "" {
						out = r.state
						return out, nil
					}
					if out.ExitIP == "" {
						out = r.state
					}
					if pending > 0 && geoGrace == nil {
						geoGrace = time.After(350 * time.Millisecond)
					}
				}
				continue
			}
			if r.err != nil {
				if lastErr == nil {
					lastErr = r.err
				}
				continue
			}
			if lastCode == 0 {
				lastCode = r.code
			}
		case <-geoGrace:
			break collect
		}
	}
	if proven {
		if out.ExitIP != "" && out.Country == "" {
			out.Country = lookupCountryMMDB(out.ExitIP)
		}
		// The tunnel forwards bytes but no source identified the exit. That is
		// still a live tunnel: reporting it dead is what tears sessions down.
		return out, nil
	}
	if lastErr != nil {
		return out, lastErr
	}
	return out, fmt.Errorf("probe via tunnel: HTTP %d", lastCode)
}

// traceField pulls one "key=value" line out of Cloudflare's /cdn-cgi/trace body.
func traceField(body, key string) string {
	for _, line := range strings.Split(body, "\n") {
		if v, ok := strings.CutPrefix(line, key+"="); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// probeDNSTunnel proves the DNS path through the proxy, which the round-trip
// above only proves implicitly: every source there is a hostname, so a failed
// lookup surfaces as the same generic error a dead tunnel gives. Resolving
// explicitly separates the two, because DNS failing while TCP still connects
// has a different fix (the resolver list) from the tunnel being torn down.
func probeDNSTunnel(mixedPort int) error {
	// Same cached client as the exit probe: this runs on every connect and on
	// every retry, and a fresh Transport per call leaks its pool. That client
	// carries no Timeout on purpose (fetchExitProbe supplies a per-request
	// deadline), so the deadline is attached here.
	client := exitProbeClient(mixedPort)
	ctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		"https://dns.google/resolve?name=cloudflare.com&type=A", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body := make([]byte, 4096)
	n, _ := resp.Body.Read(body)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("DNS over proxy: HTTP %d", resp.StatusCode)
	}
	if !strings.Contains(string(body[:n]), "\"Answer\"") {
		return fmt.Errorf("DNS over proxy: no answer record")
	}
	return nil
}

// v6ProbeClients caches one client per mixed port for the IPv6 probe.
//
// fetchV6State runs inside checkDataPlane, which the health guard calls every
// 10 seconds. Building a fresh Transport on each call leaked a connection pool
// and its reader goroutines per poll — the same handle/working-set climb
// documented for the exit probe (see exitProbeClient). The transport is
// identical for a given port, so one client serves every call.
var (
	v6ProbeMu      sync.Mutex
	v6ProbeClients = map[int]*http.Client{}
)

func v6ProbeClient(mixedPort int) *http.Client {
	v6ProbeMu.Lock()
	defer v6ProbeMu.Unlock()
	if c, ok := v6ProbeClients[mixedPort]; ok {
		return c
	}
	c := &http.Client{
		Timeout: 6 * time.Second,
		Transport: &http.Transport{
			Proxy: http.ProxyURL(mustParseURL("http://127.0.0.1:" + strconv.Itoa(mixedPort))),
		},
	}
	v6ProbeClients[mixedPort] = c
	return c
}

// fetchV6State proves the tunnel carries IPv6 by fetching Cloudflare's trace
// from a v6-only literal address through the proxy (and falling back to
// api6.ipify.org if the Cloudflare literal refuses). Trace also carries country
// and colo so v6-only sessions populate the Home geo tile.
func fetchV6State(mixedPort int) (clientState, error) {
	client := v6ProbeClient(mixedPort)
	var lastErr error
	if resp, err := client.Get("https://[2606:4700:4700::1111]/cdn-cgi/trace"); err == nil {
		body := make([]byte, 4096)
		n, _ := resp.Body.Read(body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			raw := string(body[:n])
			if ip := traceField(raw, "ip"); strings.Contains(ip, ":") {
				return clientState{
					ExitIP:   ip,
					ExitIPv6: ip,
					Country:  traceField(raw, "loc"),
					Colo:     traceField(raw, "colo"),
				}, nil
			}
		} else {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
	} else {
		lastErr = err
	}
	if resp, err := client.Get("https://api6.ipify.org"); err == nil {
		body := make([]byte, 256)
		n, _ := resp.Body.Read(body)
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			raw := strings.TrimSpace(string(body[:n]))
			if addr := net.ParseIP(raw); addr != nil && addr.To4() == nil {
				return clientState{ExitIP: raw, ExitIPv6: raw}, nil
			}
		} else if lastErr == nil {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
	} else if lastErr == nil {
		lastErr = err
	}
	if lastErr != nil {
		return clientState{}, lastErr
	}
	return clientState{}, fmt.Errorf("no IPv6 exit in trace reply")
}

func fetchV6Probe(mixedPort int) (string, error) {
	st, err := fetchV6State(mixedPort)
	return st.ExitIPv6, err
}

func distinctExitIPv6(s clientState) string {
	v6 := strings.TrimSpace(s.ExitIPv6)
	if v6 == "" || v6 == strings.TrimSpace(s.ExitIP) {
		return ""
	}
	return v6
}

// fetchSessionProbe probes a live session with a source its tunnel can reach:
// v6-only sessions use the v6 probe, everything else the hostname sources (and
// dual-stack also keeps the v6 exit address updated).
func fetchSessionProbe(mixedPort int, family string) (clientState, error) {
	if family == famV6 {
		return fetchV6State(mixedPort)
	}
	st, err := fetchExitProbe(mixedPort, 0, 0)
	if err != nil {
		return st, err
	}
	if family == famBoth {
		if v6st, v6err := fetchV6State(mixedPort); v6err == nil {
			st.ExitIPv6 = v6st.ExitIPv6
		}
	}
	return st, nil
}

// writeLanBlock emits allow-lan, bind-address and the optional authentication
// entry. Shared by the WARP renderer and the subscription renderer so the two
// cannot drift: allow-lan with a loopback bind looks enabled but is unreachable,
// and a missing authentication line would silently drop the user's password.
func writeLanBlock(b *strings.Builder, opts options) {
	fmt.Fprintf(b, "allow-lan: %t\n", opts.allowLan)
	if !opts.allowLan {
		b.WriteString("bind-address: 127.0.0.1\n")
		return
	}
	b.WriteString("bind-address: \"*\"\n")
	if opts.lanAuth != "" {
		// mihomo's shape is a list of "user:pass" strings.
		fmt.Fprintf(b, "authentication:\n  - %q\n", opts.lanAuth)
	}
}

// coldProbeWindow returns the per-source ceiling and whole-probe budget for the
// first data-plane probe of the given protocol.
//
// The first request of a session is special for any protocol whose dial is lazy.
// WireGuard/AWG handshake while the core reports ready, so 5s (and the 2s retry)
// is enough. MASQUE does not: mihomo dials CONNECT-IP on the first request
// through the outbound, and this probe *is* that request — so the 5s ceiling
// cancels the very dial it is waiting for, and the retry then lands mid-dial and
// does the same. Measured on this line against 162.159.198.1/2 (LAX, 279-333ms):
// first request 2.58-4.13s typical and 7.18s on a bad draw, while the same
// endpoint answers in 0.7-2.4s once warm. A healthy cold endpoint therefore read
// as dead, which is how four working MASQUE candidates produced three
// "数据面验证失败" lines and a 90-second connect instead of one 5-second one.
func coldProbeWindow(proto string) (sourceTimeout, budget time.Duration) {
	if proto == protoMASQUE || proto == protoMASQUEH2 {
		return masqueColdProbeTimeout, masqueColdProbeBudget
	}
	return probeTimeout, probeBudget
}

// verifyTunnel is the data-plane gate between "the core process is listening"
// and "Connected": a tunnel counts only after a real HTTPS round-trip through
// the mixed port, an IPv6 round-trip when the config asked for v6, and an exit
// IP query. logf receives one line per check so the GUI log can narrate the
// state machine (Handshaking → Tunnel Ready → Data Plane Verification).
func verifyTunnel(opts options, logf func(string)) (clientState, error) {
	family := opts.ipFamily()
	if family == famV6 {
		return verifyTunnelV6Only(opts, logf)
	}
	logf("数据面验证：HTTPS 经隧道访问…")
	srcTO, budget := coldProbeWindow(opts.proto)
	probe, perr := fetchExitProbe(opts.mixedPort, srcTO, budget)
	if perr != nil {
		// The first probe races the tunnel's own dial (the WG trigger packet is
		// dropped; a MASQUE CONNECT-IP exchange may not even have started), so
		// one retry absorbs a healthy-but-slow endpoint. The retry keeps the
		// same window — dropping back to the steady-state one made the second
		// attempt a repeat of the first rather than a chance for the dial to
		// finish.
		time.Sleep(verifyRetryDelay)
		logf("首次探测未通过，重试…")
		probe, perr = fetchExitProbe(opts.mixedPort, srcTO, budget)
	}
	if perr != nil {
		// Say which half broke. Every probe source is a hostname, so a
		// completed request already implies the resolver worked; an explicit
		// lookup here only separates "DNS is dead" from "the tunnel is dark",
		// which need different fixes and used to look identical in the log.
		if derr := probeDNSTunnel(opts.mixedPort); derr != nil {
			return probe, fmt.Errorf("HTTPS 请求超时/失败（且隧道内 DNS 不可用）: %w (DNS: %v)", perr, derr)
		}
		return probe, fmt.Errorf("HTTPS 请求超时/失败（隧道内 DNS 正常）: %w", perr)
	}
	logf("HTTPS 数据面验证成功")

	// Throughput gate: a tunnel that answers a tiny request but cannot carry a
	// real payload is the "connected but nothing loads" state — a half-dead
	// endpoint that handshakes and then stalls, or an exit throttled to nothing.
	// One meaningful transfer has to complete, so such a tunnel fails HERE, where
	// the candidate loop can rotate, instead of reaching the user as Connected.
	// An OpenVPN exit downloads a larger payload: the same transfer also feeds
	// the speed ranking, and 128 KiB cannot tell a healthy relay from one that
	// merely avoided stalling.
	payloadBytes, payloadTimeout := verifyPayloadBytes, verifyPayloadTimeout
	if opts.openvpnMode {
		payloadBytes, payloadTimeout = openvpnSpeedProbeBytes, openvpnSpeedProbeTimeout
	}
	logf("数据面验证：吞吐（下载载荷）…")
	bps, terr := probeThroughput(opts.mixedPort, payloadBytes, payloadTimeout)
	if terr != nil {
		// The small HTTPS probe above already proved the tunnel carries data.
		// A pinned relay is an explicit user choice: on slow public VPNGate
		// relays the bulk transfer can time out while ordinary browsing still
		// works, and failing here silently rotates the user to another country.
		// Keep the relay, report zero speed, and let the speed gate (which is
		// deliberately disabled for pins) decide instead.
		if opts.openvpnMode && opts.openvpnNodePin != "" {
			logf("固定节点吞吐探测超时，保留用户选择的出口（小请求已通）")
			probe.MeasuredBps = 0
		} else {
			return probe, fmt.Errorf("隧道能握手但无法传输数据: %w", terr)
		}
	} else {
		probe.MeasuredBps = bps
		logf("吞吐验证成功")
	}

	// DNS, as its own line: the round-trip above proves it implicitly (every
	// source is a hostname resolved inside the tunnel), so this is a report,
	// not a gate - a third-party lookup service being unreachable must not
	// fail a tunnel that just carried traffic.
	if derr := probeDNSTunnel(opts.mixedPort); derr == nil {
		logf("DNS 数据面验证成功")
	} else {
		logf("提示：DNS 复核服务不可用（" + derr.Error() + "）")
	}

	if family != famV4 {
		logf("数据面验证：IPv6 经隧道访问…")
		if v6st, err := fetchV6State(opts.mixedPort); err == nil {
			probe.ExitIPv6 = v6st.ExitIPv6
			logf("IPv6 数据面验证成功，出口 " + v6st.ExitIPv6)
		} else {
			return probe, fmt.Errorf("IPv6 验证失败: %w", err)
		}
	}

	if probe.ExitIP == "" {
		// The tunnel itself is proven (HTTPS crossed it); only the echo
		// services refused. Report it honestly instead of failing a live
		// tunnel — the status loop keeps retrying the exit fields.
		logf("警告：出口 IP 获取失败（探测源站拒绝），隧道已验证存活")
	} else {
		logf("出口 IP: " + probe.ExitIP)
	}
	return probe, nil
}

// verifyTunnelV6Only is the v6-only gate. The shared probe sources are v4
// hostnames, so a v6-only tunnel would fail them by design; the gate is a
// request to a v6 literal instead, which exercises DNS-free IPv6 end to end.
// Throughput is not re-probed here: the v6 trace round-trip already crossed the
// tunnel with a real TLS payload, and the only v6-literal transfer available is
// that same trace, so a second copy would measure nothing new.
func verifyTunnelV6Only(opts options, logf func(string)) (clientState, error) {
	logf("数据面验证：IPv6 经隧道访问…")
	v6st, err := fetchV6State(opts.mixedPort)
	if err != nil {
		// Same race as the v4 path: the first packet wakes the WG handshake.
		time.Sleep(verifyRetryDelay)
		logf("首次 IPv6 探测未通过，重试…")
		v6st, err = fetchV6State(opts.mixedPort)
	}
	if err != nil {
		if derr := probeDNSTunnel(opts.mixedPort); derr != nil {
			return clientState{}, fmt.Errorf("IPv6 请求超时/失败（且隧道内 DNS 不可用）: %w (DNS: %v)", err, derr)
		}
		// DNS inside the tunnel answered, so the tunnel itself is up and only the
		// IPv6 leg failed. In subscription mode that is the node's own egress
		// lacking IPv6 — the client did its part (ipv6:true, the probe routed
		// through the node), so say whose limitation it is.
		if opts.connMode == "subscription" {
			return clientState{}, fmt.Errorf("IPv6 请求超时/失败（隧道内 DNS 正常，但节点出站不通 IPv6）: %w；该节点可能只支持 IPv4 出站，请在「设置 → IP 协议」改用 IPv4 或双栈", err)
		}
		return clientState{}, fmt.Errorf("IPv6 请求超时/失败（隧道内 DNS 正常）: %w", err)
	}
	logf("IPv6 数据面验证成功，出口 " + v6st.ExitIPv6)
	if derr := probeDNSTunnel(opts.mixedPort); derr == nil {
		logf("DNS 数据面验证成功")
	} else {
		logf("提示：DNS 复核服务不可用（" + derr.Error() + "）")
	}
	return v6st, nil
}

// verifyPayloadBytes is what the connect probe asks the source for, and
// verifyPayloadTimeout bounds the whole attempt. Neither is a gate any more:
// the read is ended by the steady-state window (connectWarmup+connectWindow),
// and the gate is connectGateBytes — a tunnel that moves 64 KiB is carrying
// data, whether it took a second or ten.
//
// It used to be 128 KiB within 12s, and the number that came out of it was
// reported as "下行实测". On a fast link 128 KiB is a tenth of a second, so the
// figure was slow start wearing a measurement's clothes.
const (
	verifyPayloadBytes   = connectCapBytes
	verifyPayloadTimeout = 12 * time.Second
)

// Psiphon exit speed floor. The exit server decides its own throughput, and the
// measured spread on ONE underlay was ~150 KB/s to ~700 KB/s — a fast underlay
// behind a slow Psiphon server is still unusably slow for browsing. Below this
// floor one bounded restart buys another draw; slow-but-working is kept, never
// failed, because slow beats nothing.
const (
	// A request cap, not a target: the read ends on the steady-state window,
	// so a fast Psiphon server is measured instead of being cut off mid-slow-
	// start at 3 MB.
	psiphonSpeedProbeBytes   = connectCapBytes
	psiphonSpeedProbeTimeout = 10 * time.Second
	psiphonMinBps            = 150 * 1024
	psiphonSpeedRetries      = 1
)

var throughputPrimaryFmt = "https://speed.cloudflare.com/__down?bytes=%d"

var throughputFallbackURLs = []string{
	"https://cdn.jsdelivr.net/npm/three@0.160.0/build/three.min.js",
	"https://ajax.googleapis.com/ajax/libs/threejs/r84/three.min.js",
	"https://unpkg.com/three@0.160.0/build/three.min.js",
}

// measureDownBps downloads through the tunnel and returns the achieved bytes per
// second (0 when the probe could not run at all).
func newCloudflareSpeedRequest(bytes int) (*http.Request, error) {
	req, err := http.NewRequest(http.MethodGet, fmt.Sprintf(throughputPrimaryFmt, bytes), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Referer", metaReferer)
	return req, nil
}

func doCloudflareSpeedGet(client *http.Client, bytes int) (*http.Response, error) {
	req, err := newCloudflareSpeedRequest(bytes)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

func newThroughputProbeRequest(idx, bytes int) (*http.Request, error) {
	if idx == 0 {
		return newCloudflareSpeedRequest(bytes)
	}
	req, err := http.NewRequest(http.MethodGet, throughputFallbackURLs[idx-1], nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", bytes-1))
	return req, nil
}

// throughputAttemptOnce runs one transfer under the steady-state caliber and
// returns its bytes/sec. want is now the byte cap on the request, not a target
// to be met: the read ends when the steady window closes, and the attempt
// succeeds once connectGateBytes crossed. Failing on "did not receive all of
// want" would have made the larger cap look like a failure on any slow relay.
func throughputAttemptOnce(client *http.Client, idx, want int) (bps int64, got int64, err error) {
	req, err := newThroughputProbeRequest(idx, want)
	if err != nil {
		return 0, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return 0, 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	start := time.Now()
	s := sampleSteady(resp.Body, connectWarmup, connectSeg, connectWindow, connectCapBytes, connectMinSegs)
	bps = s.bps(time.Since(start))
	if s.Bytes < connectGateBytes {
		// A truncated tail is the relay's own problem; a body this small is
		// the tunnel's. Say which, since the caller rotates on the difference.
		return bps, s.Bytes, fmt.Errorf("仅收到 %d 字节（低于 %d 的采样下限）", s.Bytes, connectGateBytes)
	}
	return bps, s.Bytes, nil
}

func newProxyHTTPClient(mixedPort int, timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy: http.ProxyURL(mustParseURL("http://127.0.0.1:" + strconv.Itoa(mixedPort))),
		},
	}
}

func measureDownBps(mixedPort, bytes int, timeout time.Duration) int64 {
	client := newProxyHTTPClient(mixedPort, timeout)
	total := 1 + len(throughputFallbackURLs)
	var bestBps int64
	for i := 0; i < total; i++ {
		bps, got, err := throughputAttemptOnce(client, i, bytes)
		if err == nil {
			return bps
		}
		if got > 0 && bps > bestBps {
			bestBps = bps
		}
	}
	return bestBps
}

// probeThroughput downloads want bytes through the tunnel and requires the full
// amount inside the timeout, so a stalled or half-dead data plane is caught at
// connect time rather than surfacing as "connected, but pages never load". It
// falls back from speed.cloudflare.com to independent public CDNs because some
// Cloudflare-fronted exits block loopback speed probes while serving real traffic.
func probeThroughput(mixedPort, want int, timeout time.Duration) (int64, error) {
	client := newProxyHTTPClient(mixedPort, timeout)
	total := 1 + len(throughputFallbackURLs)
	var lastBps int64
	var lastErr error
	for i := 0; i < total; i++ {
		bps, _, err := throughputAttemptOnce(client, i, want)
		if err == nil {
			return bps, nil
		}
		lastBps = bps
		lastErr = err
	}
	return lastBps, lastErr
}

func mustParseURL(u string) *url.URL {
	parsed, err := url.Parse(u)
	if err != nil {
		return nil
	}
	return parsed
}

// pickBest chooses the best working endpoint per the client's criteria.
func pickBest(results []cachedEndpoint) (cachedEndpoint, bool) {
	best := cachedEndpoint{}
	found := false
	for _, ce := range results {
		if !ce.Working || ce.Endpoint == "" {
			continue
		}
		if !found || betterEndpoint(ce, best) {
			best, found = ce, true
		}
	}
	return best, found
}

// pickForced selects the cached endpoint matching addr (bare host or host:port,
// the form -best prints); it must be a working entry.
func pickForced(results []cachedEndpoint, addr string) (cachedEndpoint, bool) {
	host := addr
	if h, _, err := net.SplitHostPort(addr); err == nil {
		host = h
	}
	for _, ce := range results {
		if !ce.Working {
			continue
		}
		if ce.Endpoint == addr || ce.IP == host {
			return ce, true
		}
	}
	return cachedEndpoint{}, false
}

// cachedScanFor returns the stored scan for proto, when one exists and is fresh.
func cachedScanFor(proto string, ipv6 bool) (cachedScan, bool) {
	store, err := cache.Open(cache.Options{TTL: scanTTL})
	if err != nil {
		return cachedScan{}, false
	}
	raw, ok := store.Get(scanCacheKey(proto, ipv6))
	if !ok {
		return cachedScan{}, false
	}
	var cs cachedScan
	if json.Unmarshal(raw, &cs) != nil {
		return cachedScan{}, false
	}
	return cs, true
}

// endpointRankMode selects how pickBest orders working endpoints. It mirrors
// report.go's bestBy global: the connect/scan path sets it from the user's
// endpoint_rank choice, and it defaults to ping so an untouched install keeps
// the historical latency ordering.
var endpointRankMode = rankPing

func betterEndpoint(a, b cachedEndpoint) bool {
	// Speed tier (S1-1), only when opted in. Two measured endpoints compete by
	// throughput first, but a small edge is noise: they fall back to loss and
	// latency unless one is at least speedTierRatio times the other. A measured
	// endpoint outranks an unmeasured one — its capacity is proven, not assumed.
	if endpointRankMode == rankSpeed {
		switch {
		case a.Speed > 0 && b.Speed > 0:
			if a.Speed >= b.Speed*speedTierRatio {
				return true
			}
			if b.Speed >= a.Speed*speedTierRatio {
				return false
			}
		case a.Speed > 0:
			return true
		case b.Speed > 0:
			return false
		}
	}
	// Prefer lower in-tunnel latency when present, else endpoint ping.
	al := a.TunPingMS
	bl := b.TunPingMS
	if al <= 0 {
		al = a.EpPingMS
	}
	if bl <= 0 {
		bl = b.EpPingMS
	}
	if al <= 0 {
		return false
	}
	if bl <= 0 {
		return true
	}
	if a.Loss != b.Loss {
		return a.Loss < b.Loss
	}
	// Within the same Anycast IP and close RTT band, prefer standard HTTPS/QUIC
	// port 443 (then 4443) over alternate UDP ports that ISPs often shape.
	if sameEndpointHost(a.Endpoint, b.Endpoint) {
		diff := al - bl
		if diff < 0 {
			diff = -diff
		}
		if diff <= 35 {
			if pa, pb := masquePortPriority(a.Endpoint), masquePortPriority(b.Endpoint); pa != pb {
				return pa < pb
			}
		}
	}
	return al < bl
}

func sameEndpointHost(a, b string) bool {
	ha, _, ea := net.SplitHostPort(a)
	hb, _, eb := net.SplitHostPort(b)
	return ea == nil && eb == nil && ha != "" && ha == hb
}

func masquePortPriority(ep string) int {
	_, p, err := net.SplitHostPort(ep)
	if err != nil {
		return 2
	}
	switch p {
	case "443":
		return 0
	case "4443":
		return 1
	default:
		return 2
	}
}

// sessionProtocolLabel is the user-facing name of the base protocol stored in
// clientState.Proto. It is deliberately separate from protoLabel (which stamps
// a run's stage logs): MASQUE-H3 reads as MASQUEH3 in the composed session name,
// matching the product's WG/AWG/MASQUE naming.
func sessionProtocolLabel(proto string) string {
	switch proto {
	case protoMASQUE:
		return "MASQUEH3"
	case protoMASQUEH2:
		return "MASQUEH2"
	case protoMASQUEMASQUE:
		return "MASQUE-in-MASQUE"
	case protoWWarp:
		return "GOOL"
	}
	if proto == "" {
		return "?"
	}
	return protoLabel(proto)
}

// sessionLabel is the composed name of the whole session: the base protocol with
// the Psiphon exit switch appended when it is on. The two axes stay distinct — a
// "WG-Psiphon" session is Proto=wg plus PsiphonMode=true, never a protocol of its
// own, which is exactly what keeps health/repair from mis-routing it.
func (s clientState) sessionLabel() string {
	label := sessionProtocolLabel(s.Proto)
	if s.PsiphonMode {
		label += "-Psiphon"
	}
	if s.OpenVPNMode {
		label += "-OpenVPN"
	}
	return label
}

// relayRow is the VPN Gate relay in host:port (country) form, or "" for a
// session without an OpenVPN exit. It is a helper because status prints the
// relay in both of its layouts.
func relayRow(s clientState) string {
	if !s.OpenVPNMode || s.OpenVPNNode == nil {
		return ""
	}
	id := s.OpenVPNNode.id()
	if s.OpenVPNNode.CountryShort != "" {
		id += " (" + s.OpenVPNNode.CountryShort + ")"
	}
	return id
}

// statusLine renders the human-readable one-line status shown by `status`.
func (s clientState) statusLine() string {
	if !s.Connected {
		return "disconnected"
	}
	parts := []string{"connected"}
	parts = append(parts, "session="+s.sessionLabel())
	parts = append(parts, "proto="+s.Proto)
	if s.Endpoint != "" {
		parts = append(parts, "endpoint="+s.Endpoint)
	}
	if s.ExitIP != "" {
		parts = append(parts, "exit="+s.ExitIP)
	}
	if s.OpenVPNMode && s.OpenVPNNode != nil {
		parts = append(parts, "relay="+s.OpenVPNNode.id())
	}
	if s.Country != "" {
		parts = append(parts, "country="+s.Country)
	}
	if s.Colo != "" {
		parts = append(parts, "colo="+s.Colo)
	}
	if s.LatencyMS > 0 {
		parts = append(parts, fmt.Sprintf("latency=%dms", s.LatencyMS))
	}
	if s.ProxyWarn != "" {
		parts = append(parts, "proxy=manual")
	}
	return strings.Join(parts, " ")
}
