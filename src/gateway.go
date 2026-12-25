package main

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

func (s *Server) routes(mux *http.ServeMux) {
	mux.HandleFunc("/", s.handleDashboard)
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"status": "ok", "version": version})
	})
	mux.HandleFunc("/v1/models", s.requireKey(s.handleModels))
	mux.HandleFunc("/v1/chat/completions", s.requireKey(s.handleChat))
	// Dashboard API: loopback only, even when LAN access is on.
	mux.HandleFunc("/api/state", s.loopbackOnly(s.handleState))
	mux.HandleFunc("/api/provider", s.loopbackOnly(s.handleProviderSave))
	mux.HandleFunc("/api/provider/delete", s.loopbackOnly(s.handleProviderDelete))
	mux.HandleFunc("/api/provider/key", s.loopbackOnly(s.handleKeyAdd))
	mux.HandleFunc("/api/provider/key/delete", s.loopbackOnly(s.handleKeyDelete))
	mux.HandleFunc("/api/provider/test", s.loopbackOnly(s.handleProviderTest))
	mux.HandleFunc("/api/provider/models", s.loopbackOnly(s.handleProviderModels))
	mux.HandleFunc("/api/models", s.loopbackOnly(s.handleDashboardModels))
	mux.HandleFunc("/api/settings", s.loopbackOnly(s.handleSettings))
	mux.HandleFunc("/api/fallbacks", s.loopbackOnly(s.handleFallbacks))
	mux.HandleFunc("/api/regen-key", s.loopbackOnly(s.handleRegenKey))
	mux.HandleFunc("/api/events", s.loopbackOnly(s.handleEventsSSE))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func openAIError(w http.ResponseWriter, status int, msg, code string) {
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": msg, "type": "gateway_error", "code": code},
	})
}

func (s *Server) requireKey(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		want := s.cfg.GatewayKey
		s.mu.Unlock()
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if got == "" || got == r.Header.Get("Authorization") {
			if k := r.Header.Get("x-api-key"); k != "" {
				got = k
			}
		}
		if subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			openAIError(w, 401, s.tr("invalid_gw_key"), "invalid_api_key")
			return
		}
		next(w, r)
	}
}

func (s *Server) loopbackOnly(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || !net.ParseIP(host).IsLoopback() {
			openAIError(w, 403, "Dashboard is only available on this computer.", "forbidden")
			return
		}
		next(w, r)
	}
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		http.Error(w, "Dashboard is only available on this computer.", 403)
		return
	}
	data, _ := dashboardFS.ReadFile("dashboard.html")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(data)
}

// ---------- Models aggregation ----------

