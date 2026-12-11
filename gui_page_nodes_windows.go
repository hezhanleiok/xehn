//go:build windows

package main

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/lxn/walk"
)


// subscriptionRows filters and orders the imported proxies. Default is
// measured latency ascending with untested nodes last — the same ordering a
// Clash client shows after a delay test. The top chip switches to name order.
func (u *natUI) subscriptionRows() []ProxySpec {
	out := make([]ProxySpec, 0, len(u.m.set.CustomProxies))
	needle := strings.ToLower(strings.TrimSpace(u.m.nodeSearch))
	for _, p := range u.m.set.CustomProxies {
		// ActiveSub is a view filter: "" shows every subscription, otherwise
		// only the nodes imported from the selected source.
		if u.m.set.ActiveSub != "" && p.SubID != u.m.set.ActiveSub {
			continue
		}
		if !u.nodeRowPasses(p) {
			continue
		}
		if needle != "" && !strings.Contains(strings.ToLower(p.Name+" "+p.Type), needle) {
			continue
		}
		out = append(out, p)
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if u.m.nodeSort == "name" {
			return a.Name < b.Name
		}
		// Delay order mirrors a Clash client: measured nodes ascending, then
		// the ones never tested, then the dead ones — 超时 always sinks to the
		// bottom instead of interleaving with real numbers.
		rank := func(p ProxySpec) int {
			switch {
			case p.DelayMS > 0:
				return 0
			case p.DelayErr:
				return 2
			default:
				return 1
			}
		}
		ra, rb := rank(a), rank(b)
		if ra != rb {
			return ra < rb
		}
		if ra == 0 && a.DelayMS != b.DelayMS {
			return a.DelayMS < b.DelayMS
		}
		return a.Name < b.Name
	})
	return out
}

// clipName keeps a long subscription name inside its card.
func clipName(s string) string {
	r := []rune(s)
	if len(r) <= 24 {
		return s
	}
	return string(r[:23]) + "…"
}

// autoDelayTest runs the latency pass by itself a beat after the node list was
// published. The short delay matters: the rows (and their 未检测 state) must be
// on screen first, then the spinners take over — the same sequence the user
// gets when clicking 延迟测试, minus the click. A running test wins; the import
// that just finished is measured by the next pass instead of fighting it.
func (u *natUI) autoDelayTest() {
	go func() {
		select {
		case <-u.ctx.Done():
			return
		case <-time.After(450 * time.Millisecond):
		}
		u.sync(func() {
			if u.m.connecting || u.m.working {
				return
			}
			u.testSubscriptionDelays()
		})
	}()
}

// testSubscriptionDelays measures every imported proxy with mihomo's own
// /proxies/{name}/delay API. A live subscription session is reused; otherwise
// a throwaway core on private ports is started and stopped around the test.
func (u *natUI) testSubscriptionDelays() {
	if !u.subDelayBusy.CompareAndSwap(false, true) {
		u.addLog(tr("延迟测试正在进行中"), false)
		return
	}
	// Test the subscription in view (ActiveSub), or every node when showing all.
	proxies := make([]ProxySpec, 0, len(u.m.set.CustomProxies))
	for _, p := range u.m.set.CustomProxies {
		if u.m.set.ActiveSub == "" || p.SubID == u.m.set.ActiveSub {
			proxies = append(proxies, p)
		}
	}
	if len(proxies) == 0 {
		u.subDelayBusy.Store(false)
		u.addLog(tr("订阅模式下还没有节点，请用上方按钮导入"), true)
		return
	}
	// Mark every target as "测试中" so the list animates from 未检测 through a
	// spinner to the measured value. Cleared when the results land.
	u.m.subTesting = make(map[string]bool, len(proxies))
	for _, p := range proxies {
		u.m.subTesting[p.Name] = true
	}
	apiPort := 0
	if u.m.connected && u.m.set.ConnMode == "subscription" && u.m.status.APIPort > 0 {
		apiPort = u.m.status.APIPort
	}
	u.addLog(tr("开始延迟测试")+": "+itoa(int64(len(proxies)))+tr(" 个节点"), false)
	u.invalidate()
	go func() {
		defer u.subDelayBusy.Store(false)
		logf := func(s string) { u.sync(func() { u.addLog(s, false) }) }
		var results map[string]int
		var failed map[string]bool
		var countries map[string]string
		var err error
		if apiPort > 0 {
			results, failed = measureProxyDelays(u.ctx, apiPort, proxies, logf)
			// The live core cannot take new per-node listeners, so the country
			// pass gets its own throwaway core — best effort, never fatal.
			countries = geoPass(u.ctx, proxies, results, logf)
		} else {
			rep, rerr := runSubscriptionDelayTest(u.ctx, proxies, logf)
			results, failed, countries, err = rep.MS, rep.Failed, rep.CC, rerr
		}
		u.sync(func() {
			u.m.subTesting = nil
			if err != nil {
				u.addLog(tr("延迟测试失败")+": "+err.Error(), true)
				u.invalidate()
				return
			}
			for i := range u.m.set.CustomProxies {
				p := &u.m.set.CustomProxies[i]
				if d, ok := results[p.Name]; ok {
					p.DelayMS, p.DelayErr = d, false
				} else if failed[p.Name] {
					// Tested and did not answer: the card says 超时 in red,
					// which is different from "not measured yet" (未检测).
					p.DelayMS, p.DelayErr = 0, true
				}
				if cc, ok := countries[p.Name]; ok && cc != "" {
					p.CC = cc
				}
			}
			ok := len(results)
			if u.m.set.SubAutoSelect {
				if best := bestMeasuredProxy(u.m.set.CustomProxies); best != "" {
					u.m.set.ActiveProxy = best
				}
			}
			if serr := saveSettings(u.m.set); serr != nil {
				u.addLog(tr("设置保存失败: ")+serr.Error(), true)
			}
			u.m.subTestAt = time.Now()
			u.m.scroll = 0
			u.addLog(tr("延迟测试完成")+": "+itoa(int64(ok))+"/"+itoa(int64(len(proxies)))+tr(" 个有响应"), false)
			u.invalidate()
		})
	}()
}

// toggleSubAuto switches between manual node picking and always using the
// lowest measured delay. The connect path reads the same flag in settings.go.
func (u *natUI) toggleSubAuto() {
	u.m.set.SubAutoSelect = !u.m.set.SubAutoSelect
	if u.m.set.SubAutoSelect {
		if best := bestMeasuredProxy(u.m.set.CustomProxies); best != "" {
			u.m.set.ActiveProxy = best
			u.addLog(tr("已开启自动选点")+": "+best, false)
		} else {
			u.addLog(tr("已开启自动选点")+" · "+tr("请先做一次延迟测试"), false)
		}
	} else {
		u.addLog(tr("已切换为手动选点"), false)
	}
	if err := saveSettings(u.m.set); err != nil {
		u.addLog(tr("设置保存失败: ")+err.Error(), true)
	}
	u.invalidate()
}

type nodeFilterDef struct{ id, label string }

var nodeSorts = []nodeFilterDef{
	{"latency", "延迟"},
	{"name", "名称"},
}

