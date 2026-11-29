package subout

import (
	"net/http"
	"strings"
	"testing"
)

// 0.2.85 真机根因的回归测试：`ws-opts.headers` 里不能同时存在两种写法的 host。
//
// 用户订阅（20 个 vless+ws 节点）里的键是小写 `host`，而旧的 patchTLSHost
// 只查大写的 `Host`，于是补出第二个键：
//
//	{"Host":"mfa.gov.ua","host":"abc.zey.kdns.fr"}
//	           ↑ 伪装域名          ↑ 真实 CDN 后端
//
// mihomo 的 vless 走 `for k,v := range Headers { Headers.Add(k,v) }`，
// http.Header 归一化后取值退化成 slice[0]，而 **map 顺序随机** ——
// 实测 12.6% 拿到正确后端、87.4% 拿到伪装域名，后者被 Cloudflare 打回 403。
// 真机表现：「20 个节点只有 3 个有延迟」，连上后过一会儿上下行归 0。
func TestPatchTLSHostKeepsSingleHostHeader(t *testing.T) {
	cases := []struct {
		name     string
		proxy    map[string]any
		wantHost string
	}{
		{
			name: "订阅用小写 host，不得再补一个大写 Host",
			proxy: map[string]any{
				"type":       "vless",
				"tls":        true,
				"servername": "abc.zey.kdns.fr",
				"ws-opts": map[string]any{
					"path":    "/?ed=2560",
					"headers": map[string]any{"host": "abc.zey.kdns.fr"},
				},
			},
			wantHost: "abc.zey.kdns.fr",
		},
		{
			name: "订阅什么 host 都没配，补的必须是 servername 而不是伪装域名",
			proxy: map[string]any{
				"type":       "vless",
				"tls":        true,
				"servername": "abc.zey.kdns.fr",
				"ws-opts":    map[string]any{"path": "/?ed=2560"},
			},
			wantHost: "abc.zey.kdns.fr",
		},
		{
			name: "订阅连 servername 都没配，才退回原域名",
			proxy: map[string]any{
				"type":    "vless",
				"tls":     true,
				"ws-opts": map[string]any{"path": "/ws"},
			},
			wantHost: "real.example.com",
		},
		{
			name: "连 ws-opts 都没有时不能凭空造一个",
			proxy: map[string]any{
				"type": "vless",
				"tls":  true,
			},
			wantHost: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			patchTLSHost(c.proxy, "real.example.com")
			ws, _ := c.proxy["ws-opts"].(map[string]any)
			if ws == nil {
				if c.wantHost != "" {
					t.Fatalf("ws-opts 没生成，期望 host=%q", c.wantHost)
				}
				return
			}
			hdr, _ := ws["headers"].(map[string]any)
			if n := countHostKeys(hdr); n > 1 {
				t.Fatalf("headers 里有 %d 个 host 键（大小写不敏感），会造成取值随机: %v", n, hdr)
			}
			if got := wsHeaderValue(hdr, "Host"); got != c.wantHost {
				t.Fatalf("host = %q, 期望 %q (headers=%v)", got, c.wantHost, hdr)
			}
		})
	}
}

// 从 map 还原成 mihomo 内部真正的 http.Header，验证「Get("Host") 唯一且正确」。
//
// 这一步比只看 map 更接近事实：mihomo 是用 Add 灌进 http.Header 的，
// 重复键在那里才会露馅（两个值进同一个 slice，取值看顺序）。
func TestPatchTLSHostSurvivesMihomoHeaderAdd(t *testing.T) {
	p := map[string]any{
		"type":       "vless",
		"tls":        true,
		"servername": "abc.zey.kdns.fr",
		"ws-opts": map[string]any{
			"path":    "/?ed=2560",
			"headers": map[string]any{"host": "abc.zey.kdns.fr"},
		},
	}
	patchTLSHost(p, "mfa.gov.ua") // server 是伪装域名

	ws, _ := p["ws-opts"].(map[string]any)
	hdr, _ := ws["headers"].(map[string]any)
	// 完全复刻 mihomo adapter/outbound/vless.go 的做法。
	real := http.Header{}
	for k, v := range hdr {
		s, _ := v.(string)
		real.Add(k, s)
	}
	if got := real.Get("Host"); got != "abc.zey.kdns.fr" {
		t.Fatalf(`http.Header.Get("Host") = %q, 期望真实后端 abc.zey.kdns.fr`, got)
	}
	if vals := real.Values("Host"); len(vals) != 1 {
		t.Fatalf("Host 有 %d 个值，mihomo 只会取第一个（顺序随机）: %v", len(vals), vals)
	}
}

