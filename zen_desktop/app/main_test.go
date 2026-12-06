package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"strings"
	"testing"
)

func TestLicenseDecisionFailureKind(t *testing.T) {
	if got := licenseDecisionFailureKind(&AuthHelperResponse{Success: false}); got != "helper_rejected" {
		t.Errorf("helper business rejection = %q, want helper_rejected", got)
	}
	if got := licenseDecisionFailureKind(nil); got != "helper_unavailable" {
		t.Errorf("missing helper response = %q, want helper_unavailable", got)
	}
}

// TestResolveWasmAssetMatrix 钉住 wasm 响应的四种构建预期组合：
// release=有钥+密文解密，debug=无钥+明文原样，两种错配一律拒绝。
// 三端各有一份 resolveWasmAsset，此表防止后续改动在某一端漂移。
func TestResolveWasmAssetMatrix(t *testing.T) {
	key := bytes.Repeat([]byte{0x5a}, 32)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := bytes.Repeat([]byte{7}, gcm.NonceSize())
	plain := []byte("plain-wasm")
	sealed := append(append(append([]byte{}, sealedWasmMagic...), nonce...), gcm.Seal(nil, nonce, plain, nil)...)

	orig := wasmAssetKey
	defer func() { wasmAssetKey = orig }()

	cases := []struct {
		name string
		key  string
		data []byte
		want []byte
		bad  bool
	}{
		{"release: key+sealed -> plain", strings.Repeat("5a", 32), sealed, plain, false},
		{"debug: no-key+plain -> as-is", "", plain, plain, false},
		{"mismatch: no-key+sealed -> reject", "", sealed, nil, true},
		{"mismatch: key+plain -> reject", strings.Repeat("5a", 32), plain, nil, true},
		{"bad key hex + sealed -> reject", "zz", sealed, nil, true},
	}
	for _, c := range cases {
		wasmAssetKey = c.key
		got, err := resolveWasmAsset(c.data)
		if c.bad {
			if err == nil {
				t.Errorf("%s: 期望报错，实际放行 out=%q", c.name, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%s: 意外报错 %v", c.name, err)
			continue
		}
		if !bytes.Equal(got, c.want) {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}
