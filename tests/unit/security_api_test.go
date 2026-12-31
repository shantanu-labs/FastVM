package unit

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shantanuroy/airbox/pkg/api"
	"github.com/sirupsen/logrus"
)

func TestAPIKeyAuthMiddleware(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.PanicLevel)

	mgr := &mockManager{}
	server := api.NewServerWithSecurity(mgr, log, api.SecurityConfig{
		APIKey:       "test-secret-key-123",
		MaxBodyBytes: api.DefaultMaxBodyBytes,
	})
	router := server.Routes()

	// 1. /healthz remains accessible without API key for K8s probes
	healthReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	healthRR := httptest.NewRecorder()
	router.ServeHTTP(healthRR, healthReq)
	if healthRR.Code != http.StatusOK {
		t.Fatalf("expected /healthz 200 without auth, got %d", healthRR.Code)
	}

	payload := `{"language":"python","code":"print(1)"}`

	// 2. Missing API key -> 401
	unauthReq := httptest.NewRequest(http.MethodPost, "/v1/execute", bytes.NewBufferString(payload))
	unauthRR := httptest.NewRecorder()
	router.ServeHTTP(unauthRR, unauthReq)
	if unauthRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 without API key, got %d", unauthRR.Code)
	}

	// 3. Wrong API key -> 401
	wrongReq := httptest.NewRequest(http.MethodPost, "/v1/execute", bytes.NewBufferString(payload))
	wrongReq.Header.Set("Authorization", "Bearer wrong-key")
	wrongRR := httptest.NewRecorder()
	router.ServeHTTP(wrongRR, wrongReq)
	if wrongRR.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 with wrong API key, got %d", wrongRR.Code)
	}

	// 4. Valid Bearer token -> 200
	bearerReq := httptest.NewRequest(http.MethodPost, "/v1/execute", bytes.NewBufferString(payload))
	bearerReq.Header.Set("Authorization", "Bearer test-secret-key-123")
	bearerRR := httptest.NewRecorder()
	router.ServeHTTP(bearerRR, bearerReq)
	if bearerRR.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid Bearer token, got %d: %s", bearerRR.Code, bearerRR.Body.String())
	}

	// 5. Valid X-API-Key header -> 200
	headerReq := httptest.NewRequest(http.MethodPost, "/v1/execute", bytes.NewBufferString(payload))
	headerReq.Header.Set("X-API-Key", "test-secret-key-123")
	headerRR := httptest.NewRecorder()
	router.ServeHTTP(headerRR, headerReq)
	if headerRR.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid X-API-Key, got %d: %s", headerRR.Code, headerRR.Body.String())
	}
}

func TestMaxBodyBytesEnforcement(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.PanicLevel)

	mgr := &mockManager{}
	server := api.NewServerWithSecurity(mgr, log, api.SecurityConfig{
		MaxBodyBytes: 128,
	})
	router := server.Routes()

	oversized := api.ExecuteRequest{
		Language: "python",
		Code:     "x = '" + strings.Repeat("A", 512) + "'",
	}
	body, _ := json.Marshal(oversized)

	req := httptest.NewRequest(http.MethodPost, "/v1/execute", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 Request Entity Too Large, got %d: %s", rr.Code, rr.Body.String())
	}
}

func TestRateLimitMiddleware(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.PanicLevel)

	mgr := &mockManager{}
	server := api.NewServerWithSecurity(mgr, log, api.SecurityConfig{
		MaxBodyBytes:   api.DefaultMaxBodyBytes,
		RateLimitRPS:   1,
		RateLimitBurst: 2,
	})
	router := server.Routes()

	payload := `{"language":"python","code":"print(1)"}`

	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/execute", bytes.NewBufferString(payload))
		req.RemoteAddr = "203.0.113.10:12345"
		rr := httptest.NewRecorder()
		router.ServeHTTP(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("request %d expected 200 within burst, got %d", i+1, rr.Code)
		}
	}

	// Third immediate request from same IP should be rate-limited
	req := httptest.NewRequest(http.MethodPost, "/v1/execute", bytes.NewBufferString(payload))
	req.RemoteAddr = "203.0.113.10:12345"
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)
	if rr.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 Too Many Requests after burst exhausted, got %d", rr.Code)
	}
	if rr.Header().Get("Retry-After") == "" {
		t.Errorf("expected Retry-After header on 429 response")
	}

	// /healthz should bypass rate limiting
	hReq := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	hReq.RemoteAddr = "203.0.113.10:12345"
	hRR := httptest.NewRecorder()
	router.ServeHTTP(hRR, hReq)
	if hRR.Code != http.StatusOK {
		t.Fatalf("expected /healthz to bypass rate limit, got %d", hRR.Code)
	}
}

func TestSecurityHeaders(t *testing.T) {
	log := logrus.New()
	log.SetLevel(logrus.PanicLevel)

	mgr := &mockManager{}
	server := api.NewServer(mgr, log)
	router := server.Routes()

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rr := httptest.NewRecorder()
	router.ServeHTTP(rr, req)

	if got := rr.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Errorf("expected X-Content-Type-Options=nosniff, got %q", got)
	}
	if got := rr.Header().Get("X-Frame-Options"); got != "DENY" {
		t.Errorf("expected X-Frame-Options=DENY, got %q", got)
	}
}
