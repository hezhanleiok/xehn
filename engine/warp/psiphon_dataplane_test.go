package warp

import (
	"context"
	"strings"
	"testing"
	"time"
)

// noticeJSON 拼一条 tunnel-core 形状的 notice。
func noticeJSON(kind, data string) string {
	return `{"noticeType":"` + kind + `","data":` + data + `,"timestamp":"2026-11-28T10:55:35Z"}`
}

// TestWaitDataPlaneSkipsWithoutPacketTunnel 确认「没把 tun fd 交给 Psiphon」时
// 不去等一条根本不存在的通道 —— 否则地区刷新 / 出口测速那几条路会凭空多等 20s。
func TestWaitDataPlaneSkipsWithoutPacketTunnel(t *testing.T) {
	ex := newPsiphonExit("")
	ex.packetTunnel = false
	start := time.Now()
	if err := ex.waitDataPlane(context.Background(), 5*time.Second); err != nil {
		t.Fatalf("非 packet tunnel 模式不应报错：%v", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("非 packet tunnel 模式不应等待，实际等了 %s", d)
	}
}

// TestWaitDataPlaneSucceedsOnEstablishedChannel 是「真机那次能上网」的形态：
// DialPacketTunnelChannel 成功，notice 里带 "DialPacketTunnelChannel: established channel"。
func TestWaitDataPlaneSucceedsOnEstablishedChannel(t *testing.T) {
	ex := newPsiphonExit("")
	ex.packetTunnel = true
	go func() {
		time.Sleep(50 * time.Millisecond)
		ex.handleNotice(noticeJSON("Info", `{"message":"DialPacketTunnelChannel: established channel"}`), nil)
	}()
	if err := ex.waitDataPlane(context.Background(), 3*time.Second); err != nil {
		t.Fatalf("通道已建立却被判失败：%v", err)
	}
	if !ex.dataPlaneNow() {
		t.Fatal("dataPlaneNow 应为 true")
	}
}

// TestWaitDataPlaneFailsFastOnDialFailure 是 2026-11-28 真机那条日志的形态：
//
//	Psiphon Warning: dial packet tunnel channel failed: ...#678: EOF
//
// 在它之前隧道、SOCKS、出口验证全都「正常」。这里要求**立刻**判失败，
// 而不是傻等满 20s —— tunnel-core 自己不会重试，等下去没有意义。
func TestWaitDataPlaneFailsFastOnDialFailure(t *testing.T) {
	ex := newPsiphonExit("")
	ex.packetTunnel = true
	go func() {
		time.Sleep(30 * time.Millisecond)
		ex.handleNotice(noticeJSON("Warning",
			`{"message":"dial packet tunnel channel failed: psiphon.(*Tunnel).DialPacketTunnelChannel#605: EOF"}`), nil)
	}()
	start := time.Now()
	err := ex.waitDataPlane(context.Background(), 10*time.Second)
	if err == nil {
		t.Fatal("通道拨号失败必须报错，否则会报「已连接、上下行 0」")
	}
	if !strings.Contains(err.Error(), "数据面") {
		t.Fatalf("错误信息应说明是数据面问题，得到：%v", err)
	}
	// 必须远早于超时返回：tunnel-core 不会自己重拨，多等纯属浪费连接预算。
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("应在收到失败回执后立刻返回，实际等了 %s", d)
	}
}

// TestWaitDataPlaneNoNoticeIsNotFailure 钉住「连接阶段没回执不算失败」。
//
// 这条**推翻了我最初的写法**，也是本轮最重要的一条：DialPacketTunnelChannel
// 是懒触发的（有包要发才去拨），连接阶段通常一个包都没发，成功回执根本不会来。
// 真机日志里两次健康会话（订阅+赛风 SG、WARP+赛风 GB）全程没有这条回执；
// 唯一那条失败回执出现在 `connecting -> connected` 之后，是用户开网页时才拨的。
//
// 所以「等满窗口没有回执」必须放行。按老写法（没回执=失败）会把健康会话判死，
// 再重试三次，等于把「慢」换成「根本连不上」——比原来的 bug 更严重。
func TestWaitDataPlaneNoNoticeIsNotFailure(t *testing.T) {
	ex := newPsiphonExit("")
	ex.packetTunnel = true
	start := time.Now()
	if err := ex.waitDataPlane(context.Background(), 300*time.Millisecond); err != nil {
		t.Fatalf("没有回执时不该判失败（通道是懒触发的）：%v", err)
	}
	// 也不能因为「等不到」就白等到窗口结束 —— 连接阶段用的是 timeout=0。
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("不应久等，实际等了 %s", d)
	}
}

