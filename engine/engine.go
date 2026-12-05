// Package engine is the Go half of the Android app: everything the Kotlin UI
// calls goes through Engine, and gomobile turns this package into an .aar.
//
// Layering (see docs/porting-analysis.md):
//
//	Kotlin / Compose  ──▶  Engine (this package)  ──▶  Backend (tunnel work)
//	                                                        │
//	                          warpscout engine (wg/awg/masque + gVisor) ─┘
//
// The Backend seam exists on purpose. It lets the whole app - VpnService,
// notification, state machine, log plumbing - be built and tested against a
// fake before the warpscout code is moved into this module, which is a
// mechanical but non-trivial step (warpscout is `package main` with package
// level globals; see the migration table in docs/porting-analysis.md).
//
// Deliberate divergences from the Windows client:
//   - No external processes. mihomo.exe and psiphon.exe have no place in an
//     APK; the tunnels are the engine's own.
//   - No state file, no pid lease, no health-guard subprocess. One process, one
//     mutex, one Service lifetime.
//   - No system-proxy code. Android routes through VpnService, so
//     ProxySnapshot/ProxyWarn/NoProxy simply do not exist here.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xhwarp/android-engine/subout"
	"github.com/xhwarp/android-engine/warp"
)

// Version is reported to the UI and written into the bug-report header.
//
// P1: the warpscout engine (WG/AWG + gVisor netstack) is compiled in, so the app
// can build a real tunnel and read the real exit IP. Before this it was a
// placeholder that only reported ErrNotWired.
//
// Keep the doc comments of *bound* symbols ASCII: gomobile copies them into the
// generated Java, and javac on a Chinese Windows defaults to GBK, which turns
// any non-ASCII byte into "unmappable character" and fails the whole bind.
const Version = "0.2.0-android-p1"

// ErrNotWired is returned by the default backend: the UI and the state machine
// are in place, the warpscout engine has not been moved in yet.
var ErrNotWired = errors.New("引擎尚未接入：见 docs/porting-analysis.md 的 P1 步骤")

// LogSink receives one line per engine event. Kotlin implements it and the
// method is called from the engine goroutine, so the implementation must not
// touch the UI directly (post to a handler/coroutine instead).
type LogSink interface {
	OnLog(line string)
}

// Protector excludes one socket from the system VPN. Kotlin implements it with
// VpnService.protect(fd).
//
// This is not optional plumbing. Once VpnService is up, every packet the phone
// sends is routed into our own tun - including the encrypted UDP the tunnel uses
// to reach Cloudflare. Without this the tunnel swallows its own transport: the
// VPN key appears, the app says connected, and no page loads.
//
// Keep the doc comment ASCII: gomobile copies it into the generated Java, and
// javac on a Chinese Windows reads sources as GBK (see build-engine.ps1).
type Protector interface {
	// Protect returns true when the socket was successfully excluded.
	Protect(fd int) bool
}

// TunProvider builds the Android system VPN from parameters the OpenVPN server
// pushed (address/prefix/routes/dns/mtu) and returns the detached tun fd, or a
// value <= 0 on failure.
//
// This exists because an OpenVPN server routes replies to the ifconfig address
// it assigned; establishing the tun with the WARP address (172.16.0.2) makes the
// server drop every returning packet. The address is only known after the
// handshake, while VpnService.Builder must run before the fd exists - hence a
// callback from Go into Java in the middle of connect.
//
// Keep this comment ASCII: gomobile copies it into Java sources that javac may
// read as GBK.
type TunProvider interface {
	EstablishTun(address string, prefixLen int, routesCSV string, dnsCSV string, mtu int) int
}

// Request is one connect attempt. gomobile binds this as a plain class; every
// field is a basic type on purpose.
type Request struct {
	Proto    string // wg | awg | masque | masque-h2
	Endpoint string // ip:port, empty means "pick from the cached scan"
	Psiphon  bool   // stack a Psiphon exit on top of the base protocol
	IPv6     bool
	MTU      int
}

// Result is what a successful backend hands back.
type Result struct {
	ExitIP           string
	Country          string
	Endpoint         string
	PsiphonSocksPort int
	// Egress is the final exit kind: "" for the base protocol itself,
	// "psiphon" or "openvpn" when a second hop terminates the session.
	Egress string
}

// tunnelBackend establishes and tears down the tunnel. Implemented by the
// warpscout port; faked in tests.
//
// Deliberately unexported. gomobile generates a Java proxy for every exported
// interface so Kotlin could implement it, and this one cannot be expressed in
// Java - it takes a func(string) and returns a struct. Leaving it exported made
// gobind emit an incomplete proxy and fail the whole bind with
// "missing method Connect". Kotlin must never provide a tunnel anyway.
type tunnelBackend interface {
	// Connect blocks until the tunnel carries traffic, ctx is cancelled, or it
	// fails. The context is what makes a connect abortable: closing the tunnel
	// is not enough, because a dial that is already in flight has to be told to
	// give up.
	Connect(ctx context.Context, req Request, report func(string)) (Result, error)
	// Close releases the tunnel, the netstack and any listening port.
	Close() error
}

// Engine is the gomobile-visible object. Create exactly one and keep it for the
// process lifetime (the VpnService owns it).
type Engine struct {
	workDir string
	sess    *session

	mu          sync.Mutex
	backend     tunnelBackend
	cancel      context.CancelFunc
	tunFD       int
	statsStop   chan struct{}
	tunProvider TunProvider
	// 地区测速的逐条回调（可空）。见 RegionProbeSink。
	regionSink RegionProbeSink
	// 订阅出口出口信息查询的代数：断开/重连后，旧查询结果不能写回新会话。
	subExitGen atomic.Int64
	// 当前「刷新节点 / 真握手测速」长任务的 cancel，供 UI 的「停止」按钮调用。
	longTaskCancel context.CancelFunc
	// 正在跑的「订阅出口启动」的 cancel。StopSubExit / 新一轮启动先取消它：
	// gomobile 的阻塞调用靠 cancel 协程停不下来，两轮各起一个 mihomo 会抢同一个
	// tun（真机日志：fd 217 与 fd 211 两个 Tun adapter 并存，DoH 全超时）。
	subExitCancel   context.CancelFunc
	subExitStartGen atomic.Int64
}

// longTaskMu 串行化「刷新节点 / 真握手测速」这类长任务。
//
// 这些任务都会临时把 warp 包的全局 tunFD 清 0 再恢复（netstack 模式）。并发跑时
// 恢复的是过期值，正在建的系统 VPN 会被覆盖；真机日志（2026-11-14）里同一个
// 38 节点测速被连续触发 3 次、awg 上游「握手成功但数据面不通」刷屏，就是这么来的。
// UI 层已有防抖，这里再兜一层：引擎只放行一个，其余立刻回「忙」，不排队等几分钟。
//
// 用 channel 当令牌而不是 sync.Mutex：需要「拿不到时按时间判卡死并强制接管」，
// 用 Mutex 做这件事必须先 Lock 再改标志，而 Lock 本身就会阻塞 —— 那就是死锁。
var longTaskToken = make(chan struct{}, 1)

// longTaskState 保护「谁持有、从什么时候开始持有」这两个字段。
var longTaskState struct {
	mu     sync.Mutex
	heldAt time.Time
	gen    uint64
}

// longTaskStuckAfter 是「判为卡死」的阈值。
//
// 比最长的合法长任务预算（3 分钟）短，否则用户早就手动重启了；又远大于单次
// 节点测速（12s），不会误伤正常任务。
//
// 用变量而不是常量：单元测试要把阈值调到毫秒级才能验证「卡住会被接管」这条
// 逻辑（生产值 90s 没法在测试里等）。
var longTaskStuckAfter = 90 * time.Second

// tryLongTask 尝试开始一个长任务；返回的 release 必须在任务结束时调用。
func tryLongTask() (func(), bool) {
	return (&Engine{}).tryLongTaskCtx(context.Background())
}

// tryLongTaskCtx 尝试开始一个长任务。ctx 取消后「忙」不再持续。
//
// 为什么需要「按时间判卡死」：原先解锁完全依赖那个 goroutine 走到 defer，
// 而长任务内部有不响应 ctx 的阻塞调用（DNS、net.LookupIP、底层 socket）。
// 只要有一次卡在里面，之后的刷新/测速就永远回「已有任务在进行」—— 用户看到
// 的就是「点了没反应」，只能重启 App（2026-11-29 现场）。
//
// 两条兜底：
//  1. ctx 取消 → 立刻归还令牌（用户点了停止，界面必须马上能再操作）；
//  2. 持有时长超阈值 → 强制接管（goroutine 卡死不响应取消时）。
func (e *Engine) tryLongTaskCtx(ctx context.Context) (func(), bool) {
	select {
	case longTaskToken <- struct{}{}:
		// 拿到令牌。
		longTaskState.mu.Lock()
		longTaskState.gen++
		gen := longTaskState.gen
		longTaskState.heldAt = time.Now()
		longTaskState.mu.Unlock()
		// ctx 取消就归还：不等 goroutine 走到 defer。
		if ctx.Done() != nil {
			go func() {
				<-ctx.Done()
				releaseLongTaskGen(gen)
			}()
		}
		return func() { releaseLongTaskGen(gen) }, false
	default:
	}
	// 拿不到：要么真有人在跑，要么上一个卡死了。按持有时长判断。
	longTaskState.mu.Lock()
	stuck := !longTaskState.heldAt.IsZero() && time.Since(longTaskState.heldAt) > longTaskStuckAfter
	if !stuck {
		longTaskState.mu.Unlock()
		return nil, true
	}
	// 强制接管：把令牌从卡住的那一代手里抢过来（它回来时 release 会因代数
	// 不匹配而 no-op），然后当作自己持有的一代继续。
	longTaskState.gen++
	gen := longTaskState.gen
	longTaskState.heldAt = time.Now()
	longTaskState.mu.Unlock()
	if e != nil && e.sess != nil {
		e.sess.logf("[engine] 上一个长任务已卡住超过 %s，强制接管（否则界面点不动）", longTaskStuckAfter)
	}
	if ctx.Done() != nil {
		go func() {
			<-ctx.Done()
			releaseLongTaskGen(gen)
		}()
	}
	return func() { releaseLongTaskGen(gen) }, false
}

// releaseLongTaskGen 只在「令牌还属于自己这一代」时归还，避免卡住的任务
// 回来时把后来者的锁误释放。
func releaseLongTaskGen(gen uint64) {
	longTaskState.mu.Lock()
	if longTaskState.gen != gen {
		longTaskState.mu.Unlock()
		return // 已经被接管，令牌不归自己了
	}
	longTaskState.heldAt = time.Time{}
	longTaskState.mu.Unlock()
	select {
	case <-longTaskToken:
	default:
	}
}

// forceReleaseLongTask 清空持锁状态（仅测试与极端收尾使用）。
func (e *Engine) forceReleaseLongTask() {
	longTaskState.mu.Lock()
	longTaskState.gen++
	longTaskState.heldAt = time.Time{}
	longTaskState.mu.Unlock()
	select {
	case <-longTaskToken:
	default:
	}
}

// registerLongTask keeps the cancel handle of the running long task so the UI
// can stop it. The returned function unregisters it when the task finishes.
func (e *Engine) registerLongTask(cancel context.CancelFunc) func() {
	e.mu.Lock()
	e.longTaskCancel = cancel
	e.mu.Unlock()
	return func() {
		e.mu.Lock()
		e.longTaskCancel = nil
		e.mu.Unlock()
	}
}

// CancelLongTask cancels the running node probe or refresh. It is a no-op when
// nothing is running. Keep the doc comment ASCII (gomobile copies it to Java).
//
// 取消之后「忙」会立刻消失：令牌由 tryLongTaskCtx 里挂的 ctx.Done() 监听归还
// （微秒级）。这是必须的 —— 被取消的 goroutine 可能卡在不响应 ctx 的阻塞调用里
// （DNS / 底层 socket），要等它走到 defer 才释放，那几百毫秒里用户再点「测速」
// 得到的还是「已有任务在进行」，观感就是「点了没反应」（2026-11-29 现场）。
func (e *Engine) CancelLongTask() {
	e.mu.Lock()
	c := e.longTaskCancel
	e.mu.Unlock()
	if c != nil {
		c()
	}
}

// LongTaskRunning reports whether a node refresh / handshake probe is still running.
//
// 界面靠它避免「引擎忙、UI 却以为空闲」：用户反复点「测速」时，引擎每次都回
// 「已有任务在进行」，而旧界面照样把进度清零并写一行「本轮 0/N 个已测」——
// 真机日志里这行刷了十几次，看起来像测速一直失败。
//
// Keep the doc comment ASCII (gomobile copies it into generated Java).
func (e *Engine) LongTaskRunning() bool {
	e.mu.Lock()
	c := e.longTaskCancel
	e.mu.Unlock()
	return c != nil
}

// statsInterval is how often the data plane is sampled for the home screen's
// throughput and latency. The desktop UI used 2s as well.
const statsInterval = 2 * time.Second

