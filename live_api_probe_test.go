package main

import (
	"context"
	"io"
	"net/http"
	"os"
	"testing"
	"time"
)

// Measures what the subscription fetch actually spends its budget on: payload
// size, whether the server compresses, and how long the transfer takes through
// a real node. Diagnostic only.
//
//	WARP_CLIENT_HOME=<app dir> XEHN_LIVE_SUB=1 go test -run TestLiveAPIProbe -v -timeout 300s
func TestLiveAPIProbe(t *testing.T) {
	if os.Getenv("XEHN_LIVE_SUB") == "" {
		t.Skip("set XEHN_LIVE_SUB=1 to run against the configured subscription")
	}
	s := loadSettings()
	fronts := subscriptionFronts(s)
	if len(fronts) == 0 {
		t.Fatal("no fronts")
	}
	front := fronts[0]
	if len(fronts) > 1 {
		front = fronts[1]
	}
	t.Logf("probing through %q", front)
	err := withTempCore(context.Background(), "api-probe", func(mp, ap int) []byte {
		return subscriptionCarrierConfig(s.CustomProxies, front, mp, ap)
	}, func(mp, _ int) error {
		for _, enc := range []string{"", "gzip", "identity"} {
			req, rerr := http.NewRequest(http.MethodGet, vpnGateAPIURL, nil)
			if rerr != nil {
				return rerr
			}
			if enc != "" {
				req.Header.Set("Accept-Encoding", enc)
			}
			start := time.Now()
			resp, derr := vpnGateProxyClient(mp, 90*time.Second).Do(req)
			if derr != nil {
				t.Logf("enc=%-8q FAILED after %.1fs: %v", enc, time.Since(start).Seconds(), derr)
				continue
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			took := time.Since(start).Seconds()
			t.Logf("enc=%-8q code=%d bytes=%d content-encoding=%q took=%.1fs (%.0f KB/s)",
				enc, resp.StatusCode, len(body), resp.Header.Get("Content-Encoding"), took,
				float64(len(body))/1024/took)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("probe failed: %v", err)
	}
}
