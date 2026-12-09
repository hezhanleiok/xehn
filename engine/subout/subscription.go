package subout

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/metacubex/age"
	"github.com/metacubex/age/armor"
	"github.com/metacubex/mihomo/common/convert"
	"go.yaml.in/yaml/v3"
)

// 内置订阅（按国家分片）。
//
// 来源：github.com/Au1rxx/free-vpn-subscriptions —— 每小时刷新一次，已按 GeoIP
// 分好国家，正好省掉我们自己归类。用分片而不是整包：选日本只拉 JP 那 394 条，
// 测速量和内存都可控。
const (
	subBase = "https://github.com/Au1rxx/free-vpn-subscriptions/raw/main/output/by-country/clash-"
	// DefaultCountry 是「自动」时用的分片（节点最多）。
	DefaultCountry = "US"
	// maxSubBytes 防止误拉到整包/异常文件把内存打满。
	maxSubBytes = 8 << 20
)

// supportedTypes 是 mihomo 能直接解析的协议白名单。
//
// 2026-11-21 放宽：用户订阅 125 条只「可用 63 条」，62 条被这个白名单挡掉
// （机场还在大量提供 hysteria v1 / anytls / ssr）。订阅模式是直连 + 自有 tun，
// 这些协议都能用；单个坏节点由 mihomo 自己跳过（不会让整份配置失败）。
var supportedTypes = map[string]bool{
	"vless":     true,
	"vmess":     true,
	"trojan":    true,
	"ss":        true,
	"ssr":       true,
	"hysteria":  true,
	"hysteria2": true,
	"tuic":      true,
	"anytls":    true,
	"snell":     true,
	"ssh":       true,
	"mieru":     true,
	"wireguard": true,
	"socks5":    true,
	"http":      true,
}

// ResolveNodeServers 把节点 `server` 里的域名换成 IP（宿主解析）。
//
// 为什么必须做（2026-11-13 真机日志）：
//
//	[mihomo] [TCP] dial 订阅出口 ... error: dns resolve failed:
//	  read udp 198.18.0.1:46493->1.1.1.1:53: i/o timeout
//
// mihomo 解析节点域名时会查 1.1.1.1，而它的查询走系统路由 → 进 tun → 又被自己
// 接住，全部超时 —— 表现就是 148 个节点 health check 一律 65535、所有连接
// `dns resolve failed`。换成 IP 之后内核不需要任何 DNS。
//
// TLS 的 SNI / WebSocket 的 Host 用原域名补回（如果订阅没显式配置），
// 否则证书校验和 CDN 路由都会错。解析不出来的节点直接丢掉：留着只会拖慢
// health check，反正也连不上。
// ResolverHook 允许宿主注入「绕开系统 VPN 的 DNS 解析」。
//
// 订阅模式在系统 VPN 已经建立之后才拉订阅：默认 resolver 的 UDP:53 会被
// 自己的 tun 抓走（黑洞，mihomo 还没起来没人读 tun）。宿主注入带
// VpnService.protect 的 resolver 后，DNS 查询直连出网。nil = 用默认解析器
// （桌面 / 未开 VPN 的场景）。
var ResolverHook func(ctx context.Context, host string) ([]string, error)