// NewEngine wires an engine to a writable directory (the app's filesDir). The
// directory replaces the Windows client's WARP_CLIENT_HOME: account, cache and
// logs live there.
func NewEngine(workDir string) *Engine {
	e := &Engine{workDir: workDir, sess: newSession()}
	// 订阅出口的测速缓存落在工作目录（App 私有），卸载即清，不碰外部存储。
	subout.RankDir = workDir
	// 真正的数据面：WARP 账号 + WG/AWG 隧道 + gVisor netstack。
	// 装不上（workDir 不可写等）也只影响连不上，不影响 UI。
	e.setBackend(newWarpBackend(workDir))
	return e
}

// warpBackendOf 取出真实后端，用于账号导入与本地 SOCKS 端口查询。
// 测试里装的是假后端，这时返回 nil。
func (e *Engine) warpBackendOf() *warpBackend {
	e.mu.Lock()
	defer e.mu.Unlock()
	wb, _ := e.backend.(*warpBackend)
	return wb
}

// subEgressKindNow 返回当前订阅模式叠加的出口（""/"psiphon"/"openvpn"）。
//
// 给采样器判断「这是不是出口模式」用：出口模式没有隧道内探针可用，
// 健康判定走「长时间零流量」那条兜底；纯节点订阅模式不走它。
func (e *Engine) subEgressKindNow() string {
	if wb := e.warpBackendOf(); wb != nil {
		return wb.SubEgressKind()
	}
	return ""
}

// probeEgressHealth 对「叠加出口」做一次真实数据面探测，返回出口 IP（失败为 ""）。
//
// 这是**电脑版 checkDataPlane 的对应实现**，也是「电脑版为什么没遇到反复断线」
// 的关键答案：
//
//	电脑版（health.go）：
//	    checkDataPlane(mixedPort)  → 经本地 mixed-port 发一次真实 HTTPS 请求
//	    judgeHealth(fails, ok)     → **一次成功清零全部失败**，连续 3 次才动手
//
//	Android 0.2.89 之前（本函数不存在）：
//	    出口模式下 hostProbe=false（进程被排除出 VPN，宿主探针不可信）
//	    → 整段健康判定被跳过 → 只剩「泵自己报错」这一条
//	    → 泵静默卡死时一个信号都没有，用户看到「日志静止、网页打不开」
//
// 探测路径与用户真实流量同一条：
//
//	经 mixed-port → mihomo → 前置订阅节点 → OpenVPN/赛风出口 → 目标
//
// 注意不能用宿主栈直连（subout.FetchEgressInfo(0)）：出口模式下进程不在隧道里，
// 那是物理网卡直连，墙内必超时 —— 会把健康出口判死（这也是 0.2.74 的老坑）。
var probePsiphonSocksFn = warp.ProbeExitViaSocks

func (e *Engine) probeEgressHealth(timeout time.Duration) (string, bool) {
	wb := e.warpBackendOf()
	if wb == nil {
		return "", false
	}
	kind := wb.SubEgressKind()
	if kind == "" {
		return "", false
	}
	if kind == "psiphon" {
		socksAddr := wb.psiphonSocksAddr()
		if socksAddr == "" {
			return "", false
		}
		ip, _, ok := probePsiphonSocksFn(context.Background(), socksAddr, timeout)
		if !ok || ip == "" {
			return "", false
		}
		return ip, true
	}
	port := wb.subExitMixedPort()
	if port <= 0 {
		return "", false
	}
	info, err := subout.FetchEgressInfo(port, timeout)
	if err != nil || info.IP == "" {
		return "", false
	}
	return info.IP, true
}

// countersTrustworthy 报告「当前出口的字节计数器是否可信」。
//
// 只为一件事：决定能不能用「零流量」去判出口已死。
//
// 背景（2026-11-30 真机，订阅模式 + 赛风自动重连两次）：
// Psiphon 的实时字节以前只有两条路 —— 网卡统计（Android 上 VPN 接口的
// statistics 常不可读）与 TotalBytesTransferred（只在会话结束时发）。
// 两条都不通时 Counters() 恒返回 0，采样器就把一条正在跑 32 MB 的隧道
// 判成「30 秒零流量」并触发整条重连。
//
// 0.2.95 起 Psiphon 开了 EmitBytesTransferred，有了可靠读数；但在**还没收到
// 第一帧通知**的那几百毫秒里，读数仍然是 0。这种「暂时读不到」不能当「确实是 0」。
func (e *Engine) countersTrustworthy() bool {
	e.mu.Lock()
	backend := e.backend
	e.mu.Unlock()
	wb, ok := backend.(*warpBackend)
	if !ok {
		// 普通隧道：计数来自 tun 设备自身（fdTunDevice / netstack），一定可信。
		return true
	}
	return wb.CountersTrustworthy()
}

// egressIdleVerdictUsable 报告「当前出口的零流量读数能不能当『出口已死』的证据」。
//
// 与 countersTrustworthy 是**两个不同的问题**，必须分开判：
//
//	countersTrustworthy  → 这个数字准不准？（读不到时它恒为 0，是假的 0）
//	egressIdleVerdictUsable → 这个数字准，但它数为 0 是否等于出口死了？
//
// 2026-12-01 用户反馈「订阅模式，赛风出口出现一次自动断开重连」就是第二类：
// 读数完全准确，可它数的是 **packet tunnel 上的载荷字节**，而赛风的 SSH/OSSH
// 保活走隧道自己的控制通道，不产生载荷。用户空闲三十秒（看首页、锁屏、
// 微信不动），载荷自然是 0 —— 但隧道好得很。
//
// 所以这两个出口的「零流量」不作为判死依据，健康交给真实探测
// （probeEgressHealth 经出口发一次真请求，一次成功就清零全部失败）：
//
//   - psiphon：计数器口径是载荷，不含保活；
//   - openvpn 原生出站：载体由 mihomo 自己保活/重连，整条重连比它自愈慢一个
//     数量级（见 warpBackend.DataPlaneFailReason 的 nativeEgress 分支）。
//
// 老路径的 OpenVPN（自研包泵）仍然走零流量判死：那条路的失败模式正是「泵静默
// 卡在 ReadIPPacket 上，保活 ping 也进了黑洞」，除了重连没有别的出路。
func (e *Engine) egressIdleVerdictUsable() bool {
	switch e.subEgressKindNow() {
	case "psiphon":
		return false
	case "openvpn":
		// 原生出站才豁免；老路径（包泵）没有 subExitNodeID，必须照旧判死。
		if wb := e.warpBackendOf(); wb != nil && wb.NativeEgressActive() {
			return false
		}
		return true
	}
	return true
}

// SetAccountJSON 让 Kotlin 直接喂一份账号（例如放在 assets 里的 account.json），
// 绕开 api.cloudflareclient.com 不可达时的注册步骤。
func (e *Engine) SetAccountJSON(raw string) {
	if wb := e.warpBackendOf(); wb != nil {
		wb.SetAccountJSON(raw)
		e.sess.logf("[engine] 已导入外部账号")
	}
}

// SetPsiphonConfig hands the engine the official Psiphon client config and the
// DNS servers to use. Both are plain strings so gomobile binds the method.
//
// The config JSON is required for the Psiphon exit: it carries the SponsorId,
// server-list URLs and signature keys. dnsServers is comma-delimited.
func (e *Engine) SetPsiphonConfig(clientConfigJSON, dnsServers string) {
	if wb := e.warpBackendOf(); wb != nil {
		wb.SetPsiphonConfig(clientConfigJSON, dnsServers)
		e.sess.logf("[engine] 已导入 Psiphon 客户端配置（%d 字节）", len(clientConfigJSON))
	}
}

// SetPsiphonRegion 设置 Psiphon 的落地地区："" 或 "auto" = 自动，否则 ISO-2（如 "JP"）。
// 只影响下一次连接 —— EgressRegion 是 tunnel-core 的启动参数。
func (e *Engine) SetPsiphonRegion(region string) {
	if wb := e.warpBackendOf(); wb != nil {
		wb.SetPsiphonRegion(region)
	}
}

// RegionProbeSink 接收「赛风地区测速」的逐条结果：每测完**一个国家**回调一次，
// 界面可以边测边显示，而不是等 25 个国家全跑完再一次性刷新。
type RegionProbeSink interface {
	OnRegionProbe(region string, ms int64, bps int64, ok bool, err string)
}

// SetRegionProbeSink 安装「地区测速」的逐条回调（每测完一个国家调一次）。
func (e *Engine) SetRegionProbeSink(s RegionProbeSink) {
	e.mu.Lock()
	e.regionSink = s
	e.mu.Unlock()
}

// SetTunProvider installs the callback that builds the Android system VPN for
// the OpenVPN exit. Must be called before Connect; without it the OpenVPN exit
// reports a clear error instead of silently falling back to WARP.
// errTunEstablish 表示「隧道已经通了，但 Android 侧建系统 VPN 失败」。
//
// 它必须和「握手/上游失败」区分开：账号重置那套兜底是按「连续两次连接失败」
// 触发的，而建 tun 失败跟 WARP 账号毫无关系 —— 真机日志 12:10 里 4 次固定节点
// 全卡在 tun 上，结果 2 次之后把好好的账号删了，下一轮还得重新注册。
var errTunEstablish = errors.New("Android 侧建 tun 失败")

// SetOpenVPNLocalAddr 告诉引擎「系统 tun 实际用的是哪个本机地址」。
//
// OpenVPN 出口的数据面是「系统 tun + 包泵」，节点只认它下发的地址，而 tun 上放的是
// 一个本机保留地址（见 warp/iprewrite.go）。上层每次 establish 成功后调用一次，
// 包泵据此把源地址换成节点地址、把回程包的目的地址换回来。
func (e *Engine) SetOpenVPNLocalAddr(addr string) {
	warp.SetOpenVPNLocalAddr(addr)
}

func (e *Engine) SetTunProvider(p TunProvider) {
	e.mu.Lock()
	e.tunProvider = p
	wb, _ := e.backend.(*warpBackend)
	e.mu.Unlock()
	if wb == nil {
		return
	}
	// nil = 显式清除。原生 OpenVPN 出口（0.2.92）不需要建 tun 回调：它的出站
	// 在 mihomo 内部自己有 ipStack，不向系统要网卡。不清掉的话，上一轮（老路径
	// 或 Psiphon）留下的回调还挂着 —— 一旦哪条路径误触发，就会去 establish 一个
	// 谁都不读的 tun，系统 VPN 图标挂着、网络却是死的。
	if p == nil {
		wb.SetOpenVPNTunProvider(nil)
		warp.SetPsiphonTunProvider(nil)
		e.sess.logf("[engine] 已清除 OpenVPN / Psiphon 建 tun 回调")
		return
	}
	wb.SetOpenVPNTunProvider(func(t warp.OpenVPNTun) (int, error) {
		fd := p.EstablishTun(t.Address, t.PrefixLen,
			strings.Join(t.Routes, ","), strings.Join(t.DNS, ","), t.MTU)
		if fd <= 0 {
			return 0, fmt.Errorf("%w（address %s/%d）", errTunEstablish, t.Address, t.PrefixLen)
		}
		return fd, nil
	})
	// Psiphon 走同一条回调：它的 tun 也是"上游建好之后"才建（见 warp/psiphon.go）。
	// 参数只是占位 —— Kotlin 的 Psiphon provider 用自己的固定地址/MTU。
	warp.SetPsiphonTunProvider(func() (int, error) {
		fd := p.EstablishTun("172.16.0.2", 32, "0.0.0.0/0", "", 1500)
		if fd <= 0 {
			return 0, fmt.Errorf("%w（Psiphon）", errTunEstablish)
		}
		return fd, nil
	})
	e.sess.logf("[engine] 已安装 OpenVPN / Psiphon 建 tun 回调")
}

// SetOpenVPNExit selects the OpenVPN nodes to try, in order, as the final exit.
// idsCSV holds VPN Gate node IDs; the .ovpn configs stay inside the engine.
// An empty idsCSV turns the exit off. Only takes effect on the next Connect.
func (e *Engine) SetOpenVPNExit(idsCSV, label, country string) {
	wb := e.warpBackendOf()
	if wb == nil {
		return
	}
	ids := splitCSV(idsCSV)
	if len(ids) == 0 {
		wb.SetOpenVPNExit(false, nil, "", "")
		e.sess.logf("[engine] OpenVPN 出口已关闭（未选择节点）")
		return
	}
	// 过滤掉缓存里已经不存在的节点：列表刷新后旧的固定节点会失效，
	// 直接拿它连只会得到一个看不懂的报错。
	kept := make([]string, 0, len(ids))
	for _, id := range ids {
		if wb.VPNGateNodeConfig(id) == "" {
			e.sess.logf("[engine] 节点 %s 的配置不在缓存里，已跳过", id)
			continue
		}
		kept = append(kept, id)
	}
	if len(kept) == 0 {
		// 保持「用户要 OpenVPN 出口」这个意图，让 Connect 明确失败；不能把它
		// 当成「关闭 OpenVPN」——那样界面会显示「已连接」，出口却是 WARP。
		wb.SetOpenVPNExit(true, nil, label, country)
		e.sess.logf(
			"[engine] 选中的 %d 个节点都没有配置（节点列表可能已被刷新），本次连接会直接失败；"+
				"请到设置 → OpenVPN 出口 刷新节点列表", len(ids))
		return
	}
	wb.SetOpenVPNExit(true, kept, label, country)
	e.sess.logf("[engine] OpenVPN 出口 = %s（%s），候选 %d 个", label, country, len(kept))
}

