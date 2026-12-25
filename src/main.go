// AI Gateway Portable v0.1 — a single-file, no-install OpenAI-compatible
// gateway that pools free-tier AI providers behind one local API + key,
// with automatic failover and notifications (11 UI languages) when a limit is hit.
package main

import (
	"crypto/rand"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

//go:embed dashboard.html
var dashboardFS embed.FS

const version = "0.1"

// ---------- Config ----------

type Provider struct {
	ID      string   `json:"id"`
	Name    string   `json:"name"`
	BaseURL string   `json:"base_url"`
	Keys    []string `json:"keys"`
	Enabled bool     `json:"enabled"`
	// ManualModels is for providers without a /models endpoint
	// (e.g. Cloudflare Workers AI). When set, it replaces discovery.
	ManualModels []string `json:"manual_models,omitempty"`
}

type Config struct {
	GatewayKey     string              `json:"gateway_key"`
	Port           int                 `json:"port"`
	LAN            bool                `json:"lan_access"`
	Toast          bool                `json:"windows_notification"`
	Providers      []Provider          `json:"providers"`
	Fallbacks      map[string][]string `json:"fallbacks"`          // model id -> ordered fallback model ids
	GlobalFallback []string            `json:"global_fallback"`    // used when no per-model chain
	Language       string              `json:"language,omitempty"` // UI language code; empty = Myanmar
}

func presetProviders() []Provider {
	return []Provider{
		{ID: "groq", Name: "Groq", BaseURL: "https://api.groq.com/openai/v1", Enabled: true},
		{ID: "gemini", Name: "Google Gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", Enabled: true},
		{ID: "openrouter", Name: "OpenRouter", BaseURL: "https://openrouter.ai/api/v1", Enabled: true},
		{ID: "nvidia", Name: "NVIDIA", BaseURL: "https://integrate.api.nvidia.com/v1", Enabled: true},
		{ID: "cloudflare", Name: "Cloudflare Workers AI", BaseURL: "https://api.cloudflare.com/client/v4/accounts/ACCOUNT_ID/ai/v1", Enabled: true,
			ManualModels: []string{"@cf/meta/llama-3.3-70b-instruct-fp8-fast", "@cf/meta/llama-3.1-8b-instruct-fast"}},
		{ID: "cerebras", Name: "Cerebras (trial)", BaseURL: "https://api.cerebras.ai/v1", Enabled: true},
		// Note (Dec 2026 research): GitHub Models was retired 2026-07-30 and
		// Mistral removed its free API tier, so neither is a preset. They can
		// still be added as custom providers if that changes.
	}
}

func newGatewayKey() string {
	b := make([]byte, 24)
	rand.Read(b)
	return "sk-gateway-" + hex.EncodeToString(b)
}

func defaultConfig() *Config {
	return &Config{
		GatewayKey: newGatewayKey(),
		Port:       8787,
		LAN:        false,
		Toast:      true,
		Providers:  presetProviders(),
		Fallbacks:  map[string][]string{},
		Language:   "my",
	}
}

// ---------- Runtime state ----------

type Event struct {
	Time    string `json:"time"`
	Level   string `json:"level"` // info | warn | error | switch
	Message string `json:"message"`
	// Key/Args let the dashboard re-render the message in the
	// currently selected language; not sent over the wire as-is.
	Key  string `json:"-"`
	Args []any  `json:"-"`
}

func timeNow() string { return time.Now().Format("15:04:05") }

type keyState struct {
	CooldownUntil time.Time
	Reason        string
	LastError     string
	Requests      int
	Errors        int
	RemainingReq  string // last seen remaining-requests header
	RemainingTok  string // last seen remaining-tokens header
}

type providerStats struct {
	Requests int
	Errors   int
}

type modelCacheEntry struct {
	Models    []string
	FetchedAt time.Time
	Err       string
}

type Server struct {
	mu         sync.Mutex
	cfg        *Config
	cfgPath    string
	keys       map[string]*keyState // providerID|keyHash -> state
	stats      map[string]*providerStats
	totalReq   int
	totalErr   int
	fallbacks  int
	tokensIn   int64
	tokensOut  int64
	latencyMs  int64
	latencyN   int64
	events     []Event
	subs       map[chan Event]bool
	modelCache map[string]*modelCacheEntry
	rr         map[string]int // round-robin cursor per provider
	client     *http.Client
	streamCli  *http.Client
	port       int
	langCode   atomic.Value // string, current UI language
}

func keyID(providerID, key string) string {
	h := sha256.Sum256([]byte(key))
	return providerID + "|" + hex.EncodeToString(h[:6])
}

func maskKey(key string) string {
	if len(key) <= 4 {
		return "••••"
	}
	return "••••" + key[len(key)-4:]
}

func (s *Server) saveConfigLocked() error {
	data, err := json.MarshalIndent(s.cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.cfgPath + ".tmp"
	if err := os.WriteFile(tmp, data, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, s.cfgPath)
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		cfg := defaultConfig()
		s := &Server{cfg: cfg, cfgPath: path}
		if err := s.saveConfigLocked(); err != nil {
			return nil, err
		}
		return cfg, nil
	}
	if err != nil {
		return nil, err
	}
	cfg := defaultConfig()
	if err := json.Unmarshal(data, cfg); err != nil {
		return nil, fmt.Errorf("config file is damaged (%s): %w", path, err)
	}
	if cfg.GatewayKey == "" {
		cfg.GatewayKey = newGatewayKey()
	}
	if cfg.Port == 0 {
		cfg.Port = 8787
	}
	if cfg.Fallbacks == nil {
		cfg.Fallbacks = map[string][]string{}
	}
	if !validLang(cfg.Language) {
		cfg.Language = "my" // v0.1 configs have no language field
	}
	return cfg, nil
}

func newServer(cfg *Config, cfgPath string) *Server {
	transport := &http.Transport{
		DialContext:           (&net.Dialer{Timeout: 15 * time.Second}).DialContext,
		ResponseHeaderTimeout: 60 * time.Second,
		MaxIdleConnsPerHost:   8,
	}
	srv := &Server{
		cfg:        cfg,
		cfgPath:    cfgPath,
		keys:       map[string]*keyState{},
		stats:      map[string]*providerStats{},
		subs:       map[chan Event]bool{},
		modelCache: map[string]*modelCacheEntry{},
		rr:         map[string]int{},
		client:     &http.Client{Timeout: 180 * time.Second, Transport: transport},
		streamCli:  &http.Client{Transport: transport},
	}
	srv.setLang(cfg.Language)
	return srv
}

func (s *Server) emit(level, msg string) {
	s.emitEvent(Event{Time: timeNow(), Level: level, Message: msg})
}

func (s *Server) emitEvent(ev Event) {
	msg := ev.Message
	level := ev.Level
	s.mu.Lock()
	s.events = append(s.events, ev)
	if len(s.events) > 200 {
		s.events = s.events[len(s.events)-200:]
	}
	subs := make([]chan Event, 0, len(s.subs))
	for ch := range s.subs {
		subs = append(subs, ch)
	}
	toast := s.cfg.Toast
	s.mu.Unlock()
	log.Printf("[%s] %s", level, msg)
	for _, ch := range subs {
		select {
		case ch <- ev:
		default:
		}
	}
	if toast && (level == "switch" || level == "error") {
		go windowsToast("AI Gateway", msg)
	}
}

func (s *Server) providerByID(id string) *Provider {
	for i := range s.cfg.Providers {
		if s.cfg.Providers[i].ID == id {
			return &s.cfg.Providers[i]
		}
	}
	return nil
}

// ---------- main ----------

func configPathDefault() string {
	exe, err := os.Executable()
	if err == nil {
		dir := filepath.Dir(exe)
		// Portable: config next to the exe if that folder is writable.
		probe := filepath.Join(dir, ".aigateway-write-test")
		if f, err := os.Create(probe); err == nil {
			f.Close()
			os.Remove(probe)
			return filepath.Join(dir, "config.json")
		}
	}
	if appData := os.Getenv("APPDATA"); appData != "" {
		dir := filepath.Join(appData, "AIGateway")
		os.MkdirAll(dir, 0700)
		return filepath.Join(dir, "config.json")
	}
	home, _ := os.UserHomeDir()
	dir := filepath.Join(home, ".aigateway")
	os.MkdirAll(dir, 0700)
	return filepath.Join(dir, "config.json")
}

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	cmd.Start() // fail silently; URL is printed in console
}