// visibleNodeRows applies the search box, the filter and the sort to the scan
// cache. Starred endpoints come first for their sort key, because a favourite
// that still needs scrolling for is not a favourite.
func (u *natUI) visibleNodeRows() []cachedEndpoint {
	out := make([]cachedEndpoint, 0, len(u.m.endpoints))
	needle := strings.ToLower(strings.TrimSpace(u.m.nodeSearch))
	for _, ce := range u.m.endpoints {
		cc := ce.NodeISO
		if cc == "" {
			cc = ce.Country
		}
		if !u.nodeRowPassesCC(cc, ce.Working, u.m.set.starred(ce.Endpoint)) {
			continue
		}
		if needle != "" {
			hay := strings.ToLower(strings.Join([]string{
				ce.Endpoint, ce.IP, ce.Country, ce.Colo, ce.NodeCity, ce.NodeISO,
			}, " "))
			if !strings.Contains(hay, needle) {
				continue
			}
		}
		out = append(out, ce)
	}
	less := func(i, j int) bool {
		a, b := out[i], out[j]
		sa, sb := u.m.set.starred(a.Endpoint), u.m.set.starred(b.Endpoint)
		if sa != sb {
			return sa
		}
		if u.m.nodeSort == "name" {
			return a.Endpoint < b.Endpoint
		}
		la, lb := a.TunPingMS, b.TunPingMS
		if la == 0 {
			la = a.EpPingMS
		}
		if lb == 0 {
			lb = b.EpPingMS
		}
		if la == 0 {
			la = 1 << 30
		}
		if lb == 0 {
			lb = 1 << 30
		}
		return la < lb
	}
	sort.SliceStable(out, less)
	return out
}

// ---------------------------------------------------------------------------
// 订阅导入动作
// ---------------------------------------------------------------------------

// isQRImage 按扩展名判断导入文件是否为二维码图片。
func isQRImage(path string) bool {
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".bmp":
		return true
	}
	return false
}

// isSubscriptionURL 判断一段文本是否是单个 http(s) 订阅地址（而非节点链接）。
func isSubscriptionURL(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, "\r\n") {
		return false
	}
	lo := strings.ToLower(s)
	return strings.HasPrefix(lo, "http://") || strings.HasPrefix(lo, "https://")
}

// parseSubscriptionContent 把一段订阅内容解析成节点：单个订阅 URL 先拉取再
// 解析，其余（base64 / Clash YAML / 一行行 URI）直接交给 ParseSubscription。
// 网络请求用 u.ctx，窗口退出即取消。
func (u *natUI) parseSubscriptionContent(content string) (*ParsedInput, error) {
	content = strings.TrimSpace(content)
	if isSubscriptionURL(content) {
		raw, err := FetchSubscription(u.ctx, content, defaultFetchTimeout)
		if err != nil {
			return nil, err
		}
		return ParseSubscription(raw)
	}
	return ParseSubscription([]byte(content))
}

// parseAndApplyAsync 在后台解析订阅内容，并回到 GUI 线程写回设置。src 是这次
// 导入对应的订阅源（已生成 ID）；只有解析出节点才登记进 SubSources，避免失败的
// 导入留下空订阅。新导入的节点全部打上 src.ID，并把视图切到该订阅以便立即可见。
func (u *natUI) parseAndApplyAsync(content string, src SubSource) {
	go func() {
		parsed, err := u.parseSubscriptionContent(content)
		u.sync(func() {
			if err != nil {
				u.addLog(tr("导入失败")+": "+err.Error(), true)
				u.invalidate()
				return
			}
			if len(parsed.Proxies) == 0 {
				u.addLog(tr("导入失败")+": "+tr("未解析到有效节点"), true)
				u.invalidate()
				return
			}
			isNew := u.m.set.subSourceByID(src.ID) == nil
			if isNew {
				u.m.set.SubSources = append(u.m.set.SubSources, src)
			}
			u.applyImportedProxies(parsed.Proxies, src.ID, src.Kind)
			if isNew {
				u.m.set.ActiveSub = src.ID
				u.m.scroll = 0
				if serr := saveSettings(u.m.set); serr != nil {
					u.addLog(tr("设置保存失败: ")+serr.Error(), true)
				}
				u.invalidate()
			}
			// Show the rows first, then measure them without being asked.
			u.autoDelayTest()
		})
	}()
}

// refreshSubscriptions re-downloads every URL-kind subscription and rebuilds
// its nodes. Nodes from file/clipboard/QR/single sources and orphans are kept
// verbatim, and a source that fails to fetch keeps its old nodes rather than
// vanishing on a transient network error. The fetch runs through the live
// subscription tunnel when there is one (FetchSubscription reads state.json).
func (u *natUI) refreshSubscriptions() {
	if !u.subRefreshBusy.CompareAndSwap(false, true) {
		u.addLog(tr("订阅刷新正在进行中"), false)
		return
	}
	var urlSrcs []SubSource
	urlIDs := map[string]bool{}
	for _, src := range u.m.set.SubSources {
		if src.Kind == "url" && src.URL != "" {
			urlSrcs = append(urlSrcs, src)
			urlIDs[src.ID] = true
		}
	}
	if len(urlSrcs) == 0 {
		u.subRefreshBusy.Store(false)
		u.addLog(tr("没有可刷新的订阅链接：请先用「订阅链接」导入一次"), true)
		return
	}
	u.addLog(trf("刷新订阅节点：%d 个订阅源…", len(urlSrcs)), false)
	u.invalidate()
	// Snapshot the old nodes by source so a failed fetch can fall back to them,
	// and old measurements so a refresh never throws away latency already paid for.
	oldBySub := map[string][]ProxySpec{}
	oldMS := map[string]ProxySpec{}
	for _, p := range u.m.set.CustomProxies {
		oldBySub[p.SubID] = append(oldBySub[p.SubID], p)
		oldMS[p.Name] = p
	}
	// Everything the worker reads from the model is copied here, on the GUI
	// thread: the user can import, delete or rename while the refresh runs.
	liveNodes := append([]ProxySpec(nil), u.m.set.CustomProxies...)
	subNames := proxySubNames(u.m.set)
	go func() {
		defer u.subRefreshBusy.Store(false)
		var all []ProxySpec
		owner := map[string]string{}
		// add keeps one row per (source, name) pair. A name another source
		// already owns is renamed rather than dropped, and a name that did not
		// change keeps the latency already measured for it.
		add := func(p ProxySpec, subID string) {
			if p.Name == "" {
				return
			}
			old, hadOld := oldMS[p.Name]
			if prev, exists := owner[p.Name]; exists {
				if prev == subID {
					return
				}
				p.Name = uniqueProxyNameIn(p.Name, subID, owner, subNames)
			}
			owner[p.Name] = subID
			p.SubID = subID
			if hadOld {
				p.DelayMS, p.DelayErr, p.CC = old.DelayMS, old.DelayErr, old.CC
			}
			all = append(all, p)
		}
		// Non-URL nodes (file/clipboard/QR/single/orphan) are never re-fetched.
		for _, p := range liveNodes {
			if !urlIDs[p.SubID] {
				add(p, p.SubID)
			}
		}
		var lastErr error
		for _, src := range urlSrcs {
			ctx, cancel := context.WithTimeout(u.ctx, subscriptionTotalTimeout)
			body, err := FetchSubscription(ctx, src.URL, defaultFetchTimeout)
			cancel()
			if err != nil {
				lastErr = err
				for _, p := range oldBySub[src.ID] {
					add(p, src.ID)
				}
				continue
			}
			parsed, perr := ParseSubscription(body)
			if perr != nil {
				lastErr = perr
				for _, p := range oldBySub[src.ID] {
					add(p, src.ID)
				}
				continue
			}
			for _, p := range parsed.Proxies {
				add(p, src.ID)
			}
		}
		u.sync(func() {
			if len(all) == 0 {
				msg := tr("订阅刷新失败：没有拿到任何节点")
				if lastErr != nil {
					msg += "（" + lastErr.Error() + "）"
				}
				u.addLog(msg, true)
				u.invalidate()
				return
			}
			// A subscription deleted while the fetch ran must not come back: its
			// nodes were rebuilt from a snapshot taken before the delete.
			alive := make(map[string]bool, len(u.m.set.SubSources))
			for _, src := range u.m.set.SubSources {
				alive[src.ID] = true
			}
			kept := all[:0]
			for _, p := range all {
				if p.SubID == "" || alive[p.SubID] {
					kept = append(kept, p)
				}
			}
			all = kept
			if len(all) == 0 {
				u.addLog(tr("订阅刷新完成：订阅已被删除，未写回任何节点"), false)
				u.invalidate()
				return
			}
			u.m.set.CustomProxies = all
			// A pinned node that disappeared falls back to the first row so the
			// render never names an outbound that is not in the config.
			found := false
			for _, p := range all {
				if p.Name == u.m.set.ActiveProxy {
					found = true
					break
				}
			}
			if !found {
				u.m.set.ActiveProxy = all[0].Name
			}
			if err := saveSettings(u.m.set); err != nil {
				u.addLog(tr("设置保存失败: ")+err.Error(), true)
			}
			u.m.scroll = 0
			u.addLog(trf("订阅刷新完成：%d 个节点", len(all)), false)
			u.invalidate()
			// Refreshed nodes are new endpoints: measure them without a click.
			u.autoDelayTest()
		})
	}()
}