// ResolveNodeServers 尝试把节点域名解析成 IP（宿主解析，省一次拨号时的 DNS）。
//
// **解析失败不再丢弃节点**（2026-11-21 真机根因）：墙内宿主 DNS 解析节点域名
// 经常失败或被污染 —— 日志里「43 个解析失败」，剩下「解析成功」的 20 个只有
// 1 个能连（IP 是污染结果）。电脑版与 FlClash 都不预解析节点域名，而是交给
// mihomo 用 `proxy-server-nameserver` 在**拨号时**解析（见 config.go）。
// 所以这里：解析成功 → 换成 IP；失败 → **保留域名**，交给内核。
//
// keepUDP=true 时保留 hysteria2 / tuic / wireguard：订阅模式是直连 + 自有 tun，
// 这些协议完全可用；只有 WARP 前置的 SOCKS 桥（keepUDP=false）才必须跳过它们
// （桥只做 TCP CONNECT，QUIC 报文发不出去）。
func ResolveNodeServers(proxies []map[string]any, keepUDP bool) (
	kept []map[string]any, resolved, failed, udpSkipped, v6Skipped int,
) {
	// 先把「需要解析的域名」并发解析掉。
	//
	// 为什么不能边遍历边解析（2026-11-28 真机根因）：整段只给了一个 8s 的 ctx，
	// 63 个节点里前 14 个就把预算吃光，剩下 49 个直接 deadline exceeded ——
	// 日志就是「14 个域名转 IP，49 个留给内核解析」。而那 49 个交给内核解析时，
	// 内核的 DNS 在这条网络里同样不通，延迟测试于是 0/63 全部超时。
	// 现在每个域名独立 3s 超时、16 路并发，25s 总上限（63 个域名最坏 4 轮），
	// 正常网络下 1 秒内全部解完。
	hosts := make([]string, 0, len(proxies))
	seenHost := make(map[string]bool, len(proxies))
	for _, p := range proxies {
		s, _ := p["server"].(string)
		s = strings.TrimSpace(s)
		if s == "" || net.ParseIP(s) != nil || seenHost[s] {
			continue
		}
		seenHost[s] = true
		hosts = append(hosts, s)
	}
	dnsOut := resolveHostsConcurrent(hosts, 16, 3*time.Second, 25*time.Second)

	kept = make([]map[string]any, 0, len(proxies))
	for _, p := range proxies {
		if !keepUDP {
			switch strings.ToLower(fmt.Sprint(p["type"])) {
			case "hysteria2", "tuic", "wireguard":
				udpSkipped++
				continue
			}
		}
		server, _ := p["server"].(string)
		if strings.TrimSpace(server) == "" {
			failed++
			continue
		}
		if ip := net.ParseIP(server); ip != nil {
			// 订阅直接给了 IP 字面量：v6 节点在「手机没有 v6」时必然连不上
			// （mihomo 报 `ip version error`），提前丢掉比让它在延迟测试里
			// 刷一串超时更诚实。
			if ip.To4() == nil && !hasIPv6() {
				v6Skipped++
				continue
			}
			kept = append(kept, p)
			continue
		}
		ips := dnsOut[server]
		if len(ips) == 0 {
			// 保留域名：mihomo 拨号时会用 proxy-server-nameserver 再解析一次。
			failed++
			kept = append(kept, p)
			continue
		}
		pick := pickV4First(ips)
		if pick == "" {
			// 只有 v6 答案 + 手机没有 v6：这个节点拨不出去，留着只会拖慢每一轮测试。
			v6Skipped++
			continue
		}
		p["server"] = pick
		patchTLSHost(p, server)
		kept = append(kept, p)
		resolved++
	}
	return kept, resolved, failed, udpSkipped, v6Skipped
}

// resolveHostsConcurrent 并发解析一组域名：每个域名独立超时，总时长由 total 封顶。
//
// 只返回解析成功的（不在结果里 = 失败）。同一个域名只查一次。
func resolveHostsConcurrent(hosts []string, workers int, perHost, total time.Duration) map[string][]string {
	out := make(map[string][]string, len(hosts))
	if len(hosts) == 0 {
		return out
	}
	if workers <= 0 {
		workers = 16
	}
	if perHost <= 0 {
		perHost = 3 * time.Second
	}
	if total <= 0 {
		total = 20 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), total)
	defer cancel()
	var mu sync.Mutex
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, h := range hosts {
		wg.Add(1)
		go func(host string) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			hctx, hcancel := context.WithTimeout(ctx, perHost)
			defer hcancel()
			var ips []string
			var err error
			if ResolverHook != nil {
				ips, err = ResolverHook(hctx, host)
			} else {
				ips, err = net.DefaultResolver.LookupHost(hctx, host)
			}
			if err != nil || len(ips) == 0 {
				return
			}
			mu.Lock()
			out[host] = ips
			mu.Unlock()
		}(h)
	}
	wg.Wait()
	return out
}

