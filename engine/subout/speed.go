package subout

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 订阅出口的「按速度选最快」+ 结果缓存。
//
// 为什么不能只用 mihomo 的 url-test：它只测**延迟**。公共订阅里
// 「延迟低但带宽只有几十 KB/s」的节点很常见（握手快、限速狠）。
// 所以分两层：并发 delay 筛死节点 → 对最好的一批做**真实下载**，按速度排序。
//
// 排序结果落盘（见 RankDir），下次连接直接按它渲染 —— 第二次不用再等测速。

// RankDir 是测速缓存的落盘目录，由 warpbackend 在启动时设成 App 私有目录。
var RankDir = ""

// rankMaxDelay 超过这个延迟的节点不进入下载测速（跨境 3 秒还没握上手，下载也不会快）。
const rankMaxDelay = 3000 * time.Millisecond

// rankTop 是「并发延迟测试后进入下载测速」的节点数。
// 用户定的流程：先 TCP 延迟筛出有延迟的 10 个 → 再真实下载测速 → 留最好 5 个。
const rankTop = 10

// rankCacheTTL 是缓存有效期。公共订阅每小时刷新，排名能稳住半天左右。
const rankCacheTTL = 6 * time.Hour

// RankResult 是一个节点的测速结果。
type RankResult struct {
	Name  string        `json:"name"`
	Delay time.Duration `json:"delay"`
	Bps   int64         `json:"bps"`
}

// speedURLs 是下载测速源，**按顺序回退**。
//
// 只用 speed.cloudflare.com 不够：实测（2026-11-13）延迟都通的节点在那个地址上
// 全部下不动（TLS 被拦或限速），于是所有节点都被判 0。多源回退能让
// 「至少有一个源能出数据」的节点正常排上名次。
//
// **proof.ovh.net 必须排第一**（2026-11-29 真机实测）。同一条订阅、同一个节点：
//
//	cachefly.cachefly.net/10mb.test      HTTP 200，读到 0 字节（连上就没数据）
//	speedtest.tele2.net/10MB.zip         超时
//	speed.cloudflare.com/__down          EOF（TLS 就被断）
//	proof.ovh.net/files/10Mb.dat         正常，单流 3.4 MB/s
//
// 三个旧源全灭时 `downloadBps` 返回 0，而 0 在排序里等于「这个节点不能用」——
// 于是「按带宽挑前置」拿到的是全零，出口被钉在延迟第一的那个节点上，
// 用户看到的就是「订阅 + 出口只有几兆」。
var speedURLs = []string{
	"https://proof.ovh.net/files/10Mb.dat",
	"http://cachefly.cachefly.net/10mb.test",
	"http://speedtest.tele2.net/10MB.zip",
	"https://speed.cloudflare.com/__down?bytes=20000000",
}