// proxyNameOwner maps every live proxy name to the subscription that owns it.
func (u *natUI) proxyNameOwner() map[string]string {
	owner := make(map[string]string, len(u.m.set.CustomProxies))
	for _, p := range u.m.set.CustomProxies {
		owner[p.Name] = p.SubID
	}
	return owner
}

// proxySubNames snapshots the subscription id → display name table. Workers get
// this instead of reading u.m.set themselves.
func proxySubNames(s clientSettings) map[string]string {
	m := make(map[string]string, len(s.SubSources))
	for _, src := range s.SubSources {
		m[src.ID] = src.Name
	}
	return m
}

// uniqueProxyNameIn keeps mihomo's proxy-name uniqueness without dropping a
// node. Two subscriptions commonly ship the same "香港 01": the second one gets
// a "·<订阅名>" suffix (and a numeric tail if that is taken too) instead of being
// silently discarded, which is what the old global-name de-dupe did.
//
// Pure by design: it reads only the tables it is handed, so a worker goroutine
// can call it while the user edits settings on the GUI thread.
func uniqueProxyNameIn(name, subID string, owner, subNames map[string]string) string {
	if _, taken := owner[name]; !taken {
		return name
	}
	suffix := ""
	if n := subNames[subID]; n != "" {
		suffix = " · " + n
	}
	cand := name + suffix
	if _, taken := owner[cand]; !taken {
		return cand
	}
	for i := 2; i < 1000; i++ {
		c := cand + " (" + itoa(int64(i)) + ")"
		if _, taken := owner[c]; !taken {
			return c
		}
	}
	return cand
}

// applyImportedProxies 把解析出的节点追加进 CustomProxies，每个节点打上来源订阅
// subID，总数封顶 512，保存并汇报条数。同一订阅里重复导入的同名节点跳过；
// 来自其它订阅的同名节点改名保留，绝不静默丢弃。所有 model 写入都在 GUI 线程完成。
func (u *natUI) applyImportedProxies(proxies []ProxySpec, subID, kindLabel string) {
	if len(proxies) == 0 {
		u.addLog(tr("导入失败")+": "+tr("未解析到有效节点"), true)
		u.invalidate()
		return
	}
	owner := u.proxyNameOwner()
	subNames := proxySubNames(u.m.set)
	added, renamed := 0, 0
	for _, p := range proxies {
		if len(u.m.set.CustomProxies) >= 512 {
			break
		}
		if p.Name == "" {
			continue
		}
		if prev, exists := owner[p.Name]; exists {
			if prev == subID {
				continue // same source imported again: drop the duplicate
			}
			p.Name = uniqueProxyNameIn(p.Name, subID, owner, subNames)
			renamed++
		}
		owner[p.Name] = subID
		p.SubID = subID
		u.m.set.CustomProxies = append(u.m.set.CustomProxies, p)
		added++
	}
	if err := saveSettings(u.m.set); err != nil {
		u.addLog(tr("设置保存失败: ")+err.Error(), true)
	}
	msg := tr("导入成功") + ": " + itoa(int64(added)) + " " + kindLabel
	if renamed > 0 {
		msg += trf("（%d 个同名节点已自动改名）", renamed)
	}
	u.addLog(msg, false)
	u.invalidate()
}

// importSubscriptionURL 弹框取「名字 + 订阅地址 + 分组」→ 拉取 → 解析 → 写回。
func (u *natUI) importSubscriptionURL() {
	src, ok := u.promptSubscription(tr("导入订阅"), SubSource{Kind: "url"}, true)
	if !ok {
		return
	}
	u.parseAndApplyAsync(src.URL, src)
}

// importSingleProxy 弹框取一条分享链接（ss:// / vmess:// / trojan://）→ 解析，
// 再让用户为这一组节点命名/分组。
func (u *natUI) importSingleProxy() {
	raw, ok := u.promptText(tr("单个节点"), tr("粘贴 ss:// / vmess:// / trojan:// 分享链接"), "")
	if !ok {
		return
	}
	if raw = strings.TrimSpace(raw); raw == "" {
		return
	}
	u.importContentAsSource(raw, "single", tr("单个节点"))
}

// importSubscriptionFile 选文件 → 图片走二维码解码，文本/配置走订阅解析。
func (u *natUI) importSubscriptionFile() {
	path, ok, err := PickImportFile(u.mw)
	if err != nil {
		u.addLog(tr("导入失败")+": "+err.Error(), true)
		return
	}
	if !ok {
		return
	}
	name := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	if isQRImage(path) {
		content, derr := DecodeQRFile(path)
		if derr != nil {
			u.addLog(tr("导入失败")+": "+derr.Error(), true)
			return
		}
		u.importContentAsSource(content, "file", name)
		return
	}
	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		u.addLog(tr("导入失败")+": "+rerr.Error(), true)
		return
	}
	u.importContentAsSource(string(raw), "file", name)
}

// importSubscriptionClipboard 从剪贴板取文本或二维码 → 解析订阅。
func (u *natUI) importSubscriptionClipboard() {
	content, src, err := ImportFromClipboard()
	if err != nil {
		u.addLog(tr("导入失败")+": "+err.Error(), true)
		return
	}
	kind, name := "clipboard", tr("剪贴板订阅")
	if src == "qr" {
		kind, name = "qr", tr("二维码订阅")
	}
	u.importContentAsSource(content, kind, name)
}

// importSubscriptionQR 选二维码图片 → 解码 → 内容是 URL 则拉取，否则解析。
func (u *natUI) importSubscriptionQR() {
	path, ok, err := PickImportFile(u.mw)
	if err != nil {
		u.addLog(tr("导入失败")+": "+err.Error(), true)
		return
	}
	if !ok {
		return
	}
	content, derr := DecodeQRFile(path)
	if derr != nil {
		u.addLog(tr("导入失败")+": "+derr.Error(), true)
		return
	}
	u.importContentAsSource(content, "qr", tr("二维码订阅"))
}