// pickV4First 从解析结果里挑一个「当前网络真能拨」的地址：有 IPv4 必选 IPv4。
//
// 为什么不能直接取 ips[0]（2026-11-25 真机根因）：`LookupHost` 会同时返回
// A 和 AAAA，Andriod/Wi-Fi 上常见 AAAA 排前面。把 v6 写进 `server` 之后，
// mihomo 拨号走的是 IPv4（dns.ipv6 关着），于是报
//
//	dial ... error: [2606:4700:4700::xxxx:yyyy]:443 connect error:
//	  dns resolve failed: ip version error
//
// 那一版日志里这一行刷了 570 次 —— 63 个节点共用同一个 v6 前置域名，
// 全部连不上，延迟测试只剩 5 个「有响应」。手机没有 v6 路由时更是 100% 失败。
func pickV4First(ips []string) string {
	var v6 string
	for _, s := range ips {
		a := net.ParseIP(s)
		if a == nil {
			continue
		}
		if a.To4() != nil {
			return s
		}
		if v6 == "" {
			v6 = s
		}
	}
	if v6 != "" && hasIPv6() {
		return v6
	}
	return ""
}

// hasIPv6 报告本机当前有没有可用的全局 IPv6（决定 v6 节点要不要保留）。
var hasIPv6 = func() bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		ipn, ok := a.(*net.IPNet)
		if !ok || ipn.IP.To4() != nil || !ipn.IP.IsGlobalUnicast() || ipn.IP.IsLinkLocalUnicast() {
			continue
		}
		return true
	}
	return false
}

// patchTLSHost 把原域名补到 SNI / Host 字段（只在订阅没显式配置时）。
func patchTLSHost(p map[string]any, host string) {
	typ, _ := p["type"].(string)
	typ = strings.ToLower(typ)
	// 先记下订阅**已经**配好的 servername / sni —— 后面补 Host 头时要以它为准，
	// 不能等到补完再用（那时会被下面刚写进去的 host 覆盖掉判断依据）。
	existingServerName := strings.TrimSpace(fieldString(p["servername"]))
	if existingServerName == "" {
		existingServerName = strings.TrimSpace(fieldString(p["sni"]))
	}
	// sni / servername 二选一：不同协议/版本认的字段不同，两个都补最省事。
	if strings.TrimSpace(fieldString(p["servername"])) == "" {
		if strings.TrimSpace(fieldString(p["sni"])) == "" {
			switch typ {
			case "trojan", "hysteria2", "tuic":
				p["sni"] = host
			case "vless", "vmess":
				if on, _ := p["tls"].(bool); on {
					p["servername"] = host
				}
			}
		}
	}
	// WebSocket 的 Host 头：很多节点的域名绑定靠它。
	//
	// **只能大小写不敏感地「无则补」，绝不能只看 `Host`**（0.2.85 真机根因）：
	// 订阅里的键是小写 `host`（20/20），而这里原来只查大写的 `Host`，于是又
	// 追加了一个大写键，最终节点长这样：
	//
	//	"headers":{"Host":"mfa.gov.ua","host":"abc.zey.kdns.fr"}
	//	                          ↑ 伪装域名            ↑ 真实 CDN 后端
	//
	// mihomo 的 vless 是 `for key, value := range WSOpts.Headers { Headers.Add(key, value) }`
	// （adapter/outbound/vless.go），`Add` 会把两个键归一化成同一个，
	// 取值退化成 slice[0] —— **而 map 遍历顺序是随机的**。实测 2 万个样本：
	// 「真实后端」只赢 12.6%，其余 87.4% 都是伪装域名胜出。
	// Host 一旦是伪装域名，Cloudflare 就把 WS 升级请求打回 403：
	//
	//	failed to dial WebSocket: unexpected status: 403 Forbidden
	//
	// 表现就是「20 个节点只有 3 个有延迟」「连上后过一会儿上下行归 0」——
	// 每条新连接都重新抽一次签。所以这里必须按大小写不敏感匹配已有的 host 头。
	if ws, ok := p["ws-opts"].(map[string]any); ok {
		hdr, _ := ws["headers"].(map[string]any)
		if hdr == nil {
			hdr = map[string]any{}
		}
		if wsHeaderValue(hdr, "Host") == "" {
			// 补什么值？**优先 servername，最后才退回 server 原域名**。
			//
			// 这条订阅把 `server` 写成伪装域名（mfa.gov.ua / openai.com …），
			// 真正承载业务的 CDN 后端是 `servername`（abc.zey.kdns.fr）。
			// 拿伪装域名当 Host 去升级 WS，Cloudflare 直接 403 —— 而 mihomo
			// 在 TLS 分支里也正是用 `Headers.Get("Host")` 兜底当 SNI
			// （vless.go: `else if host := wsOpts.Headers.Get("Host")`），
			// 所以两者本就该一致。只有订阅两个都没配时才用原域名。
			fallback := existingServerName
			if fallback == "" {
				fallback = host
			}
			setWSHeader(hdr, "Host", fallback)
		}
		ws["headers"] = hdr
		p["ws-opts"] = ws
	}
}

