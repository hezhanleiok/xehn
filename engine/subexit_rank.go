package engine

import (
	"fmt"
	"sync"
	"time"

	"github.com/xhwarp/android-engine/subout"
)

// 订阅出口的「选最快 + 定时重测 + 节点缓存」。
//
// 端到端验证通过只说明「现在这条隧道能用」，不说明它是最快的那个节点。
// 这里在后台对同国节点做**真实下载测速**，把结果落盘并切到最快的；
// 之后每隔一段时间（默认 10 分钟）重测一次，节点掉线或变慢就顺延。
//
// 测速结果同时用来更新「已测节点缓存」（保存完整配置）—— 下次连接直接
// 只用这批节点，不必再拉订阅。

// subPorts 是一次订阅出口会话的本地端口，测速与重测都靠它。
type subPorts struct {
	api      int
	mixed    int
	group    string
	underlay int
}

// subRankMu 保护下面的运行标记：定时重测是最多一个，换出口/断开时不要叠加。
var (
	subRankMu   sync.Mutex
	subRankStop chan struct{}
)

// saveSubNodeCache 把「测速拿到真实速度」的节点完整配置写进缓存。
//
// 缓存只允许存测过的节点：没有速度的（延迟通但下载失败 / 死节点）一律不进，
// 否则「点击即连」会退化成「连上一个不转发的节点」。
func saveSubNodeCache(country, key string, nodes []map[string]any, ranked []subout.RankResult) int {
	if key == "" || len(ranked) == 0 {
		return 0
	}
	picked, bps := subout.SelectTestedNodes(nodes, ranked, subout.NodeCacheLimit)
	if len(picked) == 0 {
		return 0
	}
	subout.SaveNodes(subout.NodeCache{
		Key:      key,
		Country:  country,
		Source:   "session-rank",
		SavedAt:  time.Now(),
		TestedAt: time.Now(),
		Nodes:    picked,
		Bps:      bps,
	})
	return len(picked)
}

// rankSubExit 在后台按速度选最快并切过去（不阻塞 UI 的「已连接」）。
func (b *warpBackend) rankSubExit(country, cacheKey string, nodes []map[string]any, report func(string)) {
	b.mu.Lock()
	ports := b.subPorts
	b.mu.Unlock()
	if ports == nil {
		return
	}
	names := subNames(nodes)
	if len(names) == 0 {
		return
	}
	ranked, _ := subout.RankNodes(ports.api, ports.mixed, ports.group, names, 15*time.Second)
	if len(ranked) == 0 || ranked[0].Bps <= 0 {
		return
	}
	// **切换前必须验证新节点真的能出 TCP**（2026-11-28 真机「用一下断流」根因）。
	//
	// 用户看到的现象：连上之后用一下就断、谷歌打不开；日志里所有连接都是
	//
	//	[mihomo] [TCP] dial 订阅出口 198.18.0.1:49560 --> ...:443
	//	    error: 104.21.7.133:443 connect error: context deadline exceeded
	//
	// 这个 IP 就是刚被 rankSubExit 切过去的那个节点。RankNodes 的下载测速是
	// 在**切换之后**跑的，测到 Bps>0 只能说明「那一刻、那个方向还能过一点数据」；
	// CDN 前置节点经常是「测速瞬间通、随后 TCP 完全哑掉」（UDP/QUIC 还活着，
	// 所以看起来不是死节点）。直接信 Bps 就切，等于把整条链路交给一个刚断的节点。
	//
	// 这里换一个更硬的判据：切过去之后**再发一次真实 HTTP**，不通就依次往
	// 下一个候选试（最多 3 个）。全部不通就保持在原来的节点上 —— 至少用户
	// 现在这条是通的，别把它换掉。
	switched := false
	for i := 0; i < 3 && i < len(ranked); i++ {
		if ranked[i].Bps <= 0 {
			break
		}
		if err := subout.SwitchGroup(ports.api, ports.group, ranked[i].Name); err != nil {
			continue
		}
		if ok, _ := probeSocksEgress(fmt.Sprintf("127.0.0.1:%d", ports.mixed), 6*time.Second); ok {
			b.clearSubNodeFailed(ranked[i].Name)
			if i > 0 {
				report(fmt.Sprintf("[subout] 前 %d 个候选切过去不通，已改用「%s」", i, ranked[i].Name))
			}
			// **切完必须清理旧连接**：select 组只管新建连接，浏览器 / App 的
			// 旧 TCP 还挂在刚被换掉的那个节点上，不清理就表现为「换了节点
			// 还是打不开网页」，要等连接池自然过期（几十秒）才恢复。
			if err := subout.CloseAllConnections(ports.api); err != nil {
				report(fmt.Sprintf("[subout] 清理旧连接失败（不影响新连接）：%v", err))
			}
			// 把真正能用的那个提到最前，下次连接直接用。
			if i > 0 {
				ranked = append([]subout.RankResult{ranked[i]}, append(ranked[:i], ranked[i+1:]...)...)
			}
			switched = true
			break
		}
		// 测速有速度、切过去却没流量：这是个「准死节点」，记下来别再用它打头。
		b.markSubNodeFailed(ranked[i].Name)
		report(fmt.Sprintf("[subout] 节点「%s」测速有速度但切过去不通（TCP 已哑），换下一个", ranked[i].Name))
	}
	if !switched {
		report("[subout] 候选节点切过去都不通，保留当前节点不切换")
		return
	}
	// 存盘：下次连接直接按这个顺序渲染，第一个就是最快。
	subout.SaveRank(country, ranked)
	// 同时把「测过的完整配置」写进节点缓存：下次连接只用这批节点。
	if n := saveSubNodeCache(country, cacheKey, nodes, ranked); n > 0 {
		report(fmt.Sprintf("[subout] 节点缓存已更新（%d 个已测节点，下次连接直接可用）", n))
	}
}

