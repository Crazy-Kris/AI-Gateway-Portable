package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"
)

type keyView struct {
	Masked        string `json:"masked"`
	Status        string `json:"status"` // active | cooling
	CooldownSecs  int    `json:"cooldown_secs"`
	Reason        string `json:"reason,omitempty"`
	RemainingHint string `json:"remaining_hint,omitempty"`
}

type providerView struct {
	ID           string    `json:"id"`
	Name         string    `json:"name"`
	BaseURL      string    `json:"base_url"`
	Enabled      bool      `json:"enabled"`
	Keys         []keyView `json:"keys"`
	Requests     int       `json:"requests"`
	Errors       int       `json:"errors"`
	ModelErr     string    `json:"model_error,omitempty"`
	ManualModels []string  `json:"manual_models,omitempty"`
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lang := "my"
	if validLang(s.cfg.Language) {
		lang = s.cfg.Language
	}
	providers := make([]providerView, 0, len(s.cfg.Providers))
	now := time.Now()
	for _, p := range s.cfg.Providers {
		pv := providerView{ID: p.ID, Name: p.Name, BaseURL: p.BaseURL, Enabled: p.Enabled, Keys: []keyView{}, ManualModels: p.ManualModels}
		for _, key := range p.Keys {
			kv := keyView{Masked: maskKey(key), Status: "active"}
			if st := s.keys[keyID(p.ID, key)]; st != nil {
				parts := []string{}
				if st.RemainingReq != "" {
					parts = append(parts, translate(lang, "req_left", st.RemainingReq))
				}
				if st.RemainingTok != "" {
					parts = append(parts, translate(lang, "tok_left", st.RemainingTok))
				}
				kv.RemainingHint = strings.Join(parts, " · ")
				if now.Before(st.CooldownUntil) {
					kv.Status = "cooling"
					kv.CooldownSecs = int(time.Until(st.CooldownUntil).Seconds())
					kv.Reason = st.Reason
				}
			}
			pv.Keys = append(pv.Keys, kv)
		}
		if st := s.stats[p.ID]; st != nil {
			pv.Requests = st.Requests
			pv.Errors = st.Errors
		}
		if mc := s.modelCache[p.ID]; mc != nil {
			pv.ModelErr = mc.Err
		}
		providers = append(providers, pv)
	}
	avgLatency := int64(0)
	if s.latencyN > 0 {
		avgLatency = s.latencyMs / s.latencyN
	}
	events := make([]Event, 0, len(s.events))
	for _, ev := range s.events {
		events = append(events, renderEvent(ev, lang))
	}
	writeJSON(w, 200, map[string]any{
		"version":         version,
		"language":        lang,
		"languages":       languages,
		"strings":         translations[lang],
		"port":            s.port,
		"base_url":        fmt.Sprintf("http://127.0.0.1:%d/v1", s.port),
		"gateway_key":     s.cfg.GatewayKey,
		"lan":             s.cfg.LAN,
		"toast":           s.cfg.Toast,
		"config_port":     s.cfg.Port,
		"providers":       providers,
		"fallbacks":       s.cfg.Fallbacks,
		"global_fallback": s.cfg.GlobalFallback,
		"stats": map[string]any{
			"requests": s.totalReq, "errors": s.totalErr, "fallbacks": s.fallbacks,
			"tokens_in": s.tokensIn, "tokens_out": s.tokensOut, "avg_latency_ms": avgLatency,
		},
		"events": events,
	})
}

func decodeBody(r *http.Request, v any) error {
	defer r.Body.Close()
	return json.NewDecoder(r.Body).Decode(v)
}