// wsHeaderValue 大小写不敏感地取一个 header 值（HTTP 头名本来就大小写无关）。
//
// 订阅源的键名五花八门：小写 `host`、大写 `Host`、甚至 `HOST`。用精确键名
// 判断是否「已配置」会漏判，进而写出重复的键 —— 见 patchTLSHost 的注释。
func wsHeaderValue(hdr map[string]any, key string) string {
	for k, v := range hdr {
		if strings.EqualFold(k, key) {
			s, _ := v.(string)
			// 去掉两侧空白再返回：订阅里 `host: " abc.com "` 这种写法直接
			// 塞进 Host 头会让整条 WS 升级失败，不如在这里就洗干净。
			if s = strings.TrimSpace(s); s != "" {
				return s
			}
		}
	}
	return ""
}

// setWSHeader 大小写不敏感地写一个 header，**复用已存在的那个键名**。
//
// 复用键名而不是一律写大写：避免同一个头在 map 里出现两种写法。虽然
// mihomo 会在 Add 之后归一化，但我们的 rawKeyProof/测速日志直接 dump 这个
// map，重复键看起来就像又出了 bug。
func setWSHeader(hdr map[string]any, key, val string) {
	for k, v := range hdr {
		if strings.EqualFold(k, key) {
			if s, _ := v.(string); strings.TrimSpace(s) != "" {
				return // 已有非空值：不动
			}
			hdr[k] = val
			return
		}
	}
	hdr[key] = val
}

// CountryURL 返回某个国家码的分片订阅地址。
func CountryURL(cc string) string {
	cc = strings.ToUpper(strings.TrimSpace(cc))
	if cc == "" {
		cc = DefaultCountry
	}
	return subBase + cc + ".yaml"
}

// Fetch 拉一份订阅（走调用方给的 dialer —— 生产路径是经 WARP，避免 GitHub 被墙）。
func Fetch(ctx context.Context, url string, do func(ctx context.Context, url string) ([]byte, error)) ([]byte, error) {
	if do != nil {
		return do(ctx, url)
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "xehn-sub/1")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("订阅返回 HTTP %d", resp.StatusCode)
	}
	buf, err := io.ReadAll(io.LimitReader(resp.Body, maxSubBytes))
	if err != nil {
		return nil, err
	}
	return buf, nil
}

// ParseClash 从订阅内容里取出节点。支持三种常见格式（按顺序尝试）：
//
//	1. Clash YAML（`proxies:`）；
//	2. base64 包裹的 Clash YAML；
//	3. URI 列表订阅（`vless://` / `vmess://` / `ss://` / `trojan://` /
//	   `hysteria2://` / `tuic://` …，可能整体是 base64）—— 交给 mihomo 自带的
//	   convert.ConvertsV2Ray，与 mihomo 客户端行为完全一致。
//
// 2026-11-21 真机根因：日志 `cannot unmarshal !!str \`dmxlc3M...\`` —— 用户导入的是
// base64 的 vless 链接列表，以前只按 Clash YAML 解析，于是「看不到节点信息」。
func ParseClash(buf []byte) ([]map[string]any, string, error) {
	return ParseSubscriptionWithSecret(buf, "")
}

