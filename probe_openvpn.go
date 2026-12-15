package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xhwarp/warp-client/internal/core"
)

// ---------------------------------------------------------------------------
// OpenVPN 出口地区弹窗的「延迟测试」。
//
// 为什么必须严格隔离端口 / WorkDir / 进程：
//   - 线上正在运行的内核占用 7890（mixed）与 9090（controller），并把配置写在
//     core/config.yaml。探针若复用这些端口或目录，轻则绑定失败，重则把线上
//     正在用的 config.yaml 覆盖成临时节点，导致用户正在使用的会话被打断。
//   - 因此每个节点都在 cfg.WorkDir 下开一个独立子目录，写自己的 config.yaml，
//     用独立的 mixed/api 端口另起一个 mihomo 进程。多个探针内核（并发 slot）
//     也用错开的端口，彼此不冲突。所有临时文件随子目录在节点结束时删除。
//   - 探针内核绝不 TieCoreToClient：一旦为 true，core.Start 会 spawnWatchdog()，
//     那个看门狗在客户端退出时会去改系统代理、写 state.json、清理会话——这
//     些宿主状态都是探针绝对不能碰的。探针内核一律由本文件显式 Stop() 回收。
//   - 同理不调用 warmupOpenVPN：它内部写包级全局 connectStage/stageMsg 钩子，
//     并发探测多个节点时进度文案会互相串扰。这里自带一个无全局状态的握手循环，
//     日志只走 cfg.Log。
// ---------------------------------------------------------------------------

type ProbeNode struct {
	ID      string
	Region  string
	Server  string
	Port    int
	Proto   string
	Profile string
}

// ProbeOutcome 是单个节点的真实探测结果。
//   - HandshakeMS：从内核就绪到 generate_204 首次返回 2xx/3xx 的耗时（毫秒）。
//   - Bps / Bytes：真实下载测速；只有 probeThroughput 收满 BytesPerNode 字节
//     才会记为成功，Bytes 即收满的字节数，Bps 为这些字节/耗时。
//   - Stage：失败/结果所处阶段，取值 "start" / "handshake" / "download" / "ok"。
type ProbeOutcome struct {
	NodeID      string
	HandshakeMS int64
	Bps         int64
	Bytes       int64
	Stage       string
	Err         error
	// HandshakeOnly marks a relay that linked and carried bytes but whose
	// download sample did not reach the floor. It is USABLE — the handshake is
	// the expensive proof — and the old code reported it as 超时, which is the
	// single biggest reason a healthy list collapsed to "less than half usable".
	HandshakeOnly bool
}

// ProbeConfig 是 RunOpenVPNProbe 的参数。MixedPort/APIPort/WorkDir 必须与线上
// 内核隔离；Render 由主代理注入，用于生成「订阅节点或 WARP 底座 + 该 OpenVPN
// 节点 dialer-proxy」的临时 mihomo config.yaml；Log 为日志出口（可为 nil）。
type ProbeConfig struct {
	TopN           int
	BytesPerNode   int
	TotalBytes     int64
	PerNodeTimeout time.Duration
	Concurrency    int
	MixedPort      int
	APIPort        int
	WorkDir        string
	CoreBin        string
	Render         func(nodeID string) ([]byte, error)
	// BuildBatchYAML renders a single mihomo config containing the front proxy
	// and all TCP OpenVPN relays using shared YAML anchors + OPENVPN-PROBE
	// selector group so one core probes all relays concurrently via group delay.
	BuildBatchYAML func(batch []ProbeNode, mixedPort, apiPort int) ([]byte, string, map[string]int, error)
	Log            func(string)
	// Progress is called with (done, total, currentNodeID) before the first
	// node and after each completed node. Purely for UI; may be nil.
	Progress func(done, total int, current string)
	// SkipReachCheck turns off the direct TCP pre-check. It MUST be set when the
	// relay is probed through a carrier (WARP tunnel / subscription node): the
	// relay is often unreachable directly, and a direct SYN timeout says nothing
	// about whether the tunnel can reach it. That pre-check alone was killing
	// most of a 94-node list before any handshake was even attempted.
	SkipReachCheck bool
}

const (
	// 默认独立端口，刻意远离线上的 7890 / 9090；并发 slot 在此基础上 +slot。
	defaultProbeMixedPort = 47890
	defaultProbeAPIPort   = 49090
	// 单次握手探测的超时。现在这个值是「一次 /proxies/delay 调用允许跑多久」，
	// 而不是「一次 HTTP 请求等多久」：delay 接口直接跑出站自己的握手，不会被
	// inbound 的 5 秒上限掐断，所以必须给足冷握手时间——实测家宽中继 10-16s，
	// 被隧道承载时 20-28s。9 秒只够直连快节点，会把握手慢但健康的节点判死。
	probeHandshakeAttempt = 20 * time.Second
	// 端口可达性预检：连不上 TCP 的中继不可能握手成功，但也别判太早——
	// VPN Gate 的日本家宽节点从国内经 WARP 底座建 TCP 常要 3-5 秒，2 秒窗口
	// 会把大量本来能握手的节点直接标成「端口不可达」。用户实测同一批节点
	// 以往 80% 可用，现在只剩 5/46，主要就是这一条杀掉的。
	probeReachTimeout = 6 * time.Second
	// 下载采样下限：低于这个字节数算不出可信速率，高于它即使连接中途断掉
	// 也按「已实测」记录（VPN Gate 家宽节点经常传一半就断）。
	//
	// 8 KiB 而不是 64 KiB：4 秒窗口下 64 KiB 等于要求 ≥16 KB/s，一条实测
	// 11.6 KB/s 的家宽节点（4 秒收到 46,480 字节）会被判成「失败」——它其实
	// 能用，只是慢。慢节点该以低速率排在队尾，而不是从列表里消失。
	// 8 KiB 只是过滤噪声（<2 KB/s），不是可用性门槛。
	//
	// 现在它连「失败」都不再产生：低于下限只意味着速率测不出来，握手已经
	// 证明节点可用（见 ProbeOutcome.HandshakeOnly）。
	probeMinSampleBytes = 8 << 10
	// probeDownloadWindow is how long one relay's downlink is measured. Time
	// based, not byte based: a byte-count sample small enough to fit a slow relay
	// finishes inside TCP slow start and reports a burst as the sustained rate.
	//
	// 6s, not 4s: a volunteer home line needs a few seconds of slow start before
	// its rate is meaningful, and 4s measured 11.6 KB/s on links that settle at
	// 30+. The extra 2s comes out of the node budget, not out of the handshake.
	probeDownloadWindow = 6 * time.Second
	// probeSampleWarmup / probeSampleSeg are the node-pool caliber: drop the
	// opening burst, then take the median of short segments. Shorter than the
	// connect-time caliber on purpose — the per-node byte cap is small, so the
	// only job here is to stop ranking a relay by how fast it left slow start.
	// With BytesPerNode at 512 KiB a 10 Mbit/s relay still yields a segment.
	probeSampleWarmup = 200 * time.Millisecond
	probeSampleSeg    = 150 * time.Millisecond
	// 明文 HTTP 即可证明出口转发了字节，避免高延迟链路上反复做 TLS 握手。
	probeHandshakeURL = "http://www.gstatic.com/generate_204"
	// probeTotalBytesCeiling bounds the download budget no matter how many nodes
	// arrive. The budget is scaled to the list (see RunOpenVPNProbe) so that it
	// can never decide a node's verdict; this is the "don't download a gigabyte"
	// backstop, not a ranking input.
	probeTotalBytesCeiling = 96 << 20
)