func (s *Server) fetchProviderModels(ctx context.Context, p Provider) ([]string, error) {
	if len(p.Keys) == 0 {
		return nil, fmt.Errorf("no API key")
	}
	if len(p.ManualModels) > 0 {
		// Provider has no /models endpoint (Cloudflare) or the user
		// pinned a list. Still verify the key works with a light probe
		// only when testing; here just return the list.
		return append([]string{}, p.ManualModels...), nil
	}
	var lastErr error
	for _, key := range s.orderedKeys(p, false) {
		req, err := http.NewRequestWithContext(ctx, "GET", strings.TrimRight(p.BaseURL, "/")+"/models", nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		resp, err := s.client.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		resp.Body.Close()
		if resp.StatusCode != 200 {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
			if resp.StatusCode == 429 || resp.StatusCode == 401 || resp.StatusCode == 403 {
				s.markCooldown(p, key, resp, "models request")
				continue
			}
			return nil, lastErr
		}
		var parsed struct {
			Data []struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("bad /models response")
		}
		models := make([]string, 0, len(parsed.Data))
		for _, m := range parsed.Data {
			if m.ID != "" {
				models = append(models, m.ID)
			}
		}
		sort.Strings(models)
		return models, nil
	}
	return nil, lastErr
}

// aggregatedModels returns full ids "provider/model" plus per-provider errors.
func (s *Server) aggregatedModels(ctx context.Context, force bool) ([]string, map[string]string) {
	s.mu.Lock()
	providers := make([]Provider, len(s.cfg.Providers))
	copy(providers, s.cfg.Providers)
	s.mu.Unlock()

	type result struct {
		id     string
		models []string
		err    string
	}
	results := make(chan result, len(providers))
	var wg sync.WaitGroup
	for _, p := range providers {
		if !p.Enabled || len(p.Keys) == 0 {
			continue
		}
		wg.Add(1)
		go func(p Provider) {
			defer wg.Done()
			s.mu.Lock()
			cached := s.modelCache[p.ID]
			s.mu.Unlock()
			if !force && cached != nil && time.Since(cached.FetchedAt) < 5*time.Minute {
				results <- result{p.ID, cached.Models, cached.Err}
				return
			}
			cctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			defer cancel()
			models, err := s.fetchProviderModels(cctx, p)
			errStr := ""
			if err != nil {
				errStr = err.Error()
				if cached != nil && len(cached.Models) > 0 {
					models = cached.Models // serve stale rather than nothing
				}
			}
			s.mu.Lock()
			s.modelCache[p.ID] = &modelCacheEntry{Models: models, FetchedAt: time.Now(), Err: errStr}
			s.mu.Unlock()
			results <- result{p.ID, models, errStr}
		}(p)
	}
	wg.Wait()
	close(results)

	var all []string
	errs := map[string]string{}
	for r := range results {
		if r.err != "" {
			errs[r.id] = r.err
		}
		for _, m := range r.models {
			all = append(all, r.id+"/"+m)
		}
	}
	sort.Strings(all)
	return all, errs
}

func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	models, errs := s.aggregatedModels(r.Context(), r.URL.Query().Get("refresh") == "1")
	data := make([]map[string]any, 0, len(models))
	for _, m := range models {
		owner := strings.SplitN(m, "/", 2)[0]
		data = append(data, map[string]any{
			"id": m, "object": "model", "created": 0, "owned_by": owner,
		})
	}
	if len(errs) > 0 {
		parts := []string{}
		for id, e := range errs {
			parts = append(parts, id+": "+e)
		}
		sort.Strings(parts)
		w.Header().Set("X-Gateway-Model-Errors", strings.Join(parts, "; "))
	}
	writeJSON(w, 200, map[string]any{"object": "list", "data": data})
}

// ---------- Failover machinery ----------

// orderedKeys returns keys with non-cooling first (round-robin rotated
// when rotate is true, i.e. for chat traffic), cooling keys last.
func (s *Server) orderedKeys(p Provider, rotate bool) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := len(p.Keys)
	if n == 0 {
		return nil
	}
	start := 0
	if rotate {
		start = s.rr[p.ID] % n
		s.rr[p.ID]++
	}
	var ready, cooling []string
	now := time.Now()
	for i := 0; i < n; i++ {
		key := p.Keys[(start+i)%n]
		st := s.keys[keyID(p.ID, key)]
		if st != nil && now.Before(st.CooldownUntil) {
			cooling = append(cooling, key)
		} else {
			ready = append(ready, key)
		}
	}
	return append(ready, cooling...)
}

func (s *Server) keyCooling(p Provider, key string) (bool, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.keys[keyID(p.ID, key)]
	if st != nil && time.Now().Before(st.CooldownUntil) {
		return true, time.Until(st.CooldownUntil)
	}
	return false, 0
}

