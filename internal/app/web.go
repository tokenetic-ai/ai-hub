package app

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"io/fs"
	"log"
	"mime"
	"net"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/cloud"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/enhancer"
	"github.com/tokenetic-ai/ai-hub/internal/funnel"
	"github.com/tokenetic-ai/ai-hub/internal/gpu"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/imagegen"
	"github.com/tokenetic-ai/ai-hub/internal/mcp"
	"github.com/tokenetic-ai/ai-hub/internal/openaiapi"
	"github.com/tokenetic-ai/ai-hub/internal/reader"
	"github.com/tokenetic-ai/ai-hub/internal/speech"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
	"github.com/tokenetic-ai/ai-hub/internal/webtools"
	"github.com/tokenetic-ai/ai-hub/ui"
)

const (
	maxUploadSize = 10 << 20
	maxChatBody   = 4 << 20 // 4 MiB — chat conversations can grow.
)

var templateFS, staticFS = ui.Templates, ui.Static

func init() {
	_ = mime.AddExtensionType(".webmanifest", "application/manifest+json")
	_ = mime.AddExtensionType(".woff2", "font/woff2")
	// Module scripts are refused unless served as JavaScript (nosniff), and a
	// system mime.types may not know .mjs.
	_ = mime.AddExtensionType(".mjs", "text/javascript; charset=utf-8")
}

// assetVersion fingerprints the embedded static files, so URLs carrying it
// can be cached forever and change whenever a file does.
var assetVersion = func() string {
	h := sha256.New()
	_ = fs.WalkDir(staticFS, "static", func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := staticFS.ReadFile(path)
			h.Write([]byte(path))
			h.Write(b)
		}
		return nil
	})
	return fmt.Sprintf("%x", h.Sum(nil))[:12]
}()

type WebServer struct {
	// v1API is the OpenAI-compatible API with the services it shares with the
	// rest of the server (mgr, cfg, chats, tika, imageGen, speech).
	*openaiapi.V1API

	dlm  *hfcache.DownloadManager
	tmpl *template.Template
	mux  *http.ServeMux

	hostname string // lower-cased os.Hostname(), for the Host header check
	started  time.Time
	// reader is nil unless image_recognition is enabled.
	reader *reader.ImageReader
	// enhancer is nil unless prompt_enhancer is enabled.
	enhancer *enhancer.PromptEnhancer
	// webTools is nil unless web_tools.search is enabled.
	webTools *webtools.WebTools
	// crawl is the page reader with the crawler (browser, site APIs): the
	// engine behind webFetch and the crawl API; nil when neither is on.
	crawl *webtools.WebFetcher
	// webFetch is nil unless web_tools.fetch is enabled.
	webFetch *webtools.WebFetcher
	// funnel is nil unless public_api.tailscale_funnel is on.
	funnel *funnel.Funnel
	// mcp is nil unless config.yaml lists MCP servers.
	mcp *mcp.McpManager
	// docs is nil unless docs is enabled (and the chat database opened).
	docs *docs.DocService
	// cloud is nil when the cloud section is off or chats.db is missing.
	cloud *cloud.Service
	// docModels is nil unless docs sets an embedder or a reranker.
	docModels *docs.DocModels

	// users holds the accounts; nil when the chat database couldn't be
	// opened (authErr then says why, and nothing but the page is served).
	users   *auth.UserStore
	authErr error
	// pairs holds the codes apps asked for to be connected (pairing.go).
	pairs *pairStore

	// sampler reads GPUs and instances for the dashboard every 15 s.
	sampler *dashSampler
	storage storageView
	// warms rate-limits warm-ups (a sleeping model picked in the chat).
	warms supervisor.WarmLimiter

	// Settings' sections apply after a restart: bootSections is what they
	// were when AI Hub started, secretsChanged whether a secret changed
	// since, and restart (set by run) restarts AI Hub. bootID tells the page
	// a restarted AI Hub from the one it was talking to.
	bootSections   string
	secretsChanged atomic.Bool
	secrets        *config.Secrets
	restart        func()
	bootID         string

	// serviceJobs are the Docker starts and stops Settings asked for.
	serviceJobs serviceJobs
	// updates is the daily look for a newer AI Hub (updates_api.go).
	updates *updateWatch
	// backups are Settings → Backup's download links and nightly backup
	// (backup_api.go).
	backups backupState
	// checks run the capability check on new models (modelcheck_api.go).
	checks *checkRunner
}

type ServerStatus struct {
	Name             string  `json:"name"`
	Uptime           string  `json:"uptime"`
	UptimeSec        float64 `json:"uptime_sec"`
	ManagerUptimeSec float64 `json:"manager_uptime_sec"`
	Port             int     `json:"port"`
	// RestartNeeded: a Settings section changed since AI Hub started (admins).
	RestartNeeded bool `json:"restart_needed,omitempty"`
	// Build is the source this AI Hub was built from (admins; Settings, About).
	Build *BuildInfo `json:"build,omitempty"`
	// Update is the check for a newer AI Hub (admins; Settings, About, and
	// the bar when one is out).
	Update      *UpdateStatus            `json:"update,omitempty"`
	Addresses   []supervisor.HostAddress `json:"addresses"`
	ChatHistory bool                     `json:"chat_history"`
	Documents   docStatus                `json:"documents"`
	// ImageModels are the image generation models; empty when
	// image_generation is off.
	ImageModels []imagegen.ImageModelStatus `json:"image_models"`
	// Speech are the voice models that read replies aloud; empty when
	// text_to_speech is off.
	Speech []speech.SpeechModelStatus `json:"speech"`
	// PromptEnhancer expands image prompts; absent when prompt_enhancer is off.
	PromptEnhancer *enhancer.EnhancerStatus `json:"prompt_enhancer,omitempty"`
	// PublicAPI is Tailscale Funnel's state; absent when public_api is off.
	PublicAPI *funnel.FunnelStatus `json:"public_api,omitempty"`
	// OnDemand is load on request's master switch (Settings).
	OnDemand bool `json:"on_demand"`
	// Hears: a model on this machine hears speech, so the chat shows its
	// microphone (/api/transcribe).
	Hears bool `json:"hears"`
	// ChatTools are the composer's tool switches for this user.
	ChatTools []tools.ToolToggle `json:"chat_tools"`
	// Docs is the Docs feature's limits; absent when it's off or not for
	// this account.
	Docs *docsStatus `json:"docs,omitempty"`
	// Cloud is set while the cloud section is on (cloud_api.go).
	Cloud *cloudStatus `json:"cloud,omitempty"`
	// DocModels are Docs search's embedder and reranker (admins only).
	DocModels []docs.DocModelStatus `json:"doc_models,omitempty"`
}