// RankNodes 对一组节点做「延迟初筛 + 真实下载测速」，返回按速度降序的结果。
//
// group 必须渲染成 select —— 只有 select 支持通过 controller API 手动切换。
// 返回的 note 非空表示「没测出速度」的原因（全失败 / 控制器不可达）。
// ProbeController 探一次内核 REST API（/version）。测延迟全部失败时用它区分
// 「API 根本没起来」和「节点全不通」—— 这两种表现都是 0 响应，但修法完全不同。
func ProbeController(apiPort int) error {
	if apiPort <= 0 {
		return fmt.Errorf("缺少 controller 端口")
	}
	cli := &http.Client{Timeout: 3 * time.Second}
	resp, err := cli.Get(fmt.Sprintf("http://127.0.0.1:%d/version", apiPort))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

// GroupDelays 一次调用 `/group/{组名}/delay`，由 **mihomo 内核自己并发**测整组。
//
// 这是 FlClash / Clash Verge 等客户端测延迟的方式：一次 HTTP、内核内部并发，
// 60 个节点通常 1-3 秒出结果。
//
// **注意：界面已经不用它了**（2026-11-25）。它只有「全部节点测完」才返回一个
// map，界面上只能干等 15–20 秒；用户要求「测一个显示一个」，所以改走
// [MeasureNodeDelaysStream]（逐节点 + 回调）。这里保留是因为它仍是「只要最终
// 结果、不要进度」时最省资源的一条路（例如后台刷新排名）。
//
// 返回里**没出现的节点就是超时/失败**（调用方给 -1）。
func GroupDelays(apiPort int, group string, timeout time.Duration) (map[string]int64, error) {
	if apiPort <= 0 {
		return nil, fmt.Errorf("缺少 controller 端口")
	}
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	u := fmt.Sprintf("http://127.0.0.1:%d/group/%s/delay?timeout=%d&url=%s",
		apiPort, url.PathEscape(group), timeout.Milliseconds(),
		url.QueryEscape("https://www.gstatic.com/generate_204"))
	cli := &http.Client{Timeout: timeout + 5*time.Second}
	resp, err := cli.Get(u)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var raw map[string]int64
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// MeasureNodeDelays 对每个节点单独测一次延迟（mihomo /proxies/{name}/delay）。
//
// 与 RankNodes 的初筛逻辑相同（16 并发、gstatic generate_204、4s 单节点超时），
// 但**保留失败节点**：节点列表要把「超时」也显示出来，而不是让那一行空着。
// 返回 name → 毫秒；-1 表示测过但失败/超时（界面显示「超时」）。
func MeasureNodeDelays(apiPort int, names []string, timeout time.Duration) map[string]int64 {
	out := make(map[string]int64, len(names))
	if apiPort <= 0 || len(names) == 0 {
		return out
	}
	if timeout <= 0 {
		timeout = 8 * time.Second
	}
	var mu sync.Mutex
	MeasureNodeDelaysStream(apiPort, names, timeout, 16, func(name string, ms int64) {
		mu.Lock()
		out[name] = ms
		mu.Unlock()
	})
	return out
}

// MeasureNodeDelaysStream 与 MeasureNodeDelays 探测方式相同（逐节点
// `/proxies/{name}/delay`），但**每测完一个就回调一次**。
//
// 为什么不用 `/group/{组名}/delay`（一次请求、内核内部并发、更快）：那个接口要
// **全部节点都测完**才返回一个 map，界面上只能干等 —— 63 个节点、单节点 5s，
// 全死的场景要 20s 才有第一行结果。用户明确要求「测一个显示一个」。
//
// 并发 8：以前是 24。24 条 TLS 握手同时在手机网络上跑，丢包会把整批拖到超时 ——
// 真机 2026-11-28 的 0/63 就是这么来的（同一批节点连接时是好的）。
// onResult 在该节点的探测 goroutine 上同步执行，实现里别做长时间阻塞
// （界面侧只是更新一个 map + 打一行日志）。
func MeasureNodeDelaysStream(
	apiPort int, names []string, timeout time.Duration, workers int,
	onResult func(name string, ms int64),
) {
	MeasureNodeDelaysStreamWith(apiPort, names, DelayProbe{Timeout: timeout, Workers: workers}, onResult)
}

// DelayProbe 是一轮节点延迟测试的参数。
type DelayProbe struct {
	// URL 是测延迟的目标；空 = DelayProbeURL。
	URL string
	// Timeout 是单节点超时。
	Timeout time.Duration
	// Workers 是并发数。
	Workers int
	// OnReason 在失败时回调一次（节点名 + mihomo 给出的原因），可为 nil。
	// 没有它，日志里只有「超时」两个字，分不清「节点死了」「域名解析失败」
	// 「TLS 被拒」—— 这三种的修法完全不同。
	OnReason func(name, reason string)
}

// DelayProbeURL 是延迟测试的默认目标：204 无内容，够判「通/不通」。
// 与 FlClash 一致（它的 Dart 侧字符串里就是这个地址）。
const DelayProbeURL = "https://www.gstatic.com/generate_204"

// DelayProbeFallbackURL 是补测用的备用目标：gstatic 在部分出口上会被拦，
// 而 Cloudflare 的 204 只要节点能上网就一定通。
const DelayProbeFallbackURL = "http://cp.cloudflare.com/generate_204"

// MeasureNodeDelaysStreamWith 是 MeasureNodeDelaysStream 的可配置版本
// （自定义目标 / 超时 / 并发 / 失败原因回调）。
func MeasureNodeDelaysStreamWith(
	apiPort int, names []string, p DelayProbe,
	onResult func(name string, ms int64),
) {
	if apiPort <= 0 || len(names) == 0 {
		return
	}
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	workers := p.Workers
	if workers <= 0 {
		workers = 8
	}
	probeURL := strings.TrimSpace(p.URL)
	if probeURL == "" {
		probeURL = delayProbeURL
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", apiPort)
	cli := &http.Client{Timeout: timeout}
	// **不要用 fmt.Sprintf 拼模板**（2026-11-28 真机 0/63 的根因）。
	//
	// 旧代码是：
	//	probe := fmt.Sprintf("%s/proxies/%%s/delay?timeout=%d&url=%s", base, ms, url.QueryEscape(probeURL))
	//	u := fmt.Sprintf(probe, url.PathEscape(name))
	// 第二次 Sprintf 会把 url 里已经转义好的 `%3A` / `%2F` 当成格式动词重新解释：
	//	url=https%!A(MISSING)%!F(MISSING)%!F(MISSING)www.gstatic.com%!F(MISSING)generate_204
	// mihomo 拿到这个 url 后 urlToMetadata 直接报错 → delay=0 →
	// 接口回 `An error occurred in the delay test`，**每个节点都瞬间失败**。
	// 表现就是「点一下 1 秒内全部超时」。
	suffix := "/delay?timeout=" + strconv.FormatInt(timeout.Milliseconds(), 10) +
		"&url=" + url.QueryEscape(probeURL)
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, n := range names {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			ms, reason := probeOneDelayDetail(cli, base+"/proxies/"+url.PathEscape(name)+suffix)
			if ms <= 0 && reason != "" && p.OnReason != nil {
				p.OnReason(name, reason)
			}
			if onResult != nil {
				onResult(name, ms)
			}
		}(n)
	}
	wg.Wait()
}

// delayProbeURL 是内部默认目标（对外暴露成 DelayProbeURL）。
const delayProbeURL = DelayProbeURL

// probeOneDelay 打一次 controller 的 delay 接口，返回毫秒；失败/超时为 -1。
func probeOneDelay(cli *http.Client, u string) int64 {
	ms, _ := probeOneDelayDetail(cli, u)
	return ms
}

// probeOneDelayDetail 与 probeOneDelay 相同，但把 mihomo 给出的失败原因带出来。
//
// mihomo 的 /proxies/{name}/delay 失败时返回 HTTP 504 + `{"message":"..."}`，
// 里面写着真正的死因（`dial tcp ... i/o timeout` / `dns resolve failed` /
// `tls handshake failed`）。旧代码只看 `delay` 字段，于是日志里全是「超时」，
// 分不清是节点死了还是我们自己的 DNS 没配好。
func probeOneDelayDetail(cli *http.Client, u string) (int64, string) {
	resp, err := cli.Get(u)
	if err != nil {
		return -1, err.Error()
	}
	defer resp.Body.Close()
	var body struct {
		Delay   int    `json:"delay"`
		Message string `json:"message"`
	}
	if derr := json.NewDecoder(resp.Body).Decode(&body); derr != nil {
		return -1, fmt.Sprintf("HTTP %d（响应不是 JSON）", resp.StatusCode)
	}
	if body.Delay <= 0 {
		msg := strings.TrimSpace(body.Message)
		if msg == "" {
			msg = fmt.Sprintf("HTTP %d", resp.StatusCode)
		}
		return -1, msg
	}
	return int64(body.Delay), ""
}

func RankNodes(apiPort, mixedPort int, group string, names []string, timeout time.Duration) ([]RankResult, string) {
	if apiPort <= 0 || mixedPort <= 0 {
		return nil, "缺少 controller/mixed 端口"
	}
	if len(names) == 0 {
		return nil, "没有可测的节点"
	}
	if timeout <= 0 {
		timeout = 12 * time.Second
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", apiPort)

	// 1) 并发 delay 筛一遍
	type delayed struct {
		name  string
		delay time.Duration
	}
	var (
		mu    sync.Mutex
		alive []delayed
		wg    sync.WaitGroup
		sem   = make(chan struct{}, 16)
		cli   = &http.Client{Timeout: 6 * time.Second}
	)
	for _, n := range names {
		wg.Add(1)
		go func(name string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			u := fmt.Sprintf("%s/proxies/%s/delay?timeout=4000&url=%s",
				base, url.PathEscape(name),
				url.QueryEscape("https://www.gstatic.com/generate_204"))
			resp, err := cli.Get(u)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			var out struct {
				Delay int `json:"delay"`
			}
			if json.NewDecoder(resp.Body).Decode(&out) != nil || out.Delay <= 0 {
				return
			}
			d := time.Duration(out.Delay) * time.Millisecond
			if d > rankMaxDelay {
				return
			}
			mu.Lock()
			alive = append(alive, delayed{name: name, delay: d})
			mu.Unlock()
		}(n)
	}
	wg.Wait()
	if len(alive) == 0 {
		return nil, "所有节点的延迟测试都失败（订阅里的节点当前都不可用）"
	}
	sort.Slice(alive, func(i, j int) bool { return alive[i].delay < alive[j].delay })
	if len(alive) > rankTop {
		alive = alive[:rankTop]
	}

	// 2) 逐个切组 + 真实下载（多流预热测量，避免单流被 TCP 慢启动窗口压低）
	proxyURL, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", mixedPort))
	dl := &http.Client{
		Timeout:   timeout,
		Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL), DisableKeepAlives: true},
	}
	out := make([]RankResult, 0, len(alive))
	for _, a := range alive {
		if err := SwitchGroup(apiPort, group, a.name); err != nil {
			out = append(out, RankResult{Name: a.name, Delay: a.delay})
			continue
		}
		out = append(out, RankResult{Name: a.name, Delay: a.delay, Bps: downloadBpsExact(dl, 4)})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Bps > out[j].Bps })
	ok := 0
	for _, r := range out {
		if r.Bps > 0 {
			ok++
		}
	}
	if ok == 0 {
		return out, "延迟能通，但没有一个节点能下载数据（可能都被限速/拦截）"
	}
	return out, ""
}

