package engine

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// Session states, as strings so gomobile can hand them straight to Kotlin and
// the UI can switch on them without a mapping table.
const (
	StateIdle       = "idle"
	StateConnecting = "connecting"
	StateConnected  = "connected"
	StateStopping   = "stopping"
	StateError      = "error"
)

// Snapshot is everything the UI needs to render one frame of the session. It is
// deliberately plain data: the Kotlin side copies it into Compose state and
// never holds a reference into Go.
//
// It reaches Kotlin as JSON (Engine.StatusJSON) rather than as a bound object,
// because gobind silently skips any method that takes or returns a struct by
// value - see the note on Engine.Connect.
type Snapshot struct {
	State    string `json:"state"`
	Proto    string `json:"proto"`
	Endpoint string `json:"endpoint"`
	ExitIP   string `json:"exitIP"`
	Country  string `json:"country"`
	Message  string `json:"message"`
	SinceMS  int64  `json:"sinceMS"`
	UptimeMS int64  `json:"uptimeMS"`

	// Data-plane facts the home screen shows next to the exit. They come from
	// the tun device itself, not from a proxy's statistics API (the desktop
	// client read them from mihomo's /traffic - there is no mihomo here).
	LatencyMS int64 `json:"latencyMS"`
	UpBps     int64 `json:"upBps"`
	DownBps   int64 `json:"downBps"`
	UpBytes   int64 `json:"upBytes"`
	DownBytes int64 `json:"downBytes"`

	// VPN is true only while the Android system VPN is really established. The
	// app must never say "connected" without it: a tunnel that nothing routes
	// into is indistinguishable from a broken one, which is exactly how this
	// looked before the VpnService path existed.
	VPN bool `json:"vpn"`

	// Egress 是最终出口的种类："" = 就是基础协议自己，psiphon / openvpn = 叠了
	// 第二跳。首页据此把协议标签显示成 "AWG·Psiphon" / "AWG·OpenVPN"。
	Egress string `json:"egress"`

	// NeedRecover 表示「这个会话已经判定为死掉，等上层断开重连」。
	//
	// 引擎自己不做重连：tun 是 Kotlin 那边的 VpnService 建的，重连必须由它
	// 重新 establish。这里只把判断结果写进快照，由 WarpVpnService 的看门狗执行
	// 「断开 → 换端点 → 重连」。界面看到它就该提示正在重连。
	NeedRecover bool `json:"needRecover"`

	// Socks 是本地 SOCKS5 的真实监听地址（"" = 没开）。只在 StatusJSON 里填充：
	// 端口可能是内核临时分配的，界面必须读这个值，不能自己拼设置里的地址。
	Socks string `json:"socks,omitempty"`

	// 出口附加信息。订阅出口的数据面由 mihomo 接管，不经过 Engine.Connect，
	// 以前连上之后 ExitIP 一直是空字符串，首页就永远显示「获取中…」。
	// 连接成功后经 mixed-port 查询真实出口（IP / 属地 / 运营商 / 机房或家宽），
	// 由 Engine 的出口信息任务异步写进这里；ExitInfoState 区分「还在查 / 查到了 /
	// 查不到」，让界面能给出明确状态而不是一直转圈。
	ExitOrg       string `json:"exitOrg"`
	ExitType      string `json:"exitType"`
	ExitColo      string `json:"exitColo"`
	ExitInfoState string `json:"exitInfoState"` // "" | pending | ok | failed
}

// session is the one piece of state the engine owns. It replaces the Windows
// client's "state.json + cross-process pid lease" model: on Android there is a
// single process, so a mutex is the whole concurrency story (see
// docs/porting-analysis.md, section 5).
type session struct {
	mu      sync.Mutex
	snap    Snapshot
	log     []string
	logSink LogSink
}

// logRingMax 控制进程内 Go 日志缓冲容量（完整日志按滚动上限落盘在 VpnLog）。
const logRingMax = 500

func newSession() *session {
	return &session{snap: Snapshot{State: StateIdle, Message: "未连接"}}
}

func (s *session) snapshot() Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.snap
	if out.SinceMS > 0 && out.State == StateConnected {
		out.UptimeMS = time.Since(time.UnixMilli(out.SinceMS)).Milliseconds()
	}
	return out
}

// transition moves the session and refuses the moves that would hide a bug:
// a stale goroutine from an abandoned connect must not be able to push the UI
// back into "connected" after the user already disconnected.
func (s *session) transition(to string, apply func(*Snapshot)) error {
	s.mu.Lock()
	from := s.snap.State
	if !canTransition(from, to) {
		s.mu.Unlock()
		return fmt.Errorf("session: 状态 %s 不能转到 %s", from, to)
	}
	s.snap.State = to
	if apply != nil {
		apply(&s.snap)
	}
	s.mu.Unlock()
	s.logf("[session] %s -> %s", from, to)
	return nil
}

// canTransition is the state machine. stopping may be entered from connecting
// because a user can cancel a connect, which is exactly what the Windows GUI
// could not do until the button click was wired to a per-connect context.
func canTransition(from, to string) bool {
	switch from {
	case StateIdle:
		return to == StateConnecting
	case StateConnecting:
		return to == StateConnected || to == StateStopping || to == StateError
	case StateConnected:
		return to == StateStopping || to == StateError
	case StateStopping:
		return to == StateIdle || to == StateError
	case StateError:
		// error → stopping：连接失败后用户点「断开」，或者上层收尾（换节点前
		// 先把这一轮关掉）。以前这里是 false，Disconnect 会写一行
		// `Disconnect: session: 状态 error 不能转到 stopping` —— 功能上能过
		// （随后 error → idle），但日志里那一行看着像 bug，每次失败都刷一条。
		return to == StateConnecting || to == StateIdle || to == StateStopping
	}
	return false
}