func NewWebServer(mgr *supervisor.Manager, cfg *config.Config, dlm *hfcache.DownloadManager) *WebServer {
	tmpl := template.Must(template.ParseFS(templateFS, "templates/index.html"))
	hostname, _ := os.Hostname()
	cfg.Mu.RLock()
	tikaConf, readerConf, genConf, speechConf := cfg.Tika, cfg.ImageRecognition, cfg.ImageGeneration, cfg.TextToSpeech
	enhancerConf := cfg.PromptEnhancer
	webConf, docsConf, crawlConf := cfg.WebTools, cfg.Docs, cfg.Crawler
	publicConf, managerPort := cfg.PublicAPI, cfg.ManagerPort
	cfg.Mu.RUnlock()
	ws := &WebServer{
		V1API: &openaiapi.V1API{
			Tika:       tika.NewTikaClient(tikaConf),
			ImageGen:   imagegen.NewImageGen(genConf, mgr),
			Speech:     speech.NewSpeechService(speechConf, mgr),
			ImageFiles: openaiapi.NewBlobCache(openaiapi.MaxImageFileBytes, openaiapi.ImageFileTTL),
			Mgr:        mgr,
			Cfg:        cfg,
			Limits:     openaiapi.NewAPILimiter(),
		},
		reader:    reader.NewImageReader(readerConf, mgr),
		enhancer:  enhancer.NewPromptEnhancer(enhancerConf, readerConf, mgr),
		docModels: docs.NewDocModels(docsConf, mgr),
		webTools:  webtools.NewWebTools(webConf, cfg),
		dlm:       dlm,
		tmpl:      tmpl,
		mux:       http.NewServeMux(),
		hostname:  strings.ToLower(strings.TrimSuffix(hostname, ".")),
		started:   time.Now(),
		updates:   newUpdateWatch(),
		checks:    newCheckRunner(),
		pairs:     newPairStore(),
	}
	ws.HostOK = ws.hostAllowed
	ws.crawl = webtools.NewCrawlEngine(webConf.Fetch, crawlConf, ws.Tika, cfg)
	if webConf.Fetch.Enabled {
		ws.webFetch = ws.crawl
	}
	ws.Usage = openaiapi.NewAPIUsage(ws.ApiStore)
	ws.funnel = funnel.NewFunnel(publicConf, managerPort, ws.HasAPIKeys)
	ws.mcp = mcp.NewMCPManager(cfg.McpConf())
	ws.sampler = newDashSampler(ws)
	ws.mux.HandleFunc("/", ws.handleIndex)
	ws.mux.HandleFunc("/api/status", ws.handleStatus)
	ws.mux.HandleFunc("/api/dashboard", ws.handleDashboard)
	ws.mux.HandleFunc("/api/instances", ws.handleInstances)
	ws.mux.HandleFunc("/api/metrics", ws.handleMetrics)
	ws.mux.HandleFunc("/api/gpus", ws.handleGPUs)
	ws.mux.HandleFunc("/api/instances/all/", ws.handleBulkAction)
	ws.mux.HandleFunc("/api/instances/", ws.handleInstanceAction)
	ws.mux.HandleFunc("/api/models", ws.handleModels)
	ws.mux.HandleFunc("/api/ramcache", ws.handleRAMCache)
	ws.mux.HandleFunc("/api/models/quants", ws.handleModelQuants)
	ws.mux.HandleFunc("/api/models/download", ws.handleModelDownload)
	ws.mux.HandleFunc("/api/models/download/status", ws.handleModelDownloadStatus)
	ws.mux.HandleFunc("/api/models/download/stop", ws.handleModelDownloadStop)
	ws.mux.HandleFunc("/api/config/instances", ws.handleConfigInstances)
	ws.mux.HandleFunc("/api/config/instances/", ws.handleConfigInstanceAction)
	ws.mux.HandleFunc("/api/config/export", ws.handleConfigExport)
	ws.mux.HandleFunc("/api/config/import", ws.handleConfigImport)
	ws.mux.HandleFunc("/api/settings", ws.handleSettings)
	ws.mux.HandleFunc("/api/chats", ws.handleChats)
	ws.mux.HandleFunc("/api/chats/", ws.handleChat)
	ws.mux.HandleFunc("/api/folders", ws.handleFolders)
	ws.mux.HandleFunc("/api/folders/", ws.handleFolder)
	ws.mux.HandleFunc("/api/attachments/", ws.handleAttachment)
	ws.mux.HandleFunc("/api/extract", ws.handleExtract)
	ws.mux.HandleFunc("/api/describe", ws.handleDescribe)
	ws.mux.HandleFunc("/api/transcribe", ws.handleTranscribe)
	ws.mux.HandleFunc("/api/setup/wizard", ws.handleWizard)
	ws.mux.HandleFunc("/api/catalog", ws.handleCatalog)
	ws.mux.HandleFunc("/api/catalog/install", ws.handleCatalogInstall)
	ws.mux.HandleFunc("/api/backup", ws.handleBackup)
	ws.mux.HandleFunc("/api/backup/download", ws.handleBackupDownload)
	ws.mux.HandleFunc("/api/backup/now", ws.handleBackupNow)
	ws.mux.HandleFunc("/api/enhance", ws.handleEnhance)
	ws.mux.HandleFunc("/api/webtools", ws.handleWebTools)
	ws.mux.HandleFunc("/api/auth/me", ws.handleAuthMe)
	ws.mux.HandleFunc("/api/auth/login", ws.handleAuthLogin)
	ws.mux.HandleFunc("/api/auth/logout", ws.handleAuthLogout)
	ws.mux.HandleFunc("/api/auth/password", ws.handleAuthPassword)
	ws.mux.HandleFunc("/api/hello", ws.handleHello)
	ws.mux.HandleFunc("/api/auth/device", ws.handleDevice)
	ws.mux.HandleFunc("/api/auth/device/token", ws.handleDeviceToken)
	ws.mux.HandleFunc("/api/auth/device/approve", ws.handleDeviceApprove)
	ws.mux.HandleFunc("/api/auth/clients", ws.handleClients)
	ws.mux.HandleFunc("/api/auth/clients/", ws.handleClient)
	ws.mux.HandleFunc("/connect", ws.handleConnectPage)
	ws.mux.HandleFunc("/api/cloud", ws.handleCloud)
	ws.mux.HandleFunc("/api/cloud/", ws.handleCloud)
	ws.mux.HandleFunc("/api/users", ws.handleUsers)
	ws.mux.HandleFunc("/api/users/", ws.handleUser)
	ws.mux.HandleFunc("/api/qr", ws.handleQR)
	ws.mux.HandleFunc("/api/config/sections", ws.handleSections)
	ws.mux.HandleFunc("/api/config/sections/", ws.handleSection)
	ws.mux.HandleFunc("/api/crawler/chrome", ws.handleCrawlerChrome)
	ws.mux.HandleFunc("/api/config/secrets", ws.handleSecrets)
	ws.mux.HandleFunc("/api/restart", ws.handleRestart)
	ws.mux.HandleFunc("/api/services", ws.handleServices)
	ws.mux.HandleFunc("/api/services/", ws.handleService)
	ws.mux.HandleFunc("/api/mcp", ws.handleMCP)
	ws.mux.HandleFunc("/api/mcp/", ws.handleMCPAction)
	ws.mux.HandleFunc("/api/tools", ws.handleChatTools)
	ws.mux.HandleFunc("/api/projects", ws.handleProjects)
	ws.mux.HandleFunc("/api/projects/", ws.handleProject)
	ws.mux.HandleFunc("/api/docs/index", ws.handleDocsIndex)
	ws.mux.HandleFunc("/api/docs/index/rebuild", ws.handleDocsIndex)
	ws.mux.HandleFunc("/static/", ws.handleStatic)
	ws.V1 = ws.NewV1Mux()
	if crawlConf.API.Enabled {
		// The crawl API, behind /v1's keys, CORS and limits (ServeV1).
		if api := webtools.NewCrawlServer(ws.crawl); api != nil {
			h := http.StripPrefix("/v1/crawl", api.Handler())
			// Sessions and cached pages belong to the calling key.
			ws.V1.Handle("/v1/crawl/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				// Without keys /v1 answers anyone on the network; a browser
				// others can drive needs a key.
				if len(ws.ApiKeyList()) == 0 {
					openaiapi.WriteAPIError(w, http.StatusForbidden, "api_key_required", "", "The crawl API answers only with an API key, and AI Hub has none yet: add one in Settings > OpenAI API.")
					return
				}
				h.ServeHTTP(w, r.WithContext(webtools.WithCaller(r.Context(), openaiapi.KeyOwner(r.Context()))))
			}))
		}
	}
	ws.bootSections = cfg.SectionsSig()
	ws.bootID = randomHex(8)
	return ws
}

