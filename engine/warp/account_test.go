package warp

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeTestAccount 落一份可用的账号文件，并把 mtime 调到 age 之前。
func writeTestAccount(t *testing.T, path string, age time.Duration) account {
	t.Helper()
	a := account{
		ID:            "dev-test",
		Token:         "tok-test",
		PrivateKey:    "cHJpdmF0ZS1rZXktdGVzdA==",
		PeerPublicKey: "cGVlci1wdWJsaWMta2V5LXRlc3Q=",
		IPv4:          "172.16.0.2",
	}
	raw, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	old := time.Now().Add(-age)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
	return a
}

// 过期账号必须还能被读出来 —— 注册被墙时它就是唯一可用的凭据。
// 0.2.76 之前这里会直接把文件删掉，等于把一个可能还能用的账号变成没有。
func TestAccountFromCacheKeepsExpiredAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	want := writeTestAccount(t, path, accountMaxAge+24*time.Hour)

	got, fresh, err := accountFromCache(path)
	if err != nil {
		t.Fatalf("过期账号不该报错：%v", err)
	}
	if fresh {
		t.Fatal("超过 accountMaxAge 必须判为过期")
	}
	if got.PrivateKey != want.PrivateKey || got.PeerPublicKey != want.PeerPublicKey {
		t.Fatal("读出来的账号内容不对")
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("过期账号文件不能被删掉：%v", err)
	}
}

// 有效期内的账号要被判为 fresh（这条路径不联网、不注册）。
func TestAccountFromCacheFreshAccount(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	writeTestAccount(t, path, time.Hour)
	if _, fresh, err := accountFromCache(path); err != nil || !fresh {
		t.Fatalf("1 小时前的账号应判为有效（err=%v fresh=%v）", err, fresh)
	}
}

// 没有缓存文件时必须走注册分支（这里只验证错误类型，不真的联网）。
func TestAccountFromCacheMissingFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nope.json")
	if _, fresh, err := accountFromCache(path); err == nil || fresh {
		t.Fatalf("文件不存在应返回错误（fresh=%v err=%v）", fresh, err)
	}
}

// 上层喂进来的账号 JSON 直接生效，绝不会触发注册（离线可用）。
func TestLoadOrRegisterAccountUsesSuppliedJSON(t *testing.T) {
	var said []string
	raw := `{"private_key":"cHJpdg==","peer_public_key":"cHVi","ipv4":"172.16.0.9"}`
	got, err := LoadOrRegisterAccount(context.Background(),
		filepath.Join(t.TempDir(), "account.json"), raw, func(s string) { said = append(said, s) })
	if err != nil {
		t.Fatalf("喂入账号不该失败：%v", err)
	}
	if got != raw {
		t.Fatalf("应原样返回喂入的 JSON，得到 %q", got)
	}
	if strings.Join(said, "") != "" {
		t.Fatalf("这条路径不该有任何报告，得到 %v", said)
	}
	if warpPrivateKey != "cHJpdg==" {
		t.Fatalf("账号没有被应用到全局：%q", warpPrivateKey)
	}
}
