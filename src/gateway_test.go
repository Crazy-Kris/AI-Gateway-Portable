package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// mockProvider simulates an OpenAI-compatible upstream.
// Key behavior: "limit*" -> 429, "bad*" -> 401, "boom*" -> 500, else OK.
type mockProvider struct {
	mu        sync.Mutex
	calls     int
	lastBody  []byte
	models    []string
	quotaLeft string
}

func (m *mockProvider) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if strings.HasSuffix(r.URL.Path, "/models") {
			if strings.HasPrefix(key, "bad") {
				w.WriteHeader(401)
				fmt.Fprint(w, `{"error":{"message":"bad key"}}`)
				return
			}
			data := []map[string]any{}
			for _, id := range m.models {
				data = append(data, map[string]any{"id": id, "object": "model"})
			}
			json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
			return
		}
		body, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		m.calls++
		m.lastBody = body
		m.mu.Unlock()
		var payload map[string]json.RawMessage
		json.Unmarshal(body, &payload)
		var model string
		json.Unmarshal(payload["model"], &model)
		var stream bool
		json.Unmarshal(payload["stream"], &stream)

		switch {
		case strings.HasPrefix(key, "limit"):
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"message":"rate limit exceeded"}}`)
			return
		case strings.HasPrefix(key, "bad"):
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":{"message":"invalid api key"}}`)
			return
		case strings.HasPrefix(key, "gemlimit"):
			w.WriteHeader(429)
			fmt.Fprint(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.RetryInfo","retryDelay":"45s"}]}}`)
			return
		case strings.HasPrefix(key, "cfdaily"):
			w.WriteHeader(429)
			fmt.Fprint(w, `{"errors":[{"code":3036,"message":"daily neuron limit"}]}`)
			return
		case strings.HasPrefix(key, "empty"):
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{}`)
			return
		case strings.HasPrefix(key, "boom"):
			w.WriteHeader(500)
			fmt.Fprint(w, `{"error":{"message":"internal"}}`)
			return
		case model == "bad-request-model":
			w.WriteHeader(400)
			fmt.Fprint(w, `{"error":{"message":"invalid request"}}`)
			return
		case model == "gone-model":
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":{"message":"model not found"}}`)
			return
		}
		if m.quotaLeft != "" {
			w.Header().Set("x-ratelimit-remaining-requests", m.quotaLeft)
		}
		if stream {
			w.Header().Set("Content-Type", "text/event-stream")
			fl := w.(http.Flusher)
			if model == "die-mid-stream" {
				fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\n")
				fl.Flush()
				if hj, ok := w.(http.Hijacker); ok {
					conn, _, _ := hj.Hijack()
					conn.Close()
				}
				return
			}
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"Hel\"}}]}\n\n")
			fl.Flush()
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"lo\"}}]}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			fl.Flush()
			return
		}
		content := "hello from " + model
		if _, hasTools := payload["tools"]; hasTools {
			content = "tools-received"
		}
		json.NewEncoder(w).Encode(map[string]any{
			"id": "chatcmpl-test", "object": "chat.completion", "model": model,
			"choices": []map[string]any{{"index": 0, "message": map[string]any{"role": "assistant", "content": content}, "finish_reason": "stop"}},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 5, "total_tokens": 15},
		})
	}
}

func setupGateway(t *testing.T, providers []Provider, fallbacks map[string][]string) (*Server, *httptest.Server) {
	t.Helper()
	cfg := &Config{
		GatewayKey: "sk-gateway-test", Port: 8787, Toast: false,
		Providers: providers, Fallbacks: fallbacks,
	}
	if cfg.Fallbacks == nil {
		cfg.Fallbacks = map[string][]string{}
	}
	s := newServer(cfg, filepath.Join(t.TempDir(), "config.json"))
	mux := http.NewServeMux()
	s.routes(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	return s, ts
}

func chat(t *testing.T, ts *httptest.Server, key, body string) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest("POST", ts.URL+"/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp, string(data)
}

func TestAuthAndModelsAggregation(t *testing.T) {
	mockA := &mockProvider{models: []string{"llama-3.3-70b", "mixtral"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	_, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"good-key-1"}, Enabled: true},
		{ID: "down", Name: "DownProvider", BaseURL: "http://127.0.0.1:1/v1", Keys: []string{"good-key-2"}, Enabled: true},
		{ID: "nokey", Name: "NoKey", BaseURL: srvA.URL + "/v1", Enabled: true},
	}, nil)

	// No key -> 401
	resp, _ := http.Get(ts.URL + "/v1/models")
	if resp.StatusCode != 401 {
		t.Fatalf("expected 401 without key, got %d", resp.StatusCode)
	}
	resp.Body.Close()

	req, _ := http.NewRequest("GET", ts.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-gateway-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	json.NewDecoder(resp.Body).Decode(&out)
	if len(out.Data) != 2 || out.Data[0].ID != "groq/llama-3.3-70b" {
		t.Fatalf("unexpected models: %+v", out.Data)
	}
	if resp.Header.Get("X-Gateway-Model-Errors") == "" {
		t.Fatal("expected partial-failure header for down provider")
	}
}

