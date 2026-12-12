package main

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func setZenConfigForTest(t *testing.T, path string, data map[string]interface{}) {
	t.Helper()
	zenConfigMu.Lock()
	zenConfigPath = path
	zenConfigData = data
	zenConfigMu.Unlock()
	t.Cleanup(func() {
		zenConfigMu.Lock()
		zenConfigPath = ""
		zenConfigData = nil
		zenConfigMu.Unlock()
	})
}

func TestLicenseDecisionFailureKind(t *testing.T) {
	if got := licenseDecisionFailureKind(&AuthHelperResponse{Success: false}); got != "helper_rejected" {
		t.Errorf("helper business rejection = %q, want helper_rejected", got)
	}
	if got := licenseDecisionFailureKind(nil); got != "helper_unavailable" {
		t.Errorf("missing helper response = %q, want helper_unavailable", got)
	}
}

func TestHandleZenConfigReportsPersistFailure(t *testing.T) {
	original := map[string]interface{}{"tdxMode": float64(9004)}
	setZenConfigForTest(t, filepath.Join(t.TempDir(), "missing", "settings.json"), original)

	req := httptest.NewRequest(http.MethodPost, "/api/zenconfig", strings.NewReader(`{"zenConfig":{"tdxMode":9005}}`))
	rec := httptest.NewRecorder()
	handleZenConfig(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusInternalServerError)
	}
	var response struct {
		Success bool `json:"success"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if response.Success {
		t.Error("success = true, want false when persistence fails")
	}
	if got := getZenConfig(); !reflect.DeepEqual(got, original) {
		t.Errorf("in-memory config changed after failed save: got %#v, want %#v", got, original)
	}
}

func TestHandleZenConfigPersistsAndUpdatesMemory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	setZenConfigForTest(t, path, map[string]interface{}{"tdxMode": float64(9004)})

	req := httptest.NewRequest(http.MethodPost, "/api/zenconfig", strings.NewReader(`{"zenConfig":{"tdxMode":9005}}`))
	rec := httptest.NewRecorder()
	handleZenConfig(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	want := map[string]interface{}{"tdxMode": float64(9005)}
	if got := getZenConfig(); !reflect.DeepEqual(got, want) {
		t.Errorf("in-memory config = %#v, want %#v", got, want)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read saved config: %v", err)
	}
	var saved struct {
		ZenConfig map[string]interface{} `json:"zenConfig"`
	}
	if err := json.Unmarshal(data, &saved); err != nil {
		t.Fatalf("decode saved config: %v", err)
	}
	if !reflect.DeepEqual(saved.ZenConfig, want) {
		t.Errorf("saved config = %#v, want %#v", saved.ZenConfig, want)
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