func (ws *WebServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get(funnel.FunnelHeader) != "" {
		if ws.v1Waits(w, r) {
			return
		}
		ws.servePublic(w, r)
		return
	}
	if p := r.URL.Path; !strings.HasPrefix(p, "/v1/") && openaiapi.IsV1Route("/v1"+p) {
		r.URL.Path, r.URL.RawPath = "/v1"+p, ""
	}
	if strings.HasPrefix(r.URL.Path, "/v1/") {
		if ws.v1Waits(w, r) {
			return
		}
		ws.ServeV1(w, r)
		return
	}
	// DNS rebinding: a page on attacker.example re-pointed at this machine
	// sends Host and Origin that match each other, so the Origin check alone
	// would pass and the browser would let the page read every response.
	// Rebinding needs a DNS name the attacker controls; only accept names we
	// know are ours.
	if !ws.hostAllowed(r.Host) {
		http.Error(w, fmt.Sprintf("forbidden: unrecognized host %q; open AI Hub by its IP address and add the name in Settings, Network and internet (allowed_hosts)", r.Host), http.StatusForbidden)
		return
	}
	// A connected app's request carries its own token, not the cookie, so
	// another site can't make it for the person (it can't set the header):
	// it may come from the app's origin (chrome-extension://…). So may the
	// two requests an app makes before it has a token, which use no cookie.
	crossOK := auth.BearerToken(r) != "" || (r.Method == http.MethodPost && (r.URL.Path == "/api/auth/device" || r.URL.Path == "/api/auth/device/token"))
	if !crossOK && r.Method != http.MethodGet && r.Method != http.MethodHead && r.Method != http.MethodOptions {
		if origin := r.Header.Get("Origin"); origin != "" {
			allowed := "http://" + r.Host
			allowedTLS := "https://" + r.Host
			if origin != allowed && origin != allowedTLS {
				http.Error(w, "forbidden: origin mismatch", http.StatusForbidden)
				return
			}
		}
	}
	u, ok := ws.gate(w, r)
	if !ok {
		return
	}
	ws.mux.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), auth.UserCtxKey{}, u)))
}