// importContentAsSource 为非 URL 导入（文件/剪贴板/二维码/单节点）登记订阅源：
// 内容已取到，弹「名字 + 分组」框确认后生成 SubSource 并解析写回。若内容本身是
// 一个订阅 URL，则升级为可刷新的 url 源。
func (u *natUI) importContentAsSource(content, kind, defaultName string) {
	content = strings.TrimSpace(content)
	if content == "" {
		return
	}
	seed := SubSource{Name: defaultName, Kind: kind}
	showURL := false
	if isSubscriptionURL(content) {
		seed.Kind, seed.URL, showURL = "url", content, true
		if seed.Name == "" || seed.Name == defaultName {
			seed.Name = subNameFromURL(content)
		}
	}
	src, ok := u.promptSubscription(tr("导入订阅"), seed, showURL)
	if !ok {
		return
	}
	u.parseAndApplyAsync(content, src)
}

// toggleConnMode 在 "warp" / "subscription" 间切换连接模式并保存。
func (u *natUI) toggleConnMode() {
	next := "subscription"
	label := tr("订阅模式")
	if u.m.set.ConnMode == "subscription" {
		next = "warp"
		label = tr("WARP 模式")
	}
	u.m.set.ConnMode = next
	// Re-clamp the live copy to the new mode's rules (the family gate differs
	// between WARP and subscription), matching what saveSettings normalizes.
	u.m.set.normalize()
	u.m.pin = u.m.set.Pin
	if err := saveSettings(u.m.set); err != nil {
		u.addLog(tr("设置保存失败: ")+err.Error(), true)
	}
	u.addLog(tr("模式切换")+": "+label, false)
	u.invalidate()
}

// pickSubscriptionProxy 把某个已导入的订阅节点设为当前前置节点并保存设置。
// name 必须存在于 CustomProxies，否则仅记录一条错误日志。
func (u *natUI) pickSubscriptionProxy(name string) {
	found := false
	for _, p := range u.m.set.CustomProxies {
		if p.Name == name {
			found = true
			break
		}
	}
	if !found {
		u.addLog(tr("前置节点设置失败")+": "+name, true)
		u.invalidate()
		return
	}
	u.m.set.ActiveProxy = name
	// Picking a node by hand is an explicit override of automatic selection.
	u.m.set.SubAutoSelect = false
	if err := saveSettings(u.m.set); err != nil {
		u.addLog(tr("设置保存失败: ")+err.Error(), true)
	}
	u.addLog(tr("当前前置节点")+": "+name, false)
	u.invalidate()
}

// Node page, matching the approved mock: one table card under the page head.
// The head carries the mode switch (WARP / 订阅), the subscription pill, the
// search box and the action buttons; the card carries the column header, the
// region chips, the scrolling rows and a footer with the counts.
//
// The old two-card layout (a "connection mode" card with protocol chips beside a
// "current node" card) is gone. Both of those answers are already on screen
// elsewhere — the protocol is the home page's pill, and the node in use is the
// highlighted row — so drawing them again here only pushed the list, the thing
// this page exists for, below the fold.
//
// Every number shown is observed on this machine, never a catalogue entry.

// nodeCols is one frame's resolved column geometry, in design units.
//
// The widths are the mock's proportions of the card's inner width rather than
// fixed pixels, because the card is what actually changes size: at the default
// window the name column is ~200px, and on a maximised one it must grow with it
// instead of leaving a gap at the right edge.
type nodeCols struct {
	flag, name, region, ip, delay, load, pin float64
}

// nodeColsFor lays the columns out inside w (the card's inner width).
func nodeColsFor(w float64) nodeCols {
	// Fixed: the flag well and the pin well. Everything else shares the rest in
	// the mock's ratio (262:206:188:186:150 at 1440 wide).
	c := nodeCols{flag: 34, pin: 44}
	rest := w - c.flag - c.pin
	if rest < 320 {
		rest = 320
	}
	const total = 262.0 + 206 + 188 + 186 + 150
	c.name = rest * (262 / total)
	c.region = rest * (206 / total)
	c.ip = rest * (188 / total)
	c.delay = rest * (186 / total)
	c.load = rest - c.name - c.region - c.ip - c.delay
	return c
}

// paintNodes is the page body: one table card under the head band.
func (u *natUI) paintNodes(c *walk.Canvas) {
	x, y := u.contentX(), shellBodyY
	w := u.contentW()
	h := u.dh - 14 - y
	if h < 220 {
		h = 220
	}
	sub := u.m.set.ConnMode == "subscription"

	u.cardPlain(c, x, y, w, h)
	headH := 38.0
	u.paintNodeTableHead(c, x, y, w, headH, sub)
	u.hline(c, x+1, y+headH, w-2, th.line)

	filterH := 40.0
	u.paintNodeFilterRow(c, x, y+headH, w, filterH, sub)
	u.hline(c, x+1, y+headH+filterH, w-2, th.line)

	footH := 30.0
	bodyY := y + headH + filterH
	bodyH := h - headH - filterH - footH
	if bodyH < 40 {
		bodyH = 40
	}
	u.paintNodeRows(c, x, bodyY, w, bodyH, sub)
	u.paintNodeFooter(c, x, y+h-footH, w, footH, sub)
}

// paintNodesHeadTools is the node page's slice of the page head: the mode
// switch, then (subscription only) the source pill, the search box and the
// action buttons, laid out right to left from the head's right edge.
func (u *natUI) paintNodesHeadTools(c *walk.Canvas, x, w float64) {
	sub := u.m.set.ConnMode == "subscription"
	h := 34.0
	y := 2.0

	// Right to left: add (sub) / refresh / sort / 测速 / search / source pill.
	rx := x + w
	if sub {
		bw := 34.0
		rx -= bw
		u.m.ctrlRect = walk.Rectangle{X: int(rx), Y: int(y), Width: int(bw), Height: int(h)}
		u.headIconButton(c, rx, y, bw, "drop:addmenu", "add", true, th.accent, th.accentText)
		rx -= 8
	}
	rx -= 34.0
	refreshID := "rescannow"
	if sub {
		refreshID = "subrefresh"
	}
	u.headIconButton(c, rx, y, 34.0, refreshID, "refresh", !u.m.working && !u.m.connecting, th.card, th.dim)
	rx -= 8
	rx -= 34.0
	u.headIconButton(c, rx, y, 34.0, "nodesort:toggle", "list", true, th.card, th.dim)
	rx -= 8

	// 测速 button.
	testID := "rescannow"
	testLabel := tr("测速")
	if sub {
		testID = "subdelay"
	}
	tw := float64(u.measure(c, testLabel, u.f.f10))/u.k + 34
	rx -= tw
	enabled := !u.subDelayBusy.Load() && !u.m.working && !u.m.connecting
	u.headButton(c, rx, y, tw, h, pageHeadAction{testID, testLabel, "bolt", false, enabled})
	rx -= 8

	// Search box, only when there is room for a usable one. The limit is the
	// mode switch's right edge, so the box can never overlap it.
	left := u.nodesHeadLeft
	if left <= 0 {
		left = x + 120
	}
	if rx-left > 150 {
		sw := 250.0
		if rx-left > 400 {
			sw = 300
		}
		if rx-left-sw < 150 {
			sw = rx - left - 8
		}
		rx -= sw
		u.nodeSearchBox(c, rx, y, sw, h)
		rx -= 8
	}
	if sub && rx-left > 120 {
		u.paintSubPill(c, x, y, rx-left-8, h)
	}
}