// errProbeBudget 表示全局下载预算耗尽、该节点跳过下载（并非节点本身故障）。
var errProbeBudget = errors.New("总下载流量预算已用尽，跳过该节点下载")

// DefaultProbeConfig 返回默认参数：默认测全部节点（TopN=0）、单节点 48KiB、
// 总上限 16MiB、单节点 30s、并发 6、独立端口。
//
// 参数全部来自实测：VPN Gate 的匿名家宽中继握手要 10-16 秒（靠 10 秒的
// 请求超时接力重试才握上），下行常见 5-70 KB/s，单连接传到约 300KB 会被掐断。
// 所以单节点预算 30 秒、样本只取 48KiB、收到 16KiB 就按实测速率记：
// 握手必须是真的（一次完整的 generate_204 往返），但下载只取够算速率的一小段，
// 否则「握手成功但下载没跑完」会被误判成失败，整表看起来就是 0 成功。
// WorkDir / CoreBin / Render / Log 需由调用方补齐：WorkDir 为空时自动建系统
// 临时目录（绝不是 core/），CoreBin 为空时回退到可执行文件旁的 core/mihomo.exe。
func DefaultProbeConfig() ProbeConfig {
	return ProbeConfig{
		// TopN 0 = 测调用方给的全部节点。「全部」就该是全部：只测前 12 个时，
		// 用户看到的列表里其余节点仍是「未检测」，看上去就像整批失败。
		TopN: 0,
		// 512 KiB, not 256: the node-pool number is now a steady-state median,
		// and a sample that ends inside slow start has no steady segment to take
		// a median from. 512 KiB is ~0.4s on a 10 Mbit/s relay — past the 200ms
		// warmup — and still caps a full 96-node sweep at 48 MB, well under the
		// 96 MB ceiling (184 nodes = 92 MB, so the cap can never decide a
		// verdict: see the budget note in RunOpenVPNProbe).
		BytesPerNode: 512 << 10,
		TotalBytes:   16 << 20,
		// 36s = 核心启动 2–5s + 20s 握手（probeHandshakeAttempt，一次 delay
		// 调用吃满）+ 6s 下载采样 + 余量。32s 太紧：核心启动慢一点就把握手
		// 窗口挤到 15s 以下，20–28s 的家宽中继又被判死——等于换个地方误杀。
		PerNodeTimeout: 36 * time.Second,
		// 10：订阅模式下每个探针内核都经同一个前置节点拨号，14 路并发会把前置
		// 节点打到限流，后面批次失败与中继质量无关。10 路 ≈ 260 MB 常驻，仍在
		// 预算内；握手不再空转 30s 后，96 个节点约 10 轮、4 分钟内跑完。
		Concurrency: 10,
		MixedPort:   defaultProbeMixedPort,
		APIPort:     defaultProbeAPIPort,
	}
}

// normalizeProbeConfig 用默认值补齐零值字段，并给出需在 RunOpenVPNProbe 结束时
// 调用的清理函数（仅在自动创建 WorkDir 时负责删除整个临时目录）。
//
// TopN 的语义：<0 用默认值，0 表示不截断（测全部），>0 只测前 N 个。
func normalizeProbeConfig(cfg ProbeConfig) (ProbeConfig, func()) {
	d := DefaultProbeConfig()
	if cfg.TopN < 0 {
		cfg.TopN = d.TopN
	}
	if cfg.BytesPerNode <= 0 {
		cfg.BytesPerNode = d.BytesPerNode
	}
	if cfg.TotalBytes <= 0 {
		cfg.TotalBytes = d.TotalBytes
	}
	if cfg.PerNodeTimeout <= 0 {
		cfg.PerNodeTimeout = d.PerNodeTimeout
	}
	// The 42s default reserves 6s for the direct TCP reach check. A caller that
	// skips that check (the relay is only reachable through a carrier) never
	// spends it, so reclaim it instead of leaving a sixth of every node's budget
	// unused. The handshake window itself is unchanged.
	if cfg.SkipReachCheck && cfg.PerNodeTimeout == d.PerNodeTimeout {
		cfg.PerNodeTimeout -= probeReachTimeout
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = d.Concurrency
	}
	if cfg.MixedPort <= 0 {
		cfg.MixedPort = d.MixedPort
	}
	if cfg.APIPort <= 0 {
		cfg.APIPort = d.APIPort
	}
	if cfg.Log == nil {
		cfg.Log = func(string) {}
	}
	cleanup := func() {}
	if cfg.WorkDir == "" {
		// 绝不落到 core/（那里有线上正在运行的 config.yaml）。
		if dir, err := os.MkdirTemp("", "xehn-openvpn-probe-"); err == nil {
			cfg.WorkDir = dir
			cleanup = func() { _ = os.RemoveAll(dir) }
		}
	}
	if cfg.CoreBin == "" {
		if bin := os.Getenv("XEHN_PROBE_CORE"); bin != "" {
			cfg.CoreBin = bin
		} else if exe, err := os.Executable(); err == nil {
			p := filepath.Join(filepath.Dir(exe), "core", "mihomo.exe")
			if fi, serr := os.Stat(p); serr == nil && fi.Size() > 0 {
				cfg.CoreBin = p
			}
		}
		if cfg.CoreBin == "" {
			if cDir, err := coreDir(); err == nil {
				if bin, berr := core.EnsureBinary(cDir, ""); berr == nil {
					cfg.CoreBin = bin
				}
			}
		}
	}
	return cfg, cleanup
}