func main() {
	portFlag := flag.Int("port", 0, "port (default from config, 8787)")
	cfgFlag := flag.String("config", "", "config file path (default: config.json next to the exe)")
	noBrowser := flag.Bool("no-browser", false, "do not open the dashboard in a browser")
	flag.Parse()

	cfgPath := *cfgFlag
	if cfgPath == "" {
		cfgPath = configPathDefault()
	}
	cfg, err := loadConfig(cfgPath)
	if err != nil {
		fmt.Println("ERROR:", err)
		waitEnter()
		os.Exit(1)
	}
	if *portFlag > 0 {
		cfg.Port = *portFlag
	}
	s := newServer(cfg, cfgPath)

	bind := "127.0.0.1"
	if cfg.LAN {
		bind = "0.0.0.0"
	}
	var ln net.Listener
	for p := cfg.Port; p < cfg.Port+20; p++ {
		ln, err = net.Listen("tcp", fmt.Sprintf("%s:%d", bind, p))
		if err == nil {
			s.port = p
			break
		}
	}
	if ln == nil {
		fmt.Println("ERROR: no free port found near", cfg.Port)
		waitEnter()
		os.Exit(1)
	}
	if s.port != cfg.Port {
		fmt.Printf("Port %d was busy, using %d instead.\n", cfg.Port, s.port)
	}

	mux := http.NewServeMux()
	s.routes(mux)

	dashURL := fmt.Sprintf("http://127.0.0.1:%d/", s.port)
	fmt.Println("==============================================")
	fmt.Println(" AI Gateway Portable v" + version)
	fmt.Println("==============================================")
	fmt.Println(" Dashboard : " + dashURL)
	fmt.Printf(" API Base  : http://127.0.0.1:%d/v1\n", s.port)
	fmt.Println(" API Key   : " + cfg.GatewayKey)
	fmt.Println(" Config    : " + cfgPath)
	if cfg.LAN {
		fmt.Println(" LAN access: ON (other devices can use the API with the key)")
	} else {
		fmt.Println(" LAN access: OFF (this computer only)")
	}
	fmt.Println(" Keep this window open. Close it to stop the gateway.")
	fmt.Println("==============================================")

	if !*noBrowser {
		go func() {
			time.Sleep(400 * time.Millisecond)
			openBrowser(dashURL)
		}()
	}
	s.emitKey("info", "started", dashURL)
	log.Fatal(http.Serve(ln, mux))
}

func waitEnter() {
	if runtime.GOOS == "windows" {
		fmt.Println("Press Enter to close...")
		fmt.Scanln()
	}
}

var _ = strings.TrimSpace