// parseCooldown reads Retry-After / rate-limit reset headers.
func parseCooldown(resp *http.Response, status int) time.Duration {
	if resp != nil {
		if v := resp.Header.Get("Retry-After"); v != "" {
			if secs, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && secs > 0 {
				return capCooldown(time.Duration(secs) * time.Second)
			}
			if t, err := http.ParseTime(v); err == nil {
				return capCooldown(time.Until(t))
			}
		}
		for _, h := range []string{"x-ratelimit-reset-requests", "x-ratelimit-reset-tokens", "x-ratelimit-reset"} {
			if v := resp.Header.Get(h); v != "" {
				if d, err := time.ParseDuration(strings.TrimSpace(v)); err == nil && d > 0 {
					return capCooldown(d)
				}
				if secs, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil && secs > 0 {
					// Seconds-from-now, unix seconds, or unix millis
					// (OpenRouter's X-RateLimit-Reset is epoch millis).
					if secs > 1e12 {
						return capCooldown(time.Until(time.UnixMilli(int64(secs))))
					}
					if secs > 1e9 {
						return capCooldown(time.Until(time.Unix(int64(secs), 0)))
					}
					return capCooldown(time.Duration(secs * float64(time.Second)))
				}
			}
		}
	}
	switch {
	case status == 429:
		return 60 * time.Second
	case status == 402 || status == 403:
		return 5 * time.Minute
	case status == 401:
		return 10 * time.Minute
	case status >= 500:
		return 10 * time.Second
	default:
		return 30 * time.Second
	}
}

func capCooldown(d time.Duration) time.Duration {
	if d < 5*time.Second {
		return 5 * time.Second
	}
	if d > 24*time.Hour {
		return 24 * time.Hour
	}
	return d
}

func (s *Server) markCooldown(p Provider, key string, resp *http.Response, reason string) time.Duration {
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	return s.markCooldownFor(p, key, parseCooldown(resp, status), reason)
}

func (s *Server) markCooldownFor(p Provider, key string, d time.Duration, reason string) time.Duration {
	s.mu.Lock()
	id := keyID(p.ID, key)
	st := s.keys[id]
	if st == nil {
		st = &keyState{}
		s.keys[id] = st
	}
	st.CooldownUntil = time.Now().Add(d)
	st.Reason = reason
	st.Errors++
	s.mu.Unlock()
	return d
}

// noteQuotaHeaders records remaining-quota hints and warns before the limit.
func (s *Server) noteQuotaHeaders(p Provider, key string, resp *http.Response) {
	remReq := firstHeader(resp, "x-ratelimit-remaining-requests", "x-ratelimit-remaining")
	remTok := resp.Header.Get("x-ratelimit-remaining-tokens")
	if remReq == "" && remTok == "" {
		return
	}
	s.mu.Lock()
	id := keyID(p.ID, key)
	st := s.keys[id]
	if st == nil {
		st = &keyState{}
		s.keys[id] = st
	}
	prev := st.RemainingReq + "|" + st.RemainingTok
	st.RemainingReq = remReq
	st.RemainingTok = remTok
	s.mu.Unlock()
	if n, err := strconv.Atoi(remReq); err == nil && n <= 5 && prev != remReq+"|"+remTok {
		s.emitKey("warn", "quota_warn", p.Name, n)
	}
}

func firstHeader(resp *http.Response, names ...string) string {
	for _, n := range names {
		if v := resp.Header.Get(n); v != "" {
			return v
		}
	}
	return ""
}

type attempt struct {
	provider Provider
	model    string // upstream model name
	fullID   string // provider/model
}

// buildAttempts resolves primary + fallback chain into ordered targets.
func (s *Server) buildAttempts(fullModel string) ([]attempt, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	chain := []string{fullModel}
	if fb, ok := s.cfg.Fallbacks[fullModel]; ok && len(fb) > 0 {
		chain = append(chain, fb...)
	} else {
		chain = append(chain, s.cfg.GlobalFallback...)
	}
	seen := map[string]bool{}
	var attempts []attempt
	for _, id := range chain {
		id = strings.TrimSpace(id)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		parts := strings.SplitN(id, "/", 2)
		if len(parts) != 2 {
			continue
		}
		p := s.providerByID(parts[0])
		if p == nil || !p.Enabled || len(p.Keys) == 0 {
			continue
		}
		attempts = append(attempts, attempt{provider: *p, model: parts[1], fullID: id})
	}
	return attempts, fullModel
}

func isLimitStatus(status int) bool {
	return status == 429 || status == 402 || status == 403
}
func isFailoverStatus(status int) bool {
	return isLimitStatus(status) || status == 401 || status == 408 || status == 404 || status >= 500
}