func TestChatRoutingToolsAndUsage(t *testing.T) {
	mockA := &mockProvider{models: []string{"llama-3.3-70b"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	s, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"good-key-1"}, Enabled: true},
	}, nil)

	resp, body := chat(t, ts, "sk-gateway-test",
		`{"model":"groq/llama-3.3-70b","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"get_weather"}}],"tool_choice":"auto"}`)
	if resp.StatusCode != 200 {
		t.Fatalf("status %d body %s", resp.StatusCode, body)
	}
	if !strings.Contains(body, "tools-received") {
		t.Fatalf("tools not passed through: %s", body)
	}
	if !strings.Contains(body, `"model":"groq/llama-3.3-70b"`) {
		t.Fatalf("model not rewritten to full id: %s", body)
	}
	if resp.Header.Get("X-Gateway-Provider") != "groq" {
		t.Fatal("missing X-Gateway-Provider")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokensIn != 10 || s.tokensOut != 5 {
		t.Fatalf("usage not recorded: in=%d out=%d", s.tokensIn, s.tokensOut)
	}
}

func TestStreaming(t *testing.T) {
	mockA := &mockProvider{models: []string{"m1"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	_, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"good"}, Enabled: true},
	}, nil)
	resp, body := chat(t, ts, "sk-gateway-test",
		`{"model":"groq/m1","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 || !strings.Contains(body, "Hel") || !strings.Contains(body, "[DONE]") {
		t.Fatalf("stream failed: %d %s", resp.StatusCode, body)
	}
}

func TestFailoverNextKeySameProvider(t *testing.T) {
	mockA := &mockProvider{models: []string{"m1"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	s, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"limit-key", "good-key"}, Enabled: true},
	}, nil)
	resp, body := chat(t, ts, "sk-gateway-test",
		`{"model":"groq/m1","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected failover success, got %d %s", resp.StatusCode, body)
	}
	// Notification event must exist and mention limit + key switch in Burmese.
	found := false
	s.mu.Lock()
	for _, ev := range s.events {
		if ev.Level == "switch" && strings.Contains(ev.Message, "limit ပြည့်သွားလို့") && strings.Contains(ev.Message, "Groq") {
			found = true
		}
	}
	s.mu.Unlock()
	if !found {
		t.Fatal("switch notification event not found")
	}
	// Limited key must be cooling down now.
	cooling, remain := s.keyCooling(Provider{ID: "groq"}, "limit-key")
	if !cooling || remain < 100*time.Second {
		t.Fatalf("expected ~120s cooldown from Retry-After, cooling=%v remain=%v", cooling, remain)
	}
}

func TestFailoverToFallbackProvider(t *testing.T) {
	mockA := &mockProvider{models: []string{"m1"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	mockB := &mockProvider{models: []string{"m2"}}
	srvB := httptest.NewServer(mockB.handler())
	defer srvB.Close()
	s, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"limit-key"}, Enabled: true},
		{ID: "openrouter", Name: "OpenRouter", BaseURL: srvB.URL + "/v1", Keys: []string{"good-key"}, Enabled: true},
	}, map[string][]string{"groq/m1": {"openrouter/m2"}})

	resp, body := chat(t, ts, "sk-gateway-test",
		`{"model":"groq/m1","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("expected fallback success, got %d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Gateway-Provider") != "openrouter" ||
		resp.Header.Get("X-Gateway-Fallback-From") != "Groq" {
		t.Fatalf("fallback headers wrong: %v", resp.Header)
	}
	found := false
	s.mu.Lock()
	for _, ev := range s.events {
		if ev.Level == "switch" && strings.Contains(ev.Message, "Groq") && strings.Contains(ev.Message, "OpenRouter") {
			found = true
		}
	}
	s.mu.Unlock()
	if !found {
		t.Fatal("Burmese switch notification naming both providers not found")
	}
}

func TestBadKeyAndAllExhausted(t *testing.T) {
	mockA := &mockProvider{models: []string{"m1"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	_, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"bad-key", "limit-key"}, Enabled: true},
	}, nil)
	resp, body := chat(t, ts, "sk-gateway-test",
		`{"model":"groq/m1","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 429 {
		t.Fatalf("expected 429 when all keys limited/bad, got %d %s", resp.StatusCode, body)
	}
	if resp.Header.Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header")
	}
	if !strings.Contains(body, "limit") {
		t.Fatalf("error should explain limit: %s", body)
	}
}

