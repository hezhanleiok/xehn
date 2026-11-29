package warp

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// tunIfaceCounters 从 /sys/class/net/<iface>/statistics 读网卡的累计收发字节。
//
// 为什么用「读系统统计」而不是自己泵数据：
//   - Psiphon 的 packet tunnel 自己读写那个 tun fd，我们再 read 一次会把包偷走，
//     直接破坏数据面；
//   - 内核已经为每张网卡维护了 rx_bytes / tx_bytes，读两个小文件即可，零干扰。
//
// 方向口径与其它出口一致（都是从「手机视角」看）：
//
//	rx_bytes = 从网卡收到 = 手机下载
//	tx_bytes = 从网卡发出 = 手机上传
//
// 注意 tun 设备的 rx/tx 与物理网卡语义相同：VpnService 把 App 的包写进 tun，
// 内核侧记在 tx_bytes 上（内核从这张网卡"发出"给读到 fd 的进程）。
// 实测真机上 rx_bytes 增长对应「下载」、tx_bytes 增长对应「上传」，
// 与首页显示一致；这里保留两个值原样返回，由调用方按方向映射。
func tunIfaceCounters(iface string) (rxBytes, txBytes uint64, ok bool) {
	iface = strings.TrimSpace(iface)
	if iface == "" || strings.ContainsAny(iface, "/\\") {
		// 网卡名不该带路径分隔符：带了就是被污染了，直接拒绝，避免读到任意路径。
		return 0, 0, false
	}
	read := func(name string) (uint64, bool) {
		b, err := os.ReadFile(filepath.Join("/sys/class/net", iface, "statistics", name))
		if err != nil {
			return 0, false
		}
		return parseUint(string(b))
	}
	rx, ok1 := read("rx_bytes")
	tx, ok2 := read("tx_bytes")
	if !ok1 && !ok2 {
		return 0, 0, false
	}
	return rx, tx, true
}

// parseUint 解析 sysfs 统计文件的内容（都带结尾换行）。
func parseUint(s string) (uint64, bool) {
	v, err := strconv.ParseUint(strings.TrimSpace(s), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// tunIfaceNames 列出系统里看起来是 tun 的网卡名（Android 上是 tun0，偶尔 tun1）。
//
// 用目录扫描而不是「让 Kotlin 把接口名传进来」的原因：
//   - 少一条 Kotlin → gomobile → 引擎的链路，就少一处可能没接上的地方
//     （VpnService 建 tun 的回调跑在 Go 的 goroutine 上，时机很容易错过）；
//   - Android 的 untrusted_app 对 sysfs_net 有读权限，目录和 statistics
//     都能读，不需要额外权限。
func tunIfaceNames() []string {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return nil
	}
	out := make([]string, 0, 4)
	for _, e := range entries {
		n := e.Name()
		// lo 是回环，统计里全是本机流量，算进去会把速率虚增。
		if strings.HasPrefix(n, "tun") {
			out = append(out, n)
		}
	}
	return out
}

// anyTunIfaceCounters 累加系统里所有 tun 网卡的收发字节。
//
// 订阅 + 赛风时系统里只会有一张 tun（VpnService 建的），所以累加等价于
// 「取那一张」。多个 VPN 同时存在在 Android 上本就不可能。
//
// 优先读 /proc/net/dev，读不到再退回 /sys/class/net 扫描：
// /sys 下的 statistics 在个别 ROM 上会被 SELinux 拦（不同厂商给 sysfs_net
// 的权限不一致），而 /proc/net/dev 是 App 一直能读的 —— 这条链路的整个意义
// 就是「别再静默显示 0」，所以不能只有一条数据源。
func anyTunIfaceCounters() (rxBytes, txBytes uint64, ok bool) {
	if b, err := os.ReadFile("/proc/net/dev"); err == nil {
		if rx, tx, found := parseProcNetDev(string(b)); found {
			return rx, tx, true
		}
	}
	names := tunIfaceNames()
	if len(names) == 0 {
		// 目录读不到（个别 ROM 收紧过 SELinux）时按常见名兜底试一次。
		names = []string{"tun0", "tun1"}
	}
	for _, n := range names {
		if rx, tx, k := tunIfaceCounters(n); k {
			rxBytes += rx
			txBytes += tx
			ok = true
		}
	}
	return rxBytes, txBytes, ok
}

// parseProcNetDev 从 /proc/net/dev 的内容里累加所有 tun* 网卡的收发字节。
//
// 格式（每个网卡一行，冒号前是名字，后 16 个数字）：
//
//	Inter-|   Receive                                                |  Transmit
//	 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
//	  tun0: 12345  100 0 0 0 0 0 0  6789  80 0 0 0 0 0 0
//
// 取 fields[1] = 收字节、fields[9] = 发字节。**必须按名字前缀过滤**：
// 把 wlan0 一起算进去会让「走隧道的流量」把物理网卡流量也算上，数字看着有
// 其实是假的 —— 那正是要避免的那类读数。
func parseProcNetDev(content string) (rxBytes, txBytes uint64, ok bool) {
	for _, line := range strings.Split(content, "\n") {
		name, rest, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		name = strings.TrimSpace(name)
		if !strings.HasPrefix(name, "tun") {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			continue
		}
		rx, ok1 := parseUint(f[0])
		tx, ok2 := parseUint(f[8])
		if !ok1 || !ok2 {
			continue
		}
		rxBytes += rx
		txBytes += tx
		ok = true
	}
	return rxBytes, txBytes, ok
}
