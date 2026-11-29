package subout

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

// 真机复现：正式内核的 DNS 段（respect-rules + DoH + IP-CIDR 钉住解析器）
// 能不能通过**节点**解析域名。
//
// 2026-11-28 真机「连接成功但所有网页打不开」，日志是
// `all DNS requests failed, first error: ws closed: 1005` ——
// 节点不承载 UDP，裸 UDP 53 被服务端关掉。这里验证 DoH（TCP）能通。
func TestLiveDoHThroughNode(t *testing.T) {
	if os.Getenv("XEHN_LIVE") != "1" {
		t.Skip("set XEHN_LIVE=1")
	}
	nodes, err := liveNodes(t)
	if err != nil {
		t.Fatal(err)
	}
	kept, _, _, _, _ := ResolveNodeServers(nodes, true)
	if len(kept) > 6 {
		kept = kept[:6]
	}
	ports := []int{freePort(), freePort(), freePort()}
	var proxyBlock strings.Builder
	for _, p := range kept {
		fmt.Fprintf(&proxyBlock, "  - name: %q\n    type: %q\n", p["name"], p["type"])
		for _, k := range []string{"server", "port", "uuid", "tls", "servername", "network", "udp", "client-fingerprint", "skip-cert-verify", "ws-opts", "ech-opts"} {
			if v, ok := p[k]; ok {
				fmt.Fprintf(&proxyBlock, "    %s: %s\n", k, yamlValue(v))
			}
		}
	}
	var groupBlock strings.Builder
	for _, p := range kept {
		fmt.Fprintf(&groupBlock, "      - %q\n", p["name"])
	}
	// 用 raw string 保证换行是换行（之前用 "\n" 拼被工具链吃成了 /n）。
	cfg := strings.NewReplacer(
		"@MIXED@", fmt.Sprint(ports[0]),
		"@API@", fmt.Sprint(ports[2]),
		"@PROXIES@", proxyBlock.String(),
		"@GROUP@", groupBlock.String(),
	).Replace(`mixed-port: @MIXED@
external-controller: 127.0.0.1:@API@
mode: rule
log-level: info
ipv6: false
tcp-concurrent: true
dns:
  enable: true
  ipv6: false
  enhanced-mode: redir-host
  respect-rules: true
  nameserver:
    - https://1.1.1.1/dns-query
    - https://8.8.8.8/dns-query
  proxy-server-nameserver:
    - 1.1.1.1
    - 8.8.8.8
  default-nameserver:
    - 223.5.5.5
proxies:
@PROXIES@proxy-groups:
  - name: 订阅出口
    type: select
    proxies:
@GROUP@rules:
  - IP-CIDR,1.1.1.1/32,订阅出口
  - IP-CIDR,8.8.8.8/32,订阅出口
  - MATCH,订阅出口
`)

	SetLogf(func(s string) { fmt.Println("  " + s) })
	if err := Start(cfg); err != nil {
		t.Fatalf("启动内核失败: %v", err)
	}
	defer Stop()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) && ProbeController(ports[2]) != nil {
		time.Sleep(200 * time.Millisecond)
	}

	// 先确认节点本身此刻是通的（经 mixed-port 发一个真实 HTTP 请求），
	// 否则 DoH 的 403 可能只是「节点被限流」而不是 DoH 不可用。
	purl, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", ports[0]))
	pcli := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(purl)}}
	if r, err := pcli.Get("http://cp.cloudflare.com/generate_204"); err != nil {
		fmt.Printf("经节点的普通 HTTP: 失败 %v\n", err)
	} else {
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
		fmt.Printf("经节点的普通 HTTP: status=%d\n", r.StatusCode)
	}

	cli := &http.Client{Timeout: 20 * time.Second}
	for _, host := range []string{"www.google.com", "www.gstatic.com", "github.com"} {
		u := fmt.Sprintf("http://127.0.0.1:%d/dns/query?name=%s&type=A", ports[2], host)
		resp, err := cli.Get(u)
		if err != nil {
			fmt.Printf("DNS %-18s HTTP错误 %v\n", host, err)
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()
		var out map[string]any
		_ = json.Unmarshal(body, &out)
		fmt.Printf("DNS %-18s status=%d %s\n", host, resp.StatusCode, string(body))
	}
}

func yamlValue(v any) string {
	switch x := v.(type) {
	case string:
		return fmt.Sprintf("%q", x)
	case bool:
		if x {
			return "true"
		}
		return "false"
	case int:
		return fmt.Sprintf("%d", x)
	case map[string]any:
		var sb strings.Builder
		sb.WriteString("\n")
		for k, vv := range x {
			fmt.Fprintf(&sb, "      %s: %s\n", k, yamlValue(vv))
		}
		return sb.String()
	}
	return fmt.Sprintf("%v", v)
}