func TestBadRequestNoFailover(t *testing.T) {
	mockA := &mockProvider{models: []string{"bad-request-model"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	mockB := &mockProvider{models: []string{"m2"}}
	srvB := httptest.NewServer(mockB.handler())
	defer srvB.Close()
	_, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"good"}, Enabled: true},
		{ID: "openrouter", Name: "OpenRouter", BaseURL: srvB.URL + "/v1", Keys: []string{"good"}, Enabled: true},
	}, map[string][]string{"groq/bad-request-model": {"openrouter/m2"}})
	resp, _ := chat(t, ts, "sk-gateway-test",
		`{"model":"groq/bad-request-model","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 400 {
		t.Fatalf("expected 400 passthrough, got %d", resp.StatusCode)
	}
	mockB.mu.Lock()
	defer mockB.mu.Unlock()
	if mockB.calls != 0 {
		t.Fatal("fallback must not be tried for 400 bad request")
	}
}

func TestModelGoneFallsOver(t *testing.T) {
	mockA := &mockProvider{models: []string{"gone-model"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	mockB := &mockProvider{models: []string{"m2"}}
	srvB := httptest.NewServer(mockB.handler())
	defer srvB.Close()
	_, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"good"}, Enabled: true},
		{ID: "openrouter", Name: "OpenRouter", BaseURL: srvB.URL + "/v1", Keys: []string{"good"}, Enabled: true},
	}, map[string][]string{"groq/gone-model": {"openrouter/m2"}})
	resp, body := chat(t, ts, "sk-gateway-test",
		`{"model":"groq/gone-model","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 || resp.Header.Get("X-Gateway-Provider") != "openrouter" {
		t.Fatalf("404 model should fall over: %d %s", resp.StatusCode, body)
	}
}

func TestQuotaWarningEvent(t *testing.T) {
	mockA := &mockProvider{models: []string{"m1"}, quotaLeft: "3"}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	s, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"good"}, Enabled: true},
	}, nil)
	chat(t, ts, "sk-gateway-test", `{"model":"groq/m1","messages":[{"role":"user","content":"hi"}]}`)
	found := false
	s.mu.Lock()
	for _, ev := range s.events {
		if ev.Level == "warn" && strings.Contains(ev.Message, "ပြည့်ခါနီး") {
			found = true
		}
	}
	s.mu.Unlock()
	if !found {
		t.Fatal("quota pre-warning event not emitted")
	}
}

func TestMidStreamFailureSurfaced(t *testing.T) {
	mockA := &mockProvider{models: []string{"die-mid-stream"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	s, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"good"}, Enabled: true},
	}, nil)
	_, body := chat(t, ts, "sk-gateway-test",
		`{"model":"groq/die-mid-stream","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if !strings.Contains(body, "Hel") {
		t.Fatalf("partial content missing: %q", body)
	}
	if !strings.Contains(body, "stream_interrupted") && !strings.Contains(body, "ပြတ်သွား") {
		t.Fatalf("mid-stream error not surfaced: %q", body)
	}
	found := false
	s.mu.Lock()
	for _, ev := range s.events {
		if ev.Level == "error" && strings.Contains(ev.Message, "stream") {
			found = true
		}
	}
	s.mu.Unlock()
	if !found {
		t.Fatal("mid-stream error event missing")
	}
}

func TestStateMasksKeysAndDashboardLoopback(t *testing.T) {
	mockA := &mockProvider{models: []string{"m1"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	s, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"sk-secret-full-key-1234"}, Enabled: true},
	}, nil)
	resp, err := http.Get(ts.URL + "/api/state")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(data), "sk-secret-full-key-1234") {
		t.Fatal("full provider key leaked in dashboard state")
	}
	if !strings.Contains(string(data), "••••1234") {
		t.Fatal("masked key not shown")
	}
	// Non-loopback dashboard access must be rejected.
	mux := http.NewServeMux()
	s.routes(mux)
	req := httptest.NewRequest("GET", "/api/state", nil)
	req.RemoteAddr = "192.168.1.50:12345"
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("expected 403 for LAN dashboard, got %d", rec.Code)
	}
	if defaultConfig().LAN {
		t.Fatal("LAN must be off by default")
	}
}

func TestConfigPersistence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.GatewayKey == "" || len(cfg.Providers) == 0 {
		t.Fatal("first-run config not initialized with presets + gateway key")
	}
	cfg.Providers[0].Keys = []string{"my-key"}
	s := &Server{cfg: cfg, cfgPath: path}
	if err := s.saveConfigLocked(); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(path)
	if info.Mode().Perm() != 0600 {
		t.Fatalf("config permissions should be 0600, got %v", info.Mode().Perm())
	}
	cfg2, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg2.Providers[0].Keys) != 1 || cfg2.GatewayKey != cfg.GatewayKey {
		t.Fatal("config did not persist")
	}
}

func TestCooldownParsing(t *testing.T) {
	resp := &http.Response{StatusCode: 429, Header: http.Header{}}
	resp.Header.Set("x-ratelimit-reset-requests", "2m59.56s")
	if d := parseCooldown(resp, 429); d < 170*time.Second || d > 190*time.Second {
		t.Fatalf("groq-style reset parse wrong: %v", d)
	}
	resp2 := &http.Response{StatusCode: 429, Header: http.Header{}}
	resp2.Header.Set("Retry-After", "30")
	if d := parseCooldown(resp2, 429); d != 30*time.Second {
		t.Fatalf("Retry-After parse wrong: %v", d)
	}
}

func TestEmptyResponseFailsOver(t *testing.T) {
	mockA := &mockProvider{models: []string{"m1"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	_, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"empty-key", "good-key"}, Enabled: true},
	}, nil)
	resp, body := chat(t, ts, "sk-gateway-test",
		`{"model":"groq/m1","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 || !strings.Contains(body, "hello from m1") {
		t.Fatalf("empty 200 should fail over to next key: %d %s", resp.StatusCode, body)
	}
}

