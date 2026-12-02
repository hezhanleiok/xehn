package warp_test

// wwarp（WARP-in-WARP）的实网验证（0.2.101）。
//
// 桌面只能复现**netstack 那一半**：内层也用进程内 netstack，不碰系统 tun。
// 但它足以回答一个关键问题 —— 「嵌套本身能不能过数据面」：
//
//	通过  → 嵌套链路没问题，手机上的失败出在 fd 模式那一段
//	        （宿主栈 → 系统 tun → 内层设备 → bind）
//	不通过 → 嵌套链路本身有问题（外层载体 / MTU / 内层 bind）
//
// 默认跳过，跑法：
//
//	XEHN_LIVE_WWARP=1 go test ./warp/ -run TestLiveWWarpNetstack -v
//
// 会现注册一台 WARP 设备（写进临时目录），不需要手机。

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/xhwarp/android-engine/warp"
)

func TestLiveWWarpNetstack(t *testing.T) {
	if os.Getenv("XEHN_LIVE_WWARP") == "" {
		t.Skip("设置 XEHN_LIVE_WWARP=1 才跑（会注册设备并占用一分钟）")
	}
	dir := t.TempDir()
	warp.Apply(warp.Config{
		TunFD:          0, // netstack：内层也走进程内 netstack
		MTU:            1280,
		OuterCredsPath: filepath.Join(dir, "outer.json"),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Second)
	defer cancel()

	slowButUsable := false
	report := func(m string) {
		if strings.Contains(m, "判为可用") {
			slowButUsable = true
		}
		t.Logf("[warp] %s", m)
	}
	if _, err := warp.LoadOrRegisterAccount(ctx, filepath.Join(dir, "acct.json"), "", report); err != nil {
		t.Fatalf("账号注册失败（本机网络到不了 Cloudflare？）: %v", err)
	}
	s, err := warp.Dial(ctx, warp.Options{
		Proto:         "wwarp",
		InnerProto:    "wg",
		ThroughProto:  "wg",
		Budget:        90 * time.Second,
		VerifyTimeout: 8 * time.Second,
		Report:        report,
	})
	if err != nil {
		t.Fatalf("wwarp 失败: %v", err)
	}
	defer s.Close()
	t.Logf("wwarp 已连接：出口 %s (%s) endpoint=%s", s.ExitIP, s.Country, s.Endpoint)
	if s.ExitIP == "" {
		// 引擎自己的策略：TCP 通了但 HTTPS 没在预算内跑完时「判为可用、不给出口 IP」。
		// 这属于端点偏慢，不是链路不通 —— 换一个端点通常会拿到 IP（实测两次：
		// 一次 10.7s 拿到 104.28.245.204，一次 14.6s 走的是这条兜底）。
		if slowButUsable {
			t.Skip("端点偏慢：TCP 通、HTTPS 未在预算内完成（引擎判为可用但不给 IP）")
		}
		t.Fatal("连上了但没拿到出口 IP，且引擎没有给出「偏慢」的解释：数据面可能没真通")
	}
}
