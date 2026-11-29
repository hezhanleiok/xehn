package warp

import (
	"os"
	"strings"
	"testing"
	"time"
)

// diagLine 必须给出存活时长、字节数、静默时长三项。
//
// 为什么值得一个用例：这三项是判定「EOF 是谁先动手」的唯一现场证据。
// 之前失败行只写一个 `EOF`，被误读成「写不出去」，整轮排查方向跑到
// SOCKS 出口质量上 —— 有断言，就不会又被简化回一个错误值。
func TestOpenVPNDiagLineHasAllThreeFacts(t *testing.T) {
	e := &openvpnExit{startedAt: time.Now().Add(-42 * time.Second)}
	// 按物理事实赋值：上行=从 tun 读出=rxBytes，下行=写进 tun=txBytes。
	e.rxBytes.Store(1111)
	e.txBytes.Store(2222)

	got := e.diagLine()
	for _, want := range []string{"已存活", "上行 1111 B", "下行 2222 B", "距上次收到包"} {
		if !strings.Contains(got, want) {
			t.Fatalf("diagLine 缺少 %q：%s", want, got)
		}
	}
}

// 零值 openvpnExit 不能 panic、也不能返回空串。
//
// detach 泵（隧道内验证）走的是同一条 startPump，但它的 client/startedAt
// 可能还没就绪；诊断代码在故障路径上，自己崩掉就什么证据都没有了。
func TestOpenVPNDiagLineSurvivesZeroValue(t *testing.T) {
	e := &openvpnExit{}
	got := e.diagLine()
	if got == "" {
		t.Fatal("diagLine 对零值返回空串，故障行里会丢整段信息")
	}
	if !strings.Contains(got, "上行 0 B") {
		t.Fatalf("零值应报 0 字节：%s", got)
	}

	var nilExit *openvpnExit
	if s := nilExit.diagLine(); s == "" {
		t.Fatal("nil 接收者必须返回占位串而不是 panic/空串")
	}
}

// 失败原因必须带上 diagLine：上行写失败、下行读失败两条路径都要。
//
// 只断言「函数体里调用了 diagLine」是因为这两条路径都在 goroutine 里，
// 直接跑需要真实 tun + 客户端；字符串锚点足以防止有人把参数删掉。
func TestOpenVPNFailPathsCarryDiag(t *testing.T) {
	data, err := os.ReadFile("openvpn.go")
	if err != nil {
		t.Fatalf("读不到 openvpn.go：%v", err)
	}
	src := string(data)
	for _, want := range []string{
		"e.diagLine()",
		"与节点的连接已被对端关闭",
		"从节点读包失败（%v；%s）",
	} {
		if !strings.Contains(src, want) {
			t.Fatalf("openvpn.go 里找不到 %q", want)
		}
	}

	// 两条 fmt 串都必须带第二个占位符，否则 diag 传了也不会被打印。
	for _, frag := range []string{
		"mux 已停：%v；%s",
		"从节点读包失败（%v；%s）",
	} {
		if !strings.Contains(src, frag) {
			t.Fatalf("失败原因模板缺 diag 占位符：%q", frag)
		}
	}
}