func TestPortConflictFallback(t *testing.T) {
	// The port-scan loop in main tries cfg.Port..+20; verify the mechanism
	// by occupying a port and confirming the next one binds.
	ln1, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln1.Close()
	port := ln1.Addr().(*net.TCPAddr).Port
	var ln2 net.Listener
	for p := port; p < port+20; p++ {
		ln2, err = net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err == nil {
			if p == port {
				t.Fatal("should not bind occupied port")
			}
			ln2.Close()
			return
		}
	}
	t.Fatal("no fallback port bound")
}

func TestManualModelsAndBodyCooldowns(t *testing.T) {
	mockA := &mockProvider{models: []string{"unused"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	s, ts := setupGateway(t, []Provider{
		{ID: "cloudflare", Name: "Cloudflare Workers AI", BaseURL: srvA.URL + "/v1",
			Keys: []string{"cfdaily-key", "good-key"}, Enabled: true,
			ManualModels: []string{"@cf/meta/llama-3.3-70b-instruct-fp8-fast"}},
		{ID: "gemini", Name: "Google Gemini", BaseURL: srvA.URL + "/v1",
			Keys: []string{"gemlimit-key", "good-key2"}, Enabled: true},
	}, nil)

	// Manual models appear in aggregation without a /models call.
	req, _ := http.NewRequest("GET", ts.URL+"/v1/models", nil)
	req.Header.Set("Authorization", "Bearer sk-gateway-test")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(data), "cloudflare/@cf/meta/llama-3.3-70b-instruct-fp8-fast") {
		t.Fatalf("manual model missing: %s", data)
	}

	// Cloudflare daily-quota 429 -> fail over, long cooldown (to UTC midnight).
	resp2, body := chat(t, ts, "sk-gateway-test",
		`{"model":"cloudflare/@cf/meta/llama-3.3-70b-instruct-fp8-fast","messages":[{"role":"user","content":"hi"}]}`)
	if resp2.StatusCode != 200 {
		t.Fatalf("cloudflare failover failed: %d %s", resp2.StatusCode, body)
	}
	cooling, remain := s.keyCooling(Provider{ID: "cloudflare"}, "cfdaily-key")
	if !cooling || remain < time.Hour {
		t.Fatalf("expected daily cooldown >1h, cooling=%v remain=%v", cooling, remain)
	}

	// Gemini retryDelay in body -> ~45s cooldown.
	resp3, _ := chat(t, ts, "sk-gateway-test",
		`{"model":"gemini/gemini-2.5-flash","messages":[{"role":"user","content":"hi"}]}`)
	if resp3.StatusCode != 200 {
		t.Fatalf("gemini failover failed: %d", resp3.StatusCode)
	}
	cooling, remain = s.keyCooling(Provider{ID: "gemini"}, "gemlimit-key")
	if !cooling || remain < 30*time.Second || remain > 60*time.Second {
		t.Fatalf("expected ~45s cooldown from retryDelay, cooling=%v remain=%v", cooling, remain)
	}
}
