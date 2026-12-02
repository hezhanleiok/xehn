package engine

// 删除订阅后节点必须同步消失（0.2.100）。
//
// 真机反馈：「订阅模式删除订阅，但节点并没有被同步删除，节点列表里依然显示有
// 节点，还能选中」。根因是节点列表读的是引擎里那份「最近一次 prepareSubNodes
// 的产物」（subPrepared），而删订阅只改了设置里的 URL 列表，没有任何东西通知
// 引擎 —— 于是旧节点一直留着，直到下一次 prepare 才发现配置没了。

import (
	"encoding/json"
	"testing"
)

func TestClearSubNodesDropsPrepared(t *testing.T) {
	b := &warpBackend{}
	b.subPrepared = []map[string]any{
		{"name": "JP-01", "type": "vless", "__sub": "s1", "__subname": "订阅一"},
		{"name": "SG-01", "type": "vless", "__sub": "s1", "__subname": "订阅一"},
	}
	b.subPreparedKey = "sub:abc"
	b.subDelays = map[string]int64{"JP-01": 120, "SG-01": 300}

	if n := b.ClearSubNodes(); n != 2 {
		t.Fatalf("ClearSubNodes 返回 %d，期望 2", n)
	}
	if b.subPrepared != nil {
		t.Fatalf("subPrepared 没清空：%v", b.subPrepared)
	}
	if b.subPreparedKey != "" {
		t.Fatalf("subPreparedKey 没清空：%q", b.subPreparedKey)
	}
	if b.subDelays != nil {
		t.Fatalf("subDelays 没清空：%v", b.subDelays)
	}

	// 界面读的就是这个：必须是一条空列表，而不是旧节点。
	// subNodeListJSON 返回的是**数组**（界面直接当 JSONArray 读）。
	var out []map[string]any
	if err := json.Unmarshal([]byte(b.subNodeListJSON()), &out); err != nil {
		t.Fatalf("subNodeListJSON 不是合法 JSON: %v", err)
	}
	if len(out) != 0 {
		t.Fatalf("清空后列表里还有 %d 个节点：%v", len(out), out)
	}
}

func TestClearSubNodesOnEmptyIsHarmless(t *testing.T) {
	b := &warpBackend{}
	if n := b.ClearSubNodes(); n != 0 {
		t.Fatalf("空列表上 ClearSubNodes 返回 %d，期望 0", n)
	}
	// 幂等：再调一次也不能炸。
	_ = b.ClearSubNodes()
}