// v1Waits answers /v1 with 503 until the first admin exists: like the page,
// the API is closed while AI Hub is being set up, so nobody on the network
// uses the models before the admin has chosen who may. Its health check
// stays open, for monitors. True means it answered.
func (ws *WebServer) v1Waits(w http.ResponseWriter, r *http.Request) bool {
	if !ws.setupPending() || r.URL.Path == "/v1/health" {
		return false
	}
	openaiapi.WriteAPIError(w, http.StatusServiceUnavailable, "not_set_up", "", "AI Hub isn't set up yet: open it in a browser and create the admin account")
	return true
}

// servePublic answers a request from the internet, which came in through
// Tailscale Funnel: only /v1, never the dashboard or its API, whatever
// allowed_hosts says.
func (ws *WebServer) servePublic(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	if !strings.HasPrefix(p, "/v1/") || strings.Contains(p, "/../") || strings.HasSuffix(p, "/..") || strings.Contains(p, "/./") {
		ip := funnel.ClientIP(r)
		log.Printf("[public] %s %s %q 404 (only /v1 is open to the internet)", ip, r.Method, p)
		openaiapi.WriteAPIError(w, http.StatusNotFound, "", "", fmt.Sprintf("Invalid URL (%s %s): only /v1 is open to the internet", r.Method, p))
		return
	}
	ws.ServeV1(w, r.WithContext(context.WithValue(r.Context(), funnel.PublicCtxKey{}, funnel.ClientIP(r))))
}

// hostAllowed accepts IP literals, localhost, this machine's hostname (with or
// without .local) and anything listed in allowed_hosts ("*" disables the
// check).
func (ws *WebServer) hostAllowed(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.ToLower(strings.TrimSuffix(strings.Trim(host, "[]"), "."))
	if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") || net.ParseIP(host) != nil {
		return true
	}
	// Docker's names for the host; .internal can't be registered, so no
	// outside page can rebind them.
	if host == "host.docker.internal" || host == "gateway.docker.internal" {
		return true
	}
	if hn := ws.hostname; hn != "" {
		short, _, _ := strings.Cut(hn, ".")
		if host == hn || host == short || host == hn+".local" || host == short+".local" {
			return true
		}
	}
	ws.Cfg.Mu.RLock()
	defer ws.Cfg.Mu.RUnlock()
	for _, a := range ws.Cfg.AllowedHosts {
		a = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(a), "."))
		if a == "*" || a == host {
			return true
		}
	}
	return false
}