// ProbeProxyDelay 调内核的 `/proxies/{name}/delay`，让**指定的出站**真的转发// 一次请求（0.2.98）。
//
// 与「经 mixed-port 发一个 HTTP 请求」的区别（这是它存在的唯一理由）：
//
//	mixed-port：入站给一次拨号 5s（C.DefaultTCPTimeout），而且 tunnel.HandleTCPConn
//	            里的 retry() 会在这个 5s 内重拨最多 10 次 —— 一个握手需要 6s 的
//	            健康节点永远等不到成功，日志上表现为「每次恰好 5 秒」。
//	本函数：    timeout 由调用方给（最长 32767ms），只拨一次，失败时把内核的
//	            原始错误文本带回来。
//
// 返回约定：
//
//	delay > 0       成功，值是毫秒
//	delay == 0      这次探测失败，msg 是内核的原始错误（可能为空）
//	err != nil      **接口本身用不了**（控制器连不上 / 没有这个 proxy / 参数错），
//	                调用方应该换一种探测方式，而不是把节点判死
func ProbeProxyDelay(apiPort int, name, targetURL string, timeoutMs int) (string, int, error) {
	if apiPort <= 0 || name == "" {
		return "", 0, fmt.Errorf("控制器未就绪")
	}
	if timeoutMs <= 0 {
		timeoutMs = 15000
	}
	// API 的 timeout 是 int16（毫秒），超过 32767 会被拒。
	if timeoutMs > 32000 {
		timeoutMs = 32000
	}
	q := url.Values{}
	q.Set("timeout", strconv.Itoa(timeoutMs))
	q.Set("url", targetURL)
	// 目标用字面 IP 时通常只会拿到 3xx/2xx；把 200-499 都算「通了」——
	// 出口只要能带回一个 HTTP 响应就证明字节双向流动。
	q.Set("expected", "200-499")
	endpoint := fmt.Sprintf("http://127.0.0.1:%d/proxies/%s/delay?%s",
		apiPort, url.PathEscape(name), q.Encode())

	// HTTP 超时要比内核的探测预算再宽一点：否则我们先把连接掐了，
	// 拿回来的永远是「超时」，看不到内核的真实结论。
	cli := &http.Client{Timeout: time.Duration(timeoutMs)*time.Millisecond + 5*time.Second}
	resp, err := cli.Get(endpoint)
	if err != nil {
		return "", 0, fmt.Errorf("控制器请求失败: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))

	var payload struct {
		Delay   int    `json:"delay"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &payload)

	switch resp.StatusCode {
	case http.StatusOK:
		if payload.Delay > 0 {
			return "", payload.Delay, nil
		}
		return payload.Message, 0, nil
	case http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		// 内核试过了、失败了：这是**节点**的结论，不是接口不可用。
		return payload.Message, 0, nil
	default:
		return payload.Message, 0, fmt.Errorf("delay 接口返回 HTTP %d", resp.StatusCode)
	}
}

// SwitchGroup 把 select 组切到指定节点（PUT /proxies/{group}）。
func SwitchGroup(apiPort int, group, name string) error {
	body := strings.NewReader(fmt.Sprintf(`{"name":%q}`, name))
	req, err := http.NewRequest(http.MethodPut,
		fmt.Sprintf("http://127.0.0.1:%d/proxies/%s", apiPort, url.PathEscape(group)), body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	cli := &http.Client{Timeout: 5 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusOK {
		return fmt.Errorf("切换节点返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

// CloseAllConnections 让内核把已经建立的连接全部断掉（DELETE /connections）。
//
// **切节点之后必须调**（2026-11-28 真机「断开重连连不上 / 用一下就断流」）。
//
// mihomo 的 select 组只影响**新建**连接：切到新节点之后，浏览器、App、
// HTTP/2 连接池里那些旧 TCP 仍然挂在上一个（已经死掉的）节点上，内核会继续
// 往那条死链路里写 —— 用户看到的就是「刚换完节点还是打不开网页，要等半分钟
// 甚至重连才行」。FlClash 的 changeProxy 也是这个套路（closeConnections /
// resetConnections），不清理就等于只换了一半。
//
// 失败不算错误：内核可能刚好在重启，调用方不该因为清理失败而放弃换节点。
func CloseAllConnections(apiPort int) error {
	if apiPort <= 0 {
		return nil
	}
	req, err := http.NewRequest(http.MethodDelete,
		fmt.Sprintf("http://127.0.0.1:%d/connections", apiPort), nil)
	if err != nil {
		return err
	}
	cli := &http.Client{Timeout: 3 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

// APIAvailable 探一下控制器还在不在（内核停了就返回 false）。
func APIAvailable(apiPort int) bool {
	if apiPort <= 0 {
		return false
	}
	cli := &http.Client{Timeout: 2 * time.Second}
	resp, err := cli.Get(fmt.Sprintf("http://127.0.0.1:%d/version", apiPort))
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// downloadBps 经代理下载一段固定内容并算速率（字节/秒），多源回退。
//
// 这是**快速模式**：单流、短窗口，用于「测 20 个节点、界面上一行一行填数字」。
// 它的绝对值不可信（见 downloadBpsOne 的说明），只适合排相对顺序。
// 要拿来做「选出口前置」这种关键决策，用 downloadBpsExact。
func downloadBps(cli *http.Client) int64 {
	for _, u := range speedURLs {
		if bps := downloadBpsOne(cli, u); bps > 0 {
			return bps
		}
	}
	return 0
}

// downloadBpsExact 用多条并发流测带宽，专供「挑出口前置」这种关键决策。
//
// 为什么必须多流（2026-11-29 真机实测，同一条订阅、同一个节点）：
//
//	1 流   3.4 MB/s  ( 27.8 Mbps)
//	2 流   6.8 MB/s  ( 55.5 Mbps)
//	4 流  13.6 MB/s  (111.1 Mbps)
//	8 流  27.1 MB/s  (221.9 Mbps)
//
// 完美线性 —— 单条 TCP 的吞吐被「窗口/RTT」钉死（这条链路 RTT 约 250ms），
// 量到的是窗口不是链路。旧代码用单流，真机日志里 20 个节点「最快的」只有
// 236 KB/s，而同一批节点单独用订阅模式能跑 300+ 兆，差近千倍。拿这种数据
// 挑前置等于随机挑 —— 出口于是被钉在一个单流几百 KB/s 的节点上。
//
// 代价：每个节点约 3.5s（0.5s 预热 + 3s 计时）。只给 PickByBandwidth
// （后台、6 个候选）用，界面上的「测延迟」列表仍走快速模式。
func downloadBpsExact(cli *http.Client, streams int) int64 {
	for _, u := range speedURLs {
		if bps := downloadBpsMultiOne(cli, u, streams); bps > 0 {
			return bps
		}
	}
	return 0
}

// downloadBpsMultiOne 同时开 streams 条流下同一个地址，返回累加带宽。
//
// 计时口径：**用各条流自己的实际耗时，取最长的那个当分母**。
// 不能固定除以窗口长度 —— 10 MB 的测速文件在 200 Mbps 上 0.4 秒就读完了，
// 除以 3 秒会把快节点算成慢节点（这正是「快慢都测成一样」的另一个来源）。
func downloadBpsMultiOne(cli *http.Client, u string, streams int) int64 {
	if streams < 1 {
		streams = 1
	}
	const warm = 500 * time.Millisecond
	const window = 3 * time.Second
	type result struct {
		n int64
		el time.Duration
	}
	results := make([]result, streams)
	var wg sync.WaitGroup
	for i := 0; i < streams; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp, err := cli.Get(u)
			if err != nil {
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return
			}
			buf := make([]byte, 16<<10)
			// 预热：各条流自己爬自己的慢启动，不计时。
			warmStart := time.Now()
			warmEnd := warmStart.Add(warm)
			var warmN int64
			warmEOF := false
			for time.Now().Before(warmEnd) {
				k, rerr := resp.Body.Read(buf)
				warmN += int64(k)
				if rerr != nil {
					warmEOF = true
					break
				}
			}
			// 预热阶段就读完了：这条流本身已经是全部样本，不能判 0
			// （否则「快节点」会因为「读得太快」被判成「测不出来」）。
			if warmEOF {
				if warmN > 0 {
					el := time.Since(warmStart)
					// 极快链路（本地回环、万兆内网）上 128 KB 可能几微秒就读完，
					// time.Since 落到纳秒精度会给出 0 —— 直接判 0 等于「越快越测不出」。
					// 给 10ms 地板：结果仍然是「很快」的量级，又不会除零。
					if el < 10*time.Millisecond {
						el = 10 * time.Millisecond
					}
					results[idx] = result{n: warmN, el: el}
				}
				return
			}
			// 计时窗口。
			start := time.Now()
			deadline := start.Add(window)
			var n int64
			for time.Now().Before(deadline) {
				k, rerr := resp.Body.Read(buf)
				n += int64(k)
				if rerr != nil {
					break
				}
			}
			results[idx] = result{n: n, el: time.Since(start)}
		}(i)
	}
	wg.Wait()
	var total int64
	var longest time.Duration
	for _, r := range results {
		total += r.n
		if r.el > longest {
			longest = r.el
		}
	}
	if total <= 0 || longest <= 0 {
		return 0
	}
	// 太短的窗口会把一次调度抖动放大成几倍：给 300ms 地板，宁可比实际略低。
	if longest < 300*time.Millisecond {
		longest = 300 * time.Millisecond
	}
	return int64(float64(total) / longest.Seconds())
}

// downloadBpsOne 从单个地址读 1.5 秒（不等它下完，慢节点也能出数）。
//
// **必须预热，否则量到的是「窗口/RTT」而不是节点带宽**（2026-11-29 真机根因）。
//
// 这条链路是「手机 → CDN 边缘 → 反代后端」，单程 RTT 约 250ms。原来直接计时
// 1.5 秒 —— 只够 6 个往返，TCP 窗口还在慢启动的 10→20→40 MSS 上爬，平均值
// 就是 50 MSS / 250ms ≈ 290 KB/s。真机日志里 20 个节点「最快的」只有
// 236 KB/s，而同一批节点单独用订阅模式能跑 300+ 兆，差了两个数量级。
//
// 用这种数据挑前置等于随机挑：`reselectFrontByBandwidth` 会对着失真的 Bps
// 说「已是最快，不用换」，出口于是被钉在一个单流几百 KB/s 的节点上 ——
// 用户看到的正是「订阅 + 出口只有几兆」。
//
// 预热 350ms（≈1.4 个 RTT，窗口翻到 20-40 MSS）之后才计时，量到的更接近
// 真实可用带宽。预热阶段的字节也要留着：万一流很短（10 MB 的测速文件在
// 高速节点上 300ms 就读完），预热本身就是全部数据，不能判 0。
func downloadBpsOne(cli *http.Client, u string) int64 {
	resp, err := cli.Get(u)
	if err != nil {
		return 0
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0
	}
	buf := make([]byte, 64<<10)

	// ① 预热：只灌数据、不计时。
	warmStart := time.Now()
	warmDeadline := warmStart.Add(350 * time.Millisecond)
	var warm int64
	eof := false
	for time.Now().Before(warmDeadline) {
		n, rerr := resp.Body.Read(buf)
		warm += int64(n)
		if rerr != nil {
			eof = true
			break
		}
	}
	// 预热阶段就读完了：这条流本身就是全部样本（同 downloadBpsMultiOne 的地板处理）。
	if eof {
		if warm > 0 {
			el := time.Since(warmStart)
			if el < 10*time.Millisecond {
				el = 10 * time.Millisecond
			}
			return int64(float64(warm) / el.Seconds())
		}
		return 0
	}

	// ② 计时窗口。
	deadline := time.Now().Add(1500 * time.Millisecond)
	var total int64
	start := time.Now()
	for time.Now().Before(deadline) {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			total += int64(n)
		}
		if rerr != nil {
			break
		}
	}
	el := time.Since(start)
	if total <= 0 || el <= 0 {
		return 0
	}
	// 窗口过短会把一次调度抖动放大成几倍误差：文件在计时窗口开头就读完时
	// el 可能只有几十毫秒。用 200ms 当地板，宁可比实际略低也不虚高。
	if el < 200*time.Millisecond {
		el = 200 * time.Millisecond
	}
	return int64(float64(total) / el.Seconds())
}

// SortByRank 按测速结果给节点排序（最快在前）。
//
// select 组的默认节点就是 proxies 的第一个，所以「最快在前」等价于
// 「连上就用最快的」；ranked 里没有的节点（新拉的、上次没测到的）保持原序追加。
func SortByRank(nodes []map[string]any, ranked []RankResult) []map[string]any {
	if len(ranked) == 0 || len(nodes) == 0 {
		return nodes
	}
	byName := make(map[string]map[string]any, len(nodes))
	for _, n := range nodes {
		if name, ok := n["name"].(string); ok {
			byName[name] = n
		}
	}
	// 自己按速度降序，不信调用方给的顺序（缓存是 JSON，旧数据可能没排好）。
	ordered := make([]RankResult, len(ranked))
	copy(ordered, ranked)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Bps > ordered[j].Bps })

	out := make([]map[string]any, 0, len(nodes))
	used := make(map[string]bool, len(ranked))
	for _, r := range ordered {
		if r.Bps <= 0 {
			continue
		}
		if n, ok := byName[r.Name]; ok && !used[r.Name] {
			out = append(out, n)
			used[r.Name] = true
		}
	}
	for _, n := range nodes {
		if name, ok := n["name"].(string); ok && used[name] {
			continue
		}
		out = append(out, n)
	}
	return out
}

// rankCachePath 返回某个国家的测速缓存路径（RankDir 未设时返回空 = 不缓存）。
func rankCachePath(country string) string {
	dir := strings.TrimSpace(RankDir)
	if dir == "" {
		return ""
	}
	cc := strings.ToUpper(strings.TrimSpace(country))
	if cc == "" {
		cc = "DEFAULT"
	}
	return filepath.Join(dir, "subexit-rank-"+cc+".json")
}

type rankCache struct {
	Country string       `json:"country"`
	SavedAt time.Time    `json:"saved_at"`
	Ranked  []RankResult `json:"ranked"`
}

// LoadRank 读回该国的测速缓存（不存在 / 过期 / 损坏都返回 nil）。
func LoadRank(country string) []RankResult {
	p := rankCachePath(country)
	if p == "" {
		return nil
	}
	buf, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var c rankCache
	if json.Unmarshal(buf, &c) != nil {
		return nil
	}
	if time.Since(c.SavedAt) > rankCacheTTL {
		return nil
	}
	return c.Ranked
}

// SaveRank 写入测速结果（失败只影响下次速度，不报错）。
func SaveRank(country string, ranked []RankResult) bool {
	p := rankCachePath(country)
	if p == "" || len(ranked) == 0 {
		return false
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return false
	}
	buf, err := json.MarshalIndent(rankCache{
		Country: strings.ToUpper(strings.TrimSpace(country)),
		SavedAt: time.Now(),
		Ranked:  ranked,
	}, "", "  ")
	if err != nil {
		return false
	}
	return os.WriteFile(p, buf, 0o644) == nil
}

// PickByBandwidth 从候选里挑出**单流带宽最大**的几个节点（做前置用）。
//
// **为什么不能只看延迟**（2026-11-28 真机「赛风换节点能连但只有几兆」）：
// 出口模式的数据路径是
//
//	系统 tun ← 出口（赛风/OpenVPN）→ 本地 SOCKS ← 订阅节点 → 目标
//
// 整条链路的带宽 = **这一个前置节点的单流带宽**（出口自己不产生带宽，
// 它只是把流量转进这个 SOCKS）。而按延迟排序挑出来的前置常常是 CDN 优选域名：
// 延迟 30ms 很漂亮、单流却只有几百 KB/s —— 用户看到的就是「连上了、只有几兆」。
// 延迟低和带宽大是两件事，做前置必须看后者。
//
// 只测前 maxProbe 个（默认 6）：这是连接前的一步，测太多会把「点连接」拖成
// 一分钟。每个节点读 sampleFor（默认 1.2s），最坏也就 6 × 1.2s ≈ 8s。
//
// 返回按带宽降序的结果；全都测不出速度时返回 nil，调用方保持原顺序。
func PickByBandwidth(apiPort, mixedPort int, group string, names []string, maxProbe int) []RankResult {
	return PickByBandwidthCtx(context.Background(), apiPort, mixedPort, false, group, names, maxProbe)
}

// PickByBandwidthSocks 与 PickByBandwidth 相同，但通过仅走前置组的 SOCKS 端口测速，
// 避免请求经 mihomo mixed-port 落进未启动的出口（订阅+赛风/OpenVPN 冷启动选最快前置用）。
func PickByBandwidthSocks(ctx context.Context, apiPort, socksPort int, group string, names []string, maxProbe int) []RankResult {
	return PickByBandwidthCtx(ctx, apiPort, socksPort, true, group, names, maxProbe)
}

// PickByBandwidthCtx 在可取消 ctx 下从候选里挑出带宽最大的几个节点。
func PickByBandwidthCtx(ctx context.Context, apiPort, port int, socks bool, group string, names []string, maxProbe int) []RankResult {
	if apiPort <= 0 || port <= 0 || len(names) == 0 {
		return nil
	}
	if maxProbe <= 0 {
		maxProbe = 6
	}
	if len(names) > maxProbe {
		names = names[:maxProbe]
	}
	scheme := "http"
	if socks {
		scheme = "socks5"
	}
	proxyURL, err := url.Parse(fmt.Sprintf("%s://127.0.0.1:%d", scheme, port))
	if err != nil {
		return nil
	}
	proxyCl := &http.Client{
		Timeout: 12 * time.Second,
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			DisableKeepAlives: true,
		},
	}
	out := make([]RankResult, 0, len(names))
	for _, name := range names {
		if ctx != nil && ctx.Err() != nil {
			break
		}
		if err := SwitchGroup(apiPort, group, name); err != nil {
			continue
		}
		// 多流精确模式：这里是「选出口前置」，整条出口链路的上限就是这个
		// 节点的带宽，单流量到的窗口值会把快慢节点排成一样（见 downloadBpsExact）。
		bps := downloadBpsExact(proxyCl, 8)
		if bps <= 0 {
			// 一个字节都下不来：这条链路做前置必然带不动出口，直接淘汰。
			continue
		}
		out = append(out, RankResult{Name: name, Bps: bps})
	}
	if len(out) == 0 {
		return nil
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Bps > out[j].Bps })
	return out
}