// ParseSubscriptionWithSecret 同 ParseClash，额外支持 **age 加密**的配置：
// 内容形如 `-----BEGIN AGE ENCRYPTED FILE-----`（或二进制 age 文件），
// 用用户填的 age 私钥（AGE-SECRET-KEY-1…）解密后按普通格式解析。FlClash 同款。
func ParseSubscriptionWithSecret(buf []byte, ageSecret string) ([]map[string]any, string, error) {
	trimmed := bytes.TrimSpace(bytes.TrimPrefix(buf, []byte("\xef\xbb\xbf")))
	if len(trimmed) == 0 {
		return nil, "", fmt.Errorf("订阅内容为空")
	}
	// age 加密：先解密再判断格式。二进制 age 文件带 "age-encryption.org/v1"。
	if bytes.Contains(trimmed, []byte("AGE ENCRYPTED FILE")) ||
		bytes.Contains(trimmed, []byte("age-encryption.org/v1")) {
		if strings.TrimSpace(ageSecret) == "" {
			return nil, "", fmt.Errorf("这份订阅是 age 加密的：导入时请填写 age 私钥（AGE-SECRET-KEY-1…）")
		}
		plain, err := decryptAge(trimmed, ageSecret)
		if err != nil {
			return nil, "", fmt.Errorf("age 解密失败（私钥不对？）: %w", err)
		}
		return ParseSubscriptionWithSecret(plain, "")
	}
	// 1) Clash YAML
	var doc struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	yerr := yaml.Unmarshal(trimmed, &doc)
	if yerr == nil && len(doc.Proxies) > 0 {
		return sanitizeProxies(doc.Proxies, "Clash")
	}
	// 2) base64(Clash YAML)
	if decoded, derr := convert.TryDecodeBase64(string(trimmed)); derr == nil && len(decoded) > 0 &&
		bytes.Contains(decoded, []byte("proxies:")) {
		var doc2 struct {
			Proxies []map[string]any `yaml:"proxies"`
		}
		if err := yaml.Unmarshal(decoded, &doc2); err == nil && len(doc2.Proxies) > 0 {
			return sanitizeProxies(doc2.Proxies, "Clash(base64)")
		}
	}
	// 3) URI 列表（vless:// … 或整体 base64 的 URI 列表）
	if list, cerr := convert.ConvertsV2Ray(trimmed); cerr == nil && len(list) > 0 {
		return sanitizeProxies(list, "节点链接")
	}
	if yerr != nil {
		return nil, "", fmt.Errorf("订阅既不是 Clash YAML 也不是可识别的节点链接列表（%v）", yerr)
	}
	return nil, "", fmt.Errorf("订阅里没有可用节点")
}

// sanitizeProxies 白名单过滤 + 去重 + 补名字（字段原样保留，交给 mihomo 解释）。
func sanitizeProxies(list []map[string]any, kind string) ([]map[string]any, string, error) {
	seen := map[string]int{}
	out := make([]map[string]any, 0, len(list))
	skipped := 0
	for _, p := range list {
		typ, _ := p["type"].(string)
		if !supportedTypes[strings.ToLower(typ)] {
			skipped++
			continue
		}
		server, _ := p["server"].(string)
		if strings.TrimSpace(server) == "" {
			skipped++
			continue
		}
		name, _ := p["name"].(string)
		if strings.TrimSpace(name) == "" {
			name = server
		}
		// 去重必须改到全局唯一：mihomo 里同名出站只剩一个。旧写法改名后
		// 递增的是新名字的计数、原名永远停在 1，于是第 3 个起的同名节点
		// 全改成 "X #2" 互相覆盖（2026-12-10 审查发现）。
		if seen[name] > 0 {
			base := name
			for n := 2; ; n++ {
				name = fmt.Sprintf("%s #%d", base, n)
				if seen[name] == 0 {
					break
				}
			}
		}
		seen[name] = 1
		p["name"] = name
		// 传输参数折叠：必须在 patchTLSHost 之前（它只认已存在的 ws-opts）。
		normalizeTransport(p)
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, "", fmt.Errorf("%s 订阅里没有可用节点（跳过 %d 条）", kind, skipped)
	}
	return out, fmt.Sprintf("%s 订阅：共 %d 条，可用 %d 条", kind, len(list), len(out)), nil
}