// RefreshPsiphonRegions 重新获取 Psiphon 可用出口地区。
//
// subMode=true（订阅模式）时前置是**订阅节点**（临时内核的 mixed-port），
// 不建 WARP；否则经 WARP 前置。用户明确要求过「订阅模式只能走订阅节点」。
//
// BLOCKING：通常 10–60 秒。
// Returns JSON: {"ok":true,"regions":["JP","US",…]} 或 {"ok":false,"error":"…"}
func (e *Engine) RefreshPsiphonRegions(subMode bool) string {
	wb := e.warpBackendOf()
	if wb == nil {
		return `{"ok":false,"error":"引擎未安装"}`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	// 先有 ctx 再取令牌：取消时要靠 ctx 归还令牌，否则用户点了停止、
	// 而任务卡在不响应 ctx 的调用里，界面就永远「点了没反应」。
	release, busy := e.tryLongTaskCtx(ctx)
	if busy {
		return `{"ok":false,"error":"已有刷新或测速任务在进行，请等它结束再试"}`
	}
	defer release()
	unregister := e.registerLongTask(cancel)
	defer unregister()
	if subMode {
		e.sess.logf("[engine] 更新 Psiphon 地区列表（经订阅节点前置，不建 WARP）…")
	} else {
		e.sess.logf("[engine] 更新 Psiphon 地区列表（经 WARP 前置）…")
	}
	list, err := wb.RefreshPsiphonRegions(ctx, subMode, func(s string) { e.sess.logf("[psiphon] %s", s) })
	payload := map[string]any{"ok": err == nil, "regions": list}
	if err != nil {
		payload["error"] = err.Error()
		e.sess.logf("[engine] 更新 Psiphon 地区列表失败：%v", err)
	} else {
		e.sess.logf("[engine] Psiphon 地区列表已更新：%d 个", len(list))
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

// ProbePsiphonRegions 实测**全部**地区的赛风延迟（只测延迟，不测下载）。
//
// subMode=true（订阅模式）时前置是**订阅节点**（临时内核的 mixed-port），
// 不建 WARP；否则经 WARP 前置。与 RefreshPsiphonRegions 同一约定 ——
// 用户要求过四次「订阅模式只能走订阅节点」。
//
// BLOCKING：并发 4 路，每路「隧道就绪 5–20s + 一次 TCP 往返」，24 个地区通常
// 1–2 分钟内跑完（0.2.29 之前是串行，2 分钟只够测前 10 个）。必须在后台线程调用。
// Returns JSON: {"ok":true,"results":[{region,ms,readyMs,bps,ok,error}]}
func (e *Engine) ProbePsiphonRegions(regionsCSV string, subMode bool) string {
	wb := e.warpBackendOf()
	if wb == nil {
		return `{"ok":false,"error":"引擎未安装"}`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	release, busy := e.tryLongTaskCtx(ctx)
	if busy {
		return `{"ok":false,"error":"已有刷新或测速任务在进行，请等它结束再试"}`
	}
	defer release()
	unregister := e.registerLongTask(cancel)
	defer unregister()
	regions := splitCSV(regionsCSV)
	if len(regions) == 0 {
		return `{"ok":false,"error":"没有要测试的地区"}`
	}
	if subMode {
		e.sess.logf("[engine] 开始赛风地区测延迟：%d 个地区（经订阅节点前置，只测延迟）", len(regions))
	} else {
		e.sess.logf("[engine] 开始赛风地区测延迟：%d 个地区（经 WARP 前置，只测延迟）", len(regions))
	}
	e.mu.Lock()
	rs := e.regionSink
	e.mu.Unlock()
	var cb func(p PsiphonRegionProbe)
	if rs != nil {
		cb = func(p PsiphonRegionProbe) {
			rs.OnRegionProbe(p.Region, p.MS, p.Bps, p.OK, p.Error)
		}
	}
	results := wb.ProbePsiphonRegions(ctx, regions, subMode,
		func(s string) { e.sess.logf("[psiphon] %s", s) }, cb)
	b, _ := json.Marshal(map[string]any{"ok": true, "results": results})
	return string(b)
}

// PrepareAccounts 在建立系统 VPN **之前**把账号准备好（首次使用会现注册）。
//
// 为什么必须在 establish 之前：VPN 一建立，系统 DNS 就被路由进还没通的 tun，
// 注册域名解析失败。Kotlin 侧在 ACTION_CONNECT 里先调它，再建 tun。
//
// Returns JSON: {"ok":true} 或 {"ok":false,"error":"..."}
func (e *Engine) PrepareAccounts(proto string) string {
	wb := e.warpBackendOf()
	if wb == nil {
		return `{"ok":false,"error":"引擎未安装"}`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	e.sess.logf("[engine] 连接前预注册账号（协议 %s）…", proto)
	if err := wb.PrepareAccounts(ctx, proto, func(s string) { e.sess.logf("[acct] %s", s) }); err != nil {
		e.sess.logf("[engine] 预注册失败：%v", err)
		b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
		return string(b)
	}
	e.sess.logf("[engine] 账号就绪")
	return `{"ok":true}`
}

// TestOpenVPNNodes runs a REAL OpenVPN handshake against each given node and
// returns them with the measured handshake time.
//
// Why not the latency already in the node list: that number is the TCP connect
// time to the api endpoint, which says nothing about whether the node answers
// an OpenVPN handshake. On 2026-11-01 real devices, three US nodes shown at
// 193-214ms all failed (two silent, one handshook but forwarded nothing).
//
// BLOCKING: one node takes up to ~12s, 3 run concurrently, so ~40 nodes ≈ 2min.
// Call it from a background thread, never from the UI thread.
//
// Returns JSON: {"ok":true,"results":[{"id":"..","ms":123,"ok":true,"error":""}]}
func (e *Engine) TestOpenVPNNodes(idsCSV string, subMode bool) string {
	wb := e.warpBackendOf()
	if wb == nil {
		return `{"ok":false,"error":"引擎未安装"}`
	}
	ids := splitCSV(idsCSV)
	if len(ids) == 0 {
		return `{"ok":false,"error":"没有要测试的节点"}`
	}
	// 预算按节点数算，不能拍一个固定值：
	//   上游最多 120s + 每节点最坏 22s（握手 10s + 测速 12s）/ 8 并发 + 2 分钟余量。
	// 0.2.60 曾把这里压成固定 4 分钟，结果 38 个节点勉强、97 个节点必然被掐断，
	// 用户看到的就是「为什么停止，还有很多没完成」。全量 97 个约 8.5 分钟。
	// 「不卡死」靠的是每节点进度日志 + 随时可停止，不是靠缩短预算。
	timeout := 120*time.Second + time.Duration(len(ids))*22*time.Second/8 + 2*time.Minute
	if timeout < 5*time.Minute {
		timeout = 5 * time.Minute
	}
	if timeout > 15*time.Minute {
		timeout = 15 * time.Minute
	}
	// ctx 必须先于取令牌建好：取消要用它归还令牌（见 tryLongTaskCtx）。
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	release, busy := e.tryLongTaskCtx(ctx)
	if busy {
		return `{"ok":false,"error":"已有节点刷新或测速任务在进行，请等它结束再试"}`
	}
	defer release()
	unregister := e.registerLongTask(cancel)
	defer unregister()
	if subMode {
		e.sess.logf("[engine] 开始真实握手测速：%d 个节点（只握手，前置=订阅节点，本轮预算 %s）",
			len(ids), timeout)
	} else {
		e.sess.logf("[engine] 开始真实握手测速：%d 个节点（只握手，不建系统 VPN），本轮预算 %s",
			len(ids), timeout)
	}
	probes, err := wb.TestOpenVPNNodes(ctx, ids, "", 0, subMode, func(s string) {
		e.sess.logf("[probe] %s", s)
	})
	if err != nil {
		if ctx.Err() != nil {
			e.sess.logf("[engine] 测速已停止：%v", ctx.Err())
			return `{"ok":false,"error":"测速已停止"}`
		}
		b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
		e.sess.logf("[engine] 握手测速失败：%v", err)
		return string(b)
	}
	if ctx.Err() != nil {
		e.sess.logf("[engine] 测速已停止，保留已完成的 %d 条结果", len(probes))
	}
	payload := map[string]any{"ok": true, "results": probes, "stopped": ctx.Err() != nil}
	b, err := json.Marshal(payload)
	if err != nil {
		return `{"ok":false,"error":"结果编码失败"}`
	}
	return string(b)
}

// splitCSV 是 idsCSV 的解析：去空白、去空项、去重（顺序保持）。
func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	seen := map[string]bool{}
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out
}

// VPNGateNodesJSON returns the cached VPN Gate node list, configs stripped:
// {"fetchedAt":<ms>,"nodes":[{id,host,ip,port,proto,cc,country,class,...}]}
func (e *Engine) VPNGateNodesJSON() string {
	if wb := e.warpBackendOf(); wb != nil {
		return wb.VPNGateNodesJSON()
	}
	return `{"fetchedAt":0,"nodes":[]}`
}

// RefreshVPNGateNodes fetches a fresh node list. BLOCKING: call it from a
// background thread.
//
// subMode=true（订阅模式）时前置是**订阅节点**（临时内核 mixed-port），不建
// WARP；否则才建一条临时 WARP 隧道。用户要求过：订阅模式只能走订阅节点。
func (e *Engine) RefreshVPNGateNodes(subMode bool) string {
	wb := e.warpBackendOf()
	if wb == nil {
		return "引擎未安装"
	}
	// 5 分钟：内部有「用户协议 → awg → wg → masque → masque-h2」回退（总上限
	// 75s），全失败还会重置 WARP 账号**再抓一次**，再加上 90+ 个 IP 的分类补证。
	// 3 分钟会在第二轮抓到一半时被掐断，节点列表只剩旧数据。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	release, busy := e.tryLongTaskCtx(ctx)
	if busy {
		return "刷新失败：已有节点刷新或测速任务在进行，请等它结束再试"
	}
	defer release()
	unregister := e.registerLongTask(cancel)
	defer unregister()
	n, err := wb.RefreshVPNGateNodes(ctx, subMode, func(s string) { e.sess.logf("[vpngate] %s", s) })
	if err != nil {
		if ctx.Err() != nil {
			e.sess.logf("[engine] 刷新节点已停止：%v", ctx.Err())
			return "刷新已停止"
		}
		e.sess.logf("[engine] 刷新节点失败: %v", err)
		return "刷新失败：" + err.Error()
	}
	return fmt.Sprintf("已刷新 %d 个节点", n)
}

// ClearSubNodes 丢掉已解析的订阅节点（删除 / 编辑订阅后由界面调用）。
//
// 见 warpBackend.ClearSubNodes 的说明：节点列表直接读引擎里那份 prepared，
// 改了订阅源不通知引擎的话，被删掉的那条订阅的节点还会留在列表里。
func (e *Engine) ClearSubNodes() {
	if wb := e.warpBackendOf(); wb != nil {
		if n := wb.ClearSubNodes(); n > 0 {
			e.sess.logf("[subout] 订阅源已变更：清空已解析的 %d 个节点与其延迟记录", n)
		}
	}
}

// SetSocksListen 设置本地 SOCKS5 监听地址，形如 "127.0.0.1:1080"；"" 表示不开。
//
// 两种模式都要用：仅代理模式它是唯一入口；VPN 模式它是「本地代理 / 局域网共享」
// 的入口（拨号经宿主栈，会被系统路由进 tun，所以出去的就是这条隧道）。
// 传 "0.0.0.0:port" 就是允许局域网访问（SOCKS5 无认证，调用方要提醒用户）。
func (e *Engine) SetSocksListen(addr string) {
	if wb := e.warpBackendOf(); wb != nil {
		wb.SetSocksListen(addr)
	}
}

// SetSubExit 开关「订阅出口」。
//
// 打开时传入一段完整的 mihomo 配置（proxies + proxy-groups + tun.file-descriptor），
// 内核按它接管 tun、把流量交给订阅节点；关闭时停掉内核。
//
// 与 OpenVPN 出口同级：前面选 WG/AWG/MASQUE 都成立，WARP 通过本地 SOCKS5 桥
// 作为 dialer-proxy 参与（见 subout 包的说明）。
func (e *Engine) SetSubExit(enabled bool, yamlText string) error {
	if !enabled {
		subout.Stop()
		return nil
	}
	if err := subout.Start(yamlText); err != nil {
		e.sess.logf("[subout] 启动订阅出口失败: %v", err)
		return err
	}
	e.sess.logf("[subout] 订阅出口已启动")
	return nil
}

// SubExitRunning 报告订阅出口（内嵌 mihomo）当前是否在运行。
func (e *Engine) SubExitRunning() bool {
	return subout.Running()
}

// SubNodeCacheInfo reports the cached tested-node set for a subscription.
// subURLs is the raw multi-line subscription URL string from the settings.
// Returns JSON: {"ok":bool,"count":int,"savedAt":string,"ageSec":int64,
// "stale":bool,"ttlSec":int64}. Keep the doc comment ASCII: gomobile copies
// it into generated Java sources.
func (e *Engine) SubNodeCacheInfo(subURLs string) string {
	return subout.NodeCacheInfo(subout.NodeCacheKey("sub", subURLs))
}

// RefreshSubNodeCache refreshes the tested-node cache with a real speed test
// (direct connection, no WARP, no system VPN - only call while disconnected).
// BLOCKING: call it from a background thread. Returns {"ok":true,"count":N}
// or {"ok":false,"error":"..."}. Keep the doc comment ASCII for gomobile.
func (e *Engine) RefreshSubNodeCache(subURLs, iface string) string {
	wb := e.warpBackendOf()
	if wb == nil {
		return `{"ok":false,"error":"引擎未就绪"}`
	}
	st := e.sess.snapshot().State
	if st == StateConnecting || st == StateStopping {
		return `{"ok":false,"error":"连接正在进行，稍后再更新节点缓存"}`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 210*time.Second)
	defer cancel()
	n, err := wb.RefreshSubNodeCache(ctx, subURLs, iface,
		func(s string) { e.sess.logf("[subout] %s", s) })
	if err != nil {
		b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
		return string(b)
	}
	b, _ := json.Marshal(map[string]any{"ok": true, "count": n})
	return string(b)
}

// PrepareSubNodes 直连拉取全部订阅并解析节点。**必须在建立系统 VPN 之前调用**
// （VPN 一开，本进程的直连 socket 会被自己的 tun 抓走，拉订阅就死了）。
// 成功后节点暂存在引擎里，等 StartSubMode 使用。BLOCKING：后台线程调用。
// 返回 JSON {"ok":true,"count":N,"summary":"..."} 或 {"ok":false,"error":"..."}。
func (e *Engine) PrepareSubNodes(subURLs string) string {
	return e.prepareSubNodesMode(subURLs, false)
}

// PrepareSubNodesFull 同 PrepareSubNodes，但**一定拉全量订阅**。
//
// 用于需要完整节点清单的界面操作（测延迟、节点选择器）：缓存里只有最快的
// 5 个，拿它去测延迟会让用户看到「只有 5 个节点」。
// Keep the doc comment ASCII: gomobile copies it into generated Java sources.
func (e *Engine) PrepareSubNodesFull(subURLs string) string {
	return e.prepareSubNodesMode(subURLs, true)
}

func (e *Engine) prepareSubNodesMode(subURLs string, fullList bool) string {
	wb := e.warpBackendOf()
	if wb == nil {
		return `{"ok":false,"error":"引擎未就绪"}`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	subout.SetLogf(func(s string) { e.sess.logf("%s", s) })
	nodes, summary, err := wb.prepareSubNodes(ctx, subURLs, fullList,
		func(s string) { e.sess.logf("[subout] %s", s) })
	if err != nil {
		e.sess.logf("[subout] 订阅准备失败：%v", err)
		b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
		return string(b)
	}
	b, _ := json.Marshal(map[string]any{"ok": true, "count": len(nodes), "summary": summary})
	return string(b)
}

// StartSubMode 启动订阅模式（直连，不经 WARP；BLOCKING，后台线程调用）。
//
// 前置条件：PrepareSubNodes 已在建 VPN 之前成功。参数：系统 tun fd、物理网卡名
// （内核直连节点要绑它）、手选节点名（空 = 自动：用缓存里最快的）。
// 返回值直接给界面看（成功/失败原因）。
func (e *Engine) StartSubMode(tunFD int, iface, selected, egress string) string {
	wb := e.warpBackendOf()
	if wb == nil {
		return "引擎未就绪"
	}
	// 用户点连接时，正在跑的「刷新节点 / 测速 / 赛风地区」必须让路：
	// 它们会起一个临时内核并**一直占着** subCacheMu（进程里只有一个 mihomo
	// 实例），不取消的话连接会卡到测速结束（最长十几分钟）。
	// 取消后它们会在几秒内退出并释放锁。
	if e.LongTaskRunning() {
		e.sess.logf("[engine] 连接优先：正在跑的刷新/测速已请求停止，等它释放内核…")
		e.CancelLongTask()
	}
	// 240 秒硬上限。缓存命中时通常十几秒。不靠掐预算防卡死，靠 Kotlin 侧
	// 每 10 秒的进度日志与「点断开随时取消」。
	ctx, cancel := context.WithTimeout(context.Background(), 240*time.Second)
	defer cancel()
	// 让 StopSubExit（断开、换 tun、新一轮启动）能立刻中断这次阻塞调用。
	// 用代数标记：旧一轮收尾时不能把新一轮刚注册的 cancel 清掉。
	startGen := e.subExitStartGen.Add(1)
	e.mu.Lock()
	e.subExitCancel = cancel
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		if e.subExitStartGen.Load() == startGen {
			e.subExitCancel = nil
		}
		e.mu.Unlock()
	}()
	// 内核自己的日志接到 UI：tun 起不来、节点连不上都不返回 error，只能靠日志。
	subout.SetLogf(func(s string) { e.sess.logf("%s", s) })
	err := wb.StartSubMode(ctx, tunFD, iface, selected, egress,
		func(s string) { e.sess.logf("[subout] %s", s) })
	if err != nil {
		return "订阅模式失败：" + err.Error()
	}
	return "订阅模式已启动"
}

// SubNodeList 返回当前订阅里可手选的节点列表（JSON 数组：
// [{"name":"日本01","bps":123456}, ...]，bps>0 表示测过真实下载速度）。
// 数据来自最近一次 PrepareSubNodes；没准备过返回空数组。
func (e *Engine) SubNodeList() string {
	wb := e.warpBackendOf()
	if wb == nil {
		return "[]"
	}
	return wb.subNodeListJSON()
}

// TestSubNodeDelays 对当前订阅里的**全部节点**做一次并发延迟测试（mihomo 的
// /group/{group}/delay 一次下发所有名字，由内核并发探测，与 Clash 客户端一致）。
//
// 不连接也能测：起一个 TUNFD=0 的临时内核（绑物理网卡直连节点）。若还没
// PrepareSubNodes，会先直连拉一次订阅。BLOCKING：UI 放后台线程。
//
// 返回 JSON 数组 [{"name":"日本01","delayMs":123,"ok":true}, ...]；
// ok=false 表示测过但超时/失败（界面显示「超时」而不是空白）。
func (e *Engine) TestSubNodeDelays(subSources, iface string) string {
	wb := e.warpBackendOf()
	if wb == nil {
		return `{"ok":false,"error":"引擎未就绪"}`
	}
	wb.mu.Lock()
	prepared := len(wb.subPrepared)
	wb.mu.Unlock()
	if prepared == 0 && strings.TrimSpace(subSources) == "" {
		return `{"ok":false,"error":"还没有订阅：先在「模式 → 订阅管理」里添加订阅"}`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	subout.SetLogf(func(s string) { e.sess.logf("%s", s) })
	res, err := wb.testSubNodeDelays(ctx, subSources, iface,
		func(s string) { e.sess.logf("[subout] %s", s) })
	if err != nil {
		b, _ := json.Marshal(map[string]any{"ok": false, "error": err.Error()})
		return string(b)
	}
	b, _ := json.Marshal(map[string]any{"ok": true, "nodes": res})
	return string(b)
}

// StopSubExit 关闭订阅出口。
func (e *Engine) StopSubExit() {
	// 先让正在跑的 StartSubExit 失效并取消：它在 gomobile 里是阻塞调用，
	// 不取消会继续 subout.Start()，与断开/新一轮抢同一个 tun。
	e.subExitStartGen.Add(1)
	e.mu.Lock()
	cancel := e.subExitCancel
	e.subExitCancel = nil
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if wb := e.warpBackendOf(); wb != nil {
		wb.StopSubExit()
	}
}

// MarkSubExitConnecting 把会话状态置成「连接中」。
//
// 订阅出口要建 WARP 上游 + 拉订阅（十几秒），这段时间首页必须显示「连接中」——
// 否则点完按钮一直停在「未连接」，用户以为按钮没反应。
func (e *Engine) MarkSubExitConnecting() {
	e.subExitGen.Add(1) // 上一轮的出口查询结果作废
	e.sess.clearExitInfo()
	e.sess.clearNeedsRecover()
	switch e.sess.snapshot().State {
	case StateIdle, StateError:
		// Proto 必须标成 sub：closeTun() 每次都调 MarkSubExitStopped，只有
		// Proto=="sub" 才是订阅出口自己的会话（见那边的守卫）。
		_ = e.sess.transition(StateConnecting, func(s *Snapshot) {
			s.Proto, s.Endpoint, s.Message = "sub", "订阅出口", "订阅出口连接中…"
			s.ExitIP, s.Country, s.SinceMS = "", "", 0
		})
	}
}

// MarkSubExitConnected 把会话状态置成「已连接」，并立刻开始查真实出口信息。
//
// 订阅出口不经过 Connect（数据面由 mihomo 接管），以前这里只写了空 ExitIP +
// 用户选的国家：首页就永远显示「获取中…」，而 Country 还只是设置值不是实测属地。
// 现在连上后经内核 mixed-port 真查一次出口 IP / 属地 / 运营商 / 线路类型。
func (e *Engine) MarkSubExitConnected(country string) {
	switch e.sess.snapshot().State {
	case StateIdle, StateError:
		_ = e.sess.transition(StateConnecting, nil)
	}
	if err := e.sess.transition(StateConnected, func(s *Snapshot) {
		s.Proto, s.Endpoint, s.Message = "sub", "订阅出口", "已连接"
		s.ExitIP = ""
		s.Country = country
		s.Egress = "sub"
		s.SinceMS = time.Now().UnixMilli()
		s.ExitOrg, s.ExitType, s.ExitColo = "", "", ""
		s.ExitInfoState = "pending"
	}); err != nil {
		// 已经 connected（例如重连时重复调用）：不重复写状态，只把信息标成查询中。
		e.sess.setExitInfoState("pending")
	}
	// 订阅出口不走 Engine.Connect，所以以前采样器从来没启动：首页速率/延迟恒 0，
	// needRecover 也永远不会置位（节点死了不会自动重连）。这里补上：
	//   · 延迟：ProbeLatency 走系统 tun → mihomo → 节点，是真实链路；
	//   · 速率：dataCounters 改问内核 /connections；
	//   · 健康守护：连续探测失败且无流量 → needRecover → 看门狗重连。
	e.stopStats() // 先收掉上一轮可能残留的采样器
	e.startStats()
	e.refreshSubExitInfo()
}

// fetchExitMeta 补出口信息：运营商 / 线路类型 / 边缘节点，以及**缺失的 IP**。
// proxyPort 为 0 时走系统栈（fd 模式下系统栈就是当前隧道）。
//
// 普通连接（WARP / Psiphon / OpenVPN）的自己已经有 ExitIP，但没人查过机房还是
// 家宽、运营商是谁 —— 用户要的那行「机房 · 商网」信息因此一直空着。
func (e *Engine) fetchExitMeta(proxyPort int) {
	info, err := subout.FetchEgressInfo(proxyPort, 8*time.Second)
	if err != nil {
		e.sess.logf("[engine] 出口附加信息查询失败（不影响连接）：%v", err)
		return
	}
	e.applyExitMeta(info)
}

// applyExitMeta 把一次出口查询的结果写进快照。
//
// **IP 也要补**（0.2.100）。WARP 模式 + 原生 OpenVPN 出口的 IP 是**异步**查的
// （markNativeEgressReady 里另起 goroutine 经 mixed-port 查），连接返回那一刻
// 还没有值，Engine.Connect 写进去的是空串。而这里以前只补 org/kind/colo，
// 于是首页那行永远停在「获取中…」—— 即使运营商、机房、边缘节点都已经显示出来。
//
// 真机（xhwarp-log-20261202-161229）：
//
//	[engine] 已连接，出口  (JP)                        ← IP 是空的
//	[engine] 出口信息：Open Computer Network · … · KIX  ← 元信息已经有了
//
// 界面判据是 `exitInfoState == "pending" || ip.isBlank()`，两条都命中，
// 所以用户看到的是「出口 🇯🇵 获取中… 日本 JP」永远不消失。
//
// 只补**空**的：WARP-only 连接的 IP 以隧道自己的 /meta 探测为准，不能被覆盖。
func (e *Engine) applyExitMeta(info subout.EgressInfo) {
	if e.sess.snapshot().State != StateConnected {
		return
	}
	if e.sess.snapshot().ExitIP == "" && info.IP != "" {
		e.sess.setExitInfo(info.IP, info.Country, info.Org, info.Kind, info.Colo, "ok")
		e.sess.logf("[engine] 出口 IP 已补全：%s (%s) · %s · %s",
			info.IP, info.Country, info.Org, info.Kind)
		return
	}
	e.sess.setExitMeta(info.Org, info.Kind, info.Colo)
	if info.Org != "" || info.Kind != "" {
		e.sess.logf("[engine] 出口信息：%s · %s · %s", info.Org, info.Kind, info.Colo)
	}
}

// RefreshSubExitInfo retries the exit information probe. It is a no-op unless
// the subscription exit is connected.
//
// Keep the doc comment ASCII: gomobile copies it into generated Java sources.
func (e *Engine) RefreshSubExitInfo() {
	if e.sess.snapshot().State != StateConnected {
		return
	}
	e.sess.setExitInfoState("pending")
	e.refreshSubExitInfo()
}

// refreshSubExitInfo 查一次订阅模式的出口信息并写回快照。
//
// 两种模式两条路：
//   - 订阅 + 赛风/OpenVPN：出口是出口隧道，直接用它在隧道内实测的 SubEgressInfo
//     （经 mixed-port 查只会拿到前置订阅节点的 IP，真机显示成 Cloudflare WARP SG）；
//   - 纯订阅节点：经内核 mixed-port 查，失败重试 3 次（2s / 4s 间隔），三次都不行
//     就把状态标成 failed，让首页显示「获取失败」而不是一直转圈。
func (e *Engine) refreshSubExitInfo() {
	wb := e.warpBackendOf()
	if wb == nil {
		e.sess.setExitInfoState("failed")
		return
	}
	// 订阅模式 + 赛风 / OpenVPN：出口是**出口隧道**，不是前置订阅节点。
	//
	// 以前统一经 mixed-port 查，而那条路走的是前置节点 —— 真机日志里首页显示
	// 104.28.156.124 (SG) · Cloudflare WARP（前置节点的出口），而 OpenVPN 的真实
	// 出口是 112.150.223.49 (KR)。用户看到 WARP 就以为「订阅模式还在拿 WARP 做前置」。
	// 出口会话自己已经在隧道内验证过出口，直接用它的结果。
	if ip, cc := wb.SubEgressInfo(); ip != "" {
		e.subExitGen.Add(1)
		e.sess.setExitInfo(ip, cc, "", "", "", "ok")
		e.sess.logf("[subout] 出口信息：%s (%s)（出口隧道实测，不是前置节点）", ip, cc)
		return
	}
	port := wb.subExitMixedPort()
	if port <= 0 {
		e.sess.logf("[subout] 出口信息：内核 mixed-port 不可用，暂时查不到出口")
		e.sess.setExitInfoState("failed")
		return
	}
	gen := e.subExitGen.Add(1)
	e.sess.logf("[subout] 出口信息：经订阅节点查询 IP / 属地 / 运营商…")
	go func() {
		var lastErr error
		for i := 0; i < 3; i++ {
			if gen != e.subExitGen.Load() || e.sess.snapshot().State != StateConnected {
				return
			}
			info, err := subout.FetchEgressInfo(port, 8*time.Second)
			if err == nil && info.IP != "" {
				if gen != e.subExitGen.Load() || e.sess.snapshot().State != StateConnected {
					return
				}
				e.sess.setExitInfo(info.IP, info.Country, info.Org, info.Kind, info.Colo, "ok")
				e.sess.logf("[subout] 出口信息：%s (%s) · %s · %s · %s",
					info.IP, info.Country, info.Org, info.Kind, info.Colo)
				return
			}
			lastErr = err
			if i < 2 {
				time.Sleep(time.Duration(i+1) * 2 * time.Second)
			}
		}
		if gen != e.subExitGen.Load() || e.sess.snapshot().State != StateConnected {
			return
		}
		e.sess.setExitInfoState("failed")
		e.sess.logf("[subout] 出口信息获取失败：%v（首页可点「重新获取」重试）", lastErr)
	}()
}

// MarkSubExitStopped 把会话状态收回 idle（关闭订阅出口 / 启动失败时调用）。
//
// 重要：Kotlin 的 closeTun() **每次换 tun 都会调这里**（普通连接、Psiphon、
// OpenVPN 建立新 tun 前都要先关旧的）。那些会话的 Proto 是 awg/wg/…，不是 sub，
// 绝不能把它们的 connecting 打回 idle —— 否则 Connect 的结果到达时会被状态守卫
// 判定为「会话已结束」而丢弃。0.2.63 真机日志正是这样：
//
//	[vpn] 系统 VPN 已启用（tun fd=223）
//	[session] connecting -> stopping / stopping -> idle
//	[engine] 连接结果到达时会话已结束，丢弃结果
//
// 表现为「赛风/OpenVPN 明明建好了系统 VPN，却报连接失败」。
func (e *Engine) MarkSubExitStopped() {
	snap := e.sess.snapshot()
	if snap.Proto != "sub" {
		// 非订阅出口：closeTun 只是换 fd，不动会话状态。
		return
	}
	e.subExitGen.Add(1) // 作废旧查询，别把旧 IP 写回新会话
	e.stopStats()       // 订阅出口的采样器随会话一起停
	e.sess.clearExitInfo()
	switch snap.State {
	case StateConnected, StateConnecting, StateError:
		_ = e.sess.transition(StateStopping, nil)
		_ = e.sess.transition(StateIdle, func(s *Snapshot) {
			s.Message = "未连接"
			s.ExitIP, s.Country, s.SinceMS, s.Proto, s.Endpoint, s.Egress = "", "", 0, "", "", ""
		})
	}
}

// RefreshCNRoutes 立即拉一次大陆路由表（**阻塞**，调用方要放到后台线程）。
//
// 手动刷新用它。注意：在「仅代理」模式下这个请求走本机网络，在 VPN 模式下它会
// 走隧道 —— 被墙时只有后者的数据源能拉到。
func (e *Engine) RefreshCNRoutes() string {
	wb := e.warpBackendOf()
	if wb == nil {
		return "引擎未安装"
	}
	n, err := wb.refreshCNRoutes(context.Background(), func(s string) {
		e.sess.logf("[engine] %s", s)
	})
	if err != nil {
		return "刷新失败：" + err.Error()
	}
	return fmt.Sprintf("已更新 %d 条大陆网段", n)
}

// CNRoutesInfoJSON 返回大陆路由表缓存状态（count / fetched / stale），设置页用它
// 显示「有没有数据、是什么时候的」。没数据时 count=0、stale=true。
func (e *Engine) CNRoutesInfoJSON() string {
	if wb := e.warpBackendOf(); wb != nil {
		return wb.CNRoutesInfoJSON()
	}
	return "{}"
}

// SetRules 设置分流策略与自定义规则（只在「仅代理」模式执行）。
//
// policy 取 global / bypass-cn / blacklist；text 每行一条，格式见
// warp.NewRuleSet（`direct,example.com` / `proxy,1.2.3.0/24`）。
// 解析失败的行会被跳过并在这里写一行日志 —— 规则写错不能静默。
func (e *Engine) SetRules(policy, text string) {
	wb := e.warpBackendOf()
	if wb == nil {
		return
	}
	skipped := wb.SetRules(policy, text)
	if skipped > 0 {
		e.sess.logf("[engine] 分流规则有 %d 行无法解析，已跳过（格式：direct,example.com）", skipped)
	}
}

// PsiphonRegionsJSON 返回 Psiphon 可用出口地区，形如 ["AT","AU",…]。
//
// 用 JSON 而不是 []string：gobind 不支持切片返回值（会把整个方法静默跳过，
// Kotlin 侧表现为 "Unresolved reference"）。列表优先用它自己上报的，没连过时
// 用内置兜底表，所以选择器永远有东西可选。
func (e *Engine) PsiphonRegionsJSON() string {
	b, err := json.Marshal(warp.PsiphonRegions())
	if err != nil {
		return "[]"
	}
	return string(b)
}

// AccountJSON 返回当前账号 JSON（没有则为空串）。存下来下次导入即可免注册。
func (e *Engine) AccountJSON() string {
	if wb := e.warpBackendOf(); wb != nil {
		return wb.AccountJSON()
	}
	return ""
}

// SocksAddr 返回隧道自带的本地 SOCKS5 监听地址（未连接时为空）。
func (e *Engine) SocksAddr() string {
	if wb := e.warpBackendOf(); wb != nil {
		return wb.SocksAddr()
	}
	return ""
}

// setBackend installs the tunnel implementation. Called once at startup by the
// Android backend itself (same package); the scaffold's default refuses to
// connect with ErrNotWired. Unexported for the reason on tunnelBackend.
func (e *Engine) setBackend(b tunnelBackend) {
	e.mu.Lock()
	e.backend = b
	e.mu.Unlock()
}

// SetLogSink installs the Kotlin log callback.
func (e *Engine) SetLogSink(sink LogSink) { e.sess.setSink(sink) }

// SetTunFD hands the file descriptor of the tun device that Android's
// VpnService already created to the engine.
//
// This is the one thing the warpscout engine cannot do for itself: VpnService
// owns the interface and gives the app a fully configured fd, while
// amneziawg-go ships tun_darwin/tun_linux/tun_windows but no tun_android. The
// Android backend therefore wraps *this* fd as its tun.Device instead of
// asking the kernel for a new interface (see docs/porting-analysis.md, P1).
func (e *Engine) SetTunFD(fd int) {
	e.mu.Lock()
	e.tunFD = fd
	backend := e.backend
	e.mu.Unlock()
	if wb, ok := backend.(*warpBackend); ok {
		wb.SetTunFD(fd)
	}
	e.sess.logf("[engine] tun fd = %d", fd)
}

// SetVPNState tells the engine whether the Android system VPN is up. The UI
// shows it, and a tunnel is never reported as usable while it is false.
func (e *Engine) SetVPNState(up bool) {
	e.sess.setVPN(up)
}

// SetProtector installs the socket excluder. Must be called before Connect, and
// must stay installed for the whole session: every new socket the tunnel opens
// needs it.
func (e *Engine) SetProtector(p Protector) {
	if p == nil {
		warp.SetProtector(nil)
		subout.SetSocketHook(nil)
		return
	}
	warp.SetProtector(protectorFunc(func(fd int) bool { return p.Protect(fd) }))
	subout.SetSocketHook(warp.ProtectControl)
	e.sess.logf("[engine] socket protector 已安装（含 mihomo 内核出站保护）")
}

// protectorFunc adapts the bound interface to the package-internal one without
// exporting anything else to gomobile.
type protectorFunc func(fd int) bool

func (f protectorFunc) Protect(fd int) bool { return f(fd) }

// ProbeLocalJSON reports the address the internet currently sees for this phone,
// as {"ok":true,"ip":"...","country":"XX"}.
//
// It blocks for up to a few seconds, so Kotlin must call it off the UI thread.
// The disconnected home screen shows this as "your IP": it is the same probe the
// exit readout uses, so the two numbers are always comparable.
func (e *Engine) ProbeLocalJSON() string {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ip, country, ok := warp.ProbeNetwork(ctx, 8*time.Second)
	if !ok {
		return `{"ok":false}`
	}
	b, err := json.Marshal(map[string]any{"ok": true, "ip": ip, "country": country})
	if err != nil {
		return `{"ok":false}`
	}
	return string(b)
}

// SetTimeout sets the per-endpoint handshake timeout in seconds (0 = default).
// Comes from the settings screen's "connection timeout".
func (e *Engine) SetTimeout(sec int) {
	if wb := e.warpBackendOf(); wb != nil {
		wb.SetTimeout(sec)
	}
}

// MTU reports the device MTU the engine will use. The VpnService.Builder must
// set the same value: a tun whose MTU disagrees with what the device expects
// makes the kernel hand up packets the tunnel then has to fragment or drop.
func (e *Engine) MTU() int { return defaultMTU }

const defaultMTU = 1280

// TunFD reports the fd installed by SetTunFD (0 when there is none).
func (e *Engine) TunFD() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.tunFD
}

// VersionString reports the engine build.
func (e *Engine) VersionString() string { return Version }

// dataCounters reads the tun device's cumulative byte counters.
func (e *Engine) dataCounters() (uint64, uint64) {
	e.mu.Lock()
	backend := e.backend
	e.mu.Unlock()
	if wb, ok := backend.(*warpBackend); ok {
		// 订阅出口的数据面在 mihomo 里（它直接读写 tun fd），引擎 Session 的
		// 计数器恒为 0。先问内核的 /connections，有数就用它 —— 否则首页的
		// 上下行速率永远是 0 B/s，健康守护也判断不了「数据是否在流动」。
		// 必须限定会话是订阅出口：缓存定时刷新也会起一个临时内核，普通连接
		// 时读它的 /connections 会把首页速率写成刷新任务的流量。
		//
		// **出口叠加时是否能用内核读数，取决于出口住在哪一侧**：
		//
		//   · 赛风 / 老 OpenVPN（自研包泵）：mihomo 只是**前置 SOCKS**，
		//     /connections 记的是「出口 → 前置」这段加密隧道，既不是手机上
		//     真实的上下行，也会在出口已经断流时继续有数字 —— 拿它当读数比
		//     显示 0 更糟：界面看着正常、看门狗也以为数据在流动。这类会话的
		//     计数由 Session.Counters() 从 tun 网卡统计里读（warp/tunstat.go）。
		//
		//   · 原生 OpenVPN 出口（0.2.92）：出口**就是 mihomo 的一个出站**，
		//     数据全程在内核里，/connections 记的正是用户真实的上下行 ——
		//     这时它就是唯一（也是最好的）读数来源。
		kind := wb.SubEgressKind()
		nativeEgress := kind == "openvpn" && wb.NativeEgressActive()
		// **不能用 `Egress == "sub"` 限定**（0.2.99）。
		//
		// 那条限定是为「缓存刷新会起临时内核」加的，但它把 WARP 模式 + 原生
		// OpenVPN 出口挡在了门外：那条会话的 Egress 是 "openvpn"，于是读数
		// 回落到 Session.Counters()，而 netstack 模式没有 tun 设备计数器
		// （wgTunnel.byteCounter 为 nil）→ 恒 0 → 36 秒后判「零流量」→
		// 看门狗把一条健康的隧道断开重连（0.2.98 真机 4 次）。
		//
		// 原生出口的判据用 nativeEgress 就够了：它同时要求 kind == "openvpn"
		// 和「内核在跑」，临时内核（kind 为空）不会命中。
		if nativeEgress || (e.sess.snapshot().Egress == "sub" && kind == "") {
			if tx, rx := wb.SubExitTraffic(); tx > 0 || rx > 0 {
				return tx, rx
			}
		}
		return wb.Counters()
	}
	return 0, 0
}

// startStats samples the data plane while a session is up: bytes in and out for
// the throughput readout, plus one round trip through the tunnel for the latency.
//
// The desktop client read these from mihomo's REST API (/traffic,
// /proxies/WARP/delay). There is no mihomo on Android, so the numbers come from
// the tun device itself - which is the better source anyway: it counts what the
// phone really sent, not what a proxy says it forwarded.
func (e *Engine) startStats() {
	e.mu.Lock()
	if e.statsStop != nil {
		e.mu.Unlock()
		return
	}
	stop := make(chan struct{})
	e.statsStop = stop
	// Latency is only meaningful with the system VPN up: without it the request
	// never enters the tunnel and we would be measuring the phone's own uplink
	// while labelling it "connection latency".
	throughVPN := e.tunFD > 0
	// 还有第二个必要条件：本进程的 socket 要真的被系统路由进 tun。
	//
	// 订阅模式（进程内 mihomo 必须直连节点）会把自身包名排除出 VPN，此时
	// ProbeLatency 走的是物理网卡 —— 墙内直连 1.1.1.1 必超时，连续 5 次后
	// 就会把一条**正常**的隧道标成「出口已不可达」，看门狗随即断开重连。
	// 判据放在 warp 包里（源地址 == tun 本机地址），不用猜设置。
	hostProbe := throughVPN && warp.HostStackProbeInTunnel()
	e.mu.Unlock()
	if throughVPN && !hostProbe {
		e.sess.logf("[engine] 本进程的 socket 不进隧道（排除自身/分流未覆盖）：延迟探测不参与健康判断，只用隧道流量")
	}

	// 探测参数。判「出口不可达」必须慢、且必须有旁证，否则会把「刚连上还在
	// 预热」「探测包被丢」写成断线 —— 现场就是这样：连上 6s 就报不可达，而
	// 界面延迟还有数值、上网也正常。三条约束缺一不可：
	//   1) 连上后先静默 probeGrace，别在隧道还没热的时候下结论；
	//   2) 单次超时给到 5s（移动网络 + 隧道，3s 太紧）；
	//   3) 只要 tun 还在进出字节（flowed），探测失败就不计数 —— 那是探测包
	//      被丢（DNS/ICMP/端口被拦都会这样），不是隧道死了。
	const (
		probeTimeout   = 5 * time.Second
		probeGrace     = 12 * time.Second
		probeFailLimit = 5
		probeFlowSlack = 512
		// 出口模式（赛风 / OpenVPN）的「零流量多久算死」。
		//
		// 出口模式下**没有任何隧道内探针**可用，唯一能用的判据就是「tun 上有没有
		// 字节在走」。而「零流量」本身不等于死：用户挂着不动、只发 ping 的健康
		// 隧道也是零流量。所以这个阈值必须足够长，只用来兜住「数据面彻底不响」：
		//   · 配置里 keepalive 10s，服务端在健康时会持续回 ping；
		//   · 但**我们只看 tun 上的字节**，keepalive 是加密通道内的，tun 上看不到；
		//   · 用户连上后不打开网页的那段时间同样是零流量。
		// 真机上「连上就断」的故障在 1s 内就会被 DataPlaneFailReason 抓住，
		// 这条只是兜底，不参与快速响应。
		//
		// 0.2.110：30s → 90s。真机 2026-12-03 23:10 日志里，OpenVPN 出口刚
		// 起来（695ms 开始转发）、用户还没打开任何网页，30s 一到就被这条兜底
		// 判死 —— 日志 line 724「出口长时间无数据，自动重连（第 1 次）」，
		// 然后重连、再 30s 再断，就是用户说的「断开自动连接、断开自动连接」。
		// 30s 只够「连上 → 看首页」，不够「连上 → 用户想好要点什么」。
		egressIdleLimit = 90 * time.Second
		// 出口模式真实探测的节奏与判死门槛（对齐电脑版：healthFailLimit=3）。
		//
		// 电脑版每 3 次采样判一次、连续 3 次失败才 repair；这里用「每 8 秒探测
		// 一次、连续 3 次失败判死」，也就是最坏 24 秒发现真死 —— 与电脑版同量级，
		// 而比「一次 EOF 就重连」稳得多。
		//
		// 0.2.110：单次探测 6s → 10s。上游只有 5 Mbps（真机 23:10 那条 WARP）
		// 时，经 OpenVPN 出口的一条**冷启动 HTTPS**在 6s 内根本走不完 TLS，
		// 于是健康出口被连续判超时。探测慢一点没有代价（每 8s 一次、3 次才判死），
		// 误杀一条正常出口的代价却是整条隧道重连。
		egressProbeEvery     = 8 * time.Second
		egressProbeTimeout   = 10 * time.Second
		egressProbeFailLimit = 3
		// tun 上一直有数据在流时，连续失败要持续这么久才判死（0.2.108）。
		//
		// 24s 的判死阈值适合「连上了什么都不通」，不适合「用户正在测速」：
		// 探测是单条冷启动 HTTPS，压满带宽时 6s 内几乎不可能完成。真机
		// 2026-12-03 17:12/17:13 两次都是这样被误杀的。60s 让 15–30s 的
		// 测速窗口整个落在宽限期内，而真死的出口仍在 1 分钟内被发现。
		egressFlowKillGrace = 60 * time.Second
		// 数据面失败回执要连续出现几轮才判死。
		//
		// statsInterval = 2s，2 轮 = 最多 4 秒发现真死 —— 用户感知仍然是「很快」，
		// 但一次瞬时 EOF 不会立刻拆掉一条好隧道（0.2.89 就是一次就断）。
		dataPlaneConfirmTicks = 2
	)
	started := time.Now()
	go func() {
		ticker := time.NewTicker(statsInterval)
		defer ticker.Stop()
		var lastTx, lastRx uint64
		var lastAt time.Time
		var latency int64
		// 连续探测失败计数 / 是否已经就这次故障写过日志（只在状态翻转时写一行，
		// 免得日志被刷屏）。
		var probeFails int
		var probeWarned bool
		// 采样器只属于「已连接」会话。历史上有过取消竞态留下的野采样器
		//（Disconnect 早已 stopStats，它却刚被 startStats 拉起，没人再关），
		// 会一直误报 needRecover。连续几轮发现会话不在 connected 就自行退出。
		var idleTicks int
		// 订阅出口的真实延迟来自 mihomo 的 /delay（经节点请求），节流到 5 秒一次。
		var lastDelayAt time.Time
		var lastDelay int64
		// 数据面通道失败只写一次日志（每 2 秒写一遍会刷屏，而这是确定状态）。
		var dataPlaneWarned bool
		// 数据面失败回执的连续轮数：确认两轮（≈4 秒）才重连，避开瞬时 EOF。
		var dataPlaneFails int
		// 出口模式的零流量兜底计时：最近一次「tun 上有字节」的时刻、
		// 当前叠加的出口类型，以及这次零流量是否已经报过（只写一行日志）。
		noFlowSince := started
		egressKind := e.subEgressKindNow()
		var egressIdleWarned bool
		// 「读不到字节计数」只提示一次，避免每轮刷屏。
		var countersUntrustedWarned bool
		// 「这个出口的零流量不能当死亡证据」只提示一次（0.2.97）。
		var egressIdleVerdictWarned bool
		// 出口模式真实探测的状态（对齐电脑版 judgeHealth 的语义）。
		var lastEgressProbeAt time.Time
		var egressProbeFails int
		var egressProbeWarned bool
		// 有流量时「连续失败」的起点：判死要按时长复核，见下面的说明。
		var egressProbeFailSince time.Time
		var lastEgressIP string
		for {
			select {
			case <-stop:
				// 断开后清零：界面上「共 0 B」才是真的没在传，留着上次会话的
				// 累计值会让人以为还在跑。
				e.sess.setStats(0, 0, 0, 0, 0)
				return
			case <-ticker.C:
			}
			if e.sess.snapshot().State != StateConnected {
				idleTicks++
				if idleTicks >= 3 {
					e.mu.Lock()
					if e.statsStop == stop {
						e.statsStop = nil
					}
					e.mu.Unlock()
					e.sess.setStats(0, 0, 0, 0, 0)
					return
				}
				continue
			}
			idleTicks = 0
			tx, rx := e.dataCounters()
			now := time.Now()
			var up, down int64
			if !lastAt.IsZero() {
				if secs := now.Sub(lastAt).Seconds(); secs > 0 {
					up = int64(float64(tx-lastTx) / secs)
					down = int64(float64(rx-lastRx) / secs)
				}
			}
			// 这一轮里数据面有没有真的动过（两个方向都算）。
			flowed := (tx-lastTx)+(rx-lastRx) > probeFlowSlack
			lastTx, lastRx, lastAt = tx, rx, now

			// 出口模式的**真实数据面探测**（对齐电脑版 checkDataPlane）。
			//
			// 下面那条「零流量」只是兜底：它分不清「出口死了」和「用户没在用它」。
			// 这条走 mixed-port 发一次真实请求，直接问「现在能不能出网」。
			//
			// 判定语义照抄电脑版 judgeHealth：**一次成功清零全部失败**，
			// 连续 egressProbeFailLimit 次才判死。单个 EOF、一次 DNS 抖动、
			// 一次慢响应都不该拆掉一条其实健康的隧道 —— 这正是电脑版不反复
			// 断线的原因，而 Android 之前只要数据面报一次错就立刻重连。
			if egressKind != "" && now.Sub(started) >= probeGrace {
				if now.Sub(lastEgressProbeAt) >= egressProbeEvery {
					lastEgressProbeAt = now
					if ip, ok := e.probeEgressHealth(egressProbeTimeout); ok {
						if ip != "" {
							lastEgressIP = ip
						}
						egressProbeFails = 0
						egressProbeFailSince = time.Time{}
						if egressProbeWarned {
							egressProbeWarned = false
							e.sess.logf("[engine] 出口数据面探测恢复（出口 %s）", lastEgressIP)
							e.sess.clearNeedsRecover()
						}
					} else {
						egressProbeFails++
						// 判死要区分「真的死了」和「正在被大流量挤住」。
						//
						// 0.2.106 的写法是「有流量就清零」，结果真死了的出口
						// （ICMP 洪泛顶着字节计数）永远判不死 —— 用户看到界面
						// 「已连接 3 分钟」却打不开任何网页。
						//
						// 0.2.107 改成「有流量也只准免责 limit-1 次」，又矫枉过正：
						// 真机 2026-12-03 17:12 与 17:13 两次都是**用户正在跑
						// Speedtest（4 Mbps）**时，探测连续 3 次超时 → 判「出口
						// 已不可达」→ 看门狗断开重连。而这条链路上「单条冷启动
						// TLS 常常十几秒才回来」是 warp/tunnel.go 414–422 行早就
						// 写下的事实，所以探测在有负载时必然超时。
						//
						// 现在按**时长**复核：tun 上有数据在流时，连续失败必须
						// 持续满 egressFlowKillGrace（60s）才判死 —— 测速一般
						// 15–30s 就结束；没有流量时仍按 3 次（≈24s）立刻判死，
						// 那才是「连上了却什么都不通」的形态。
						if !flowed {
							egressProbeFailSince = time.Time{}
						} else if egressProbeFailSince.IsZero() {
							egressProbeFailSince = now
						}
						if egressProbeFails >= egressProbeFailLimit &&
							(!flowed || now.Sub(egressProbeFailSince) >= egressFlowKillGrace) {
							if !egressProbeWarned {
								egressProbeWarned = true
								note := "tun 无流量"
								if flowed {
									note = fmt.Sprintf("tun 一直在传数据，但探测连续失败已持续 %.0fs",
										now.Sub(egressProbeFailSince).Seconds())
								}
								e.sess.logf("[engine] 出口数据面连续 %d 次探测失败（经 mixed-port 的真实请求，%s）："+
									"出口已不可达", egressProbeFails, note)
							}
							e.sess.markNeedsRecover()
						}
					}
				}
			}

			// 出口模式（赛风 / OpenVPN）的**兜底判死**：长时间零流量。
			//
			// 为什么要有这一条：出口模式下 hostProbe 恒为 false（进程被
			// addDisallowedApplication 排除，HostStackProbeInTunnel 为假），
			// 下面那段「隧道连败 probeFailLimit 次」的健康判定**整段被跳过**。
			// 于是出口模式唯一的判据只有 DataPlaneFailReason 那条失败回执，
			// 而它依赖泵自己报错 —— 泵如果静默卡在 ReadIPPacket 上，就一个
			// 信号都没有（这正是 0.2.89 之前「日志静止」的成因）。
			//
			// **只对叠加出口生效**（SubEgressKind != ""）：纯节点订阅模式下
			// hostProbe 也可能为 false，但那条链路有 mihomo 自己的健康检查与
			// rankSubExit 兜着，不需要也不该由这里判死 —— 否则会把一条正常
			// 空闲的纯节点会话误杀。
			//
			// 判据取「连续 egressIdleLimit 无流量」：
			//   · 不用宿主探针：出口模式下它走物理网卡直连，不可信；
			//   · 不用 SubExitDelay：那测的是**前置订阅节点**，出口断流它照样正常，
			//     拿它当出口健康判据会把死出口判成活（假阴性）；
			//   · 阈值 30s：配置里 keepalive 10s，健康隧道每 10s 至少一次往返，
			//     30s 一个字节都没有才说明数据面真的不响了。
			if flowed {
				// 有字节在走就重置计时：用户挂着不动也会被保活刷到，不会误判。
				// **必须先重置再判断**，否则「这一轮刚好有流量」也会被上一条
				// 计时戳判死。
				noFlowSince = now
				egressIdleWarned = false
			} else if egressKind != "" && now.Sub(noFlowSince) >= egressIdleLimit {
				// **判死之前必须先证明「读数本身是可信的」**（0.2.95）。
				//
				// 这是 2026-11-30 真机「订阅模式 + 赛风：上下行都没数据、选了新加坡
				// 节点后自动断开重连了几次」的直接根因：Psiphon 自己结束时报
				// received=32082945（32 MB，数据明明在走），而我们的计数器读到 0
				// （网卡统计在 Android 上读不到），于是这里判「30 秒零流量」→
				// markNeedsRecover → 看门狗断开重连。用户主观感受是「能上网但自己
				// 断了重连」，日志里则是一场谋杀现场。
				//
				// 判据：出口自己报过字节（liveBytes ok）才允许用它判死。
				// 读不到读数时宁可不断 —— 「漏判一条真死」的代价是一次手动重连，
				// 「误杀一条健康隧道」的代价是用户正用着就断网，后者糟糕得多。
				if !e.countersTrustworthy() {
					if !countersUntrustedWarned {
						countersUntrustedWarned = true
						e.sess.logf("[engine] 出口读不到字节计数（网卡统计不可用）：" +
							"本次不按「零流量」判死，避免误杀正在工作的出口")
					}
				} else if !e.egressIdleVerdictUsable() {
					// **读数可信不等于「能拿它当判死依据」**（0.2.97）。
					//
					// 这是「订阅模式 + 赛风：选了新加坡节点，用着用着自己断开重连
					// 一次」的第二个成因，和上面那条不是一回事：
					//
					//   · 上面那条讲「读不到」—— 计数器恒 0，读数不可信；
					//   · 这条讲「读得到，但它天然就是 0」—— 读数**准**，只是
					//     它数的东西在空闲时本来就是零。
					//
					// 赛风的 BytesTransferred 数的是 packet tunnel 上的**载荷字节**
					// （tunnel-core 的 recentBytesSent/Swap），而它的 SSH/OSSH 保活
					// 走的是隧道自己的控制通道，一个载荷字节都不产生。所以：
					//
					//	用户挂着不动（看首页、刷微信不动、锁屏）→ 载荷恒 0
					//	→ 30 秒后这里判「保活也没有回包」→ markNeedsRecover
					//	→ 看门狗 [vpn] 出口长时间无数据，自动重连（第 1 次）
					//
					// 注意日志里那句「保活也没有回包」对赛风是**错的**：保活正常，
					// 只是它不进这个计数器。原生 OpenVPN 出站同理 —— 它的载体由
					// mihomo 自己保活/重连（见 DataPlaneFailReason 的 nativeEgress
					// 分支为什么刻意不返回失败回执）。
					//
					// 这两种出口的空闲不能当死亡证据，交给真实探测
					// （probeEgressHealth，经出口发一次真请求）判。
					if !egressIdleVerdictWarned {
						egressIdleVerdictWarned = true
						e.sess.logf("[engine] 出口 %s 的字节计数只统计载荷、不含保活："+
							"「零流量」不作为判死依据（改为依赖真实探测）", egressKind)
					}
				} else {
					if !egressIdleWarned {
						egressIdleWarned = true
						// 把判据一起打出来：这一行下次再出现时，能直接看出是
						// 「出口类型判错」还是「读数来源不对」，不用再猜一轮。
						native := false
						if wb := e.warpBackendOf(); wb != nil {
							native = wb.NativeEgressActive()
						}
						e.sess.logf("[engine] 出口模式 %d 秒内 tun 上零流量（保活也没有回包）："+
							"判定出口数据面已死（kind=%s，原生出口=%v）",
							int(now.Sub(noFlowSince)/time.Second), egressKind, native)
					}
					e.sess.markNeedsRecover()
				}
			}
			if nk := e.subEgressKindNow(); nk != egressKind {
				// 出口换了/关掉了：计时重新起算，别拿上一条出口的空闲时间去判新的。
				egressKind = nk
				noFlowSince = now
				egressIdleWarned = false
			}

			// **数据面确定失败时立刻请求重连**，不等探测连败。
			//
			// 这条判定覆盖两种出口，现象完全一样（已连接、上下行 0、网页全打不开）：
			//
			//   · 赛风：tunnel-core 拨 tun@psiphon.ca 那条承载通道失败后永不重试，
			//     getChannel() 永久阻塞（2026-11-28 真机）。
			//   · OpenVPN：包泵退了或对端静默（本地 socket 不报错、ReadIPPacket
			//     永远阻塞），保活 ping 写进内核也"成功"（2026-11-29 真机）。
			//     这条以前完全没有检测手段 —— 用户看到的正是「日志静止不动」。
			//
			// 失败回执一定出现在「已连接之后」（两条通道都是懒触发的），连接阶段
			// 抓不到。拿到回执基本就是坏了 —— 但**不能一次就断**（2026-11-29
			// 用户反馈「反复跳节点」的直接来源）。
			//
			// 为什么不能立刻重连：回执可能是**瞬时**的。一次 EOF 也许只是前置
			// 节点瞬断，下一个请求就会建新连接。电脑版判死要连续 3 次
			// （health.go 的 healthFailLimit=3），而 0.2.89 这里是「拿到回执立刻
			// markNeedsRecover」→ 看门狗马上断开重连 → 用户看到「不到 1 分钟就
			// 跳一次节点」。
			//
			// 改成「先记一次、下一轮确认」：数据面真死了的话回执会一直在，
			// 最多再过 2 秒就走到重连 —— 对用户依然是「很快」，但不会因为一次
			// 抖动白断一条好隧道。
			if e.sess.snapshot().State == StateConnected {
				backend := e.backend
				if wb, ok := backend.(*warpBackend); ok {
					if reason := wb.DataPlaneFailReason(); reason != "" {
						if !dataPlaneWarned {
							dataPlaneWarned = true
							e.sess.logf("[engine] 出口数据面已失效：%s", reason)
							e.sess.logf("[engine] 会话仍是「已连接」但 tun 上的包没有出口通道 —— " +
								"这就是「上下行 0、网页全打不开、日志静止」，下一轮采样确认后重连")
						}
						dataPlaneFails++
						if dataPlaneFails >= dataPlaneConfirmTicks {
							e.sess.markNeedsRecover()
						}
					} else {
						// 回执消失了：刚才那次是瞬时的，不要再用它触发重连。
						dataPlaneFails = 0
					}
				}
			}

			// ---- 延迟显示：与 hostProbe 解耦（0.2.95）----
			//
			// **这是「首页延迟一直显示测量中」的根因**（2026-11-30 真机，订阅模式 +
			// OpenVPN 出口，两次连接、日本与韩国节点、从开始到结束没有一个数值）。
			//
			// 出口模式下 hostProbe 恒为 false：进程被 addDisallowedApplication
			// 排除出 VPN，HostStackProbeInTunnel() 为假（日志第 711 行写得很清楚：
			// 「本进程的 socket 不进隧道…延迟探测不参与健康判断」）。而延迟测量
			// 整段被 `if hostProbe && …` 包住 → 一次都没跑 → latencyMS 永远 0
			// → 首页 pingLabel 落到 else 分支显示「测量中…」。
			//
			// 但订阅出口的延迟**本来就不走宿主栈**：它问的是 mihomo 的
			// `/proxies/<组>/delay`，由内核经节点发一次真实 HTTP 请求。
			// 这条路和 hostProbe 毫无关系，把它一起挡掉纯粹是条件写太宽。
			//
			// 所以拆成两段：
			//   · 这一段只负责「显示用的延迟」，只看「是不是订阅出口」；
			//   · 下面那段保留原 hostProbe 条件，那是**健康判据**，不能放宽
			//     （宿主探针在出口模式下不可信，见 probeEgressHealth 的注释）。
			if now.Sub(started) >= probeGrace {
				subExit := subout.Running() && e.sess.snapshot().Egress == "sub"
				// 出口模式（赛风 / OpenVPN 叠加）：延迟必须经出口自己测，
				// 与 hostProbe 无关。判据取 SubEgressKind（"psiphon"/"openvpn"），
				// 它在两种模式下都会被设置 —— 订阅模式和 WARP 模式都走这里。
				egressNow := e.subEgressKindNow()
				if subExit {
					// 节流 5 秒：/delay 与拨 SOCKS 都是真实往返，2 秒一次纯属浪费。
					if now.Sub(lastDelayAt) >= 5*time.Second {
						lastDelayAt = now
						// 不在这里清零 lastDelay：测不通时留着上一次的值，
						// 否则首页会在「有个数」和「测量中」之间来回跳。
						if wb := e.warpBackendOf(); wb != nil {
							if d, dok := wb.SubEgressLatency(); dok {
								lastDelay = d
							}
						}
					}
					if lastDelay > 0 {
						latency = lastDelay
					}
				} else if egressNow != "" {
					// 叠加了出口但 Egress 不是 "sub"（订阅 + 赛风就是这一支：
					// setEgress(res.Egress) 把 Egress 写成 "psiphon"）。
					//
					// **不能加 hostProbe 条件**：出口延迟走的是 127.0.0.1 上的
					// 出口 SOCKS，本进程一定能连，与「进程是否被路由进 tun」
					// 毫无关系。加了就会和 0.2.94 一样整段被挡掉（真机里
					// 订阅 + 赛风「没有延迟」、订阅 + OpenVPN「一直测量中」）。
					if now.Sub(lastDelayAt) >= 5*time.Second {
						lastDelayAt = now
						if wb := e.warpBackendOf(); wb != nil {
							if d, dok := wb.SubEgressLatency(); dok {
								lastDelay = d
							}
						}
					}
					if lastDelay > 0 {
						latency = lastDelay
					}
				} else if hostProbe {
					// 普通隧道（WARP / 纯节点）：走隧道内的一次往返。
					if ms, mok := warp.ProbeLatency(context.Background(), probeTimeout); mok {
						latency = ms
					}
				}
			}

			if hostProbe && now.Sub(started) >= probeGrace {
				var ms int64
				var ok bool
				// 订阅出口下本地 TCP 探针会在 mihomo 上得到 1-2ms 的假延迟（真机
				// 日志首页显示 1/2），改问内核的真实节点延迟。
				// 必须同时确认会话是订阅出口：缓存定时刷新也会起临时内核。
				// 数值直接复用上面那段的 lastDelay，不在这里再拨一次
				// （连拨两次只会让两次读数互相对不上）。
				if subout.Running() && e.sess.snapshot().Egress == "sub" {
					ms, ok = lastDelay, lastDelay > 0
				} else {
					ms, ok = warp.ProbeLatency(context.Background(), probeTimeout)
				}
				if ok {
					latency = ms
					probeFails = 0
					if probeWarned {
						probeWarned = false
						e.sess.logf("[engine] 隧道探测恢复")
					}
					// 隧道自己缓过来了：撤掉「等重连」标记，别让看门狗白断开一次。
					e.sess.clearNeedsRecover()
				} else if flowed {
					// 探测失败但隧道在传数据：探针被丢，不是出口不可达。
					probeFails = 0
				} else {
					// 「已连接但上不了网」最难查的就是分不清「隧道从没通过」和
					// 「通了一会儿被切断」。连续失败且完全没有数据流动才写一行。
					probeFails++
					if probeFails >= probeFailLimit {
						// 判定为断：清掉延迟，界面上显示「—」，别留一个早就
						// 过期的数字骗人。
						latency = 0
						if !probeWarned {
							probeWarned = true
							e.sess.logf("[engine] 隧道连续 %d 次探测失败且无数据流动：出口已不可达（可能被切断）", probeFails)
						}
						// 只写日志不够：界面会一直显示「已连接」，而实际上一个网页
						// 都打不开（用户实测就是这样，39 分钟零流量）。标记出来，
						// 由 WarpVpnService 的看门狗断开并**换端点**重连。
						e.sess.markNeedsRecover()
					}
				}
			}
			e.sess.setStats(latency, up, down, int64(tx), int64(rx))
		}
	}()
}

func (e *Engine) stopStats() {
	e.mu.Lock()
	stop := e.statsStop
	e.statsStop = nil
	e.mu.Unlock()
	if stop != nil {
		close(stop)
	}
}

// StatusJSON returns the current snapshot as a JSON object. The UI polls this
// (or the engine pushes through LogSink); polling is what makes the Android
// port need no state file.
//
// JSON and not a struct: gobind skips a method whose parameter or return type is
// a Go struct passed by value (it writes "skipped method ... with unsupported
// parameter or return types" into the generated Java and binds nothing), so a
// bound Status() Snapshot would simply not exist on the Kotlin side. Kotlin
// parses this with the platform's org.json - no extra dependency.
func (e *Engine) StatusJSON() (out string) {
	// 返回类型是 string，没有 error 可用：panic 时回一个合法的 JSON，
	// 界面按「异常」显示，进程活着（比整页闪退好得多）。
	defer func() {
		if r := recover(); r != nil {
			e.sess.logf("[engine] StatusJSON 内部错误（已拦住）: %v\n%s", r, debug.Stack())
			out = `{"state":"error","message":"snapshot panic"}`
		}
	}()
	snap := e.sess.snapshot()
	// 本地 SOCKS 的真实监听地址（连接后才有，端口可能是内核临时给的）。
	// 界面靠它显示「正在监听 x.x.x.x:port」，也是局域网共享唯一的可信来源 ——
	// 以前界面只显示设置里填的地址，端口没起来也照显，用户根本没法判断。
	if wb := e.warpBackendOf(); wb != nil {
		snap.Socks = wb.SocksAddr()
	}
	b, err := json.Marshal(snap)
	if err != nil {
		// A Snapshot is all basic types; failing to encode it is not something
		// the UI could act on, so answer with a valid object carrying the state.
		return `{"state":"error","message":"snapshot encode failed"}`
	}
	return string(b)
}

// status is the typed view, for this package and its tests.
func (e *Engine) status() Snapshot { return e.sess.snapshot() }

// Logs returns the in-memory log ring as one string, for the log screen.
func (e *Engine) Logs() (out string) {
	defer func() {
		if r := recover(); r != nil {
			e.sess.logf("[engine] Logs 内部错误（已拦住）: %v", r)
			out = ""
		}
	}()
	return e.sess.logs()
}

// guardPanicErr 把 panic 转成 error，绝不让它穿过 JNI。
//
// 为什么必须做（审计 §4.2 A）：gobind 生成的 Java 方法直接在调用线程上跑 Go 代码，
// Go 的 panic 不会变成 Java 异常 —— 它一路穿过 JNI，进程直接 abort。用户看到的就是
// 「点一下就闪退」，而 crash.log 里只有一条 SIGABRT，没有可读的 Java 栈。
func (e *Engine) guardPanicErr(where string, err *error) {
	if r := recover(); r != nil {
		e.sess.logf("[engine] %s 内部错误（已拦住，没让它穿过 JNI）: %v\n%s", where, r, debug.Stack())
		if err != nil {
			*err = fmt.Errorf("%s 内部错误：%v", where, r)
		}
	}
}

// Connect starts a tunnel and returns immediately: Android's UI thread must not
// block, and a connect can take tens of seconds. Progress arrives through
// StatusJSON() and the LogSink.
//
// Cancellation is a first-class path (unlike the desktop GUI, where a click
// during "connecting" used to be swallowed): Disconnect during connecting moves
// the session to stopping and cancels the attempt.
//
// Every parameter is a basic type on purpose. An earlier signature took a
// Request struct by value and gobind dropped the whole method - it binds struct
// fields as accessors on a generated class but refuses a struct in a method
// signature ("skipped method Engine_.Connect with unsupported parameter or
// return types"), which surfaced as "Unresolved reference 'connect'" in Kotlin.
func (e *Engine) Connect(proto, endpoint string, psiphon, ipv6 bool, mtu int) (err error) {
	defer e.guardPanicErr("Connect", &err)
	req := Request{Proto: proto, Endpoint: endpoint, Psiphon: psiphon, IPv6: ipv6, MTU: mtu}

	// 这是「看门狗判定死亡后自动重连」的那一轮：把刚死掉的端点从「下次优先」缓存
	// 里删掉，否则新一轮还会先试同一个端点 —— 表现就是「不会换断点」。
	if prev := e.sess.snapshot(); prev.NeedRecover {
		if wb := e.warpBackendOf(); wb != nil {
			wb.forgetEndpoint(req.Proto)
		}
		e.sess.logf("[engine] 自动重连：%s 端点 %s 已从优选缓存移除，本轮会用新端点", req.Proto, prev.Endpoint)
	}
	e.sess.clearNeedsRecover()

	e.mu.Lock()
	backend := e.backend
	e.mu.Unlock()

	if backend == nil {
		backend = unwiredBackend{}
		e.sess.logf("[engine] 未安装 Backend，使用占位实现")
	}
	if err := e.sess.transition(StateConnecting, func(s *Snapshot) {
		s.Proto, s.Endpoint, s.Message = req.Proto, req.Endpoint, "连接中…"
		s.ExitIP, s.Country, s.SinceMS = "", "", 0
		// 上一次会话若是 Psiphon/OpenVPN/订阅出口，不在这里清掉的话，新会话
		// 握手期间首页会继续显示上一轮的结论。
		s.Egress = ""
		s.ExitOrg, s.ExitType, s.ExitColo, s.ExitInfoState = "", "", "", ""
	}); err != nil {
		return err
	}

	// 一次连接一个可取消的 context：Disconnect 调它，正在飞的拨号/握手/探测
	// 都会立刻收手，而不是等它自己跑完。
	ctx, cancel := context.WithCancel(context.Background())
	e.mu.Lock()
	e.cancel = cancel
	e.mu.Unlock()

	go func() {
		defer cancel()
		// 这条 goroutine 里 panic = 整个进程 abort（Go 的 panic 无法被 Kotlin 捕获，
		// 只能表现为闪退）。连接路径是最容易踩到「空指针 / 类型断言」的地方，
		// 所以兜住它：失败就干净地转成 error 状态，用户还能重试、日志里也有栈。
		defer func() {
			if r := recover(); r != nil {
				e.sess.logf("[engine] 连接内部错误（已拦住）: %v\n%s", r, debug.Stack())
				_ = backend.Close()
				_ = e.sess.transition(StateError, func(s *Snapshot) {
					s.Message = fmt.Sprintf("内部错误：%v", r)
				})
			}
		}()
		e.sess.logf("[engine] Connect proto=%s endpoint=%s psiphon=%v", req.Proto, req.Endpoint, req.Psiphon)
		// 记下起点：用户反馈「以前十几秒、这次好几分钟」，必须有阶段耗时才能判断
		// 慢在基础端点扫描还是 OpenVPN 中继握手（0.2.106 doc 7.6 挂着的那个问题）。
		connectStarted := time.Now()
		e.sess.logf("%s", fdDiag("连接开始"))
		res, err := backend.Connect(ctx, req, func(msg string) { e.sess.logf("[tunnel] %s", msg) })
		e.sess.logf("%s 耗时=%.1fs",
			fdDiag(fmt.Sprintf("连接结束（成功=%v）", err == nil)),
			time.Since(connectStarted).Seconds())

		if err != nil {
			// A cancelled connect is an expected outcome, not a failure.
			if ctx.Err() != nil {
				e.sess.logf("[engine] 连接已取消")
				_ = e.sess.transition(StateStopping, func(s *Snapshot) { s.Message = "正在取消…" })
				_ = e.sess.transition(StateIdle, func(s *Snapshot) { s.Message = "未连接" })
				return
			}
			e.sess.logf("[engine] 连接失败: %v", err)
			_ = e.sess.transition(StateError, func(s *Snapshot) { s.Message = err.Error() })
			return
		}

		// cancelled 以前是「Connect 返回瞬间采样的一个布尔值」，取消若发生在采样之后
		// 就会漏判：Disconnect 已经把状态经 stopping 收成 idle，这里却照样 setExit +
		// startStats + 打印「已连接」，制造一个没人停的看门狗采样器（真机日志里
		// `状态 idle 不能转到 connected` 与 `已连接，出口 …` 相邻出现）。
		// 现在实时查 ctx 与状态机，任何一步不对就丢弃这次结果。
		if ctx.Err() != nil || e.sess.snapshot().State != StateConnecting {
			e.sess.logf("[engine] 连接结果到达时会话已结束，丢弃结果并回收隧道（不再标记已连接）")
			_ = backend.Close()
			return
		}

		e.sess.setExit(req.Proto, res.Endpoint, res.ExitIP, res.Country)
		e.sess.setEgress(res.Egress)
		if err := e.sess.transition(StateConnected, nil); err != nil {
			// 状态机拒绝就必须整条作废：绝不继续 startStats / 报已连接。
			e.sess.logf("[engine] %v；本次连接结果作废", err)
			e.sess.clearExit()
			_ = backend.Close()
			return
		}
		e.startStats()
		// 普通连接也补一份运营商/线路类型：首页只在拿到 org/type 时显示那一行。
		// IP/属地仍以隧道自己的 /meta 探测为准，这里不覆盖。
		e.sess.setExitInfo(res.ExitIP, res.Country, "", "", "", "ok")
		e.sess.logf("[engine] 已连接，出口 %s (%s)", res.ExitIP, res.Country)
		go e.fetchExitMeta(0)
		// 一次性诊断：量「用户真正在用的那条路」（系统 tun）能跑多快，每进程一次。
		//
		// 0.2.107 真机的数字对不上：App 内 4 流上游 ≈4194 KB/s，用户 Speedtest
		// 只有 4 Mbps（≈500 KB/s）；同一次纯 WARP 会话里用户只有 100 KB/s，
		// 日志里连一条速度数字都没有（fd 模式不做测速）。差 8 倍的两种可能
		// ——端点慢、还是我们这段转发慢——只有这一行能分开，见 diag_system.go。
		go warp.DiagSystemTunnelSpeed(context.Background(), func(s string) {
			e.sess.logf("[engine] %s", s)
		})
		// 大陆路由表只给「绕过大陆」用，且缓存过期才拉。必须放在**连上之后**：
		// fd 模式下这个请求会被系统路由进 tun，也就是「用当前隧道拉」——
		// 被墙的网络里这是唯一能拿到数据源的路径（见 cnroutes.go）。
		if wb := e.warpBackendOf(); wb != nil && wb.needsCNRoutes() {
			go func() {
				_, _ = wb.refreshCNRoutes(context.Background(), func(s string) {
					e.sess.logf("[engine] %s", s)
				})
			}()
		}
	}()
	return nil
}

// Disconnect tears the tunnel down. Safe to call in any state: from idle it is
// a no-op, from connecting it cancels the attempt.
func (e *Engine) Disconnect() (err error) {
	defer e.guardPanicErr("Disconnect", &err)
	// 断开就把「待重连」和出口附加信息一起清掉：needRecover 是粘滞标记，
	// 不清的话看门狗每 5 秒都会再重连一次（真机日志里 3 次重连叠在一起）。
	e.sess.clearNeedsRecover()
	e.sess.clearExitInfo()
	e.subExitGen.Add(1)
	snap := e.sess.snapshot()
	if snap.State == StateIdle {
		return nil
	}
	// The sampler only makes sense while a session exists; leaving it running
	// would keep probing a tunnel that is on its way down and paint a stale
	// latency back onto the disconnected screen.
	e.stopStats()
	e.mu.Lock()
	backend := e.backend
	cancel := e.cancel
	e.cancel = nil
	e.mu.Unlock()

	if err := e.sess.transition(StateStopping, func(s *Snapshot) { s.Message = "断开中…" }); err != nil {
		// Already stopping or in error: still make sure the resources go.
		e.sess.logf("[engine] Disconnect: %v", err)
	}
	if cancel != nil {
		cancel()
	}
	if backend != nil {
		if err := backend.Close(); err != nil {
			e.sess.logf("[engine] 关闭隧道失败: %v", err)
			_ = e.sess.transition(StateError, func(s *Snapshot) { s.Message = err.Error() })
			return err
		}
		e.sess.logf("%s", fdDiag("断开后"))
	}
	err = e.sess.transition(StateIdle, func(s *Snapshot) {
		s.Message = "未连接"
		s.ExitIP, s.Country, s.SinceMS, s.Proto, s.Endpoint = "", "", 0, "", ""
	})
	if err != nil {
		// Stopping -> Idle is the only legal move here; anything else means a
		// bug worth seeing in the log rather than hiding.
		e.sess.logf("[engine] 状态收敛失败: %v", err)
	}
	return nil
}

// unwiredBackend is the placeholder until the warpscout port lands. It fails
// loudly instead of pretending to connect, so the UI's error path is exercised
// from day one.
type unwiredBackend struct{}

func (unwiredBackend) Connect(context.Context, Request, func(string)) (Result, error) {
	return Result{}, fmt.Errorf("%w", ErrNotWired)
}

func (unwiredBackend) Close() error { return nil }