func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		openAIError(w, 405, "POST only", "method_not_allowed")
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		openAIError(w, 400, "Cannot read request body", "bad_request")
		return
	}
	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err != nil {
		openAIError(w, 400, "Request body must be JSON", "bad_request")
		return
	}
	var model string
	json.Unmarshal(payload["model"], &model)
	var stream bool
	json.Unmarshal(payload["stream"], &stream)
	if model == "" {
		openAIError(w, 400, "model is required, e.g. groq/llama-3.3-70b-versatile", "bad_request")
		return
	}
	attempts, _ := s.buildAttempts(model)
	if len(attempts) == 0 {
		openAIError(w, 400, s.tr("model_not_found_srv", model), "model_not_found")
		return
	}

	s.mu.Lock()
	s.totalReq++
	s.mu.Unlock()
	start := time.Now()

	type failure struct {
		providerName string
		reason       string // limit | error | auth
		detail       string
	}
	var failures []failure
	var firstFailure *failure
	anyLimit := false
	var earliestRetry time.Duration

	for _, att := range attempts {
		keys := s.orderedKeys(att.provider, true)
		for _, key := range keys {
			if cooling, remain := s.keyCooling(att.provider, key); cooling {
				if earliestRetry == 0 || remain < earliestRetry {
					earliestRetry = remain
				}
				continue
			}
			// Rewrite only the model field; everything else passes through.
			payload["model"], _ = json.Marshal(att.model)
			upBody, _ := json.Marshal(payload)

			req, err := http.NewRequestWithContext(r.Context(), "POST",
				strings.TrimRight(att.provider.BaseURL, "/")+"/chat/completions", bytes.NewReader(upBody))
			if err != nil {
				continue
			}
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", "application/json")
			if att.provider.ID == "openrouter" {
				req.Header.Set("X-Title", "AI Gateway Portable")
			}
			cli := s.client
			if stream {
				cli = s.streamCli
			}
			resp, err := cli.Do(req)
			s.recordProviderReq(att.provider.ID)
			if err != nil {
				d := s.markCooldown(att.provider, key, nil, "connection error")
				_ = d
				f := failure{att.provider.Name, "error", "connection error"}
				failures = append(failures, f)
				if firstFailure == nil {
					firstFailure = &f
				}
				s.emitKey("warn", "conn_error_warn", att.provider.Name, shortErr(err))
				continue
			}
			s.noteQuotaHeaders(att.provider, key, resp)

			var preBody []byte
			if resp.StatusCode >= 200 && resp.StatusCode < 300 && !stream {
				// Some free providers return HTTP 200 with an empty or
				// error body; treat that as a failure and fail over.
				preBody, _ = io.ReadAll(io.LimitReader(resp.Body, 32<<20))
				resp.Body.Close()
				var probe struct {
					Choices []json.RawMessage `json:"choices"`
				}
				if len(preBody) == 0 || json.Unmarshal(preBody, &probe) != nil || len(probe.Choices) == 0 {
					s.recordProviderErr(att.provider.ID)
					s.markCooldownFor(att.provider, key, 15*time.Second, "empty response")
					f := failure{att.provider.Name, "error", "empty response"}
					failures = append(failures, f)
					if firstFailure == nil {
						firstFailure = &f
					}
					s.emitKey("warn", "empty_resp_warn", att.provider.Name)
					continue
				}
			}
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				// Success — notify if we had to switch.
				switched := len(failures) > 0
				w.Header().Set("X-Gateway-Provider", att.provider.ID)
				w.Header().Set("X-Gateway-Model", att.fullID)
				if switched && firstFailure != nil {
					w.Header().Set("X-Gateway-Fallback-From", firstFailure.providerName)
					s.mu.Lock()
					s.fallbacks++
					s.mu.Unlock()
					switch {
					case firstFailure.providerName == att.provider.Name && firstFailure.reason == "limit":
						s.emitKey("switch", "switch_same_limit", att.provider.Name, att.provider.Name, att.fullID)
					case firstFailure.providerName == att.provider.Name:
						s.emitKey("switch", "switch_same_other", att.provider.Name, att.fullID)
					case firstFailure.reason == "limit":
						s.emitKey("switch", "switch_limit", firstFailure.providerName, att.provider.Name, att.fullID)
					default:
						s.emitKey("switch", "switch_other", firstFailure.providerName, att.provider.Name, att.fullID)
					}
				}
				s.serveUpstream(w, resp, preBody, att, stream, start)
				return
			}

			// Failure status: read a snippet for the error detail, then decide.
			snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
			resp.Body.Close()
			status := resp.StatusCode
			s.recordProviderErr(att.provider.ID)

			if !isFailoverStatus(status) {
				// e.g. 400 bad request — another provider won't fix the payload.
				s.mu.Lock()
				s.totalErr++
				s.mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Gateway-Provider", att.provider.ID)
				w.WriteHeader(status)
				w.Write(snippet)
				return
			}

			reason := "error"
			if isLimitStatus(status) {
				reason = "limit"
				anyLimit = true
			} else if status == 401 {
				reason = "auth"
			}
			if status != 404 {
				d := s.markCooldownBody(att.provider, key, resp, snippet, fmt.Sprintf("HTTP %d", status))
				if earliestRetry == 0 || d < earliestRetry {
					earliestRetry = d
				}
				if reason == "limit" {
					s.emitKey("warn", "limit_hit_warn", att.provider.Name, maskKey(key), durArg{d.Seconds()})
				} else if reason == "auth" {
					s.emitKey("warn", "auth_warn", att.provider.Name, maskKey(key))
				}
			}
			f := failure{att.provider.Name, reason, fmt.Sprintf("HTTP %d", status)}
			failures = append(failures, f)
			if firstFailure == nil {
				firstFailure = &f
			}
			if status == 404 {
				break // model gone on this provider; next target, not next key
			}
		}
	}

	// Everything exhausted.
	s.mu.Lock()
	s.totalErr++
	s.mu.Unlock()
	tried := []string{}
	seenName := map[string]bool{}
	for _, f := range failures {
		if !seenName[f.providerName] {
			seenName[f.providerName] = true
			tried = append(tried, f.providerName)
		}
	}
	status := 502
	code := "all_providers_failed"
	msgKey := "all_failed"
	msgArgs := []any{strings.Join(tried, ", ")}
	if anyLimit {
		status = 429
		code = "rate_limit_exhausted"
		msgKey = "all_limit"
		if earliestRetry > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(int(earliestRetry.Seconds())))
		}
	}
	msg := s.tr(msgKey, msgArgs...)
	if anyLimit && earliestRetry > 0 {
		msg += s.tr("all_limit_retry", s.humanDuration(earliestRetry))
	}
	s.emitEvent(Event{Time: timeNow(), Level: "error", Message: msg, Key: msgKey, Args: msgArgs})
	openAIError(w, status, msg, code)
}

