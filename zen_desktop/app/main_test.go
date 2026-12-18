package main

import (
	"net/http"
	"net/http/httptest"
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