// headIconButton is a square, bordered icon button for the page head. It is the
// same 34px square the mock draws for 刷新 / 排序 / 加号, so the head reads as one
// row of controls rather than a mix of buttons and links.
func (u *natUI) headIconButton(c *walk.Canvas, x, y, size float64, id, kind string, enabled bool, bg, fg walk.Color) {
	r := u.r(x, y, size, size)
	col := bg
	if u.m.hover == id && enabled {
		col = mix(bg, th.text, 0.10)
	}
	u.fillRound(c, col, r, ctrlRadius-1)
	if bg != th.accent {
		u.strokeRound(c, th.line, r, ctrlRadius-1)
	}
	ic := fg
	if !enabled {
		ic = th.faint
	}
	icS := size * 0.53
	u.icon(c, kind, x+(size-icS)/2, y+(size-icS)/2, icS, ic)
	if enabled {
		u.addSpot(id, r, true)
	}
}

// nodeSearchBox is the head's search field: a bordered white box with the
// magnifier, the query, and a clear affordance once something is typed.
func (u *natUI) nodeSearchBox(c *walk.Canvas, x, y, w, h float64) {
	r := u.r(x, y, w, h)
	u.fillRound(c, th.card, r, ctrlRadius-1)
	if u.m.hover == "nodesearch" {
		u.strokeRound(c, th.accentLine, r, ctrlRadius-1)
	} else {
		u.strokeRound(c, th.line, r, ctrlRadius-1)
	}
	u.icon(c, "search", x+8, y+(h-11)/2, 11, th.faint)
	txtW := w - 34
	val, col := u.m.nodeSearch, th.text
	if val == "" {
		val, col = tr("搜索节点或地区"), th.faint
	}
	u.txt(c, x+24, y, txtW, h, val, u.f.f9, col)
	u.addSpot("nodesearch", u.r(x, y, w-22, h), true)
	if u.m.nodeSearch != "" {
		u.icon(c, "close", x+w-18, y+(h-10)/2, 10, th.dim)
		u.addSpot("nodesearch:clear", u.r(x+w-24, y, 22, h), true)
	}
}

// paintNodeTableHead is the column caption row.
func (u *natUI) paintNodeTableHead(c *walk.Canvas, x, y, w, h float64, sub bool) {
	cols := nodeColsFor(w - 28)
	cx := x + 14
	u.txt(c, cx, y, cols.flag, h, "", u.f.f8, th.faint)
	cx += cols.flag
	u.txt(c, cx, y, cols.name, h, tr("节点名称"), u.f.f8, th.faint)
	cx += cols.name
	u.txt(c, cx, y, cols.region, h, tr("国家 / 地区"), u.f.f8, th.faint)
	cx += cols.region
	u.txt(c, cx, y, cols.ip, h, tr("IP 地址"), u.f.f8, th.faint)
	cx += cols.ip
	u.txt(c, cx, y, cols.delay, h, tr("延迟"), u.f.f8, th.faint)
	cx += cols.delay
	// 负载 is the endpoint's measured packet loss in WARP mode and the node's own
	// load field in subscription mode; the caption says which, because "负载"
	// over a loss number would be a lie.
	loadCap := tr("丢包")
	if sub {
		loadCap = tr("负载")
	}
	u.txt(c, cx, y, cols.load, h, loadCap, u.f.f8, th.faint)
	u.textR(c, tr("固定"), u.f.f8, th.faint, u.r(x+w-14-cols.pin, y, cols.pin, h))
}

// nodeRegions is the chip row's order for SUBSCRIPTION mode only.
//
// WARP mode has no chips at all: the endpoint list is a flat, latency-sorted
// list of servers, and slicing it into 亚洲/欧洲/美洲 was never part of the
// approved design — it made a 60-row table look like a taxonomy exercise and
// cost the reader a click to see everything. The region filter survives only
// where it earns its place: a large imported subscription.
var nodeRegions = []struct{ id, label string }{
	{"all", "全部"},
	{"asia", "亚洲"},
	{"eu", "欧洲"},
	{"am", "美洲"},
	{"oc", "大洋洲"},
}

// paintNodeFilterRow is the chip row plus the two quick toggles and the sort
// control. In WARP mode the chip row is omitted entirely and the quick filters
// start at the left edge.
func (u *natUI) paintNodeFilterRow(c *walk.Canvas, x, y, w, h float64, sub bool) {
	chipH := 26.0
	cy := y + (h-chipH)/2
	cx := x + 14
	if sub {
		for _, r := range nodeRegions {
			label := tr(r.label)
			cw := float64(u.measure(c, label, u.f.f9))/u.k + 26
			box := u.r(cx, cy, cw, chipH)
			active := u.m.nodeFilter == r.id
			switch {
			case active:
				u.fillRound(c, th.accentSoft, box, pillRad(chipH))
			case u.m.hover == "nodefilter:"+r.id:
				u.fillRound(c, th.cardHover, box, pillRad(chipH))
			}
			if !active {
				u.strokeRound(c, th.line, box, pillRad(chipH))
			}
			col := th.dim
			if active {
				col = th.accent
			}
			u.textC(c, label, u.f.f9, col, box)
			u.addSpot("nodefilter:"+r.id, box, true)
			cx += cw + 8
		}
		cx += 6
	}
	for _, q := range []struct {
		id, label string
		on        bool
		col       walk.Color
	}{
		{"nodefilter:working", tr("可用"), u.m.nodeOnlyUp, th.ok},
		{"nodefilter:starred", tr("固定"), u.m.nodeOnlyStar, th.accent},
	} {
		cw := float64(u.measure(c, q.label, u.f.f9))/u.k + 26
		box := u.r(cx, cy, cw, chipH)
		bg, fg := th.card, th.dim
		if q.on {
			bg, fg = mix(q.col, th.card, 0.86), q.col
			u.fillRound(c, bg, box, pillRad(chipH))
		} else {
			u.strokeRound(c, th.line, box, pillRad(chipH))
		}
		u.textC(c, q.label, u.f.f9, fg, box)
		u.addSpot(q.id, box, true)
		cx += cw + 8
	}

	// Sort control on the right: one chip showing the active key, cycling
	// between 延迟 and 名称 — the mock's "按延迟排序 ⌄" without a second popup.
	label := tr("按延迟排序")
	if u.m.nodeSort == "name" {
		label = tr("按名称排序")
	}
	lw := float64(u.measure(c, label, u.f.f9))/u.k + 30
	box := u.r(x+w-14-lw, cy, lw, chipH)
	if u.m.hover == "nodesort:toggle" {
		u.fillRound(c, th.cardHover, box, pillRad(chipH))
	}
	u.textC(c, label, u.f.f9, th.dim, u.r(x+w-14-lw, cy, lw-14, chipH))
	u.icon(c, "chevron", x+w-14-14, cy+chipH/2-5, 10, th.faint)
	u.addSpot("nodesort:toggle", box, true)
}

