package subout

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"time"
)

func liveNodes(t interface{ Fatalf(string, ...any) }) ([]map[string]any, error) {
	subURL := os.Getenv("XEHN_SUB_URL")
	if subURL == "" {
		subURL = "https://mihomo.xiaolei.qzz.io/f42cc5e2-5342-413b-af0e-fce43c2866e1/sub?target=vg"
	}
	cli := &http.Client{Timeout: 30 * time.Second}
	req, _ := http.NewRequest(http.MethodGet, subURL, nil)
	req.Header.Set("User-Agent", "clash.meta")
	resp, err := cli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("拉订阅失败: %w", err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	nodes, format, err := ParseSubscriptionWithSecret(raw, "")
	if err != nil {
		return nil, fmt.Errorf("解析失败(%s): %w", format, err)
	}
	return nodes, nil
}
