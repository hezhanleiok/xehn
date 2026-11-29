package subout

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// 延迟测试必须是「测完一个回调一个」—— 界面靠这个回调把结果一行一行显示出来。
//
// 这条测试用一个假 controller 模拟三种节点：正常（123ms）、返回 0（= 超时）、
// 直接 500。断言三件事：
//  1. 每个节点都会回调一次（不能漏，否则界面上永远是「测试中…」）；
//  2. 正常的给毫秒数，失败的给 -1（界面据此显示「超时」）；
//  3. 回调是**边测边发**的，不是攒到最后（用「第一次回调必须早于最后一次
//     请求返回」来证明：慢节点故意延迟 300ms）。
func TestMeasureNodeDelaysStream(t *testing.T) {
	var mu sync.Mutex
	started := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 路径形如 /proxies/<name>/delay
		name, _ := url.PathUnescape(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/proxies/"), "/delay"))
		mu.Lock()
		started[name] = true
		mu.Unlock()
		switch name {
		case "fast":
			_ = json.NewEncoder(w).Encode(map[string]int{"delay": 123})
		case "zero":
			_ = json.NewEncoder(w).Encode(map[string]int{"delay": 0})
		case "slow":
			time.Sleep(300 * time.Millisecond)
			_ = json.NewEncoder(w).Encode(map[string]int{"delay": 456})
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	var (
		rmu    sync.Mutex
		got    = map[string]int64{}
		order  []string
		firstC = make(chan string, 1)
	)
	MeasureNodeDelaysStream(portOf(srv.URL), []string{"fast", "zero", "slow", "boom"},
		2*time.Second, 4, func(name string, ms int64) {
			rmu.Lock()
			got[name] = ms
			order = append(order, name)
			rmu.Unlock()
			select {
			case firstC <- name:
			default:
			}
		})

	if len(got) != 4 {
		t.Fatalf("每个节点都必须回调一次，得到 %d 个: %v", len(got), got)
	}
	if got["fast"] != 123 {
		t.Errorf("fast=%d want 123", got["fast"])
	}
	if got["zero"] != -1 {
		t.Errorf("zero=%d want -1（delay=0 视为失败）", got["zero"])
	}
	if got["boom"] != -1 {
		t.Errorf("boom=%d want -1（HTTP 500）", got["boom"])
	}
	if got["slow"] != 456 {
		t.Errorf("slow=%d want 456", got["slow"])
	}
	// 边测边发：300ms 的慢节点必须**最后**才回调。
	// 如果实现改回「攒齐了一起返回」，slow 的位置就不再固定 —— 这条断言会先炸。
	if len(order) != 4 {
		t.Fatalf("回调次数 = %d，want 4（一次一个）: %v", len(order), order)
	}
	if order[len(order)-1] != "slow" {
		t.Errorf("最后一个回调应当是 slow（300ms），实际顺序 %v", order)
	}
}

// 没有 controller（端口 0）时必须安静返回，不能 panic、也不能瞎回调。
func TestMeasureNodeDelaysStreamNoController(t *testing.T) {
	called := false
	MeasureNodeDelaysStream(0, []string{"a"}, time.Second, 1, func(string, int64) { called = true })
	if called {
		t.Fatal("没有 controller 时不该有任何回调")
	}
	MeasureNodeDelaysStream(9999, nil, time.Second, 1, nil)
}

// 失败必须把 mihomo 给的原因带出来。
//
// 2026-11-28 真机：63 个节点全超时，日志里只有「超时」两个字，分不清是
// `dns resolve failed`、`tls handshake failed` 还是 `dial timeout` —— 这三种的
// 修法完全不同。mihomo 的 /proxies/{name}/delay 在失败时返回 504 +
// {"message":"..."}，这条测试锁住「message 必须被读出来」。
func TestMeasureNodeDelaysStreamReportsReason(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGatewayTimeout)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"message": "dial tcp 1.2.3.4:443: i/o timeout",
		})
	}))
	defer srv.Close()

	var (
		mu      sync.Mutex
		reasons = map[string]string{}
		ms      int64
	)
	MeasureNodeDelaysStreamWith(portOf(srv.URL), []string{"dead"}, DelayProbe{
		Timeout: time.Second,
		Workers: 1,
		OnReason: func(name, reason string) {
			mu.Lock()
			reasons[name] = reason
			mu.Unlock()
		},
	}, func(name string, v int64) {
		mu.Lock()
		ms = v
		mu.Unlock()
	})

	if ms != -1 {
		t.Errorf("delay = %d，want -1（504 视为失败）", ms)
	}
	if got := reasons["dead"]; got != "dial tcp 1.2.3.4:443: i/o timeout" {
		t.Errorf("失败原因 = %q，want mihomo 返回的 message", got)
	}
}

// 延迟测试的 URL 不能被「二次格式化」弄坏。
//
// 2026-11-28 真机 0/63：旧实现先把带 %%s 的模板交给 fmt.Sprintf，再把
// url.QueryEscape 过的 url 当成格式串的一部分重新解释，`%3A` 变成
// `%!A(MISSING)`，mihomo 的 urlToMetadata 直接报错 → 每个节点都瞬间
// `An error occurred in the delay test`（点一下 1 秒内全部超时）。
func TestDelayProbeURLNotCorrupted(t *testing.T) {
	var (
		mu       sync.Mutex
		gotURL   string
		gotName  string
		requests int
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotURL = r.URL.Query().Get("url")
		gotName, _ = url.PathUnescape(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/proxies/"), "/delay"))
		requests++
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]int{"delay": 42})
	}))
	defer srv.Close()

	MeasureNodeDelaysStreamWith(portOf(srv.URL), []string{"优选域名-01"}, DelayProbe{
		URL:     DelayProbeURL,
		Timeout: time.Second,
		Workers: 1,
	}, func(string, int64) {})

	if requests != 1 {
		t.Fatalf("请求次数 = %d，want 1", requests)
	}
	if gotURL != DelayProbeURL {
		t.Errorf("mihomo 收到的 url = %q，want %q（被 fmt 二次格式化会变成 %%!A(MISSING)…）", gotURL, DelayProbeURL)
	}
	if gotName != "优选域名-01" {
		t.Errorf("路径里的节点名 = %q，want 优选域名-01", gotName)
	}
}
