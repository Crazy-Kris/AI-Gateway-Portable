package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var verbRe = regexp.MustCompile(`%[#0\- +]*\d*(?:\.\d+)?[a-zA-Z%]`)

func TestTranslationCompleteness(t *testing.T) {
	if len(languages) != 11 {
		t.Fatalf("expected 11 languages, got %d", len(languages))
	}
	en := translations["en"]
	for _, lang := range languages {
		table, ok := translations[lang.Code]
		if !ok {
			t.Fatalf("no translation table for %s", lang.Code)
		}
		if len(table) != len(en) {
			t.Fatalf("%s has %d keys, en has %d", lang.Code, len(table), len(en))
		}
		for key, enText := range en {
			text, ok := table[key]
			if !ok || strings.TrimSpace(text) == "" {
				t.Fatalf("%s missing/empty key %q", lang.Code, key)
			}
			// Format verbs must match English exactly (same args work).
			if got, want := verbRe.FindAllString(text, -1), verbRe.FindAllString(enText, -1); strings.Join(got, ",") != strings.Join(want, ",") {
				t.Fatalf("%s key %q verbs %v != en %v", lang.Code, key, got, want)
			}
			// No leftover Burmese in other languages.
			if lang.Code != "my" {
				for _, r := range text {
					if r >= 0x1000 && r <= 0x109F {
						t.Fatalf("%s key %q contains Burmese text: %q", lang.Code, key, text)
					}
				}
			}
		}
	}
	// Tamil was explicitly dropped by the user.
	if validLang("ta") {
		t.Fatal("Tamil must not be included")
	}
}

func TestLanguageConfigCompatibilityAndPersistence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	// A v0.1 config: no language field, with a provider key + settings.
	v01 := `{"gateway_key":"sk-gateway-old","port":9999,"lan_access":false,
		"windows_notification":true,
		"providers":[{"id":"groq","name":"Groq","base_url":"https://api.groq.com/openai/v1","keys":["my-real-key"],"enabled":true}],
		"fallbacks":{"groq/m1":["openrouter/m2"]},"global_fallback":["gemini/gemini-2.5-flash"]}`
	if err := os.WriteFile(path, []byte(v01), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Language != "my" {
		t.Fatalf("v0.1 config should default to Myanmar, got %q", cfg.Language)
	}
	if len(cfg.Providers) != 1 || len(cfg.Providers[0].Keys) != 1 ||
		cfg.Providers[0].Keys[0] != "my-real-key" || cfg.GatewayKey != "sk-gateway-old" ||
		cfg.Port != 9999 || len(cfg.GlobalFallback) != 1 {
		t.Fatalf("v0.1 config data lost: %+v", cfg)
	}
	// Switch language, save, reload: choice persists, data intact.
	cfg.Language = "th"
	s := &Server{cfg: cfg, cfgPath: path}
	if err := s.saveConfigLocked(); err != nil {
		t.Fatal(err)
	}
	cfg2, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.Language != "th" || cfg2.Providers[0].Keys[0] != "my-real-key" {
		t.Fatalf("language/data did not persist: %+v", cfg2)
	}
	// Bogus language in config falls back to Myanmar.
	cfg2.Language = "xx"
	s2 := &Server{cfg: cfg2, cfgPath: path}
	s2.saveConfigLocked()
	cfg3, _ := loadConfig(path)
	if cfg3.Language != "my" {
		t.Fatalf("invalid language should fall back to my, got %q", cfg3.Language)
	}
}

func TestLanguageSwitchEndpointAndEventRerender(t *testing.T) {
	mockA := &mockProvider{models: []string{"m1"}}
	srvA := httptest.NewServer(mockA.handler())
	defer srvA.Close()
	mockB := &mockProvider{models: []string{"m2"}}
	srvB := httptest.NewServer(mockB.handler())
	defer srvB.Close()
	_, ts := setupGateway(t, []Provider{
		{ID: "groq", Name: "Groq", BaseURL: srvA.URL + "/v1", Keys: []string{"limit-key"}, Enabled: true},
		{ID: "openrouter", Name: "OpenRouter", BaseURL: srvB.URL + "/v1", Keys: []string{"good-key"}, Enabled: true},
	}, map[string][]string{"groq/m1": {"openrouter/m2"}})

	// Trigger a switch notification (default Myanmar).
	resp, _ := chat(t, ts, "sk-gateway-test", `{"model":"groq/m1","messages":[{"role":"user","content":"hi"}]}`)
	if resp.StatusCode != 200 {
		t.Fatalf("failover chat failed: %d", resp.StatusCode)
	}

	getState := func() map[string]any {
		r, err := http.Get(ts.URL + "/api/state")
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		var out map[string]any
		json.NewDecoder(r.Body).Decode(&out)
		return out
	}
	st := getState()
	if st["language"] != "my" || len(st["languages"].([]any)) != 11 {
		t.Fatalf("state language wrong: %v", st["language"])
	}

	// Switch to English via the settings endpoint.
	r, err := http.Post(ts.URL+"/api/settings", "application/json", strings.NewReader(`{"language":"en"}`))
	if err != nil || r.StatusCode != 200 {
		t.Fatalf("language switch failed: %v %v", err, r.StatusCode)
	}
	r.Body.Close()
	st = getState()
	if st["language"] != "en" {
		t.Fatalf("language not switched: %v", st["language"])
	}
	strs := st["strings"].(map[string]any)
	if strs["tagline"] != translations["en"]["tagline"] {
		t.Fatalf("strings not English: %v", strs["tagline"])
	}
	// The earlier Burmese switch event re-renders in English, naming both.
	found := false
	for _, e := range st["events"].([]any) {
		ev := e.(map[string]any)
		if ev["level"] == "switch" && strings.Contains(ev["message"].(string), "Groq") &&
			strings.Contains(ev["message"].(string), "OpenRouter") &&
			strings.Contains(ev["message"].(string), "limit") &&
			!strings.Contains(ev["message"].(string), "ပြည့်") {
			found = true
		}
	}
	if !found {
		t.Fatal("switch event did not re-render in English")
	}

	// Invalid language is rejected.
	r, _ = http.Post(ts.URL+"/api/settings", "application/json", strings.NewReader(`{"language":"ta"}`))
	if r.StatusCode != 400 {
		t.Fatalf("expected 400 for unsupported language, got %d", r.StatusCode)
	}
	r.Body.Close()

	// Dashboard HTML carries the Language label + dropdown.
	r, _ = http.Get(ts.URL + "/")
	data, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if !strings.Contains(string(data), `id="langSel"`) || !strings.Contains(string(data), ">Language</label>") {
		t.Fatal("dashboard missing Language dropdown")
	}
}