// TestWaitDataPlaneZeroTimeoutChecksOnlyCurrentState 覆盖连接阶段的实际用法。
//
// timeout=0 = 只把**已经异步到达的失败回执**转成错误，绝不等待。
// 这条同时守住「健康的会话不会因为没回执而变慢」。
func TestWaitDataPlaneZeroTimeoutChecksOnlyCurrentState(t *testing.T) {
	// 无回执：立刻通过。
	clean := newPsiphonExit("")
	clean.packetTunnel = true
	start := time.Now()
	if err := clean.waitDataPlane(context.Background(), 0); err != nil {
		t.Fatalf("无回执应立即通过，得到：%v", err)
	}
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("timeout=0 不该等待，实际等了 %s", d)
	}

	// 已有失败回执：立刻判死。
	bad := newPsiphonExit("")
	bad.packetTunnel = true
	msg := "psiphon.(*Tunnel).dialChannel.func2#678: EOF"
	bad.dataPlaneErr.Store(&msg)
	if err := bad.waitDataPlane(context.Background(), 0); err == nil {
		t.Fatal("已有失败回执时必须报错，否则会报「已连接、上下行 0」")
	} else if !strings.Contains(err.Error(), "数据面") {
		t.Fatalf("错误信息应说明是数据面问题，得到：%v", err)
	}

	// 已有成功回执：通过。
	good := newPsiphonExit("")
	good.packetTunnel = true
	good.dataPlaneFlag.Store(1)
	if err := good.waitDataPlane(context.Background(), 0); err != nil {
		t.Fatalf("通道已建立却判失败：%v", err)
	}
}

// TestWaitDataPlaneRespectsContextCancel 确认断开连接能立刻打断等待。
func TestWaitDataPlaneRespectsContextCancel(t *testing.T) {
	ex := newPsiphonExit("")
	ex.packetTunnel = true
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	if err := ex.waitDataPlane(ctx, 10*time.Second); err == nil {
		t.Fatal("取消后必须返回错误")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("取消应立即生效，实际等了 %s", d)
	}
}

// TestResetDataPlaneClearsAllCriteria 确认重建 controller 之前判据被清干净。
//
// 不清的话新一轮会被上一轮的失败回执立刻判死（或反过来被当成已就绪），
// 两种都是「重试形同虚设」。
func TestResetDataPlaneClearsAllCriteria(t *testing.T) {
	ex := newPsiphonExit("US")
	ex.packetTunnel = true
	ex.socksPort.Store(1234)
	ex.readyFlag.Store(1)
	ex.dataPlaneFlag.Store(1)
	msg := "boom"
	ex.dataPlaneErr.Store(&msg)
	ex.regionErr.Store(&msg)

	ex.resetDataPlane()

	if ex.socksPort.Load() != 0 || ex.readyNow() || ex.dataPlaneNow() {
		t.Fatalf("判据没清干净：socks=%d ready=%v data=%v",
			ex.socksPort.Load(), ex.readyNow(), ex.dataPlaneNow())
	}
	if ex.dataPlaneError() != "" || ex.regionErrNow() != "" {
		t.Fatalf("错误态没清干净：dataPlaneErr=%q regionErr=%q",
			ex.dataPlaneError(), ex.regionErrNow())
	}
}

// TestReadyRequiresBothSocksAndTunnel 守住「就绪」的定义。
//
// 只听 SOCKS 端口会得到一个「端口开着、每个请求都被丢弃」的假成功 ——
// 这是出口读数最容易骗人的形态，历史上真出过。
func TestReadyRequiresBothSocksAndTunnel(t *testing.T) {
	ex := newPsiphonExit("")
	ex.socksPort.Store(8080)
	if ex.readyNow() {
		t.Fatal("只有 SOCKS 端口、没有隧道时不能算就绪")
	}
	ex.readyFlag.Store(1)
	if !ex.readyNow() {
		t.Fatal("端口与隧道都在时应当就绪")
	}
	ex.socksPort.Store(0)
	if ex.readyNow() {
		t.Fatal("没有 SOCKS 端口时不能算就绪")
	}
}