// 大小写混写的键也要认出来，不能重复补。
func TestWSHeaderValueCaseInsensitive(t *testing.T) {
	hdr := map[string]any{"HOST": "  abc.zey.kdns.fr  "}
	if got := wsHeaderValue(hdr, "Host"); got != "abc.zey.kdns.fr" {
		t.Fatalf("wsHeaderValue = %q", got)
	}
	if got := wsHeaderValue(map[string]any{}, "Host"); got != "" {
		t.Fatalf("空 map 应为空，得到 %q", got)
	}
	if got := wsHeaderValue(map[string]any{"host": "   "}, "Host"); got != "" {
		t.Fatalf("纯空白应视为未配置，得到 %q", got)
	}
}

// setWSHeader 复用已有键名，不制造第二种写法。
func TestSetWSHeaderReusesExistingKey(t *testing.T) {
	hdr := map[string]any{"host": ""}
	setWSHeader(hdr, "Host", "abc.zey.kdns.fr")
	if len(hdr) != 1 {
		t.Fatalf("键数 = %d，应复用已有的小写键: %v", len(hdr), hdr)
	}
	if got, _ := hdr["host"].(string); got != "abc.zey.kdns.fr" {
		t.Fatalf("小写 host 没被填上: %v", hdr)
	}
	// 已有非空值时不覆盖（订阅显式配置优先）。
	setWSHeader(hdr, "Host", "other.com")
	if got, _ := hdr["host"].(string); got != "abc.zey.kdns.fr" {
		t.Fatalf("覆盖了订阅显式配置的值: %v", hdr)
	}
}

// normalizeTransport 处理扁平 host 键时，同样不能和已有的小写 host 撞车。
func TestNormalizeTransportNoDuplicateHost(t *testing.T) {
	p := map[string]any{
		"type":    "vless",
		"network": "ws",
		"path":    "/?ed=2560",
		"host":    "flat.example.com",
		"ws-opts": map[string]any{"headers": map[string]any{"host": "abc.zey.kdns.fr"}},
	}
	normalizeTransport(p)
	ws, _ := p["ws-opts"].(map[string]any)
	hdr, _ := ws["headers"].(map[string]any)
	if n := countHostKeys(hdr); n != 1 {
		t.Fatalf("headers 里有 %d 个 host 键: %v", n, hdr)
	}
	if got := wsHeaderValue(hdr, "Host"); got != "abc.zey.kdns.fr" {
		t.Fatalf("host = %q，嵌套配置应当优先于扁平键", got)
	}
	flat, _ := ws["path"].(string)
	if !strings.Contains(flat, "ed=2560") {
		t.Fatalf("path 丢了: %v", ws)
	}
}

// countHostKeys 统计 host（大小写不敏感）键的数量。
func countHostKeys(hdr map[string]any) int {
	n := 0
	for k := range hdr {
		if strings.EqualFold(k, "Host") {
			n++
		}
	}
	return n
}

// 反证：如果按旧代码那样塞两个 host 键，mihomo 侧的取值就是不确定的。
//
// 这条测试不复刻 bug，而是钉住「为什么必须只有一个键」——它模拟
// adapter/outbound/vless.go 的 Add 行为，证明双键会让 Get("Host") 随机。
func TestDuplicateHostHeaderIsNondeterministic(t *testing.T) {
	src := map[string]string{"Host": "mfa.gov.ua", "host": "abc.zey.kdns.fr"}
	right, wrong := 0, 0
	for i := 0; i < 5000; i++ {
		h := http.Header{}
		for k, v := range src {
			h.Add(k, v) // 完全复刻 mihomo 的做法（map 遍历顺序随机）
		}
		if h.Get("Host") == "abc.zey.kdns.fr" {
			right++
		} else {
			wrong++
		}
	}
	// 只要两种结果都出现过，就说明双键必然不可靠。
	if right == 0 || wrong == 0 {
		t.Fatalf("双键居然稳定（right=%d wrong=%d）—— 若真如此，本修复的前提变了", right, wrong)
	}
	t.Logf("双键采样：正确 %d 次 / 错误 %d 次（错误占比 %.1f%%）",
		right, wrong, float64(wrong)*100/float64(right+wrong))
}
