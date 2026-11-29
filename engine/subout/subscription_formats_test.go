package subout

import (
	"bytes"
	"encoding/base64"
	"testing"

	"github.com/metacubex/age"
	"github.com/metacubex/age/armor"
)

// 2026-11-21 真机：用户导入的订阅是 base64 的 vless 链接列表，只按 Clash YAML
// 解析就会「看不到节点」。这里覆盖三种格式 + age 加密。
func TestParseSubscriptionFormats(t *testing.T) {
	uri := "vless://11111111-2222-3333-4444-555555555555@1.2.3.4:443" +
		"?encryption=none&security=tls&sni=a.com&type=ws&host=a.com&path=%2Fws#测试节点"

	// 1) base64 的 URI 列表
	b64 := base64.StdEncoding.EncodeToString([]byte(uri))
	nodes, note, err := ParseSubscriptionWithSecret([]byte(b64), "")
	if err != nil {
		t.Fatalf("base64 URI 列表解析失败: %v", err)
	}
	if len(nodes) != 1 {
		t.Fatalf("base64 URI 列表: want 1 node, got %d (%s)", len(nodes), note)
	}
	if typ, _ := nodes[0]["type"].(string); typ != "vless" {
		t.Fatalf("base64 URI 列表: type=%q want vless", typ)
	}

	// 2) 普通 Clash YAML
	yamlText := []byte("proxies:\n  - {name: A, type: ss, server: 1.1.1.1, port: 8388, cipher: aes-128-gcm, password: x}\n")
	nodes, _, err = ParseSubscriptionWithSecret(yamlText, "")
	if err != nil || len(nodes) != 1 {
		t.Fatalf("Clash YAML 解析失败: err=%v nodes=%d", err, len(nodes))
	}

	// 3) base64(Clash YAML)
	b64Yaml := base64.StdEncoding.EncodeToString(yamlText)
	nodes, _, err = ParseSubscriptionWithSecret([]byte(b64Yaml), "")
	if err != nil || len(nodes) != 1 {
		t.Fatalf("base64 Clash YAML 解析失败: err=%v nodes=%d", err, len(nodes))
	}

	// 4) age 加密（armor）：私钥正确 → 解密并解析
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatalf("生成 age 身份失败: %v", err)
	}
	var enc bytes.Buffer
	aw := armor.NewWriter(&enc)
	w, err := age.Encrypt(aw, identity.Recipient())
	if err != nil {
		t.Fatalf("age 加密失败: %v", err)
	}
	if _, err := w.Write(yamlText); err != nil {
		t.Fatalf("age 写入失败: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("age 关闭失败: %v", err)
	}
	if err := aw.Close(); err != nil {
		t.Fatalf("armor 关闭失败: %v", err)
	}
	nodes, _, err = ParseSubscriptionWithSecret(enc.Bytes(), identity.String())
	if err != nil || len(nodes) != 1 {
		t.Fatalf("age 解密解析失败: err=%v nodes=%d", err, len(nodes))
	}
	// 没给私钥时必须给出可操作的提示
	if _, _, err := ParseSubscriptionWithSecret(enc.Bytes(), ""); err == nil {
		t.Fatalf("age 加密但没给私钥，应当报错")
	}
}