func slugify(name string) string {
	var b strings.Builder
	for _, c := range strings.ToLower(strings.TrimSpace(name)) {
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteRune(c)
		} else if b.Len() > 0 {
			b.WriteByte('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "provider"
	}
	return s
}

// POST /api/provider {id?, name, base_url, enabled} — create or update (keys untouched)
func (s *Server) handleProviderSave(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID      string `json:"id"`
		Name    string `json:"name"`
		BaseURL string `json:"base_url"`
		Enabled *bool  `json:"enabled"`
	}
	if err := decodeBody(r, &in); err != nil || strings.TrimSpace(in.Name) == "" || strings.TrimSpace(in.BaseURL) == "" {
		openAIError(w, 400, "name and base_url are required", "bad_request")
		return
	}
	if !strings.HasPrefix(in.BaseURL, "https://") && !strings.HasPrefix(in.BaseURL, "http://") {
		openAIError(w, 400, s.tr("base_url_https"), "bad_request")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if in.ID != "" {
		p := s.providerByID(in.ID)
		if p == nil {
			openAIError(w, 404, "provider not found", "not_found")
			return
		}
		p.Name = strings.TrimSpace(in.Name)
		p.BaseURL = strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
		if in.Enabled != nil {
			p.Enabled = *in.Enabled
		}
		delete(s.modelCache, p.ID)
	} else {
		id := slugify(in.Name)
		base := id
		for i := 2; s.providerByID(id) != nil; i++ {
			id = fmt.Sprintf("%s-%d", base, i)
		}
		enabled := true
		if in.Enabled != nil {
			enabled = *in.Enabled
		}
		s.cfg.Providers = append(s.cfg.Providers, Provider{
			ID: id, Name: strings.TrimSpace(in.Name),
			BaseURL: strings.TrimRight(strings.TrimSpace(in.BaseURL), "/"), Enabled: enabled,
		})
	}
	if err := s.saveConfigLocked(); err != nil {
		openAIError(w, 500, err.Error(), "save_failed")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleProviderDelete(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID string `json:"id"`
	}
	decodeBody(r, &in)
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.cfg.Providers[:0]
	for _, p := range s.cfg.Providers {
		if p.ID != in.ID {
			out = append(out, p)
		}
	}
	s.cfg.Providers = out
	delete(s.modelCache, in.ID)
	if err := s.saveConfigLocked(); err != nil {
		openAIError(w, 500, err.Error(), "save_failed")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleKeyAdd(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID  string `json:"id"`
		Key string `json:"key"`
	}
	if err := decodeBody(r, &in); err != nil || strings.TrimSpace(in.Key) == "" {
		openAIError(w, 400, "key is required", "bad_request")
		return
	}
	s.mu.Lock()
	p := s.providerByID(in.ID)
	if p == nil {
		s.mu.Unlock()
		openAIError(w, 404, "provider not found", "not_found")
		return
	}
	key := strings.TrimSpace(in.Key)
	for _, k := range p.Keys {
		if k == key {
			s.mu.Unlock()
			openAIError(w, 400, s.tr("dup_key"), "duplicate_key")
			return
		}
	}
	p.Keys = append(p.Keys, key)
	name := p.Name
	delete(s.modelCache, p.ID)
	err := s.saveConfigLocked()
	s.mu.Unlock()
	if err != nil {
		openAIError(w, 500, err.Error(), "save_failed")
		return
	}
	s.emitKey("info", "key_added", name, maskKey(key))
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleKeyDelete(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID    string `json:"id"`
		Index int    `json:"index"`
	}
	decodeBody(r, &in)
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.providerByID(in.ID)
	if p == nil || in.Index < 0 || in.Index >= len(p.Keys) {
		openAIError(w, 404, "key not found", "not_found")
		return
	}
	p.Keys = append(p.Keys[:in.Index], p.Keys[in.Index+1:]...)
	delete(s.modelCache, p.ID)
	if err := s.saveConfigLocked(); err != nil {
		openAIError(w, 500, err.Error(), "save_failed")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleProviderTest(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID string `json:"id"`
	}
	decodeBody(r, &in)
	s.mu.Lock()
	p := s.providerByID(in.ID)
	var prov Provider
	if p != nil {
		prov = *p
	}
	s.mu.Unlock()
	if p == nil {
		openAIError(w, 404, "provider not found", "not_found")
		return
	}
	if len(prov.Keys) == 0 {
		writeJSON(w, 200, map[string]any{"ok": false, "message": s.tr("no_key_yet")})
		return
	}
	if strings.Contains(prov.BaseURL, "ACCOUNT_ID") {
		writeJSON(w, 200, map[string]any{"ok": false, "message": s.tr("account_id_hint")})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
	defer cancel()
	start := time.Now()
	if len(prov.ManualModels) > 0 {
		// No /models endpoint: probe with a 1-token chat instead.
		ok, msg := s.probeChat(ctx, prov)
		if ok {
			s.mu.Lock()
			s.modelCache[prov.ID] = &modelCacheEntry{Models: prov.ManualModels, FetchedAt: time.Now()}
			s.mu.Unlock()
			msg = s.tr("test_ok_manual", len(prov.ManualModels), time.Since(start).Milliseconds())
			s.emit("info", prov.Name+" test: "+msg)
		} else {
			s.emitKey("warn", "test_failed", prov.Name, msg)
		}
		writeJSON(w, 200, map[string]any{"ok": ok, "message": msg, "models": len(prov.ManualModels)})
		return
	}
	models, err := s.fetchProviderModels(ctx, prov)
	if err != nil {
		s.emitKey("warn", "test_failed", prov.Name, err.Error())
		writeJSON(w, 200, map[string]any{"ok": false, "message": err.Error()})
		return
	}
	s.mu.Lock()
	s.modelCache[prov.ID] = &modelCacheEntry{Models: models, FetchedAt: time.Now()}
	s.mu.Unlock()
	msg := s.tr("test_ok_models", len(models), time.Since(start).Milliseconds())
	s.emit("info", prov.Name+" test: "+msg)
	writeJSON(w, 200, map[string]any{"ok": true, "message": msg, "models": len(models)})
}

func (s *Server) handleDashboardModels(w http.ResponseWriter, r *http.Request) {
	models, errs := s.aggregatedModels(r.Context(), r.URL.Query().Get("refresh") == "1")
	if models == nil {
		models = []string{}
	}
	writeJSON(w, 200, map[string]any{"models": models, "errors": errs})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Port     *int    `json:"port"`
		LAN      *bool   `json:"lan"`
		Toast    *bool   `json:"toast"`
		Language *string `json:"language"`
	}
	if err := decodeBody(r, &in); err != nil {
		openAIError(w, 400, "bad request", "bad_request")
		return
	}
	s.mu.Lock()
	if in.Port != nil && *in.Port > 0 && *in.Port < 65536 {
		s.cfg.Port = *in.Port
	}
	if in.LAN != nil {
		s.cfg.LAN = *in.LAN
	}
	if in.Toast != nil {
		s.cfg.Toast = *in.Toast
	}
	if in.Language != nil {
		if !validLang(*in.Language) {
			s.mu.Unlock()
			openAIError(w, 400, "unsupported language", "bad_request")
			return
		}
		s.cfg.Language = *in.Language
		s.setLang(*in.Language)
	}
	err := s.saveConfigLocked()
	s.mu.Unlock()
	if err != nil {
		openAIError(w, 500, err.Error(), "save_failed")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "note": s.tr("settings_note")})
}

func (s *Server) handleFallbacks(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Fallbacks      map[string][]string `json:"fallbacks"`
		GlobalFallback []string            `json:"global_fallback"`
	}
	if err := decodeBody(r, &in); err != nil {
		openAIError(w, 400, "bad request", "bad_request")
		return
	}
	s.mu.Lock()
	if in.Fallbacks != nil {
		s.cfg.Fallbacks = in.Fallbacks
	}
	s.cfg.GlobalFallback = in.GlobalFallback
	err := s.saveConfigLocked()
	s.mu.Unlock()
	if err != nil {
		openAIError(w, 500, err.Error(), "save_failed")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) handleRegenKey(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	s.cfg.GatewayKey = newGatewayKey()
	key := s.cfg.GatewayKey
	err := s.saveConfigLocked()
	s.mu.Unlock()
	if err != nil {
		openAIError(w, 500, err.Error(), "save_failed")
		return
	}
	s.emitKey("warn", "regen_event")
	writeJSON(w, 200, map[string]any{"ok": true, "gateway_key": key})
}

func (s *Server) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		openAIError(w, 500, "streaming unsupported", "error")
		return
	}
	ch := make(chan Event, 32)
	s.mu.Lock()
	s.subs[ch] = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	flusher.Flush()
	heartbeat := time.NewTicker(25 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case ev := <-ch:
			data, _ := json.Marshal(ev)
			fmt.Fprintf(w, "data: %s\n\n", data)
			flusher.Flush()
		case <-heartbeat.C:
			fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case <-r.Context().Done():
			return
		}
	}
}