// plainHost is a host name or an IPv4 address: what may go in a CSP source
// as it is.
var plainHost = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$`)

// pageCSP is the page's Content-Security-Policy. Scripts run only from AI
// Hub's own files (no inline script, no eval), so HTML that text from a
// model, a web page or a document got into a reply couldn't run. Styles may
// be inline: KaTeX, Mermaid and the page set them. connect-src also allows
// this host on any port, for the page to wait for AI Hub on a new port after
// a restart; a host that isn't plain (IPv6, odd characters) is left out.
func pageCSP(hostport string) string {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	connect := "'self'"
	if plainHost.MatchString(host) {
		connect += " http://" + host + ":* https://" + host + ":*"
	}
	return "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; " +
		"media-src 'self' blob:; font-src 'self' data:; connect-src " + connect + "; worker-src 'self'; " +
		"object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'none'"
}

func (ws *WebServer) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Security-Policy", pageCSP(r.Host))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	ws.tmpl.Execute(w, map[string]string{"V": assetVersion})
}

func (ws *WebServer) handleStatic(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Vendored libraries carry their version in the folder name (pdf.js loads
	// its wasm by path, so it can't take ?v=).
	if r.URL.Query().Get("v") == assetVersion || strings.HasPrefix(r.URL.Path, "/static/vendor/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "no-cache")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.FileServer(http.FS(staticFS)).ServeHTTP(w, r)
}

func (ws *WebServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	hostname, _ := os.Hostname()
	uptime := getSystemUptime()
	ws.Cfg.Mu.RLock()
	port := ws.Cfg.ManagerPort
	ws.Cfg.Mu.RUnlock()
	status := ServerStatus{
		Name:             hostname,
		Uptime:           textx.FormatDuration(uptime),
		UptimeSec:        uptime.Seconds(),
		ManagerUptimeSec: time.Since(ws.started).Seconds(),
		Port:             port,
		Addresses:        supervisor.HostAddresses(),
		ChatHistory:      ws.Chats != nil,
		Documents:        ws.docStatus(),
		OnDemand:         ws.Cfg.OnDemandParams().Enabled,
		Hears:            ws.LocalHearing(r.Context(), false) != nil,
	}
	status.ImageModels = []imagegen.ImageModelStatus{}
	if ws.ImageGen != nil {
		status.ImageModels = ws.ImageGen.Status()
	}
	status.Speech = []speech.SpeechModelStatus{}
	if ws.Speech != nil {
		status.Speech = ws.Speech.Status()
	}
	if ws.enhancer != nil {
		st := ws.enhancer.Status()
		status.PromptEnhancer = &st
	}
	status.PublicAPI = ws.funnel.Status()
	status.ChatTools = ws.Chats.ToolToggles(auth.UserOf(r))
	status.Docs = ws.docsStatus(r)
	status.Cloud = ws.cloudStatus(r)
	if auth.IsAdmin(r) {
		status.DocModels = ws.docModels.Status()
		status.RestartNeeded = ws.restartNeeded()
		status.Build = &buildInfo
		status.Update = ws.updateStatus()
	}
	if !auth.IsAdmin(r) {
		status.Addresses, status.PublicAPI = []supervisor.HostAddress{}, nil
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(status)
}

func (ws *WebServer) handleInstances(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	statuses := []supervisor.InstanceStatus{} // [] rather than null when there are none
	insts := ws.Mgr.Instances()
	for _, inst := range insts {
		statuses = append(statuses, ws.Mgr.Status(inst))
	}
	if auth.IsAdmin(r) {
		ws.fillVRAM(insts, statuses)
		ws.fillAdminStatus(insts, statuses)
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(statuses)
}

func (ws *WebServer) handleInstanceAction(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/instances/")
	parts := strings.SplitN(path, "/", 2)
	if len(parts) < 1 || parts[0] == "" {
		http.NotFound(w, r)
		return
	}

	name := parts[0] // r.URL.Path is already decoded; decoding again mangles '%'
	inst := ws.Mgr.Get(name)
	if inst == nil {
		http.Error(w, "instance not found", http.StatusNotFound)
		return
	}

	if len(parts) == 1 || parts[1] == "" {
		st := []supervisor.InstanceStatus{ws.Mgr.Status(inst)}
		if auth.IsAdmin(r) {
			ws.fillVRAM([]*supervisor.Instance{inst}, st)
			ws.fillAdminStatus([]*supervisor.Instance{inst}, st)
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(st[0])
		return
	}

	action := parts[1]

	switch action {
	case "logs":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		lines := inst.Logs()
		n := 100
		if q := r.URL.Query().Get("n"); q != "" {
			if parsed, err := strconv.Atoi(q); err == nil && parsed > 0 {
				n = parsed
			}
		}
		if len(lines) > n {
			lines = lines[len(lines)-n:]
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(lines)

	case "start":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if ws.fetchingModel(inst) {
			httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"status": "downloading"})
			return
		}
		// Make room: unload idle on-request models on its GPUs, then start.
		if r.URL.Query().Get("make_room") == "1" {
			if err := ws.Mgr.Sched.MakeRoom(r.Context(), inst); err != nil {
				httpx.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
			return
		}
		if s := inst.State(); (s == supervisor.StateStopped || s == supervisor.StateCrashed) && !ws.startGuard(w, r, inst) {
			return
		}
		if err := ws.Mgr.StartInstance(name); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

	case "stop":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if err := ws.Mgr.StopInstance(name); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

	case "restart":
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if ws.fetchingModel(inst) {
			httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"status": "downloading"})
			return
		}
		if err := ws.Mgr.RestartInstance(name); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

	case "chat":
		ws.proxyChat(w, r, inst)

	case "measure":
		ws.handleMeasure(w, r, inst)

	case "check":
		ws.handleCheckAgain(w, r, inst)

	case "warm":
		ws.handleWarm(w, r, inst)

	case "props":
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		p, err := inst.FetchProps(r.Context())
		if err != nil {
			// A sleeping model answers with what its last run said.
			if last, ok := inst.LastProps(); ok && inst.State() != supervisor.StateRunning {
				last.Cached = true
				httpx.WriteJSON(w, http.StatusOK, ws.withCheck(inst, last))
				return
			}
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, ws.withCheck(inst, p))

	default:
		http.NotFound(w, r)
	}
}

// fetchingModel is true when inst is an image, voice or Docs model whose
// files are being downloaded (starting the download now if any is missing);
// it then starts by itself once they are in.
func (ws *WebServer) fetchingModel(inst *supervisor.Instance) bool {
	switch inst.Conf.Role {
	case config.RoleImageGen:
		return ws.ImageGen != nil && ws.ImageGen.Fetch(inst.Conf.Name)
	case config.RoleSpeech:
		return ws.Speech != nil && ws.Speech.Fetch(inst.Conf.Name)
	case config.RoleDocEmbed, config.RoleDocRerank:
		return ws.docModels.Fetch(inst.Conf.Name)
	}
	return false
}

// proxyChat forwards the request body to <inst>/v1/chat/completions on the
// underlying llama-server (forwardLlama relays streams as they arrive).
func (ws *WebServer) proxyChat(w http.ResponseWriter, r *http.Request, inst *supervisor.Instance) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !ws.Mgr.Sched.Usable(inst) {
		http.Error(w, fmt.Sprintf("instance is %s, not running", inst.State()), http.StatusServiceUnavailable)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxChatBody)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "reading request: "+err.Error(), http.StatusBadRequest)
		return
	}
	// A sleeping on-request model is loaded first (a user may do that by
	// chatting), and one in use isn't unloaded for idleness.
	release, _, err := ws.Mgr.Sched.Use(r.Context(), inst, supervisor.SrcChat, nil)
	if err != nil {
		if r.Context().Err() == nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
		}
		return
	}
	defer release()
	openaiapi.ForwardLlama(w, r, inst, "/v1/chat/completions", body)
}

func (ws *WebServer) handleGPUs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws.Cfg.Mu.RLock()
	backend := ws.Cfg.GPUBackend
	ws.Cfg.Mu.RUnlock()
	stats, errMsg := gpu.ReadGPUs(backend)
	w.Header().Set("Content-Type", "application/json")
	resp := map[string]interface{}{
		"backend": backend,
		"gpus":    ws.gpuViews(stats),
	}
	if errMsg != "" {
		resp["error"] = errMsg
	}
	json.NewEncoder(w).Encode(resp)
}

func (ws *WebServer) handleMetrics(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	instances := ws.Mgr.Instances()

	type metricsResult struct {
		name    string
		metrics *supervisor.InstanceMetrics
	}

	ch := make(chan metricsResult, len(instances))
	var wg sync.WaitGroup
	for _, inst := range instances {
		wg.Add(1)
		go func(inst *supervisor.Instance) {
			defer wg.Done()
			m := inst.FetchMetrics()
			if m != nil {
				ch <- metricsResult{name: inst.Conf.Name, metrics: m}
			}
		}(inst)
	}
	wg.Wait()
	close(ch)

	result := make(map[string]*supervisor.InstanceMetrics)
	for mr := range ch {
		result[mr.name] = mr.metrics
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

func (ws *WebServer) handleBulkAction(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	action := strings.TrimPrefix(r.URL.Path, "/api/instances/all/")
	switch action {
	case "start":
		// One after another, each checked against what the ones before it
		// will take; those that won't fit are skipped and reported.
		force := r.URL.Query().Get("force") == "1"
		reserve := map[int]int64{}
		skipped := []supervisor.FitReport{}
		for _, inst := range ws.Mgr.Instances() {
			s := inst.State()
			if (s != supervisor.StateStopped && s != supervisor.StateCrashed) || ws.fetchingModel(inst) {
				continue
			}
			if !force {
				rep := ws.Mgr.Vram.CheckFit(r.Context(), inst.Conf, supervisor.VramGuardWait, reserve)
				if rep.Fits != nil && !*rep.Fits {
					skipped = append(skipped, rep)
					continue
				}
				for g, n := range rep.Need {
					reserve[g] += n
				}
			}
			ws.Mgr.StartInstance(inst.Conf.Name)
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "skipped": skipped})
		return
	case "stop":
		for _, inst := range ws.Mgr.Instances() {
			ws.Mgr.StopInstance(inst.Conf.Name)
		}
	case "restart":
		instances := ws.Mgr.Instances()
		go func() {
			for _, inst := range instances {
				if !ws.fetchingModel(inst) {
					ws.Mgr.RestartInstance(inst.Conf.Name)
				}
			}
		}()
	default:
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (ws *WebServer) handleModels(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		ws.Cfg.Mu.RLock()
		extra := append([]string(nil), ws.Cfg.ModelDirs...)
		ws.Cfg.Mu.RUnlock()
		models, err := hfcache.ScanCachedModels(extra)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		disks, idx := hfcache.ScanDiskUsage(models, hfcache.GetCacheDir())
		for i := range models {
			models[i].Disk = idx[i]
			if pct, ok := ws.Mgr.Ram.ModelPct(models[i].Path); ok {
				models[i].RAMPct = &pct
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{
			"cache_dir":  hfcache.GetCacheDir(),
			"model_dirs": extra,
			"models":     models,
			"disks":      disks,
		})
	case http.MethodDelete:
		path := r.URL.Query().Get("path")
		if path == "" {
			http.Error(w, "path parameter is required", http.StatusBadRequest)
			return
		}
		if err := hfcache.DeleteCachedModel(path); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (ws *WebServer) handleModelQuants(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	repo := r.URL.Query().Get("repo")
	if repo == "" {
		http.Error(w, "repo parameter is required", http.StatusBadRequest)
		return
	}
	quants, err := hfcache.FetchQuants(repo)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(quants)
}

func (ws *WebServer) handleModelDownload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Repo  string `json:"repo"`
		Quant string `json:"quant"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Repo == "" {
		http.Error(w, "repo is required", http.StatusBadRequest)
		return
	}
	if err := ws.dlm.Start(req.Repo, req.Quant); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (ws *WebServer) handleModelDownloadStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(ws.dlm.GetStatus())
}