func (s *Server) serveUpstream(w http.ResponseWriter, resp *http.Response, preBody []byte, att attempt, stream bool, start time.Time) {
	defer resp.Body.Close()
	if stream {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.WriteHeader(200)
		flusher, _ := w.(http.Flusher)
		buf := make([]byte, 8192)
		reportedStreamErr := false
		for {
			n, err := resp.Body.Read(buf)
			if n > 0 && !reportedStreamErr && bytes.Contains(buf[:n], []byte(`"finish_reason":"error"`)) {
				// e.g. OpenRouter sends a mid-stream limit as an SSE
				// error chunk instead of HTTP 429.
				reportedStreamErr = true
				s.emitKey("error", "stream_err", att.provider.Name)
			}
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return // client went away
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			if err != nil {
				if err != io.EOF {
					// Mid-stream death: cannot fail over without duplicating
					// output, so surface it honestly.
					msg := s.tr("stream_interrupted", att.provider.Name)
					s.emitKey("error", "stream_interrupted", att.provider.Name)
					errJSON, _ := json.Marshal(map[string]any{"error": map[string]any{"message": msg, "type": "gateway_error", "code": "stream_interrupted"}})
					fmt.Fprintf(w, "data: %s\n\n", errJSON)
					if flusher != nil {
						flusher.Flush()
					}
				}
				break
			}
		}
		s.recordLatency(start)
		return
	}
	body := preBody
	// Rewrite model to the full gateway id and harvest usage.
	var parsed map[string]json.RawMessage
	if json.Unmarshal(body, &parsed) == nil {
		parsed["model"], _ = json.Marshal(att.fullID)
		if raw, ok := parsed["usage"]; ok {
			var usage struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
			}
			if json.Unmarshal(raw, &usage) == nil {
				s.mu.Lock()
				s.tokensIn += usage.PromptTokens
				s.tokensOut += usage.CompletionTokens
				s.mu.Unlock()
			}
		}
		if out, err := json.Marshal(parsed); err == nil {
			body = out
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	w.Write(body)
	s.recordLatency(start)
}

func (s *Server) recordProviderReq(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stats[id]
	if st == nil {
		st = &providerStats{}
		s.stats[id] = st
	}
	st.Requests++
}
func (s *Server) recordProviderErr(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.stats[id]
	if st == nil {
		st = &providerStats{}
		s.stats[id] = st
	}
	st.Errors++
}
func (s *Server) recordLatency(start time.Time) {
	s.mu.Lock()
	s.latencyMs += time.Since(start).Milliseconds()
	s.latencyN++
	s.mu.Unlock()
}

func shortErr(err error) string {
	msg := err.Error()
	if len(msg) > 120 {
		msg = msg[:120] + "…"
	}
	return msg
}

func (s *Server) humanDuration(d time.Duration) string {
	if d < time.Minute {
		return s.tr("dur_seconds", int(d.Seconds()))
	}
	if d < time.Hour {
		return s.tr("dur_minutes", int(d.Minutes()))
	}
	return s.tr("dur_hours", d.Hours())
}

// windowsToast shows a balloon notification; fails silently everywhere.
func windowsToast(title, msg string) {
	if runtime.GOOS != "windows" {
		return
	}
	esc := func(s string) string { return strings.ReplaceAll(s, "'", "''") }
	script := fmt.Sprintf(`
Add-Type -AssemblyName System.Windows.Forms
$n = New-Object System.Windows.Forms.NotifyIcon
$n.Icon = [System.Drawing.SystemIcons]::Information
$n.Visible = $true
$n.ShowBalloonTip(8000, '%s', '%s', [System.Windows.Forms.ToolTipIcon]::Info)
Start-Sleep -Seconds 9
$n.Dispose()`, esc(title), esc(msg))
	cmd := exec.Command("powershell", "-NoProfile", "-WindowStyle", "Hidden", "-Command", script)
	cmd.Start()
}

// markCooldownBody also parses provider-specific hints in the error body:
// Gemini puts google.rpc.RetryInfo.retryDelay ("30s") in the body, and
// Cloudflare code 3036 means the daily Neuron quota is gone until 00:00 UTC.
func (s *Server) markCooldownBody(p Provider, key string, resp *http.Response, body []byte, reason string) time.Duration {
	text := string(body)
	if strings.Contains(text, `"code":3036`) || strings.Contains(text, `"code": 3036`) {
		now := time.Now().UTC()
		midnight := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		return s.markCooldownFor(p, key, capCooldown(time.Until(midnight)), reason+" daily quota")
	}
	if i := strings.Index(text, `"retryDelay"`); i >= 0 {
		rest := text[i:]
		if j := strings.Index(rest, `"`); j >= 0 {
			// find the value string after the colon
			if k := strings.Index(rest, ":"); k >= 0 {
				val := strings.TrimSpace(rest[k+1:])
				val = strings.TrimPrefix(val, `"`)
				if end := strings.Index(val, `"`); end > 0 {
					if d, err := time.ParseDuration(val[:end]); err == nil && d > 0 {
						return s.markCooldownFor(p, key, capCooldown(d), reason)
					}
				}
			}
		}
	}
	return s.markCooldown(p, key, resp, reason)
}