// RunOpenVPNProbe probes OpenVPN exit relays; when BuildBatchYAML is supplied
// it uses a single isolated mihomo core with YAML-anchored certificates and
// /group/OPENVPN-PROBE/delay to test the whole batch concurrently in ~10s.
func RunOpenVPNProbe(ctx context.Context, cfg ProbeConfig, nodes []ProbeNode) []ProbeOutcome {
	cfg, cleanup := normalizeProbeConfig(cfg)
	defer cleanup()

	if cfg.TopN > 0 && len(nodes) > cfg.TopN {
		nodes = nodes[:cfg.TopN]
	}
	outcomes := make([]ProbeOutcome, len(nodes))
	if len(nodes) == 0 {
		return outcomes
	}
	if cfg.Progress != nil {
		cfg.Progress(0, len(nodes), "准备中")
	}
	failAll := func(err error) []ProbeOutcome {
		cfg.Log("[probe] " + err.Error())
		for i := range outcomes {
			outcomes[i] = ProbeOutcome{NodeID: nodes[i].ID, Stage: "start", Err: err}
		}
		return outcomes
	}
	if cfg.CoreBin == "" {
		return failAll(errors.New("未定位到 mihomo.exe（CoreBin 为空）"))
	}
	if err := os.MkdirAll(cfg.WorkDir, 0o755); err != nil {
		return failAll(fmt.Errorf("创建隔离 WorkDir 失败: %w", err))
	}
	if cfg.BuildBatchYAML != nil {
		return runBatchOpenVPNProbe(ctx, cfg, nodes, outcomes)
	}
	if cfg.Render == nil {
		return failAll(errors.New("Render 回调未设置"))
	}

	// 全局下载预算，原子扣减，供所有并发 worker 共享。
	//
	// The budget MUST cover the list it is handed, or it silently becomes the
	// verdict. It did: TotalBytes was a flat 16 MiB while BytesPerNode was
	// 512 KiB, so exactly 32 nodes could ever reach the download stage. Every
	// node after the 32nd got errProbeBudget, which the caller counted as a
	// failure and painted 超时 — a 99-node VPN Gate list therefore reported
	// "20-30 usable" no matter how good the relays were. The cap exists to
	// bound traffic, not to rank nodes, so scale it to the work.
	//
	// The absolute ceiling stays: a caller that hands over a thousand nodes
	// must not turn one button press into a gigabyte.
	if need := int64(len(nodes)) * int64(cfg.BytesPerNode); cfg.TotalBytes < need {
		if need > probeTotalBytesCeiling {
			need = probeTotalBytesCeiling
		}
		cfg.TotalBytes = need
	}
	remaining := new(atomic.Int64)
	remaining.Store(cfg.TotalBytes)
	// 完成计数，供 UI 进度回调跨并发槽汇总。
	done := new(atomic.Int64)

	conc := cfg.Concurrency
	if conc > len(nodes) {
		conc = len(nodes)
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for slot := 0; slot < conc; slot++ {
		wg.Add(1)
		go func(slot int) {
			defer wg.Done()
			for idx := range jobs {
				// 每个 slot 固定占用一组端口，节点在该 slot 内串行，端口可复用；
				// 不同 slot 端口错开，因此多个探针内核可真正并发而互不抢端口。
				if cfg.Progress != nil {
					cfg.Progress(int(done.Load()), len(nodes), nodes[idx].ID)
				}
				outcomes[idx] = runOneProbe(ctx, cfg, nodes[idx], idx, slot, remaining)
				if cfg.Progress != nil {
					cfg.Progress(int(done.Add(1)), len(nodes), nodes[idx].ID)
				}
			}
		}(slot)
	}

feed:
	for i := range nodes {
		select {
		case <-ctx.Done():
			break feed // 取消后不再领取新节点
		case jobs <- i:
		}
	}
	close(jobs)
	wg.Wait()

	// 因取消而从未被领取的节点，补一个明确的「已取消」结果。
	for i := range outcomes {
		if outcomes[i].Stage == "" {
			outcomes[i] = ProbeOutcome{NodeID: nodes[i].ID, Stage: "start", Err: ctx.Err()}
		}
	}
	ok := 0
	for _, o := range outcomes {
		if o.Stage == "ok" && o.Err == nil {
			ok++
		}
	}
	cfg.Log(fmt.Sprintf("[probe] 完成：%d/%d 个节点测速成功", ok, len(outcomes)))
	return outcomes
}

// runOneProbe 完成单个节点：起独立内核 → 就绪 → 真实握手 → 真实下载 → 回收。
// 任何失败路径都会通过 defer 保证 Stop() 内核并删除独立子目录。
func runOneProbe(ctx context.Context, cfg ProbeConfig, node ProbeNode, idx, slot int, remaining *atomic.Int64) ProbeOutcome {
	out := ProbeOutcome{NodeID: node.ID, Stage: "start"}

	// 单节点总超时覆盖启动 / 握手 / 下载全部阶段。
	nodeCtx, cancel := context.WithTimeout(ctx, cfg.PerNodeTimeout)
	defer cancel()

	// 每节点一个独立子目录 + 每 slot 一组独立端口，彻底与线上 7890/9090 隔离。
	subdir := filepath.Join(cfg.WorkDir, fmt.Sprintf("probe-%d", idx))
	mixedPort := cfg.MixedPort + slot
	apiPort := cfg.APIPort + slot

	if err := nodeCtx.Err(); err != nil {
		out.Err = err
		return out
	}
	if err := nodeCtx.Err(); err != nil {
		out.Err = err
		return out
	}
	// A UDP profile cannot be brought up by this core at all, so measuring it
	// would spend the whole node budget to learn nothing. Measured: three UDP
	// relays (JP ×2, KR) each burned the full 32s handshake window with the
	// dials timing out, while TCP relays on the same carrier linked in 10–20s.
	if !openvpnTransportSupported(node.Proto) {
		out.Err = fmt.Errorf("UDP 传输的节点当前内核无法建链（openvpn 出站只走 TCP）")
		return out
	}
	// Cheap reachability gate first: no core, no config, no 30s budget. A relay
	// whose TCP port is silent cannot handshake, and most of a VPN Gate list is
	// exactly that from any given network.
	if !cfg.SkipReachCheck && node.Server != "" && node.Port > 0 && (node.Proto == "" || node.Proto == "tcp") {
		addr := net.JoinHostPort(node.Server, strconv.Itoa(node.Port))
		var derr error
		// Two attempts: a home router that is being hammered drops the odd SYN,
		// and one lost handshake must not disqualify a relay that would work.
		for attempt := 0; attempt < 2; attempt++ {
			var conn net.Conn
			d := net.Dialer{Timeout: probeReachTimeout}
			conn, derr = d.DialContext(nodeCtx, "tcp", addr)
			if derr == nil {
				_ = conn.Close()
				break
			}
		}
		if derr != nil {
			out.Err = fmt.Errorf("中继端口不可达（%s，%s 内无响应）: %w", addr, probeReachTimeout, derr)
			return out
		}
	}
	if err := os.MkdirAll(subdir, 0o755); err != nil {
		out.Err = fmt.Errorf("创建隔离目录失败: %w", err)
		return out
	}
	// defer 顺序：先删目录、后 Stop，LIFO 执行时先 Stop 再删目录，避免文件被占用。
	defer func() { _ = os.RemoveAll(subdir) }()

	cfg.Log(fmt.Sprintf("[probe] %s (%s) 开始：slot %d, mixed %d / api %d",
		node.ID, node.Region, slot, mixedPort, apiPort))

	// 1) 主代理渲染该节点的 config.yaml，再覆盖监听端口（见 rewriteProbePorts）。
	yamlBytes, err := cfg.Render(node.ID)
	if err != nil {
		out.Err = fmt.Errorf("渲染配置失败: %w", err)
		return out
	}
	yamlBytes = rewriteProbePorts(yamlBytes, mixedPort, apiPort)

	// 2) 另起一个完全独立的 mihomo 进程。TieCoreToClient / TUN 保持 false：
	//    不启健康守护、不改系统代理、不写 state.json，进程由本函数 Stop 回收。
	c, err := core.New(core.Config{
		BinaryPath: cfg.CoreBin,
		WorkDir:    subdir,
		MixedPort:  mixedPort,
		APIPort:    apiPort,
	})
	if err != nil {
		out.Err = fmt.Errorf("初始化内核失败: %w", err)
		return out
	}
	defer func() { _ = c.Stop() }()
	if err := c.WriteConfig(yamlBytes); err != nil {
		out.Err = fmt.Errorf("写入独立 config.yaml 失败: %w", err)
		return out
	}
	if err := c.Start(); err != nil {
		out.Err = fmt.Errorf("启动独立内核失败: %w", err)
		return out
	}
	if err := c.WaitReady(nodeCtx); err != nil {
		out.Err = fmt.Errorf("内核未就绪: %w", err)
		return out
	}
	// 「core 就绪」时刻，HandshakeMS 从这里起算。
	readyAt := time.Now()

	if err := nodeCtx.Err(); err != nil {
		out.Err = err
		return out
	}

	// 3) 真实握手：请求经该独立 mixed 端口穿过 mihomo 的 openvpn 出站，
	//    反复 GET 直到 generate_204 首次返回 2xx/3xx，记录耗时。
	out.Stage = "handshake"
	hsMS, err := probeHandshake(nodeCtx, mixedPort, apiPort, readyAt)
	if err != nil {
		out.Err = fmt.Errorf("OpenVPN 握手未完成: %w", err)
		return out
	}
	out.HandshakeMS = hsMS

	if err := nodeCtx.Err(); err != nil {
		out.Err = err
		return out
	}

	// 4) 全局预算：原子预留本次下载字节；接近 / 达到 TotalBytes 后停止后续下载。
	out.Stage = "download"
	if !reserveProbeBytes(remaining, int64(cfg.BytesPerNode)) {
		out.Err = errProbeBudget
		cfg.Log(fmt.Sprintf("[probe] %s 预算用尽，跳过下载（已完成握手 %dms）", node.ID, hsMS))
		return out
	}

	// 5) 真实下载：probeThroughput 必须收满 BytesPerNode 字节才算成功。
	//    它无 ctx 参数，只能用 client.Timeout 间接服从单节点剩余时间；若取消发生
	//    在下载中途，用 goroutine + select 让本节点及时退出，残留请求由 Timeout 收尾。
	dlTimeout := cfg.PerNodeTimeout
	if d, ok := nodeCtx.Deadline(); ok {
		dlTimeout = time.Until(d)
	}
	if dlTimeout <= 0 {
		out.Err = errors.New("单节点超时，未开始下载")
		return out
	}
	type dlResult struct {
		bps int64
		got int64
		err error
	}
	// The window is the node's remaining budget, capped: measuring for 4s gives
	// a sustained rate, and a relay that cannot deliver 64KB in that window is
	// too slow to be worth ranking.
	window := probeDownloadWindow
	if dlTimeout < window {
		window = dlTimeout
	}
	dlCh := make(chan dlResult, 1)
	go func() {
		bps, got, err := probeDownload(mixedPort, cfg.BytesPerNode, window, probeMinSampleBytes)
		dlCh <- dlResult{bps: bps, got: got, err: err}
	}()
	select {
	case <-nodeCtx.Done():
		out.Err = nodeCtx.Err()
		return out
	case r := <-dlCh:
		if r.err != nil {
			// The handshake already proved this relay links and forwards bytes;
			// a short/slow download sample only means the RATE is unknown. The
			// old code set Err here, the list painted 超时, and a volunteer home
			// line that answers in 12s but trickles for the first four seconds
			// was thrown away — measured as most of a 96-node sweep.
			out.Bytes = r.got
			out.Bps = 0
			out.Stage = "handshake-only"
			out.HandshakeOnly = true
			out.Err = nil
			cfg.Log(fmt.Sprintf("[probe] %s 握手成功（%dms），下载采样不足（%d 字节），按可用记录",
				node.ID, hsMS, r.got))
			return out
		}
		// A partial transfer still yields a real rate; Bytes records what was
		// actually received so the number is never a fabricated full download.
		out.Bytes = r.got
		out.Bps = r.bps
		out.Stage = "ok"
		out.Err = nil
		cfg.Log(fmt.Sprintf("[probe] %s 完成：握手 %dms · %s（%d 字节）", node.ID, hsMS, formatProbeBps(r.bps), r.got))
		return out
	}
}

// probeAttemptBudget decides how long one handshake attempt may run when the
// node has `left` of its budget remaining.
//
// The rule is "always leave room for a second attempt, unless a second attempt
// could not possibly link either":
//   - plenty of time: one full attempt (cap).
//   - half of what is left still reaches the floor: halve it, so a lost SYN
//     during the window costs a retry rather than the verdict.
//   - too little for two, but enough for one: one attempt at the floor.
//   - less than the floor: whatever is left — spending it is the honest answer,
//     since no attempt can link in that time anyway.
func probeAttemptBudget(left, cap, floor time.Duration) time.Duration {
	if left >= 2*cap {
		return cap
	}
	if left >= 2*floor {
		if half := left / 2; half < cap {
			return half
		}
		return cap
	}
	if left > floor {
		return floor
	}
	return left
}

// probeHandshake 判定该节点的 openvpn 出站是否已真正承载请求。
//
// 走核心自己的 /proxies/{name}/delay 而不是经 mixed 端口发 HTTP：inbound 对
// 任何拨号 5 秒就放弃，而冷 OpenVPN 中继要 7-20 秒才能建链，于是每次请求都
// 在握手做到一半时被掐断、重试又从零开始——健康的节点也会被记成「握手未完成」。
// 这正是「测速把节点测没了」的机制：不是节点死，是探针不等它活。
// delay 接口直接跑该出站自己的握手，超时由调用方给，一次调用就能等到结果。
func probeHandshake(ctx context.Context, mixedPort, apiPort int, readyAt time.Time) (int64, error) {
	_ = mixedPort // 保留形参：调用方与测试仍按原签名传，实际不再经 inbound
	deadline := time.Now().Add(probeHandshakeAttempt)
	for {
		if err := ctx.Err(); err != nil {
			return 0, err
		}
		remain := time.Until(deadline)
		// Never outlive the node budget.
		if d, ok := ctx.Deadline(); ok {
			if left := time.Until(d); left < remain {
				remain = left
			}
		}
		if remain <= 0 {
			return 0, fmt.Errorf("握手超时（%s 内未建链）", probeHandshakeAttempt)
		}
		// The whole remaining budget goes to ONE delay call. Splitting it was
		// the old HTTP design's compromise (a cancelled request restarted the
		// handshake); a delay call does not restart anything, and halving 32s to
		// 16s is exactly what made 20-28s relays look dead.
		if ms, err := proxyDelayMS(ctx, apiPort, mihomoOpenVPNName, remain); err == nil && ms > 0 {
			return time.Since(readyAt).Milliseconds(), nil
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// rewriteProbePorts 把 Render 生成的 mihomo 配置里的监听端口改成本节点专属的
// 隔离端口。Render 只拿到 nodeID、并不知道该用哪一组端口，所以必须由这里覆盖：
//   - 强制写入 mixed-port / external-controller（原配置缺失也补上）。否则 mihomo
//     会退回默认 7890/9090，正好撞上线上内核，且 WaitReady 也找不到 controller。
//   - 把 port / socks-port / redir-port / tproxy-port 置 0，避免它们额外监听
//     7890 等端口或与本节点端口冲突。
//
// 代理链（proxies / proxy-groups / rules）保持不动，由 Render 负责保证
// generate_204 与 speed.cloudflare.com 的流量经该 OpenVPN 出站转发（如
// MATCH,<openvpn>），否则测到的不是该节点。
func rewriteProbePorts(yamlBytes []byte, mixedPort, apiPort int) []byte {
	lines := strings.Split(string(yamlBytes), "\n")
	seenMixed, seenAPI, seenBind := false, false, false
	for i, ln := range lines {
		switch topLevelYAMLKey(ln) {
		case "mixed-port":
			lines[i] = fmt.Sprintf("mixed-port: %d", mixedPort)
			seenMixed = true
		case "external-controller":
			lines[i] = fmt.Sprintf("external-controller: 127.0.0.1:%d", apiPort)
			seenAPI = true
		case "port", "socks-port", "redir-port", "tproxy-port":
			lines[i] = topLevelYAMLKey(ln) + ": 0"
		case "bind-address":
			lines[i] = "bind-address: 127.0.0.1"
			seenBind = true
		}
	}
	header := make([]string, 0, 3)
	if !seenMixed {
		header = append(header, fmt.Sprintf("mixed-port: %d", mixedPort))
	}
	if !seenAPI {
		header = append(header, fmt.Sprintf("external-controller: 127.0.0.1:%d", apiPort))
	}
	if !seenBind {
		header = append(header, "bind-address: 127.0.0.1")
	}
	if len(header) > 0 {
		lines = append(header, lines...)
	}
	return []byte(strings.Join(lines, "\n"))
}

// topLevelYAMLKey 返回顶格（无缩进、非注释）YAML 行的键名；用于只改顶层监听
// 配置，绝不误伤 proxies 列表里缩进的同名字段。
func topLevelYAMLKey(ln string) string {
	if ln == "" || ln[0] == ' ' || ln[0] == '\t' {
		return ""
	}
	t := strings.TrimSpace(ln)
	if t == "" || strings.HasPrefix(t, "#") {
		return ""
	}
	idx := strings.IndexByte(t, ':')
	if idx < 0 {
		return ""
	}
	return strings.TrimSpace(t[:idx])
}

// reserveProbeBytes 原子地从剩余预算里预留 want 字节；不足则返回 false。
// 并发 worker 共享同一预算，CAS 保证累计下载不越过 TotalBytes。
func reserveProbeBytes(remaining *atomic.Int64, want int64) bool {
	for {
		cur := remaining.Load()
		if cur < want {
			return false
		}
		if remaining.CompareAndSwap(cur, cur-want) {
			return true
		}
	}
}

// BudgetSkipped reports that the node completed its handshake but was not
// speed-tested because the shared download budget ran out.
//
// This is NOT a failure and must never be painted as one: a relay that
// handshakes in 1.2s is demonstrably usable, and calling it 超时 because a
// global counter hit zero is exactly the false verdict that made a 99-node list
// report 20-30 usable.
func (o ProbeOutcome) BudgetSkipped() bool {
	return errors.Is(o.Err, errProbeBudget) && o.HandshakeMS > 0
}

// Summary 给 UI 一行展示用：成功显示握手耗时 + 真实下载速率，失败显示阶段与原因。
func (o ProbeOutcome) Summary() string {
	if o.HandshakeOnly {
		return fmt.Sprintf("握手 %.1fs · 可用（下载采样 %d 字节，速率未测出）",
			float64(o.HandshakeMS)/1000, o.Bytes)
	}
	if errors.Is(o.Err, errProbeBudget) {
		// Handshake succeeded: the relay works, only the speed sample was
		// skipped. Say so instead of reporting a failure.
		if o.HandshakeMS > 0 {
			return fmt.Sprintf("握手 %.1fs · 未测速（总流量预算已用尽）", float64(o.HandshakeMS)/1000)
		}
		return "未测速：总流量预算已用尽"
	}
	if o.Err != nil {
		switch o.Stage {
		case "start":
			return "启动失败：" + o.Err.Error()
		case "handshake":
			return "握手失败：" + o.Err.Error()
		case "download":
			return "测速失败：" + o.Err.Error()
		default:
			return "失败：" + o.Err.Error()
		}
	}
	if o.Stage == "ok" {
		return fmt.Sprintf("握手 %.1fs · %s", float64(o.HandshakeMS)/1000, formatProbeBps(o.Bps))
	}
	if o.HandshakeMS > 0 {
		return fmt.Sprintf("握手 %.1fs · 未测速", float64(o.HandshakeMS)/1000)
	}
	return "无结果"
}

func formatProbeBps(bps int64) string {
	switch {
	case bps >= 1<<20:
		return fmt.Sprintf("%.1f MB/s", float64(bps)/(1<<20))
	case bps >= 1<<10:
		return fmt.Sprintf("%.0f KB/s", float64(bps)/(1<<10))
	case bps > 0:
		return fmt.Sprintf("%d B/s", bps)
	default:
		return "0 B/s"
	}
}

// probeDownload measures the relay's real downlink over a TIME window instead of
// a fixed byte count. A 48 KiB sample finishes in ~40 ms on a 1 MB/s relay, so
// the number was the TCP slow-start burst, not the sustained rate — the list
// promised 1.2 MB/s while the session measured 0.5 MB/s on the same class of
// relay. Reading for a fixed window (capped by bytes) reports what the relay
// actually sustains, and still fits the per-node budget.
//
// A partial transfer is accepted once it clears minBytes: a VPN Gate home router
// routinely drops the connection after a few hundred KB, and that measurement is
// still real.
func probeDownload(mixedPort int, maxBytes int, maxDuration time.Duration, minBytes int64) (bps, got int64, err error) {
	// Every source in the shared fallback chain is tried, not just Cloudflare.
	//
	// speed.cloudflare.com throttles some exits to a trickle while answering
	// normally otherwise — measured: the request connects, `trace` works, and
	// the body returns 1 byte. A relay behind such an exit carries traffic
	// perfectly well but measured as "下载测速失败" here, which the list paints
	// as 超时. probeThroughput already walks this chain; this path did not.
	client := &http.Client{
		// One stall must not eat the whole node budget.
		Timeout: maxDuration + 3*time.Second,
		Transport: &http.Transport{
			Proxy:             http.ProxyURL(mustParseURL("http://127.0.0.1:" + strconv.Itoa(mixedPort))),
			DisableKeepAlives: true,
		},
	}
	var lastErr error
	for src := 0; src <= len(throughputFallbackURLs); src++ {
		bps, got, err = probeDownloadFrom(client, src, maxBytes, maxDuration, minBytes)
		if err == nil {
			return bps, got, nil
		}
		lastErr = err
	}
	return bps, got, lastErr
}

// probeDownloadFrom measures one source. src==0 is Cloudflare's speed endpoint;
// the rest come from throughputFallbackURLs, which are static CDN objects that
// honour Range and are not rate-limited per egress.
//
// The rate comes from the shared steady-state caliber — warmup dropped, short
// segments, median — not from bytes/elapsed. The old whole-transfer average
// ranked a relay by how much of its sample fell inside TCP slow start, which
// made a 512 KiB cap measure the cap rather than the link.
func probeDownloadFrom(client *http.Client, src, maxBytes int, maxDuration time.Duration, minBytes int64) (bps, got int64, err error) {
	req, err := newThroughputProbeRequest(src, maxBytes)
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
	// One segment is enough to accept: the byte cap is small, and the final
	// partial segment is the second half of the transfer, not the opening
	// burst. Requiring two would reject every relay that fits its cap quickly.
	win := maxDuration - probeSampleWarmup
	if win < probeSampleSeg {
		win = probeSampleSeg
	}
	s := sampleSteady(resp.Body, probeSampleWarmup, probeSampleSeg, win, int64(maxBytes), 1)
	got = s.Bytes
	bps = s.bps(time.Since(start))
	if got >= minBytes {
		// Enough bytes over enough time to trust the rate; a truncated tail is
		// the relay's own problem, not a reason to discard the measurement.
		return bps, got, nil
	}
	return bps, got, fmt.Errorf("仅收到 %d 字节（低于 %d 的采样下限）", got, minBytes)
}

const (
	openVPNProbeGroupName   = "OPENVPN-PROBE"
	openVPNBatchTimeoutMS   = 15000
	openVPNBatchHandshakeTO = 25
	openVPNBatchMaxSize     = 90
	openVPNBatchWarmupMS    = 9000
)

// buildOpenVPNBatchYAML renders a single mihomo config containing frontProxiesYAML
// plus every TCP relay in nodes using YAML anchors so shared CA/cert/key PEMs
// are written once and one mihomo core probes the entire batch via group delay.
func buildOpenVPNBatchYAML(frontProxiesYAML, frontName string, nodes []ProbeNode, mixedPort, apiPort int) ([]byte, map[string]int, error) {
	if strings.TrimSpace(frontProxiesYAML) == "" || strings.TrimSpace(frontName) == "" {
		return nil, nil, errors.New("缺少 OpenVPN 测速前置节点配置")
	}

	type anchorKey struct {
		ca, cert, key, tlsAuth, tlsCrypt, tlsCryptV2 string
	}
	var anchors []anchorKey
	anchorIdx := map[anchorKey]int{}
	nameToIdx := make(map[string]int, len(nodes))
	proxyNames := make([]string, 0, len(nodes))

	var pb strings.Builder
	for i, n := range nodes {
		if !openvpnTransportSupported(n.Proto) || strings.TrimSpace(n.Profile) == "" {
			continue
		}
		p, perr := parseOVPNProfile(n.Profile)
		if perr != nil {
			continue
		}
		p = normalizeOVPNProfile(p)
		if !openvpnTransportSupported(p.Proto) {
			continue
		}
		ak := anchorKey{p.CA, p.Cert, p.Key, p.TLSAuth, p.TLSCrypt, p.TLSCryptV2}
		idx, seenAnchor := anchorIdx[ak]
		if !seenAnchor {
			idx = len(anchors)
			anchorIdx[ak] = idx
			anchors = append(anchors, ak)
		}
		pname := fmt.Sprintf("OVPN-P-%03d", i)
		if reg := strings.TrimSpace(n.Region); reg != "" {
			pname += "-" + reg
		}
		nameToIdx[pname] = i
		proxyNames = append(proxyNames, pname)

		fmt.Fprintf(&pb, "  - name: %q\n    type: openvpn\n    server: %s\n    port: %d\n    proto: %s\n    dev: %s\n",
			pname, p.Remote, p.Port, p.Proto, p.Dev)
		if p.Cipher != "" {
			fmt.Fprintf(&pb, "    cipher: %s\n", p.Cipher)
		}
		if len(p.DataCiphers) > 0 {
			qdc, _ := json.Marshal(p.DataCiphers)
			fmt.Fprintf(&pb, "    data-ciphers: %s\n", string(qdc))
		}
		if p.Auth != "" {
			fmt.Fprintf(&pb, "    auth: %s\n", p.Auth)
		}
		if p.KeyDirection != "" {
			fmt.Fprintf(&pb, "    key-direction: %s\n", p.KeyDirection)
		}
		if p.CompLZO != "" {
			fmt.Fprintf(&pb, "    comp-lzo: %s\n", p.CompLZO)
		}
		emitAnchorField := func(field, val, tag string) {
			if val == "" {
				return
			}
			if !seenAnchor {
				qb, _ := json.Marshal(val)
				fmt.Fprintf(&pb, "    %s: &%s_%d %s\n", field, tag, idx, string(qb))
			} else {
				fmt.Fprintf(&pb, "    %s: *%s_%d\n", field, tag, idx)
			}
		}
		emitAnchorField("ca", p.CA, "ovpn_ca")
		emitAnchorField("cert", p.Cert, "ovpn_cert")
		emitAnchorField("key", p.Key, "ovpn_key")
		emitAnchorField("tls-auth", p.TLSAuth, "ovpn_ta")
		emitAnchorField("tls-crypt", p.TLSCrypt, "ovpn_tc")
		emitAnchorField("tls-crypt-v2", p.TLSCryptV2, "ovpn_tcv2")
		fmt.Fprintf(&pb, "    udp: true\n    handshake-timeout: %d\n    dialer-proxy: %q\n", openVPNBatchHandshakeTO, frontName)
	}
	if len(proxyNames) == 0 {
		return nil, nil, errors.New("没有支持 TCP 传输的可测 OpenVPN 节点")
	}

	var b strings.Builder
	fmt.Fprintf(&b, "mixed-port: %d\nallow-lan: false\nbind-address: 127.0.0.1\n", mixedPort)
	fmt.Fprintf(&b, "external-controller: 127.0.0.1:%d\nmode: rule\nlog-level: warning\nipv6: false\n", apiPort)
	b.WriteString("tcp-concurrent: true\nunified-delay: true\n")
	fmt.Fprintf(&b, "dns:\n  enable: true\n  ipv6: false\n  enhanced-mode: fake-ip\n  nameserver:\n    - https://1.1.1.1/dns-query#%s\n    - 1.1.1.1\n", frontName)
	b.WriteString("proxies:\n")
	b.WriteString(frontProxiesYAML)
	if !strings.HasSuffix(frontProxiesYAML, "\n") {
		b.WriteByte('\n')
	}
	b.WriteString(pb.String())
	fmt.Fprintf(&b, "proxy-groups:\n  - name: %s\n    type: select\n    proxies:\n", openVPNProbeGroupName)
	for _, pn := range proxyNames {
		fmt.Fprintf(&b, "      - %q\n", pn)
	}
	fmt.Fprintf(&b, "rules:\n  - MATCH,%s\n", openVPNProbeGroupName)
	return []byte(b.String()), nameToIdx, nil
}

func runBatchOpenVPNProbe(ctx context.Context, cfg ProbeConfig, nodes []ProbeNode, outcomes []ProbeOutcome) []ProbeOutcome {
	// Mark unsupported UDP relays up front before handing TCP nodes to mihomo.
	var tcpIdx []int
	for i, n := range nodes {
		if !openvpnTransportSupported(n.Proto) {
			outcomes[i] = ProbeOutcome{NodeID: n.ID, Stage: "handshake", Err: errors.New("不支持 UDP 传输")}
		} else {
			tcpIdx = append(tcpIdx, i)
		}
	}
	if len(tcpIdx) == 0 {
		for i := range outcomes {
			if outcomes[i].Stage == "" {
				outcomes[i] = ProbeOutcome{NodeID: nodes[i].ID, Stage: "start", Err: errors.New("没有可测 OpenVPN 节点")}
			}
		}
		return outcomes
	}

	okTotal := 0
	doneCount := len(nodes) - len(tcpIdx)
	for start := 0; start < len(tcpIdx); start += openVPNBatchMaxSize {
		if ctx.Err() != nil {
			break
		}
		end := start + openVPNBatchMaxSize
		if end > len(tcpIdx) {
			end = len(tcpIdx)
		}
		waveGlobal := tcpIdx[start:end]
		waveNodes := make([]ProbeNode, len(waveGlobal))
		for k, gi := range waveGlobal {
			waveNodes[k] = nodes[gi]
		}
		waveOut := make([]ProbeOutcome, len(waveNodes))
		okWave := runBatchOpenVPNWave(ctx, cfg, waveNodes, waveOut, len(nodes), doneCount)
		okTotal += okWave
		for k, gi := range waveGlobal {
			outcomes[gi] = waveOut[k]
		}
		doneCount += len(waveGlobal)
	}
	for i := range outcomes {
		if outcomes[i].Stage == "" {
			stage, err := "handshake", errors.New("节点配置无法解析")
			if ctx.Err() != nil {
				stage, err = "start", ctx.Err()
			}
			outcomes[i] = ProbeOutcome{NodeID: nodes[i].ID, Stage: stage, Err: err}
		}
	}
	if cfg.Progress != nil {
		cfg.Progress(len(nodes), len(nodes), "")
	}
	cfg.Log(fmt.Sprintf("[probe] 单核批量延迟测试完成：%d/%d 个节点有响应", okTotal, len(tcpIdx)))
	return outcomes
}

func runBatchOpenVPNWave(ctx context.Context, cfg ProbeConfig, nodes []ProbeNode, outcomes []ProbeOutcome, totalNodes, doneBefore int) int {
	failRest := func(err error) int {
		cfg.Log("[probe] " + err.Error())
		for i := range outcomes {
			if outcomes[i].Stage == "" {
				outcomes[i] = ProbeOutcome{NodeID: nodes[i].ID, Stage: "start", Err: err}
			}
		}
		return 0
	}

	mixedPort, err := freeTCPPort()
	if err != nil {
		mixedPort = cfg.MixedPort
	}
	apiPort, err := freeTCPPort()
	if err != nil {
		apiPort = cfg.APIPort
	}
	if apiPort == mixedPort {
		apiPort++
	}

	rawCfg, frontName, nameToIdx, err := cfg.BuildBatchYAML(nodes, mixedPort, apiPort)
	if err != nil {
		return failRest(err)
	}
	if len(nameToIdx) == 0 {
		return failRest(errors.New("没有可测 OpenVPN 节点"))
	}

	slotDir, err := os.MkdirTemp(cfg.WorkDir, "batch-")
	if err != nil {
		return failRest(fmt.Errorf("创建测速临时目录失败: %w", err))
	}
	defer os.RemoveAll(slotDir)

	c, err := core.New(core.Config{
		BinaryPath: cfg.CoreBin,
		WorkDir:    slotDir,
		MixedPort:  mixedPort,
		APIPort:    apiPort,
	})
	if err != nil {
		return failRest(err)
	}
	if err := c.WriteConfig(rawCfg); err != nil {
		return failRest(fmt.Errorf("写入测速配置失败: %w", err))
	}
	if err := c.Start(); err != nil {
		return failRest(fmt.Errorf("测速内核启动失败: %w", err))
	}
	stopDone := make(chan struct{})
	defer func() {
		close(stopDone)
		_ = c.Stop()
	}()
	go func() {
		select {
		case <-ctx.Done():
			_ = c.Stop()
		case <-stopDone:
		}
	}()

	readyCtx, cancelReady := context.WithTimeout(ctx, 10*time.Second)
	err = c.WaitReady(readyCtx)
	cancelReady()
	if err != nil {
		return failRest(fmt.Errorf("测速内核未就绪: %w", err))
	}

	if cfg.Progress != nil {
		cfg.Progress(doneBefore, totalNodes, "预热前置节点")
	}
	if frontName != "" {
		if d, werr := core.ProxyDelayTimeout(apiPort, frontName, probeHandshakeURL, openVPNBatchWarmupMS); werr == nil && d > 0 {
			cfg.Log(fmt.Sprintf("[probe] 前置节点 %s 已就绪（%d ms），并发测试 %d 个 OpenVPN 节点…", frontName, d, len(nameToIdx)))
		} else {
			cfg.Log(fmt.Sprintf("[probe] 前置节点 %s 预热告警: %v（继续并发测速 %d 个节点）", frontName, werr, len(nameToIdx)))
		}
	}
	if cfg.Progress != nil {
		cfg.Progress(doneBefore, totalNodes, "并发测速中")
	}

	delays, derr := core.ProxyGroupDelay(apiPort, openVPNProbeGroupName, probeHandshakeURL, openVPNBatchTimeoutMS)
	if ctx.Err() != nil {
		return failRest(ctx.Err())
	}
	if derr != nil && len(delays) == 0 {
		return failRest(fmt.Errorf("批量延迟测试失败: %w", derr))
	}

	ok := 0
	for pname, idx := range nameToIdx {
		if idx < 0 || idx >= len(outcomes) {
			continue
		}
		if ms, exists := delays[pname]; exists && ms > 0 {
			outcomes[idx] = ProbeOutcome{
				NodeID:      nodes[idx].ID,
				Stage:       "done",
				HandshakeMS: ms,
			}
			ok++
		} else {
			outcomes[idx] = ProbeOutcome{
				NodeID: nodes[idx].ID,
				Stage:  "handshake",
				Err:    context.DeadlineExceeded,
			}
		}
	}
	if cfg.Progress != nil {
		cfg.Progress(doneBefore+len(nodes), totalNodes, "")
	}
	return ok
}
