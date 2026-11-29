package warp

import (
	"sync/atomic"
)

// tunCounter 是「能报出累计收发字节的 tun 设备」这一能力。
//
// 它存在的原因：数据面有三种形态 —— 系统 VPN 的 fd 设备（fdTunDevice）、进程内
// netstack、以及**交给出口（Psiphon packet tunnel）的 tun fd**。前两者各自能数包，
// 第三种由 psiphonTunCounter 数。计数器按接口取，取不到就当 0（见
// Session.Counters 与首页的上下行速率 / 总量）。桌面版是去读 mihomo 的 /traffic，
// 安卓这边没有 mihomo，只能从设备本身数。
type tunCounter interface {
	Counters() (tx, rx uint64)
}

// psiphonTunCounter 统计「交给 Psiphon packet tunnel 的那个 tun fd」的字节数。
//
// 为什么需要它（2026-11-28 真机「赛风出口已连接但首页上下行一直是 0」）：
//
//	订阅模式 + 赛风的数据路径是「系统 tun ← Psiphon ← 订阅节点」。
//	Session.tn 是 WARP netstack，这条路根本没有它（tn == nil），
//	Session.ovpn 也没有 —— 于是 Session.Counters() 一路 return 0，
//	首页显示「已连接、上下行 0 B/s」，健康守护也判断不了「数据在流动」。
//
// 计数口径与其它出口一致：tx = 手机发出的字节（CPU 侧写进 tun 的包），
// rx = 手机收到的字节（从 tun 读出的包）。
//
// 为什么不让 Psiphon 自己报：packet_metrics 与 TotalBytesTransferred 都只在
// **会话结束**时输出（common/tun/tun.go 的 Stop 里 checkpoint），拿不到实时速率。
type psiphonTunCounter struct {
	tx atomic.Uint64
	rx atomic.Uint64
}

func (c *psiphonTunCounter) AddTx(n int) { c.tx.Add(uint64(n)) }
func (c *psiphonTunCounter) AddRx(n int) { c.rx.Add(uint64(n)) }

func (c *psiphonTunCounter) Counters() (tx, rx uint64) {
	return c.tx.Load(), c.rx.Load()
}