func (ws *WebServer) handleModelDownloadStop(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws.dlm.Stop()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
}

func (ws *WebServer) handleConfigInstances(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ws.Cfg.GetInstances())

	case http.MethodPost:
		var ic config.InstanceConf
		var pw passwordField
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = json.Unmarshal(body, &ic)
		}
		if err == nil {
			err = json.Unmarshal(body, &pw)
		}
		if err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		if err := config.ValidateInstance(ic); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if ic.ExtraArgs != nil {
			if err := config.CheckRemovedFlags("extra_args", *ic.ExtraArgs); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		if !ws.confirmArgs(w, r, nil, ic.ExtraArgs, pw.Password) {
			return
		}
		ic.SyncLoad()
		if err := ws.Cfg.AddInstance(ic); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if err := ws.Mgr.AddInstance(ic); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		ws.Mgr.Events.Add(supervisor.EvConfig, ic.Name, "instance added")
		if ic.LoadModeOrDefault() == config.LoadAlways {
			if err := ws.Mgr.StartInstance(ic.Name); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ic)

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (ws *WebServer) handleConfigInstanceAction(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/api/config/instances/") // already decoded
	if name == "" {
		http.NotFound(w, r)
		return
	}
	// POST never edits an instance, so an instance named "check" keeps its
	// PUT and DELETE.
	if name == "check" && r.Method == http.MethodPost {
		ws.handleFitCheck(w, r)
		return
	}
	if inst := ws.Mgr.Get(name); inst != nil && inst.Conf.Role == config.RoleReader {
		http.Error(w, name+" is the image reader; change it in Settings, Add-ons, Image reader", http.StatusConflict)
		return
	}
	if inst := ws.Mgr.Get(name); inst != nil && inst.Conf.Role == config.RoleImageGen {
		http.Error(w, name+" is an image model; change it in Settings, Add-ons, Image generation", http.StatusConflict)
		return
	}
	if inst := ws.Mgr.Get(name); inst != nil && inst.Conf.Role == config.RoleSpeech {
		http.Error(w, name+" is a voice model; change it in Settings, Add-ons, Read aloud", http.StatusConflict)
		return
	}
	if inst := ws.Mgr.Get(name); inst != nil && inst.Conf.Role == config.RolePromptEnhancer {
		http.Error(w, name+" is the prompt enhancer; change it in Settings, Add-ons, Prompt enhancer", http.StatusConflict)
		return
	}
	if inst := ws.Mgr.Get(name); inst != nil && supervisor.IsDocRole(inst.Conf.Role) {
		http.Error(w, name+" is a Docs search model; change it in Settings, Add-ons, Documents", http.StatusConflict)
		return
	}

	switch r.Method {
	case http.MethodPut:
		var ic config.InstanceConf
		var sent map[string]json.RawMessage
		var pw passwordField
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = json.Unmarshal(body, &ic)
		}
		if err == nil {
			err = json.Unmarshal(body, &sent)
		}
		if err == nil {
			err = json.Unmarshal(body, &pw)
		}
		if err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		keepUnsentOverrides(&ic, sent, ws.Cfg.GetInstances(), name)
		if err := config.ValidateInstance(ic); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if ic.ExtraArgs != nil {
			if err := config.CheckRemovedFlags("extra_args", *ic.ExtraArgs); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		ic.SyncLoad()
		prev, hadPrev := findInstanceConf(ws.Cfg.GetInstances(), name)
		if !ws.confirmArgs(w, r, prev.ExtraArgs, ic.ExtraArgs, pw.Password) {
			return
		}
		// Validate and persist first: a rejected edit must leave the running
		// instance alone.
		if err := ws.Cfg.UpdateInstance(name, ic); err != nil {
			http.Error(w, err.Error(), configErrStatus(err, http.StatusBadRequest))
			return
		}
		// A new label only changes what the chat shows: the model keeps
		// running, and nobody's reply is cut off by a restart.
		if inst := ws.Mgr.Get(name); hadPrev && inst != nil && onlyLabelChanged(prev, ic) {
			inst.SetLabel(ic.Label)
			ws.Mgr.Events.Add(supervisor.EvConfig, ic.Name, "label changed")
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(ic)
			return
		}
		ws.Mgr.RemoveInstance(name)
		if err := ws.Mgr.AddInstance(ic); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		if ic.Name != name {
			ws.Mgr.Events.Add(supervisor.EvConfig, ic.Name, "instance changed (was "+name+")")
		} else {
			ws.Mgr.Events.Add(supervisor.EvConfig, ic.Name, "instance changed")
		}
		if ic.LoadModeOrDefault() == config.LoadAlways {
			if err := ws.Mgr.StartInstance(ic.Name); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ic)

	case http.MethodDelete:
		// Persist first: if the delete can't be saved the instance keeps running.
		if err := ws.Cfg.DeleteInstance(name); err != nil {
			status := configErrStatus(err, http.StatusInternalServerError)
			if strings.HasSuffix(err.Error(), "not found") {
				status = http.StatusNotFound
			}
			http.Error(w, err.Error(), status)
			return
		}
		ws.Mgr.RemoveInstance(name)
		ws.Mgr.Events.Add(supervisor.EvConfig, name, "instance removed")
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func findInstanceConf(list []config.InstanceConf, name string) (config.InstanceConf, bool) {
	for _, ic := range list {
		if ic.Name == name {
			return ic, true
		}
	}
	return config.InstanceConf{}, false
}

// onlyLabelChanged is true when an edit changes the label and nothing else.
func onlyLabelChanged(before, after config.InstanceConf) bool {
	if before.Label == after.Label {
		return false
	}
	before.Label, after.Label = "", ""
	return reflect.DeepEqual(before, after)
}

// configErrStatus maps a config mutation error to an HTTP status: 409 when
// the file was hand-edited since load, def otherwise.
func configErrStatus(err error, def int) int {
	if errors.Is(err, config.ErrConfigChangedOnDisk) {
		return http.StatusConflict
	}
	return def
}

// keepUnsentOverrides carries per-instance extra_args, jinja, load and
// idle_unload over from the stored instance when the edit doesn't mention
// them. A client that doesn't know about them (an older UI) must not wipe
// them. Sending the key, even as null, still sets it.
func keepUnsentOverrides(ic *config.InstanceConf, sent map[string]json.RawMessage, current []config.InstanceConf, name string) {
	for _, old := range current {
		if old.Name != name {
			continue
		}
		if _, ok := sent["extra_args"]; !ok {
			ic.ExtraArgs = old.ExtraArgs
		}
		if _, ok := sent["label"]; !ok {
			ic.Label = old.Label
		}
		if _, ok := sent["jinja"]; !ok {
			ic.Jinja = old.Jinja
		}
		// A client that doesn't know load (an older page) keeps it unless it
		// changed auto_start, which then decides.
		if _, ok := sent["load"]; !ok && ic.AutoStart == old.AutoStart {
			ic.Load = old.Load
		}
		if _, ok := sent["idle_unload"]; !ok {
			ic.IdleUnload = old.IdleUnload
		}
		if _, ok := sent["load_mode"]; !ok {
			ic.LoadMode = old.LoadMode
		}
		if _, ok := sent["preload"]; !ok && ic.Load == old.Load {
			ic.Preload = old.Preload
		}
		return
	}
}

func (ws *WebServer) handleConfigExport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws.Cfg.Mu.RLock()
	path := ws.Cfg.Path
	ws.Cfg.Mu.RUnlock()
	data, err := os.ReadFile(path)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// The /v1 keys leave shortened, like secrets they stay here; an import of
	// this file keeps them.
	if data, err = config.MaskAPIKeys(data); err != nil {
		http.Error(w, "couldn't hide the API keys in the export: "+err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/x-yaml")
	w.Header().Set("Content-Disposition", "attachment; filename=\"config.yaml\"")
	w.Write(data)
}

func (ws *WebServer) handleConfigImport(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxUploadSize)
	file, _, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "file upload required: "+err.Error(), http.StatusBadRequest)
		return
	}
	defer file.Close()

	data, err := io.ReadAll(file)
	if err != nil {
		http.Error(w, "reading file: "+err.Error(), http.StatusBadRequest)
		return
	}
	// An export has the API keys shortened: put back the ones AI Hub has, so
	// the file written below holds them whole.
	if data, err = ws.Cfg.UnmaskAPIKeys(data); err != nil {
		http.Error(w, "invalid config: "+err.Error(), http.StatusBadRequest)
		return
	}

	incoming, err := config.DecodeConfig(data)
	if err != nil {
		http.Error(w, "invalid yaml: "+err.Error(), http.StatusBadRequest)
		return
	}
	test := incoming
	// An invalid file is refused before any password is asked for.
	if err := test.Validate(); err != nil {
		http.Error(w, "invalid config: "+err.Error(), http.StatusBadRequest)
		return
	}
	if err := test.ImportRemovedFlags(); err != nil {
		http.Error(w, "invalid config: "+err.Error(), http.StatusBadRequest)
		return
	}

	// The file may change what Settings' sections set (add-ons, MCP servers,
	// the programs AI Hub runs): the same rules as there. Program paths it
	// changes must be programs on this machine, and a sensitive change needs
	// the admin's password (the "password" form field).
	if err := ws.Cfg.CheckChangedPrograms(test); err != nil {
		http.Error(w, "invalid config: "+err.Error(), http.StatusBadRequest)
		return
	}
	if reasons := ws.Cfg.SensitiveChanges(test); len(reasons) > 0 && ws.users != nil {
		pw := r.FormValue("password")
		if pw == "" {
			needPassword(w, "this file changes "+strings.Join(reasons, "; "))
			return
		}
		if !ws.confirmPassword(w, r, pw) {
			return
		}
	}

	ws.Cfg.Mu.Lock()
	// An import deliberately replaces the whole file, hand edits included.
	if err := config.WriteFileAtomic(ws.Cfg.Path, data); err != nil {
		ws.Cfg.Mu.Unlock()
		http.Error(w, "writing config: "+err.Error(), http.StatusInternalServerError)
		return
	}
	ws.Cfg.SetDiskSumLocked(data)
	ws.Cfg.ApplyLocked(test)
	confs := ws.Cfg.ManagedInstancesLocked()
	ws.Cfg.Mu.Unlock()

	added, updated, removed := ws.Mgr.ReconcileInstances(confs)
	ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("config.yaml imported: %d instance(s) added, %d changed, %d removed", len(added), len(updated), len(removed)))
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"status":  "ok",
		"message": fmt.Sprintf("config imported: %d instance(s) added, %d updated, %d removed", len(added), len(updated), len(removed)),
		"added":   added,
		"updated": updated,
		"removed": removed,
	})
}

