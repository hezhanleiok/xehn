package warp

import (
	"os"
	"strings"
	"testing"
)

// mux 的物理读侧失败必须在错误里标明来源。
//
// 背景（真实踩过的坑）：PacketMux.write 一开头就 `currentError()`，命中时返回
// 的是**已经存下来的 closeErr**。而 closeErr 有两个写入者 —— 物理读协程
// （closeWithReadError）和写侧自己的 ctx 取消/主动 Close（closeWithError）。
// 日志里只看到一个裸 `EOF`，无法区分「对端把流关了」和「我们自己关的」，
// 于是整轮排查被引到 SOCKS 出口质量上，方向完全错。
//
// 这里扫源码而不是跑行为：openvpn 包是上游 vendored 的，没有测试桩能把
// 物理读协程的 io 失败注入进去；字符串锚点足够防止有人把标注删掉。
func TestPacketMuxReadErrorIsLabelled(t *testing.T) {
	data, err := os.ReadFile("../third_party/mihomo/openvpn/mux.go")
	if err != nil {
		t.Fatalf("读不到 mux.go：%v", err)
	}
	src := string(data)

	if !strings.Contains(src, "物理读侧先失败") {
		t.Fatal("mux.go 的 Run() 没有把读侧来源标进错误里 —— " +
			"日志里又会只剩一个裸 EOF，无法区分是谁先动手")
	}

	// 标注必须仍然走 closeWithReadError（带 drainReads=true），
	// 换成 closeWithError 会改变「先投递已入队包」的语义。
	if !strings.Contains(src, "m.closeWithReadError(fmt.Errorf(") {
		t.Fatal("Run() 的读失败分支不再是 closeWithReadError —— " +
			"drainReads 语义会变，已入队的包会被丢掉")
	}
}