// normalizeTransport 把「扁平的传输参数」折进 mihomo 真正读取的嵌套结构。
//
// 为什么要有这一步（Windows 版 1.1.34 追了五个版本的 bug，这里做防御性对齐）：
// 分享链接是 `vless://...?type=ws&path=/ws&host=x`，某些订阅/转换器会把
// path/host 留在**顶层**；而 mihomo 的 vless/vmess 只读 `ws-opts.path` 与
// `ws-opts.headers.Host`（见 adapter/outbound/vless.go 的 WSOpts 字段），
// 顶层键被静默丢弃 —— 结果是 TCP 通、TLS 通，但 WebSocket 升级请求没带对
// 路径/Host，CDN 回 502 或直接超时。
//
// 现状核实（0.2.77，mihomo v1.19.32）：`convert.ConvertsV2Ray` 自己已经折叠了
// （common/convert/v.go 的 handleVShareLink 直接产出 ws-opts），所以**节点链接
// 订阅本来就没这个问题**；这里兜的是 Clash YAML 订阅里出现扁平键、以及未来
// 换转换器的情况。已有 ws-opts 时只补缺，绝不覆盖订阅显式配置的值。
func normalizeTransport(p map[string]any) {
	netw := strings.ToLower(strings.TrimSpace(fieldString(p["network"])))
	switch netw {
	case "ws", "websocket":
		path, host := fieldString(p["path"]), fieldString(p["host"])
		if path == "" && host == "" {
			return
		}
		ws, _ := p["ws-opts"].(map[string]any)
		if ws == nil {
			ws = map[string]any{}
		}
		if path != "" {
			if _, ok := ws["path"]; !ok {
				ws["path"] = path
			}
		}
		if host != "" {
			hdr, _ := ws["headers"].(map[string]any)
			if hdr == nil {
				hdr = map[string]any{}
			}
			// 大小写不敏感：订阅里常见小写 `host`，只看大写会误判成「没配」
			// 而写出第二个键，最终在 mihomo 里变成不确定的取值（见 patchTLSHost）。
			if wsHeaderValue(hdr, "Host") == "" {
				setWSHeader(hdr, "Host", host)
			}
			ws["headers"] = hdr
		}
		p["ws-opts"] = ws
		p["network"] = "ws"
		delete(p, "path")
		delete(p, "host")
	case "grpc":
		if svc := fieldString(p["grpc-service-name"]); svc != "" {
			opts, _ := p["grpc-opts"].(map[string]any)
			if opts == nil {
				opts = map[string]any{}
			}
			if _, ok := opts["grpc-service-name"]; !ok {
				opts["grpc-service-name"] = svc
			}
			p["grpc-opts"] = opts
			delete(p, "grpc-service-name")
		}
	case "h2", "http":
		path, host := fieldString(p["path"]), fieldString(p["host"])
		if path == "" && host == "" {
			return
		}
		opts, _ := p["h2-opts"].(map[string]any)
		if opts == nil {
			opts = map[string]any{}
		}
		if path != "" {
			if _, ok := opts["path"]; !ok {
				opts["path"] = path
			}
		}
		if host != "" {
			if _, ok := opts["host"]; !ok {
				opts["host"] = []any{host}
			}
		}
		p["h2-opts"] = opts
		delete(p, "path")
		delete(p, "host")
	}
}

// fieldString 取 map 里的字符串字段（类型不对就当空）。
func fieldString(v any) string {
	s, _ := v.(string)
	return s
}

// decryptAge 用 age 私钥解密（支持 ASCII armor 与二进制两种封装）。
func decryptAge(data []byte, secret string) ([]byte, error) {
	id, err := age.ParseX25519Identity(strings.TrimSpace(secret))
	if err != nil {
		return nil, fmt.Errorf("解析 age 私钥失败: %w", err)
	}
	var src io.Reader = bytes.NewReader(data)
	if bytes.Contains(data, []byte("AGE ENCRYPTED FILE")) {
		src = armor.NewReader(src)
	}
	r, err := age.Decrypt(src, id)
	if err != nil {
		return nil, err
	}
	return io.ReadAll(io.LimitReader(r, maxSubBytes))
}