// paintNodeRows draws the scrolling list.
func (u *natUI) paintNodeRows(c *walk.Canvas, x, y, w, h float64, sub bool) {
	const rowH = 52.0
	rows := u.modeRows(sub)
	if len(rows) == 0 {
		msg := tr("无匹配节点")
		if sub && len(u.m.set.CustomProxies) == 0 {
			msg = tr("订阅模式下还没有节点，请用「+」导入")
		} else if !sub && len(u.m.endpoints) == 0 {
			msg = tr("缓存中暂无节点，点击「测速」重新扫描")
		}
		u.textC(c, msg, u.f.f10, th.faint, u.r(x+16, y+h/2-12, w-32, 24))
		u.m.nodeVisibleRows, u.m.subVisibleRows, u.m.subMaxScroll = 0, 0, 0
		return
	}
	maxRows := int(h / rowH)
	if maxRows < 1 {
		maxRows = 1
	}
	maxScroll := len(rows) - maxRows
	if maxScroll < 0 {
		maxScroll = 0
	}
	if u.m.scroll > maxScroll {
		u.m.scroll = maxScroll
	}
	if u.m.scroll < 0 {
		u.m.scroll = 0
	}
	u.m.nodeVisibleRows = maxRows
	u.m.subVisibleRows = maxRows
	u.m.subMaxScroll = maxScroll
	end := u.m.scroll + maxRows
	if end > len(rows) {
		end = len(rows)
	}
	cols := nodeColsFor(w - 28)
	for i, r := range rows[u.m.scroll:end] {
		ry := y + float64(i)*rowH
		switch {
		case sub:
			u.subNodeRow(c, x, ry, w, rowH, cols, r.p)
		case r.auto:
			u.warpAutoNodeRow(c, x, ry, w, rowH, cols)
		default:
			u.warpNodeRow(c, x, ry, w, rowH, cols, r.ce)
		}
	}
	if maxScroll > 0 {
		listH := float64(maxRows) * rowH
		thumbH := listH * float64(maxRows) / float64(len(rows))
		if thumbH < 20 {
			thumbH = 20
		}
		thumbY := y + (listH-thumbH)*float64(u.m.scroll)/float64(maxScroll)
		u.fillRound(c, th.line, u.r(x+w-6, y, 3, listH), 2)
		u.fillRound(c, th.faint, u.r(x+w-6, thumbY, 3, thumbH), 2)
	}
}

// paintNodeFooter is the card's foot: the counts on the left, the last test time
// on the right.
func (u *natUI) paintNodeFooter(c *walk.Canvas, x, y, w, h float64, sub bool) {
	u.hline(c, x+1, y, w-2, th.line)
	total, working, timeout, starred := u.modeCounts(sub)
	u.txt(c, x+14, y, w-220, h, trf("共 %d 个节点 · 可用 %d · 超时 %d · 固定 %d", total, working, timeout, starred),
		u.f.f8, th.dim)
	last := u.m.scanAt
	if sub {
		last = u.m.subTestAt
	}
	if !last.IsZero() {
		u.textR(c, tr("上次测速 ")+last.Format("15:04:05"), u.f.f8, th.faint, u.r(x+w-200, y, 186, h))
	}
}

// nodeRowBg is the row's backing: the selected node is an accent-soft band with
// a 3px accent bar on its left edge (the mock's selection language), a hovered
// row is one shade quieter and keeps the bar transparent.
func (u *natUI) nodeRowBg(c *walk.Canvas, x, y, w, h float64, id string, active bool) {
	row := u.r(x+8, y+1, w-16, h-2)
	switch {
	case active:
		u.fillRound(c, th.accentSoft, row, 9)
		u.fillRound(c, th.accent, u.r(x+8, y+10, 3, h-20), 1.5)
	case u.m.hover == id:
		u.fillRound(c, th.cardHover, row, 9)
	}
}

// nodeLatencyBar is the mock's thin latency meter: a 3px track with a coloured
// fill proportional to the value, then the number in mono. A bar with no number
// is decoration; the number without a bar makes the list unskimmable.
func (u *natUI) nodeLatencyBar(c *walk.Canvas, x, y, w, h float64, ms int, text string, col walk.Color, frac float64) {
	const barW = 56.0
	by := y + h/2 - 1.5
	u.fillRound(c, th.line, u.r(x, by, barW, 3), 2)
	if frac > 0 {
		fw := barW * frac
		if fw < 3 {
			fw = 3
		}
		if fw > barW {
			fw = barW
		}
		u.fillRound(c, col, u.r(x, by, fw, 3), 2)
	}
	u.txt(c, x+barW+10, y, w-barW-10, h, text, u.f.fmonoM, col)
}

// nodePinCell is the right-hand 固定 toggle.
func (u *natUI) nodePinCell(c *walk.Canvas, x, y, w, h float64, key string) {
	pinned := u.m.set.starred(key)
	col := th.line2
	if pinned {
		col = th.accent
	}
	u.icon(c, "pin", x+w-18, y+h/2-9, 18, col)
	u.addSpot("star:"+key, u.r(x+w-30, y+8, 30, h-16), true)
}

// nodeFlagWell draws the flag at the head of a row, or a globe when the country
// is unknown (never a guessed flag).
func (u *natUI) nodeFlagWell(c *walk.Canvas, x, y, w, h float64, cc string) {
	if cc == "" {
		u.icon(c, "globe", x+4, y+h/2-8, 16, th.faint)
		return
	}
	u.flagChip(c, x+1, y+(h-18)/2, 26, 18, cc)
}

func (u *natUI) warpAutoNodeRow(c *walk.Canvas, x, y, w, h float64, cols nodeCols) {
	active := u.m.pin == ""
	u.nodeRowBg(c, x, y, w, h, "pin:clear", active)
	cx := x + 14
	u.icon(c, "bolt", cx+4, y+h/2-9, 18, th.accent2)
	cx += cols.flag
	nw := cols.name - 10
	u.txt(c, cx, y, nw, h, tr("自动选择（推荐）"), u.f.f14, th.text)
	u.txt(c, cx, y, nw, h-8, "", u.f.f8, th.faint)
	u.txt(c, cx+nw-58, y+(h-16)/2, 58, 16, tr("自动"), u.f.f8, th.faint)
	cx += cols.name
	u.txt(c, cx, y, cols.region, h, "Anycast", u.f.f9, th.dim)
	cx += cols.region
	ip := "—"
	if u.m.connected {
		ip = u.displayIP()
	}
	u.txt(c, cx, y, cols.ip, h, ip, u.f.fmonoM, th.faint)
	cx += cols.ip
	ms := 0
	if u.m.connected {
		ms = int(u.m.latency)
	}
	u.paintNodeLatency(c, cx, y, cols.delay, h, ms, !u.m.connected, false)
	cx += cols.delay
	u.txt(c, cx, y, cols.load, h, "—", u.f.fmonoM, th.faint)
	u.nodePinCell(c, x+14+cols.flag+cols.name+cols.region+cols.ip+cols.delay+cols.load, y, cols.pin, h, "")
	u.addSpot("pin:clear", u.r(x+8, y+1, w-60, h-2), true)
}

func (u *natUI) warpNodeRow(c *walk.Canvas, x, y, w, h float64, cols nodeCols, ce cachedEndpoint) {
	active := u.m.pin == ce.Endpoint
	u.nodeRowBg(c, x, y, w, h, "row:"+ce.Endpoint, active)
	cc := ce.NodeISO
	if cc == "" {
		cc = ce.Country
	}
	cx := x + 14
	u.nodeFlagWell(c, cx, y, cols.flag, h, cc)
	cx += cols.flag

	name := ce.Endpoint
	if ce.NodeCity != "" {
		name = ce.NodeCity + " · " + ce.Endpoint
	}
	nameW := cols.name - 10
	u.txt(c, cx, y, nameW, h, name, u.f.f14, th.text)
	if active {
		u.txt(c, cx+nameW-52, y+(h-16)/2, 52, 16, tr("使用中"), u.f.f8, th.accent)
	}
	cx += cols.name

	region := "—"
	if cc != "" {
		region = regionName(cc)
		if ce.NodeCity != "" {
			region += " · " + ce.NodeCity
		}
	}
	u.txt(c, cx, y, cols.region, h, region, u.f.f9, th.dim)
	cx += cols.region
	u.txt(c, cx, y, cols.ip, h, orDash(ce.IP), u.f.fmonoM, th.faint)
	cx += cols.ip

	ms := ce.TunPingMS
	if ms == 0 {
		ms = ce.EpPingMS
	}
	u.paintNodeLatency(c, cx, y, cols.delay, h, int(ms), !ce.Working && ms == 0, false)
	cx += cols.delay

	// Loss: the only per-endpoint quality number a scan actually measures.
	lossTxt := "—"
	lossCol := th.faint
	frac := 0.0
	if ce.Working || ce.Loss > 0 {
		lossTxt = itoa(int64(ce.Loss+0.5)) + "%"
		lossCol = th.dim
		frac = float64(ce.Loss) / 100
		if frac > 1 {
			frac = 1
		}
	}
	u.nodeLatencyBar(c, cx, y, cols.load, h, 0, lossTxt, lossCol, frac)
	cx += cols.load
	u.nodePinCell(c, cx, y, cols.pin, h, ce.Endpoint)
	u.addSpot("row:"+ce.Endpoint, u.r(x+8, y+1, w-60, h-2), true)
}

