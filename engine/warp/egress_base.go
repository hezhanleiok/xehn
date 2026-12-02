package warp

// EgressBase 是「把 WARP 前置渲染成 mihomo 原生出站」所需的全部参数（0.2.104）。
//
// 为什么需要它：电脑版的 WARP+OpenVPN 出口是**一个进程里两条出站**
// （`openvpn` 出站 → `dialer-proxy` → `wireguard` 出站），没有额外一跳；
// 手机端以前是 `openvpn` 出站 → 本地 SOCKS5 → 本引擎的 netstack。
// 真机（xhwarp-log-20261202-195723）同一节点两条路径差 68 倍：
//
//	节点探测（本引擎自己的客户端 → WARP → 节点）  ≈22.5 MB/s
//	出口（mihomo → SOCKS 桥 → netstack → 节点）    ≈329 KB/s
//
// 这个结构就是给「把 WARP 搬进内核」用的：拿到账号参数后，subout 能渲染出
// 与电脑版同构的 `type: wireguard` 出站。
type EgressBase struct {
	PrivateKey    string
	PeerPublicKey string
	Address4      string
	Address6      string

	// AmneziaWG 参数。Jc 为 0 表示按普通 wireguard 渲染。
	//
	// 手机端默认走 awg（明文 wg 在目标网络里常被识别丢弃），所以这几个值
	// 必须跟着账号一起交给内核，否则渲染出来的出站拨不出去。
	Jc   int
	Jmin int
	Jmax int
	I1   string
}

// CurrentEgressBase 返回当前账号对应的 EgressBase。
//
// 第二个返回值为 false 表示账号还没准备好（没注册 / 没有密钥），
// 调用方应回落到原来的 SOCKS 桥。
func CurrentEgressBase() (EgressBase, bool) {
	if warpPrivateKey == "" || warpPublicKey == "" {
		return EgressBase{}, false
	}
	return EgressBase{
		PrivateKey:    warpPrivateKey,
		PeerPublicKey: warpPublicKey,
		Address4:      warpAddress,
		Address6:      warpAddressV6,
		Jc:            awgJc,
		Jmin:          awgJmin,
		Jmax:          awgJmax,
		I1:            awgI1,
	}, true
}