// POST /api/provider/models {id, models:[...]} — manual model list
// (for providers without /models, e.g. Cloudflare). Empty list = auto-discover.
func (s *Server) handleProviderModels(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ID     string   `json:"id"`
		Models []string `json:"models"`
	}
	if err := decodeBody(r, &in); err != nil {
		openAIError(w, 400, "bad request", "bad_request")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.providerByID(in.ID)
	if p == nil {
		openAIError(w, 404, "provider not found", "not_found")
		return
	}
	models := []string{}
	for _, m := range in.Models {
		if m = strings.TrimSpace(m); m != "" {
			models = append(models, m)
		}
	}
	p.ManualModels = models
	delete(s.modelCache, p.ID)
	if err := s.saveConfigLocked(); err != nil {
		openAIError(w, 500, err.Error(), "save_failed")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) probeChat(ctx context.Context, p Provider) (bool, string) {
	body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"hi"}],"max_tokens":1}`, p.ManualModels[0])
	var lastErr string
	for _, key := range s.orderedKeys(p, false) {
		req, err := http.NewRequestWithContext(ctx, "POST",
			strings.TrimRight(p.BaseURL, "/")+"/chat/completions", strings.NewReader(body))
		if err != nil {
			return false, err.Error()
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.client.Do(req)
		if err != nil {
			lastErr = err.Error()
			continue
		}
		resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return true, ""
		}
		lastErr = fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return false, lastErr
}
