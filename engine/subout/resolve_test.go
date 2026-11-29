package subout

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// 域名解析不能「一个 ctx 管一整个列表」。
//
// 2026-11-28 真机根因：`ResolveNodeServers` 串行解析 63 个域名、共用一个 8s
// 预算，前 14 个把预算用光，剩下 49 个直接 deadline exceeded —— 日志就是
// 「14 个域名转 IP，49 个留给内核解析」，而那 49 个交给内核解析同样不通，
// 延迟测试于是 0/63。
//
// 这条测试用「20 个域名 × 400ms」构造同样的形状：串行需要 8s（> 5s 预算，
// 后半段必然失败），并发 10 路只要 ~0.8s，必须全部解析出来。
func TestResolveHostsConcurrentNoStarvation(t *testing.T) {
	old := ResolverHook
	defer func() { ResolverHook = old }()
	ResolverHook = func(ctx context.Context, host string) ([]string, error) {
		select {
		case <-time.After(400 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return []string{"1.2.3.4"}, nil
	}

	hosts := make([]string, 0, 20)
	for i := 0; i < 20; i++ {
		hosts = append(hosts, fmt.Sprintf("h%02d.example", i))
	}
	started := time.Now()
	out := resolveHostsConcurrent(hosts, 10, 2*time.Second, 5*time.Second)
	elapsed := time.Since(started)

	if len(out) != len(hosts) {
		t.Fatalf("并发解析只拿到 %d/%d 个结果（后面的域名被前面的吃光了预算）", len(out), len(hosts))
	}
	if elapsed > 3*time.Second {
		t.Errorf("20 个 400ms 的域名用了 %s，并发没生效（期望 ~0.8s）", elapsed)
	}
}

// 单个域名的超时必须独立：一个卡死的域名不能拖住别人。
func TestResolveHostsConcurrentPerHostTimeout(t *testing.T) {
	old := ResolverHook
	defer func() { ResolverHook = old }()
	ResolverHook = func(ctx context.Context, host string) ([]string, error) {
		if host == "stuck.example" {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return []string{"9.9.9.9"}, nil
	}

	out := resolveHostsConcurrent([]string{"stuck.example", "fast.example"}, 2,
		150*time.Millisecond, 2*time.Second)
	if _, ok := out["stuck.example"]; ok {
		t.Error("卡死的域名不该出现在结果里")
	}
	if got := out["fast.example"]; len(got) != 1 || got[0] != "9.9.9.9" {
		t.Errorf("fast.example = %v，want [9.9.9.9]", got)
	}
}

// 解析失败必须**保留节点**（把域名交给内核再解析），而不是丢掉它。
func TestResolveNodeServersKeepsUnresolved(t *testing.T) {
	old := ResolverHook
	defer func() { ResolverHook = old }()
	ResolverHook = func(ctx context.Context, host string) ([]string, error) {
		if host == "ok.example" {
			return []string{"2606:4700::1", "5.6.7.8"}, nil
		}
		return nil, fmt.Errorf("no such host")
	}

	nodes := []map[string]any{
		{"name": "a", "type": "trojan", "server": "ok.example", "port": 443},
		{"name": "b", "type": "trojan", "server": "dead.example", "port": 443},
	}
	kept, resolved, failed, _, _ := ResolveNodeServers(nodes, true)
	if resolved != 1 || failed != 1 {
		t.Fatalf("resolved=%d failed=%d，want 1/1", resolved, failed)
	}
	if len(kept) != 2 {
		t.Fatalf("解析失败也要保留节点，得到 %d 个", len(kept))
	}
	// 有 IPv4 必选 IPv4（v6 字面量写进 server 会让 mihomo 报 ip version error）。
	if got := kept[0]["server"]; got != "5.6.7.8" {
		t.Errorf("server = %v，want 5.6.7.8（v4 优先）", got)
	}
	if got := kept[1]["server"]; got != "dead.example" {
		t.Errorf("解析失败的节点应保留域名，得到 %v", got)
	}
}
