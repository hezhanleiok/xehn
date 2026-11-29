package warp

import (
	"os"
	"strings"
	"testing"
)

// TestTunIfaceCountersRejectsBadNames 覆盖「网卡名被污染」的情况。
//
// tunIfaceCounters 会拿名字去拼 /sys/class/net/<name>/statistics/... 的路径，
// 名字里带 "/" 或 ".." 就能读到任意系统文件。这些名字必须直接判假，
// 而且不能因为读不到就 panic。
func TestTunIfaceCountersRejectsBadNames(t *testing.T) {
	bad := []string{
		"",
		"   ",
		"../../etc/passwd",
		"tun0/../../shadow",
		`tun0\..\..\x`,
		"tun0\n",
	}
	for _, name := range bad {
		if _, _, ok := tunIfaceCounters(name); ok {
			t.Fatalf("tunIfaceCounters(%q) 应该返回 false，实际 true", name)
		}
	}
}

// TestTunIfaceCountersUnknownIface 不存在的网卡名不该报错，只报「没数据」。
//
// 采样器每 2 秒调一次，任何 error 冒出去都会污染日志。
func TestTunIfaceCountersUnknownIface(t *testing.T) {
	if _, _, ok := tunIfaceCounters("tun-definitely-not-here-9999"); ok {
		t.Fatal("不存在的网卡不该返回 ok")
	}
}

// TestTunIfaceNamesOnlyTun 目录扫描只收 tun 前缀。
//
// 把 lo 或 wlan0 也算进去会让「赛风上下行」把本机回环和物理网卡流量一起算上，
// 数字看着有、其实是假的 —— 这正是要避免的那类读数。
func TestTunIfaceNamesOnlyTun(t *testing.T) {
	names := tunIfaceNames()
	for _, n := range names {
		if !strings.HasPrefix(n, "tun") {
			t.Fatalf("tunIfaceNames 返回了非 tun 网卡 %q", n)
		}
	}
	// 测试机（Linux/WSL）上通常没有 tun；有则必须能在 statistics 里读到。
	// 这里不断言「一定为空」，只保证不 panic、名字干净。
	if len(names) > 0 {
		t.Logf("本机 tun 网卡：%v", names)
	}
}

// TestAnyTunIfaceCountersNeverPanics 目录读不到 / 没有 tun 时返回 false 而不是崩。
func TestAnyTunIfaceCountersNeverPanics(t *testing.T) {
	rx, tx, ok := anyTunIfaceCounters()
	if ok {
		t.Logf("本机读到了 tun 统计：rx=%d tx=%d", rx, tx)
		return
	}
	if rx != 0 || tx != 0 {
		t.Fatalf("ok=false 时不该带出数字，得到 rx=%d tx=%d", rx, tx)
	}
}

// TestPsiphonTunIfaceCachesAfterDataPlane 覆盖「缓存只在通道建好后固化」。
//
// 建 tun 之前的一次探测如果被缓存成空串，整个会话的上下行就会一直是 0 ——
// 这正是要修的那个 bug 的另一种写法，所以专门钉住。
func TestPsiphonTunIfaceCachesAfterDataPlane(t *testing.T) {
	p := newPsiphonExit("")
	// 数据面没就绪：允许返回空，但**不能**把空值固化。
	_ = p.tunIfaceForCounters()
	if v := p.tunIface.Load(); v != nil {
		t.Fatalf("通道未建好时不该缓存网卡名，却缓存了 %q", *v)
	}
	// 通道就绪之后才允许固化（有 tun 才固化为名字，没有则固化为空）。
	p.dataPlaneFlag.Store(1)
	got := p.tunIfaceForCounters()
	if v := p.tunIface.Load(); v == nil {
		t.Fatal("通道就绪后应该缓存探测结果（哪怕是空串）")
	} else if *v != got {
		t.Fatalf("缓存值与返回值不一致：缓存 %q，返回 %q", *v, got)
	}
	// 第二次必须直接命中缓存，不再扫目录。
	if second := p.tunIfaceForCounters(); second != got {
		t.Fatalf("第二次调用应与缓存一致：%q != %q", second, got)
	}
}

// TestTunIfaceCountersReadsSyntheticStats 用真实文件验证解析逻辑（不依赖真机）。
//
// 直接把 /sys 路径换掉是不行的（函数里写死了），所以这里造一个同名目录结构
// 在临时目录下，验证的是「读 - 去空白 - ParseUint」这段在遇到
// 真实 sysfs 内容（带换行）时不会失败。
func TestTunIfaceCountersParsesTrailingNewline(t *testing.T) {
	dir := t.TempDir()
	statDir := dir + "/statistics"
	if err := os.MkdirAll(statDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// sysfs 的统计文件都带结尾换行，这是真实形态。
	if err := os.WriteFile(statDir+"/rx_bytes", []byte("123456\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(statDir+"/tx_bytes", []byte("7890\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// 复用同一段解析：读 dir 而不是 /sys/class/net/<iface>。
	readOne := func(name string) (uint64, bool) {
		b, err := os.ReadFile(statDir + "/" + name)
		if err != nil {
			return 0, false
		}
		return parseUint(string(b))
	}
	rx, ok := readOne("rx_bytes")
	if !ok || rx != 123456 {
		t.Fatalf("rx_bytes 解析错误：%d ok=%v", rx, ok)
	}
	tx, ok := readOne("tx_bytes")
	if !ok || tx != 7890 {
		t.Fatalf("tx_bytes 解析错误：%d ok=%v", tx, ok)
	}
}