// keepSubExitFresh 每隔 interval 重测一次，失效或明显变慢就切到更快的。
//
// 控制器不可达（用户断开 / 换出口）时自己退出，不会留下空转的 goroutine。
func (b *warpBackend) keepSubExitFresh(country, cacheKey string, nodes []map[string]any, interval time.Duration) {
	if interval <= 0 {
		interval = 10 * time.Minute
	}
	names := subNames(nodes)
	if len(names) == 0 {
		return
	}

	subRankMu.Lock()
	if subRankStop != nil {
		close(subRankStop) // 旧会话的循环退出
	}
	stop := make(chan struct{})
	subRankStop = stop
	subRankMu.Unlock()

	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		b.mu.Lock()
		ports := b.subPorts
		b.mu.Unlock()
		if ports == nil || !subout.APIAvailable(ports.api) {
			return
		}
		ranked, _ := subout.RankNodes(ports.api, ports.mixed, ports.group, names, 15*time.Second)
		if len(ranked) == 0 || ranked[0].Bps <= 0 {
			continue
		}
		// 与 rankSubExit 同一条约束：测速有速度 ≠ 切过去还能用。
		// 定时重测是最容易踩这个坑的地方 —— 它在一段长会话里反复切，
		// 任何一次切到「测速通、TCP 哑」的节点，用户那边就是突然断流。
		if !b.switchVerified(ports, ranked, 6*time.Second) {
			continue
		}
		subout.SaveRank(country, ranked)
		saveSubNodeCache(country, cacheKey, nodes, ranked)
	}
}

// switchVerified 依次试候选节点，切到第一个「真实 HTTP 能通」的并返回 true。
// 全部不通时返回 false，调用方保持现有节点不动。
//
// 顺带维护「刚断过的节点」名单：切过去发不出流量的节点记一笔，验证通过的
// 撤掉 —— 这样即便本次切换失败，下一次连接也不会再从同一个死节点开始试。
func (b *warpBackend) switchVerified(ports *subPorts, ranked []subout.RankResult, timeout time.Duration) bool {
	mixed := fmt.Sprintf("127.0.0.1:%d", ports.mixed)
	for i := 0; i < 3 && i < len(ranked); i++ {
		if ranked[i].Bps <= 0 {
			return false
		}
		if err := subout.SwitchGroup(ports.api, ports.group, ranked[i].Name); err != nil {
			continue
		}
		if ok, _ := probeSocksEgress(mixed, timeout); ok {
			b.clearSubNodeFailed(ranked[i].Name)
			// 同 rankSubExit：定时重测换完节点也要清理旧连接，否则长会话里
			// 「换到更快的节点」这个动作对已经建立的连接完全无效。
			_ = subout.CloseAllConnections(ports.api)
			return true
		}
		b.markSubNodeFailed(ranked[i].Name)
	}
	return false
}

// subNames 取节点名（测速 API 用名字引用节点）。
func subNames(nodes []map[string]any) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if s, ok := n["name"].(string); ok {
			out = append(out, s)
		}
	}
	return out
}
