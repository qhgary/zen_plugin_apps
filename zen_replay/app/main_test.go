package main

import (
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

func TestValidWasmAssetHeaders(t *testing.T) {
	if !validWasmAsset([]byte("\x00asm\x01\x00\x00\x00")) {
		t.Error("plain wasm header was rejected")
	}
	if !validWasmAsset(append(append([]byte{}, sealedWasmMagic...), make([]byte, 12+16)...)) {
		t.Error("sealed wasm header was rejected")
	}
	if validWasmAsset([]byte("not wasm")) {
		t.Error("invalid wasm header was accepted")
	}
}

func TestEntryCORSRequiresExactOrigin(t *testing.T) {
	cases := []struct {
		name   string
		origin string
		target string
		want   bool
	}{
		{"same origin", "http://127.0.0.1:5001", "http://127.0.0.1:5001/", true},
		{"different port", "http://127.0.0.1:5002", "http://127.0.0.1:5001/", false},
		{"different scheme", "https://127.0.0.1:5001", "http://127.0.0.1:5001/", false},
		{"different loopback host", "http://localhost:5001", "http://127.0.0.1:5001/", false},
		{"normalized default port", "http://localhost:80", "http://localhost/", true},
		{"origin path rejected", "http://127.0.0.1:5001/evil", "http://127.0.0.1:5001/", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", tc.target, nil)
			if got := isRequestOrigin(tc.origin, req); got != tc.want {
				t.Errorf("isRequestOrigin(%q, %q) = %v, want %v", tc.origin, tc.target, got, tc.want)
			}
		})
	}
}

func TestLoopbackHostGuardRejectsForgedOriginAndHostPort(t *testing.T) {
	handler := loopbackHostGuard(5001, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entryCORS(w, r)
		w.WriteHeader(http.StatusNoContent)
	}))
	for _, host := range []string{
		"evil.com:5001",
		"127.0.0.1:5002",
		"127.0.0.1:5001/path",
	} {
		t.Run(host, func(t *testing.T) {
			req := httptest.NewRequest("GET", "http://127.0.0.1:5001/", nil)
			req.Host = host
			req.Header.Set("Origin", "http://127.0.0.1:5001")
			resp := httptest.NewRecorder()

			handler.ServeHTTP(resp, req)

			if resp.Code != http.StatusForbidden {
				t.Fatalf("Host %q status = %d, want %d", host, resp.Code, http.StatusForbidden)
			}
			if got := resp.Header().Get("Access-Control-Allow-Origin"); got != "" {
				t.Fatalf("Host %q received ACAO %q", host, got)
			}
		})
	}

	validReq := httptest.NewRequest("GET", "http://localhost:5001/", nil)
	validReq.Header.Set("Origin", "http://localhost:5001")
	validResp := httptest.NewRecorder()
	handler.ServeHTTP(validResp, validReq)
	if validResp.Code != http.StatusNoContent {
		t.Fatalf("valid listener Host/Origin status = %d, want %d", validResp.Code, http.StatusNoContent)
	}
	if got := validResp.Header().Get("Access-Control-Allow-Origin"); got != "http://localhost:5001" {
		t.Fatalf("valid listener Origin got ACAO %q", got)
	}
}