func (u *natUI) subNodeRow(c *walk.Canvas, x, y, w, h float64, cols nodeCols, p ProxySpec) {
	activeName := u.m.set.ActiveProxy
	if u.m.set.SubAutoSelect {
		if best := bestMeasuredProxy(u.subscriptionRows()); best != "" {
			activeName = best
		}
	}
	active := p.Name == activeName
	u.nodeRowBg(c, x, y, w, h, "subpick:"+p.Name, active)
	cx := x + 14
	u.nodeFlagWell(c, cx, y, cols.flag, h, p.CC)
	cx += cols.flag

	nameW := cols.name - 10
	u.txt(c, cx, y, nameW, h, clipName(p.Name), u.f.f14, th.text)
	if active {
		u.txt(c, cx+nameW-52, y+(h-16)/2, 52, 16, tr("使用中"), u.f.f8, th.accent)
	}
	cx += cols.name

	region := "—"
	if p.CC != "" {
		region = regionName(p.CC)
	}
	u.txt(c, cx, y, cols.region, h, region, u.f.f9, th.dim)
	cx += cols.region
	ip := "—"
	if s, ok := p.Fields["server"].(string); ok && s != "" {
		ip = s
	}
	u.txt(c, cx, y, cols.ip, h, ip, u.f.fmonoM, th.faint)
	cx += cols.ip

	u.paintNodeLatency(c, cx, y, cols.delay, h, p.DelayMS, p.DelayErr, u.m.subTesting[p.Name])
	cx += cols.delay

	// Subscription nodes carry no load telemetry; the column shows the protocol
	// instead of a fabricated percentage.
	tag := p.Type
	if tag == "" {
		tag = tr("订阅")
	}
	u.txt(c, cx, y, cols.load, h, tag, u.f.f9, th.faint)
	cx += cols.load
	u.nodePinCell(c, cx, y, cols.pin, h, p.Name)
	u.addSpot("subpick:"+p.Name, u.r(x+8, y+1, w-60, h-2), true)
}

// paintNodeLatency is the delay cell for both modes, with the three real states:
// measured / timeout / never tested (or testing).
func (u *natUI) paintNodeLatency(c *walk.Canvas, x, y, w, h float64, ms int, bad, testing bool) {
	switch {
	case testing:
		u.spinner(c, x+8, y+h/2, 7, th.accent2)
		u.txt(c, x+22, y, w-22, h, tr("测试中"), u.f.f9, th.accent2)
	case ms > 0 && !bad:
		frac := float64(ms) / 300
		if frac > 1 {
			frac = 1
		}
		if frac < 0.06 {
			frac = 0.06
		}
		u.nodeLatencyBar(c, x, y, w, h, ms, itoa(int64(ms))+" ms", homeLatColor(ms), frac)
	case bad:
		u.nodeLatencyBar(c, x, y, w, h, 0, tr("超时"), th.bad, 1)
	default:
		u.nodeLatencyBar(c, x, y, w, h, 0, "—", th.faint, 0)
	}
}

// nodeRegionOf maps a country to the chip row's bucket. It reads the same
// coordinates the node map plots, so "亚洲" means the same thing on both pages.
func nodeRegionOf(cc string) string {
	p, ok := countryPoints[cc]
	if !ok {
		return ""
	}
	switch {
	case p.lon < -25:
		return "am"
	case p.lon > 100 && p.lat < -8:
		return "oc"
	case p.lat >= 34 && p.lon <= 45:
		return "eu"
	case p.lon >= 45 && p.lat >= 5:
		return "asia"
	}
	return ""
}

// nodeRowPassesCC applies the region chip and the two quick filters to one row.
// The region test only applies in subscription mode, where the chips exist.
func (u *natUI) nodeRowPassesCC(cc string, working, pinned bool) bool {
	if u.m.set.ConnMode == "subscription" && u.m.nodeFilter != "" && u.m.nodeFilter != "all" {
		if nodeRegionOf(cc) != u.m.nodeFilter {
			return false
		}
	}
	if u.m.nodeOnlyUp && !working {
		return false
	}
	if u.m.nodeOnlyStar && !pinned {
		return false
	}
	return true
}

// nodeRowPasses is nodeRowPassesCC for a subscription proxy.
func (u *natUI) nodeRowPasses(p ProxySpec) bool {
	return u.nodeRowPassesCC(p.CC, p.DelayMS > 0, u.m.set.starred(p.Name))
}

// modeRow unifies the two tables: an auto selector row plus WARP endpoints, or
// the imported subscription proxies.
type modeRow struct {
	auto bool
	ce   cachedEndpoint
	p    ProxySpec
}

func (u *natUI) modeRows(sub bool) []modeRow {
	if sub {
		proxies := u.subscriptionRows()
		out := make([]modeRow, 0, len(proxies))
		for _, p := range proxies {
			out = append(out, modeRow{p: p})
		}
		return out
	}
	endpoints := u.visibleNodeRows()
	out := make([]modeRow, 0, len(endpoints)+1)
	if u.m.nodeFilter == "all" && strings.TrimSpace(u.m.nodeSearch) == "" &&
		!u.m.nodeOnlyUp && !u.m.nodeOnlyStar {
		out = append(out, modeRow{auto: true})
	}
	for _, ce := range endpoints {
		out = append(out, modeRow{ce: ce})
	}
	return out
}

// modeCounts returns total / working / timeout / starred for the active mode.
func (u *natUI) modeCounts(sub bool) (total, working, timeout, starred int) {
	if sub {
		for _, p := range u.m.set.CustomProxies {
			// The footer counts what the table shows: with a subscription
			// selected the view is that source's nodes, not the whole pool.
			if u.m.set.ActiveSub != "" && p.SubID != u.m.set.ActiveSub {
				continue
			}
			total++
			if p.DelayMS > 0 {
				working++
			}
			if p.DelayErr {
				timeout++
			}
			if u.m.set.starred(p.Name) {
				starred++
			}
		}
		return
	}
	for _, ce := range u.m.endpoints {
		total++
		if ce.Working {
			working++
		} else {
			timeout++
		}
		if u.m.set.starred(ce.Endpoint) {
			starred++
		}
	}
	return
}

// ---------------------------------------------------------------------------
// The add menu
// ---------------------------------------------------------------------------

// modeAddAnchor is the 加号 button's rectangle. The node page publishes it while
// drawing, so the menu opens under the button rather than at a recomputed spot.
func (u *natUI) modeAddAnchor() (x, y, w, h float64) {
	r := u.m.ctrlRect
	if r.Width <= 0 {
		return u.contentX() + u.contentW() - 34, 4, 34, 34
	}
	return float64(r.X), float64(r.Y), float64(r.Width), float64(r.Height)
}