func (s *session) setExit(proto, endpoint, exitIP, country string) {
	s.mu.Lock()
	s.snap.Proto, s.snap.Endpoint, s.snap.ExitIP, s.snap.Country = proto, endpoint, exitIP, country
	s.snap.SinceMS = time.Now().UnixMilli()
	s.snap.Message = "已连接"
	s.mu.Unlock()
}

// setEgress records which second hop terminates the session ("" = none).
func (s *session) setEgress(kind string) {
	s.mu.Lock()
	s.snap.Egress = kind
	s.mu.Unlock()
}

// setExitInfo writes the asynchronously probed exit details. It never resets
// SinceMS, so the uptime readout keeps counting.
func (s *session) setExitInfo(ip, country, org, kind, colo, state string) {
	s.mu.Lock()
	if ip != "" {
		s.snap.ExitIP = ip
	}
	if country != "" {
		s.snap.Country = country
	}
	s.snap.ExitOrg = org
	s.snap.ExitType = kind
	s.snap.ExitColo = colo
	s.snap.ExitInfoState = state
	s.mu.Unlock()
}

// setExitMeta 只补出口的附加信息（运营商 / 线路类型 / 边缘节点），不动 IP 与
// 属地：普通连接的 IP 以隧道自己的 /meta 探测为准，这里只是把「机房/商网」补上。
func (s *session) setExitMeta(org, kind, colo string) {
	s.mu.Lock()
	if org != "" {
		s.snap.ExitOrg = org
	}
	if kind != "" {
		s.snap.ExitType = kind
	}
	if colo != "" {
		s.snap.ExitColo = colo
	}
	if s.snap.ExitInfoState == "" || s.snap.ExitInfoState == "pending" {
		s.snap.ExitInfoState = "ok"
	}
	s.mu.Unlock()
}

// clearExitInfo drops the previous session's exit details so they cannot be
// displayed next to a new tunnel.
func (s *session) clearExitInfo() {
	s.mu.Lock()
	s.snap.ExitOrg, s.snap.ExitType, s.snap.ExitColo = "", "", ""
	s.snap.ExitInfoState = ""
	s.mu.Unlock()
}

// setExitInfoState only flips the probe status (pending/ok/failed).
func (s *session) setExitInfoState(state string) {
	s.mu.Lock()
	s.snap.ExitInfoState = state
	s.mu.Unlock()
}

// clearExit drops a connect result that must not be published (e.g. the state
// machine refused the transition to connected because the user cancelled).
func (s *session) clearExit() {
	s.mu.Lock()
	s.snap.ExitIP, s.snap.Country, s.snap.SinceMS = "", "", 0
	s.snap.Message = "未连接"
	s.snap.Egress = ""
	s.mu.Unlock()
}

func (s *session) setMessage(msg string) {
	s.mu.Lock()
	s.snap.Message = msg
	s.mu.Unlock()
}

// setStats records the sampler's latest numbers. Called every couple of seconds
// while connected, so it must stay cheap and never block the UI.
func (s *session) setStats(latencyMS, upBps, downBps, upBytes, downBytes int64) {
	s.mu.Lock()
	if latencyMS > 0 {
		s.snap.LatencyMS = latencyMS
	}
	s.snap.UpBps, s.snap.DownBps = upBps, downBps
	s.snap.UpBytes, s.snap.DownBytes = upBytes, downBytes
	s.mu.Unlock()
}

// setVPN records whether the system VPN is up. Kept separate from the session
// state machine on purpose: the state machine tracks the tunnel, this tracks
// the phone, and the UI needs both to tell "connected" from "connected and
// actually carrying this phone's traffic".
func (s *session) setVPN(up bool) {
	s.mu.Lock()
	s.snap.VPN = up
	s.mu.Unlock()
}

// markNeedsRecover 标记「会话已死，等上层重连」。
func (s *session) markNeedsRecover() {
	s.mu.Lock()
	s.snap.NeedRecover = true
	s.mu.Unlock()
}

// clearNeedsRecover 撤掉上面的标记（隧道自己恢复了，或者新一次连接开始了）。
func (s *session) clearNeedsRecover() {
	s.mu.Lock()
	s.snap.NeedRecover = false
	s.mu.Unlock()
}

// setSink installs the log callback the Kotlin service uses to push lines into
// the notification or a log screen. Written from the UI thread while the engine
// goroutine may be logging, hence the mutex.
func (s *session) setSink(sink LogSink) {
	s.mu.Lock()
	s.logSink = sink
	s.mu.Unlock()
}

// logf records one line and forwards it. It never blocks the caller on the
// sink: a slow Kotlin callback must not stall tunnel setup.
func (s *session) logf(format string, args ...any) {
	line := fmt.Sprintf(format, args...)
	s.mu.Lock()
	s.log = append(s.log, line)
	if n := len(s.log); n > logRingMax {
		s.log = s.log[n-logRingMax:]
	}
	sink := s.logSink
	s.mu.Unlock()
	if sink != nil {
		sink.OnLog(line)
	}
}

func (s *session) logs() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.log, "\n")
}
