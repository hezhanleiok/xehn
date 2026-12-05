package engine

import (
	"bytes"
	"fmt"
	"os"
	"runtime"
	"runtime/pprof"
	"strings"
)

// fdCount 数 /proc/self/fd 下的条目数。Android 上读不到时返回 -1。
//
// 为什么需要：真机日志里出现过 `socket: too many open files` 与「连接成功但
// 网页打不开」同时出现 —— 这是 fd 被榨干的典型表现（新 socket 建不起来，DNS
// 解析失败，OpenVPN 读到 EOF）。进程内数一遍，比外部 `adb shell ls /proc/pid/fd`
// （非 root 读不到）可靠得多。
func fdCount() int {
	d, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		return -1
	}
	return len(d)
}

// diagBurst 是触发「立刻 dump goroutine 聚合栈」的阈值。
//
// 正常会话几十个 fd、几百个 goroutine。真机实测断开后到过
// `fd=31164 goroutines=30918`（Android 上限 32768）—— 那是 3 万级泄漏，
// 一次就够把进程打死。超过这个数说明**当下就在漏**，不是历史残留，必须留现场。
const diagBurst = 2000

// fdDiag 打一行 fd + goroutine 数。数量进入泄漏量级时，附带 goroutine 聚合栈
// 的 Top N —— 30918 个 goroutine 不可能一个个看，但同一栈会聚合成一个 count 块，
// 头部十几块就能指出泄漏发生在哪个函数。
func fdDiag(tag string) string {
	fds, g := fdCount(), runtime.NumGoroutine()
	head := fmt.Sprintf("[diag] %s fd=%d goroutines=%d", tag, fds, g)
	if fds < diagBurst && g < diagBurst {
		return head
	}
	return head + "\n" + goroutineTop(14)
}

// goroutineTop 取 pprof goroutine profile（debug=0：同一栈聚合成一个 count 块）
// 里 count 最大的前 maxBlocks 块。返回的文本自带分块标记，VpnLog 的 3KB 分块
// 会负责切行，这里只保证每一块完整。
func goroutineTop(maxBlocks int) string {
	p := pprof.Lookup("goroutine")
	if p == nil {
		return "goroutine profile 不可用"
	}
	var buf bytes.Buffer
	// debug=0 的输出形如：
	//   30857 @ 0x... 0x...
	//   # labels: ...
	//   github.com/.../foo()
	//   \t/path/file.go:123 +0x...
	if err := p.WriteTo(&buf, 0); err != nil {
		return "goroutine profile 写出失败: " + err.Error()
	}
	blocks := strings.Split(buf.String(), "\n\n")
	type blk struct {
		count int
		text  string
	}
	all := make([]blk, 0, len(blocks))
	total := 0
	for _, b := range blocks {
		b = strings.TrimSpace(b)
		if b == "" {
			continue
		}
		n := 0
		if i := strings.IndexByte(b, ' '); i > 0 {
			_, _ = fmt.Sscanf(b[:i], "%d", &n)
		}
		total += n
		all = append(all, blk{count: n, text: b})
	}
	// 插入排序即可：聚合后通常几十到几百块。
	for i := 1; i < len(all); i++ {
		for j := i; j > 0 && all[j].count > all[j-1].count; j-- {
			all[j], all[j-1] = all[j-1], all[j]
		}
	}
	var out strings.Builder
	fmt.Fprintf(&out, "goroutine 总数=%d（聚合 %d 种），Top %d：\n", total, len(all), maxBlocks)
	for i, b := range all {
		if i >= maxBlocks {
			break
		}
		out.WriteString(b.text)
		out.WriteString("\n=====\n")
	}
	return out.String()
}
