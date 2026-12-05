package warp

import (
	"os"
	"strings"
)

// protoFallbackAllowed 决定「用户选定的前置协议拨不通时，能不能悄悄换成别的协议」。
//
// **默认禁止（0.2.107 起）**。用户的要求是：
//
//	选哪个协议，OpenVPN / 赛风出口就必须用哪个协议做前置，
//	订阅模式选哪个节点，就必须用哪个节点做前置。
//
// 而在此之前的代码里有四处会静默替换协议（都不是用户的选择）：
//
//	① session.go    masque-h2 建不起来 → 改成 h3 再来一轮；
//	② openvpn.go    orderUnderlayProtos 在用户协议后面无条件追加
//	                awg / wg / masque / masque-h2 —— 用户协议失败就换下一个；
//	③ psiphon.go    上游多流 < 500 KB/s → 拨一条 masque 对比，快就整条换掉。
//	                真机实测这条最伤人：39 Mbps 的 awg 被判「偏慢」后换成了
//	                2 Mbps 的 masque，用户看到的就是「什么协议都只有一两兆」；
//	④ openvpn.go    自研出口的 fallback 直接把 UnderlayProto 改成 hint/masque。
//
// 现在这些替换只在显式打开环境变量时才会发生 —— 它只用于真机 A/B 对照，
// 不是产品行为。
func protoFallbackAllowed() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("XEHN_ALLOW_PROTO_FALLBACK"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// onlyProto 把「按顺序试多个协议」收敛成「只试用户选的那个」。
// pref 为空时按引擎默认（awg），与 protoRunFor 的默认保持一致。
func onlyProto(pref string) []string {
	if strings.TrimSpace(pref) == "" {
		return []string{protoAWG}
	}
	return []string{pref}
}