func (ws *WebServer) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		if !auth.IsAdmin(r) {
			// A user's chat settings panel shows what the general ones are.
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"chat": ws.Cfg.GetSettings().Chat})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ws.settingsWithUsage())

	case http.MethodPut:
		var s config.Settings
		var pw passwordField
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		body, err := io.ReadAll(r.Body)
		if err == nil {
			err = json.Unmarshal(body, &s)
		}
		if err == nil {
			err = json.Unmarshal(body, &pw)
		}
		if err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		// A sensitive change (other extra arguments) is made with the
		// admin's password, as in the sections.
		confirmed := ws.users == nil
		if pw.Password != "" && !confirmed {
			if !ws.confirmPassword(w, r, pw.Password) {
				return
			}
			confirmed = true
		}
		reason, err := ws.Cfg.UpdateSettings(s, confirmed)
		if errors.Is(err, config.ErrConfirmNeeded) {
			needPassword(w, reason)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), configErrStatus(err, http.StatusBadRequest))
			return
		}
		ws.Mgr.Events.Add(supervisor.EvConfig, "", "settings saved")
		if s.RAMCache != nil {
			ws.Mgr.Ram.Kick()
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(ws.settingsWithUsage())

	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// settingsWithUsage is the settings (keys shortened) with each key's usage,
// counted by the whole keys, in the same order.
func (ws *WebServer) settingsWithUsage() config.Settings {
	s := ws.Cfg.GetSettings()
	if keys := ws.ApiKeyList(); len(keys) > 0 {
		s.APIUsage = ws.Usage.ForKeys(keys, ws.Usage.Now())
	}
	return s
}