// paintAddMenuPopup is the import menu behind the 加号: every way to get nodes
// in, each with the one-line explanation that tells them apart.
func (u *natUI) paintAddMenuPopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	const rowH, pad = 50.0, 6.0
	items := []struct {
		id, icon, title, sub string
		col                  walk.Color
	}{
		{"suburl", "link", tr("订阅地址"), tr("粘贴 URL，导入整份订阅"), th.accent2},
		{"subsingle", "nodes", tr("单个节点"), tr("粘贴 ss:// vmess:// trojan:// 分享链接"), th.up},
		{"subclip", "copy", tr("剪贴板导入"), tr("自动识别剪贴板中的链接或订阅"), th.ok},
		{"subfile", "folder", tr("配置文件"), tr("导入 Clash YAML / JSON 配置"), th.vio},
		{"subqr", "grid", tr("二维码"), tr("选择二维码图片导入节点"), th.warn},
		{"subrefresh", "refresh", tr("刷新订阅"), tr("重新下载已记住的订阅源"), th.mag},
	}
	pw := 300.0
	ph := pad*2 + float64(len(items))*rowH
	px := ax + aw - pw
	if px < 8 {
		px = 8
	}
	py := popupBelow(ay, ah, ph)
	box := u.r(px, py, pw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.overlay, box, panelRadius)
	u.strokeRound(c, th.line, box, panelRadius)
	for i, it := range items {
		ry := py + pad + float64(i)*rowH
		r := u.r(px+6, ry, pw-12, rowH)
		if u.m.hover == it.id {
			u.fillRound(c, th.cardHover, r, ctrlRadius)
		}
		is := 30.0
		ix, iy := px+14, ry+(rowH-is)/2
		u.fillRound(c, mix(it.col, th.card, 0.82), u.r(ix, iy, is, is), 8)
		u.icon(c, it.icon, ix+is*0.24, iy+is*0.24, is*0.52, it.col)
		tx := ix + is + 12
		u.txt(c, tx, ry+7, pw-(tx-px)-20, 18, it.title, u.f.f10b, th.text)
		u.txt(c, tx, ry+27, pw-(tx-px)-20, 14, it.sub, u.f.f8, th.dim)
		u.addSpot(it.id, r, true)
	}
}

// paintConnModeSwitch is the node page's head control: the mock's two-segment
// WARP / 订阅 switch. It replaces the old "connection mode" card — the mode is a
// two-way choice, and a card with a dropdown for two items was a menu to open
// before you could make the choice.
func (u *natUI) paintConnModeSwitch(c *walk.Canvas, x, y, h float64) float64 {
	// A DROPDOWN, not a segmented control. The approved design puts the current
	// mode in the head with a chevron beside it; a two-segment switch spends
	// twice the width advertising a choice the user makes once, and it kept
	// getting mistaken for a filter for the table below it.
	sub := u.m.set.ConnMode == "subscription"
	label := tr("WARP 模式")
	icon := "globe"
	if sub {
		label = tr("订阅模式")
		icon = "list"
	}
	iconW := 16.0
	chevW := 14.0
	tw := float64(u.measure(c, label, u.f.f10)) / u.k
	w := tw + 10 + iconW + 8 + chevW + 14

	box := u.r(x, y, w, h)
	open := u.m.dropOpen == "connmode"
	switch {
	case open:
		u.fillRound(c, th.accentSoft, box, ctrlRadius)
		u.strokeRound(c, th.accentLine, box, ctrlRadius)
	case u.m.hover == "drop:connmode":
		u.fillRound(c, th.cardHover, box, ctrlRadius)
		u.strokeRound(c, th.line, box, ctrlRadius)
	default:
		u.strokeRound(c, th.line, box, ctrlRadius)
	}
	col := th.text
	if open {
		col = th.accent
	}
	u.icon(c, icon, x+7, y+(h-iconW)/2, iconW, col)
	u.txt(c, x+7+iconW+8, y, tw+4, h, label, u.f.f10, col)
	// Chevron flips when the menu is open, the way every other dropdown on this
	// client behaves.
	// The chevron points down when closed and up when open, the way every
	// dropdown on this client behaves.
	chy := y + h/2 - 2
	if open {
		u.thickLine(c, col, x+w-14-chevW+3+9*0.18, chy+9*0.34, x+w-14-chevW+3+9*0.50, chy+9*0.66, 1.8)
		u.thickLine(c, col, x+w-14-chevW+3+9*0.50, chy+9*0.66, x+w-14-chevW+3+9*0.82, chy+9*0.34, 1.8)
	} else {
		u.icon(c, "chevron", x+w-14-chevW+3, chy, 9, col)
	}
	u.m.ctrlRect = walk.Rectangle{X: int(x), Y: int(y), Width: int(w), Height: int(h)}
	u.addSpot("drop:connmode", box, true)
	return w
}

// connModeAnchor is the dropdown's own rectangle, published by
// paintConnModeSwitch as it draws. Reading it back keeps the menu under the
// control that opened it instead of a recomputed offset.
func (u *natUI) connModeAnchor() (x, y, w, h float64) {
	r := u.m.ctrlRect
	if r.Width <= 0 {
		return u.contentX(), 4, 200, 30
	}
	return float64(r.X), float64(r.Y), float64(r.Width), float64(r.Height)
}

// paintConnModePopup is the menu the mode dropdown opens: two rows, one per
// mode, with the active one marked. It replaces the segmented switch that used
// to sit in the head.
func (u *natUI) paintConnModePopup(c *walk.Canvas, ax, ay, aw, ah float64) {
	const (
		rowH = 36.0
		pad  = 6.0
	)
	items := []struct{ mode, label, hint, icon string }{
		{"warp", tr("WARP 模式"), tr("内置端点，按延迟选择"), "globe"},
		{"subscription", tr("订阅模式"), tr("使用导入的订阅节点"), "list"},
	}
	ph := pad*2 + float64(len(items))*rowH
	pw := math.Max(aw, 232)
	box := u.r(ax, ay+ah+6, pw, ph)
	u.shadowRound(c, box, panelRadius, shadowTint(), th.window)
	u.fillRound(c, th.card, box, panelRadius)
	u.strokeRound(c, th.line2, box, panelRadius)

	for i, it := range items {
		ry := ay + ah + 6 + pad + float64(i)*rowH
		id := "connmode:" + it.mode
		r := u.r(ax+6, ry, pw-12, rowH)
		if u.m.hover == id {
			u.fillRound(c, th.cardHover, r, ctrlRadius)
		}
		active := u.m.set.ConnMode == it.mode
		iconCol, textCol := th.dim, th.text
		if active {
			iconCol, textCol = th.accent, th.accent
		}
		u.icon(c, it.icon, ax+16, ry+(rowH-16)/2, 16, iconCol)
		u.txt(c, ax+16+16+9, ry, pw-16-16-9-30, 20, it.label, u.f.f10, textCol)
		u.txt(c, ax+16+16+9, ry+19, pw-16-16-9-30, 14, it.hint, u.f.f8, th.faint)
		if active {
			// A small tick, drawn directly: the icon set has no check glyph.
			cx, cy := ax+pw-26, ry+rowH/2
			u.thickLine(c, th.accent, cx, cy, cx+4, cy+4, 1.9)
			u.thickLine(c, th.accent, cx+4, cy+4, cx+11, cy-5, 1.9)
		}
		u.addSpot(id, r, true)
	}
}
