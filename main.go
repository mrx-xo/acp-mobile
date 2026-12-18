package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/websocket"
)

//go:embed index.html
var indexHTML []byte

// buildID fingerprints the embedded UI; clients compare it against
// /api/sessions' version and reload themselves when it changes — iOS
// standalone web apps resume frozen pages and never refetch on their own.
var buildID = func() string {
	sum := sha256.Sum256(indexHTML)
	return hex.EncodeToString(sum[:4])
}()

// Iosevka Term Slab (subset woff2) — same face the Emacs rig runs, so
// the phone UI and agent-shell read as one tool.
//
//go:embed fonts
var fontsFS embed.FS

//go:embed assets
var assetsFS embed.FS

// cspHeader builds the page CSP.  worker-src 'self' is what lets
// navigator.serviceWorker.register('/sw.js') through a nonce-only
// script-src (the worker fetch falls back to script-src otherwise).
func cspHeader(nonce string) string {
	return cspHeaderFor(nonce, occultOrigin, stageOrigin)
}

// cspHeaderFor is cspHeader with the Occult origin made explicit.  An empty
// origin leaves the policy exactly as it was.  With one, connect-src is
// added: it replaces the default-src fallback for fetch, WebSocket and
// EventSource, so 'self' is repeated to keep the app's own sockets working.
func cspHeaderFor(nonce string, origins ...string) string {
	csp := fmt.Sprintf("default-src 'self'; img-src 'self' data: blob:; script-src 'nonce-%s'; worker-src 'self'; manifest-src 'self'; style-src 'unsafe-inline'; frame-ancestors 'none'", nonce)
	seen := map[string]bool{}
	for _, origin := range origins {
		if origin == "" || seen[origin] {
			continue
		}
		if len(seen) == 0 {
			csp += "; connect-src 'self'"
		}
		csp += " " + origin
		seen[origin] = true
	}
	return csp
}

// occultOrigin is the web origin of the companion Occult app, read once at
// startup from SYZYGY_OCCULT_ORIGIN.  Empty means the pull request handoff
// is off.
var occultOrigin string

// stageOrigin enables the optional installed Stage preview handoff.
var stageOrigin string

func initStageOrigin() {
	stageOrigin = ""
	if raw := os.Getenv("SYZYGY_STAGE_ORIGIN"); raw != "" {
		origin, err := parseOccultOrigin(raw)
		if err != nil {
			log.Printf("SYZYGY_STAGE_ORIGIN ignored, Stage handoff disabled: %v", err)
			return
		}
		stageOrigin = origin
	}
}

var occultOriginPattern = regexp.MustCompile(`^(https://[A-Za-z0-9.-]+(:[0-9]{1,5})?|http://(127\.0\.0\.1|localhost):[0-9]{1,5})$`)

// parseOccultOrigin validates an origin before it is written into a response
// header and a script.  The pattern is deliberately narrow: anything with a
// space, semicolon, quote, line break, path beyond one trailing slash, or a
// second origin is refused, which is what prevents header injection.
func parseOccultOrigin(raw string) (string, error) {
	origin := strings.TrimSuffix(raw, "/")
	bad := fmt.Errorf("must be https://host[:port] (or http://127.0.0.1:port, http://localhost:port) with no path, query or userinfo")
	m := occultOriginPattern.FindStringSubmatch(origin)
	if m == nil {
		return "", bad
	}
	hostport := origin[strings.Index(origin, "://")+3:]
	host, port := hostport, ""
	if i := strings.LastIndex(hostport, ":"); i >= 0 {
		host, port = hostport[:i], hostport[i+1:]
	}
	if port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return "", bad
		}
	}
	if strings.ContainsAny(host[:1]+host[len(host)-1:], ".-") || strings.Contains(host, "..") {
		return "", bad
	}
	return origin, nil
}

// initOccultOrigin reads SYZYGY_OCCULT_ORIGIN.  An invalid value disables
// the feature and logs one line; it never stops the server.
func initOccultOrigin() {
	occultOrigin = ""
	raw := os.Getenv("SYZYGY_OCCULT_ORIGIN")
	if raw == "" {
		return
	}
	origin, err := parseOccultOrigin(raw)
	if err != nil {
		log.Printf("SYZYGY_OCCULT_ORIGIN ignored, Occult handoff disabled: %v", err)
		return
	}
	occultOrigin = origin
}

// renderIndexPage fills the server-side placeholders of index.html.  The
// origin is JSON-encoded into a script string literal, never concatenated.
func renderIndexPage(nonce, origin string, stageOrigins ...string) []byte {
	encoded, _ := json.Marshal(origin)
	page := bytes.Replace(indexHTML, []byte("__CSP_NONCE__"), []byte(nonce), 1)
	page = bytes.Replace(page, []byte("__BUILD_ID__"), []byte(buildID), 1)
	page = bytes.Replace(page, []byte(`"__OCCULT_ORIGIN__"`), encoded, 1)
	stage := ""
	if len(stageOrigins) > 0 {
		stage = stageOrigins[0]
	}
	encoded, _ = json.Marshal(stage)
	return bytes.Replace(page, []byte(`"__STAGE_ORIGIN__"`), encoded, 1)
}

// Buffer names are opaque identities, including user-authored titles.
// elispStr/elispB64 handle quoting; an ASCII allowlist rejects valid chats.
func validSessionBufferName(name string) bool {
	return name != "" && len(name) <= 512 && utf8.ValidString(name) &&
		strings.IndexFunc(name, unicode.IsControl) == -1
}

// --- Configuration ---

type config struct {
	ExtraPath []string `json:"extraPath"`
	Registry  string   `json:"registry"`
	// Hubs lists the Tailscale node names (MagicDNS, e.g.
	// mrx.<tailnet>.ts.net) allowed to call this node as a peer.
	Hubs []string `json:"hubs"`
}

var appConfig config

func configPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".acp-mobile", "config.json")
}

func loadConfig() config {
	var cfg config
	data, err := os.ReadFile(configPath())
	if err != nil {
		return cfg
	}
	json.Unmarshal(data, &cfg)
	return cfg
}

// command creates an exec.Cmd with extra PATH directories from config.
func command(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	configureCommandEnv(cmd)
	return cmd
}

func commandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	configureCommandEnv(cmd)
	return cmd
}

// tailscaleMu serializes every run of the tailscale CLI.  On macOS the CLI
// is the app binary: each run loads the system VPN profiles and re-saves
// Tailscale's when it looks stale.  Concurrent runs collide on that save;
// the slow symptom is duplicate "Tailscale 2" profiles, the loud one
// (2026-11-06, three runs within 10 ms) is the tunnel being torn down and
// restarted with WantRunning=false, which leaves Tailscale stopped until a
// human clicks Connect.  Never call the CLI except through tailscaleOutput.
var tailscaleMu sync.Mutex

// tailscaleExec runs one tailscale CLI command.  A var for tests.
var tailscaleExec = func(ctx context.Context, args ...string) ([]byte, error) {
	return commandContext(ctx, "tailscale", args...).Output()
}

// tailscaleOutput is the only entry point to the tailscale CLI; see
// tailscaleMu.  Callers pass a context with a deadline so a wedged CLI
// cannot hold the lock forever.
func tailscaleOutput(ctx context.Context, args ...string) ([]byte, error) {
	tailscaleMu.Lock()
	defer tailscaleMu.Unlock()
	return tailscaleExec(ctx, args...)
}

func configureCommandEnv(cmd *exec.Cmd) {
	if len(appConfig.ExtraPath) > 0 {
		env := os.Environ()
		extra := strings.Join(appConfig.ExtraPath, string(os.PathListSeparator))
		found := false
		for i, e := range env {
			if strings.HasPrefix(e, "PATH=") {
				env[i] = "PATH=" + extra + string(os.PathListSeparator) + e[5:]
				found = true
				break
			}
		}
		if !found {
			env = append(env, "PATH="+extra)
		}
		cmd.Env = env
	}
}

// At boot the service can start before Tailscale does.  Startup asks again
// every tailscaleWaitInterval for up to tailscaleWaitLimit before settling
// for localhost only.
const (
	tailscaleWaitInterval = 3 * time.Second
	tailscaleWaitLimit    = 2 * time.Minute
)

// waitForTailscale calls self until it succeeds or limit has passed, and
// returns the last result.  A missing tailscale CLI will not appear by
// waiting, so that returns at once.  Every failure is logged: a silent
// localhost-only start hid NEMESIS from the hub for four days (2026-11-05).
func waitForTailscale(self func() (tailscaleInfo, error), interval, limit time.Duration) (tailscaleInfo, error) {
	deadline := time.Now().Add(limit)
	for {
		ts, err := self()
		if err == nil {
			return ts, nil
		}
		if errors.Is(err, exec.ErrNotFound) {
			log.Printf("tailscale: CLI not found, serving localhost only: %v", err)
			return ts, err
		}
		if time.Now().Add(interval).After(deadline) {
			log.Printf("tailscale: no answer after %v, serving localhost only: %v", limit, err)
			return ts, err
		}
		log.Printf("tailscale: not up yet, retrying in %v: %v", interval, err)
		time.Sleep(interval)
	}
}

type tailscaleInfo struct {
	Hostname string
	IP       string
	Login    string
}

func tailscaleSelf() (tailscaleInfo, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out, err := tailscaleOutput(ctx, "status", "--self", "--json")
	if err != nil {
		return tailscaleInfo{}, err
	}
	var status struct {
		Self struct {
			DNSName      string   `json:"DNSName"`
			TailscaleIPs []string `json:"TailscaleIPs"`
		} `json:"Self"`
	}
	if err := json.Unmarshal(out, &status); err != nil {
		return tailscaleInfo{}, err
	}
	name := strings.TrimSuffix(status.Self.DNSName, ".")
	if name == "" {
		return tailscaleInfo{}, fmt.Errorf("no tailscale hostname")
	}
	var ip string
	for _, addr := range status.Self.TailscaleIPs {
		if strings.Contains(addr, ".") {
			ip = addr
			break
		}
	}
	info := tailscaleInfo{Hostname: name, IP: ip}
	if ip != "" {
		if login, _, err := whoisPeer(ip); err == nil {
			info.Login = login
		}
	}
	return info, nil
}

func authKeyPath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".acp-mobile", "authkey")
}

func loadOrCreateAuthKey() string {
	p := authKeyPath()
	data, err := os.ReadFile(p)
	if err == nil {
		key := strings.TrimSpace(string(data))
		if key != "" {
			return key
		}
	}
	// Generate new key
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		log.Fatalf("failed to generate authkey: %v", err)
	}
	key := hex.EncodeToString(b)
	os.MkdirAll(filepath.Dir(p), 0700)
	if err := os.WriteFile(p, []byte(key+"\n"), 0600); err != nil {
		log.Fatalf("failed to write authkey: %v", err)
	}
	log.Printf("generated new authkey at %s", p)
	return key
}

// Auth rate limiter: tracks failed attempts per IP
type rateLimiter struct {
	mu       sync.Mutex
	attempts map[string][]time.Time
}

func newRateLimiter() *rateLimiter {
	return &rateLimiter{attempts: make(map[string][]time.Time)}
}

// check returns true if the IP is rate-limited (too many recent failures).
func (rl *rateLimiter) check(ip string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	window := time.Now().Add(-15 * time.Minute)
	attempts := rl.attempts[ip]
	// Prune old entries
	valid := attempts[:0]
	for _, t := range attempts {
		if t.After(window) {
			valid = append(valid, t)
		}
	}
	rl.attempts[ip] = valid
	return len(valid) >= 10 // 10 failures in 15 min = locked out
}

func (rl *rateLimiter) record(ip string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	rl.attempts[ip] = append(rl.attempts[ip], time.Now())
}

func (rl *rateLimiter) reset(ip string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	delete(rl.attempts, ip)
}

var testMode bool

func main() {
	appConfig = loadConfig()
	initOccultOrigin()
	initStageOrigin()
	fleet.self = localMachineID()
	reloadFleet()
	installFleetReload()

	port := "8090"
	for _, arg := range os.Args[1:] {
		if arg == "--test-mode" {
			testMode = true
		} else {
			port = arg
		}
	}

	authKey := loadOrCreateAuthKey()
	authRL := newRateLimiter()
	if _, err := loadOrCreateVAPID(); err != nil {
		log.Printf("webpush: vapid keys unavailable, phone push disabled: %v", err)
	}
	go runEscalation(context.Background())
	cleanupTurnCaptures()

	mux := http.NewServeMux()

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		// Generate per-request CSP nonce
		nonceBytes := make([]byte, 16)
		rand.Read(nonceBytes)
		nonce := base64.StdEncoding.EncodeToString(nonceBytes)

		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "strict-origin-when-cross-origin")
		w.Header().Set("Content-Security-Policy", cspHeader(nonce))
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(renderIndexPage(nonce, occultOrigin, stageOrigin))
	})

	mux.Handle("/ws", &websocket.Server{
		Handler:   handleWS,
		Handshake: wsHandshake,
	})

	mux.Handle("/fonts/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		http.FileServerFS(fontsFS).ServeHTTP(w, r)
	}))

	mux.HandleFunc("/assets/", handleAsset)

	mux.HandleFunc("/apple-touch-icon.png", func(w http.ResponseWriter, r *http.Request) {
		data, err := fontsFS.ReadFile("fonts/apple-touch-icon.png")
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "public, max-age=86400")
		w.Write(data)
	})

	mux.HandleFunc("/api/sessions", handleSessions)
	mux.HandleFunc("/api/statuses", handleStatuses)
	mux.HandleFunc("/api/spawn", fleetRoute(handleSpawn))
	mux.HandleFunc("/api/presets", fleetRoute(handlePresets))
	mux.HandleFunc("/api/mode-words", fleetRoute(handleModeWords))
	mux.HandleFunc("/api/launch-options", fleetRoute(handleLaunchOptions))
	registerModelHandlers(mux)
	mux.HandleFunc("/api/projects", fleetRoute(handleProjects))
	mux.HandleFunc("/api/mermaid-config", handleMermaidConfig)
	mux.HandleFunc("/api/kill", fleetRoute(handleKill))
	mux.HandleFunc("/api/label", fleetRoute(handleLabel))
	mux.HandleFunc("/api/push", fleetRoute(handlePush))
	mux.HandleFunc("/api/fork", fleetRoute(handleFork))
	mux.HandleFunc("/api/catalogue", fleetRoute(handleCatalogue))
	mux.HandleFunc("/api/diff-review", fleetRoute(handleDiffReview))
	mux.HandleFunc("/api/git-status", fleetRoute(handleGitStatus))
	mux.HandleFunc("/api/pin", fleetRoute(handlePin))
	mux.HandleFunc("/api/push-key", handlePushKey)
	mux.HandleFunc("/api/push-subscribe", handlePushSubscribe)
	mux.HandleFunc("/api/notify", handleNotify)
	mux.HandleFunc("/api/push-trace", handlePushTrace)
	mux.HandleFunc("/api/presence", handlePresence)
	mux.HandleFunc("/sw.js", handleServiceWorker)
	mux.HandleFunc("/manifest.webmanifest", handleManifest)
	mux.HandleFunc("/api/preview", fleetRoute(handlePreview))
	mux.HandleFunc("/api/transcripts", fleetRoute(handleTranscripts))
	mux.HandleFunc("/api/transcript-search", fleetRoute(handleTranscriptSearch))
	mux.HandleFunc("/api/transcript", fleetRoute(handleTranscript))
	mux.HandleFunc("/api/resume-transcript", fleetRoute(handleResumeTranscript))
	mux.HandleFunc("/files/list", fleetRoute(handleFileList))
	mux.HandleFunc("/files/read", fleetRoute(handleFileRead))

	// CSRF protection via Sec-Fetch-Site headers
	cop := http.NewCrossOriginProtection()

	// Allowed hosts for DNS rebinding protection
	allowedHosts := map[string]bool{
		"127.0.0.1": true,
		"localhost": true,
	}
	ts, tsErr := waitForTailscale(tailscaleSelf, tailscaleWaitInterval, tailscaleWaitLimit)
	if ts.IP != "" {
		hubOrigin = "http://" + net.JoinHostPort(ts.IP, port)
	} else {
		hubOrigin = "http://127.0.0.1:" + port
	}
	if tsErr == nil {
		allowedHosts[ts.Hostname] = true
		if ts.IP != "" {
			allowedHosts[ts.IP] = true
		}
	}

	if len(appConfig.Hubs) == 0 {
		log.Printf("peer auth: no hubs configured, hub calls will be refused")
	} else {
		log.Printf("peer auth: admitting hubs %v", appConfig.Hubs)
	}
	peers := newPeerAuth(ts.Login, ts.IP, appConfig.Hubs)
	handler := buildAuthHandler(mux, authKey, authRL, allowedHosts, peers)

	// Write link file.  Prefer the `tailscale serve` https origin: Web
	// Push only works from a secure origin, and the home-screen app has
	// to be installed from the same origin that registers the worker.
	serveOrigin := tailscaleServeURL(port)
	if serveOrigin != "" {
		log.Printf("acp-mobile: tailscale serve proxies %s to this port", serveOrigin)
	}
	tailnetHost := ""
	if tsErr == nil {
		tailnetHost = ts.Hostname
	}
	link := linkURL(serveOrigin, tailnetHost, port, authKey)
	log.Printf("acp-mobile: %s", link)
	linkPath := filepath.Join(filepath.Dir(authKeyPath()), "link")
	os.WriteFile(linkPath, []byte(link+"\n"), 0600)

	wrapped := cop.Handler(handler)

	// Limit request body size (1MB)
	limited := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		wrapped.ServeHTTP(w, r)
	})

	// No ReadTimeout/WriteTimeout because they kill long-lived WebSocket
	// connections. ReadHeaderTimeout protects against slowloris without
	// affecting WebSockets (only applies during header read).
	makeServer := func(addr string) *http.Server {
		return &http.Server{
			Addr:              addr,
			Handler:           limited,
			IdleTimeout:       120 * time.Second,
			ReadHeaderTimeout: 10 * time.Second,
		}
	}

	// Listen on localhost
	go func() {
		log.Fatal(makeServer(fmt.Sprintf("127.0.0.1:%s", port)).ListenAndServe())
	}()
	// Listen on Tailscale IP if available
	if tsErr == nil && ts.IP != "" {
		log.Printf("acp-mobile: also listening on %s:%s", ts.IP, port)
		log.Fatal(makeServer(fmt.Sprintf("%s:%s", ts.IP, port)).ListenAndServe())
	} else {
		select {}
	}
}

// --- Socket discovery ---

func socketDir() string {
	dir := os.Getenv("XDG_RUNTIME_DIR")
	if dir == "" {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "acp-multiplex")
}

type socketEntry struct {
	pid   int
	path  string
	mtime int64
}

func discoverSockets() []socketEntry {
	var socks []socketEntry
	seen := map[int]bool{}

	// New location: $TMPDIR/acp-multiplex/<pid>.sock
	dir := socketDir()
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if !strings.HasSuffix(name, ".sock") {
				continue
			}
			pid, err := strconv.Atoi(strings.TrimSuffix(name, ".sock"))
			if err != nil {
				continue
			}
			if !processAlive(pid) {
				os.Remove(filepath.Join(dir, name))
				continue
			}
			seen[pid] = true
			var mt int64
			if info, err := e.Info(); err == nil {
				mt = info.ModTime().Unix()
			}
			socks = append(socks, socketEntry{pid, filepath.Join(dir, name), mt})
		}
	}

	// Legacy: $TMPDIR/acp-multiplex-<pid>.sock
	tmpdir := os.TempDir()
	if entries, err := os.ReadDir(tmpdir); err == nil {
		for _, e := range entries {
			name := e.Name()
			if !strings.HasPrefix(name, "acp-multiplex-") || !strings.HasSuffix(name, ".sock") {
				continue
			}
			pidStr := strings.TrimSuffix(strings.TrimPrefix(name, "acp-multiplex-"), ".sock")
			pid, err := strconv.Atoi(pidStr)
			if err != nil || seen[pid] {
				continue
			}
			if !processAlive(pid) {
				os.Remove(filepath.Join(tmpdir, name))
				continue
			}
			var mt int64
			if info, err := e.Info(); err == nil {
				mt = info.ModTime().Unix()
			}
			socks = append(socks, socketEntry{pid, filepath.Join(tmpdir, name), mt})
		}
	}

	return socks
}

func findSocket(pidStr string) string {
	p := filepath.Join(socketDir(), pidStr+".sock")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	p = filepath.Join(os.TempDir(), "acp-multiplex-"+pidStr+".sock")
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}

// --- Session probing ---

type sessionInfo struct {
	Pid          int    `json:"pid"`
	SessionID    string `json:"sessionId,omitempty"`
	Title        string `json:"title,omitempty"`
	Cwd          string `json:"cwd,omitempty"`
	Project      string `json:"project,omitempty"`
	BufferName   string `json:"bufferName,omitempty"`
	Preview      string `json:"preview,omitempty"` // first user message, for card headlines
	Label        string `json:"label,omitempty"`   // user-set label from labels.json sidecar
	Status       string `json:"status,omitempty"`  // busy/permission/idle from status.json sidecar
	Push         bool   `json:"push"`              // phone push armed, from push.json sidecar
	LastActivity int64  `json:"lastActivity"`      // unix timestamp
	Machine      string `json:"machine"`           // owning machine id (fleet)
}

// loadSidecar reads a sessionId→value JSON sidecar written by Emacs.
// Missing/corrupt file is not an error — sidecars are optional.
func loadSidecar(name string) map[string]string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(home, ".acp-mobile", name))
	if err != nil {
		return nil
	}
	var m map[string]string
	if json.Unmarshal(data, &m) != nil {
		return nil
	}
	return m
}

// loadPush reads the sessionId→armed sidecar written by Emacs
// (agent-shell-push--sync-sidecar).  Missing/corrupt file means nothing
// is armed — the bell is a convenience, not a dependency.
func loadPush() map[string]bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(home, ".acp-mobile", "push.json"))
	if err != nil {
		return nil
	}
	var push map[string]bool
	if json.Unmarshal(data, &push) != nil {
		return nil
	}
	return push
}

// mergePush marks sessions whose id is armed in the push sidecar.
func mergePush(sessions []sessionInfo, push map[string]bool) {
	for i := range sessions {
		if sessions[i].SessionID != "" && push[sessions[i].SessionID] {
			sessions[i].Push = true
		}
	}
}

// loadLabels reads the sessionId→label sidecar written by Emacs (or by hand).
// Missing/corrupt file is not an error — labels are optional.
func loadLabels() map[string]string {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(home, ".acp-mobile", "labels.json"))
	if err != nil {
		return nil
	}
	var labels map[string]string
	if json.Unmarshal(data, &labels) != nil {
		return nil
	}
	return labels
}

// currentStatuses returns the latest session status snapshot.  Emacs owns
// rig-driven turn state; phoneTurns fills the one gap for prompts submitted
// through this process.  Keeping this separate from session discovery lets
// the navigator refresh status frequently without probing every socket.
func currentStatuses() map[string]string {
	statuses := loadSidecar("status.json")
	if statuses == nil {
		statuses = make(map[string]string)
	}

	phoneTurns.mu.Lock()
	defer phoneTurns.mu.Unlock()
	for sessionID, count := range phoneTurns.m {
		if count > 0 && statuses[sessionID] != "permission" {
			statuses[sessionID] = "busy"
		}
	}
	return statuses
}

func handleStatuses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	// A hub's call gets this machine's statuses and nothing else: it is not
	// the phone looking at this machine's page, so it is no presence
	// heartbeat and collects no pushes, and it never fans out again.
	if isPeerRequest(r) {
		json.NewEncoder(w).Encode(map[string]interface{}{
			"statuses": currentStatuses(),
			"version":  buildID,
		})
		return
	}
	// The Orrery polls only while visible: that is a presence heartbeat.
	setPresence(true, "")
	var req struct {
		PushSince int64 `json:"pushSince"`
	}
	if r.Body != nil {
		_ = json.NewDecoder(io.LimitReader(r.Body, 1024)).Decode(&req)
	}
	// Local statuses win a (never expected) session id clash.
	statuses := peerStatuses(r.Context())
	for id, status := range currentStatuses() {
		statuses[id] = status
	}
	json.NewEncoder(w).Encode(map[string]interface{}{
		"statuses": statuses,
		"version":  buildID,
		"now":      nowFunc().UnixMilli(),
		"pushes":   pushesSince(req.PushSince),
	})
}

// probeCache: identity fields from the last successful probe of each pid.
// /api/sessions probes race a 3s budget; under load a slow probe used to
// return a bare {pid} card with no bufferName/sessionId.
var probeCache = struct {
	mu sync.Mutex
	m  map[int]sessionInfo
}{m: map[int]sessionInfo{}}

// localSessions probes this machine's acp-multiplex sockets and returns
// the deduped, sidecar-merged session list, each tagged with this machine.
func localSessions(parent context.Context) []sessionInfo {
	socks := discoverSockets()

	// Prune cache entries for sockets that no longer exist.
	alive := map[int]bool{}
	for _, s := range socks {
		alive[s.pid] = true
	}
	probeCache.mu.Lock()
	for pid := range probeCache.m {
		if !alive[pid] {
			delete(probeCache.m, pid)
		}
	}
	probeCache.mu.Unlock()

	type result struct {
		info sessionInfo
		ok   bool
	}

	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	results := make([]result, len(socks))

	for i, s := range socks {
		idx := i
		sock := s
		wg.Add(1)
		go func() {
			defer wg.Done()
			done := make(chan struct{})
			var info sessionInfo
			go func() {
				info = probeSocket(sock.path, sock.pid)
				close(done)
			}()
			select {
			case <-done:
				info.LastActivity = sock.mtime
				if info.BufferName != "" || info.SessionID != "" {
					probeCache.mu.Lock()
					probeCache.m[sock.pid] = info
					probeCache.mu.Unlock()
				}
				results[idx] = result{info: info, ok: true}
			case <-ctx.Done():
				// Timed out — fall back to the last successful probe's
				// identity fields.  A bare {pid} card can't be matched by
				// bufferName/sessionId, which breaks the client's card
				// keying and reconnect re-resolve exactly when a rig-side
				// reload makes them matter most.
				probeCache.mu.Lock()
				cached := probeCache.m[sock.pid]
				probeCache.mu.Unlock()
				cached.Pid = sock.pid
				cached.LastActivity = sock.mtime
				cached.Status = "" // liveness is stale; sidecars re-merge below
				results[idx] = result{info: cached, ok: true}
			}
		}()
	}
	wg.Wait()

	var sessions []sessionInfo
	for _, r := range results {
		if r.ok {
			sessions = append(sessions, r.info)
		}
	}

	// One card per CONVO, not per socket.  The rig's reload (SPC c y)
	// kills the client and respawns it with the SAME buffer name but a
	// NEW pid and — because claude resume forks — a NEW session id.  So
	// the buffer name is the only identity that survives a resync; fall
	// back to session id for non-rig sessions, and let mid-handshake
	// sockets (neither yet) pass through untouched.  Newest socket wins
	// — the dying pid can still pass discovery's liveness check.
	byKey := map[string]int{}
	deduped := sessions[:0]
	for _, s := range sessions {
		key := s.BufferName
		if key == "" {
			key = s.SessionID
		}
		if key == "" {
			deduped = append(deduped, s)
			continue
		}
		if j, ok := byKey[key]; ok {
			if s.LastActivity > deduped[j].LastActivity ||
				(s.LastActivity == deduped[j].LastActivity && s.Pid > deduped[j].Pid) {
				deduped[j] = s
			}
			continue
		}
		byKey[key] = len(deduped)
		deduped = append(deduped, s)
	}
	sessions = deduped

	labels := loadLabels()
	statuses := currentStatuses()
	for i := range sessions {
		if l, ok := labels[sessions[i].SessionID]; ok {
			sessions[i].Label = l
		}
		if st, ok := statuses[sessions[i].SessionID]; ok {
			sessions[i].Status = st
		}
	}
	mergePush(sessions, loadPush())

	fleet.mu.RLock()
	self := fleet.self
	fleet.mu.RUnlock()
	for i := range sessions {
		sessions[i].Machine = self
		if sessions[i].Project == "" {
			sessions[i].Project = projectFromBufferName(sessions[i].BufferName)
		}
	}
	return sessions
}

func handleSessions(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	fleet.mu.RLock()
	self := fleet.self
	hasPeers := len(fleet.reg.peers(self)) > 0
	fleet.mu.RUnlock()

	// A peer's call gets local sessions only, so two hubs never recurse
	// into each other (spec section 8).
	body := map[string]interface{}{"machine": self, "version": buildID}
	if isPeerRequest(r) || !hasPeers {
		body["sessions"] = localSessions(r.Context())
	} else {
		sessions, states := mergedSessions(r.Context())
		body["sessions"] = sessions
		body["machines"] = states
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(body)
}

// spawnRequest is the body of /api/spawn. Cwd names the project to start
// in; CloneOf instead names an existing agent-shell buffer whose agent,
// model, permission mode and directory the new convo copies (the phone
// side of the rig's clone, SPC c n). One of the two is required.
type spawnRequest struct {
	Cwd      string          `json:"cwd"`
	Name     string          `json:"name"`
	Task     string          `json:"task"`
	Preset   string          `json:"preset"`
	CloneOf  string          `json:"cloneOf"`
	Settings *launchSettings `json:"settings,omitempty"`
}

// spawnArgs lays out the positional argv for the agent-shell-spawn
// bridge: NAME CWD [TASK] [PRESET] [CLONE_OF]. Trailing empties are only
// kept when a later slot is set, so plain spawns keep their old shape.
func spawnArgs(req spawnRequest) []string {
	args := []string{req.Name, req.Cwd}
	if req.Task != "" || req.Preset != "" || req.CloneOf != "" {
		args = append(args, req.Task)
	}
	if req.Preset != "" || req.CloneOf != "" {
		args = append(args, req.Preset)
	}
	if req.CloneOf != "" {
		args = append(args, req.CloneOf)
	}
	return args
}

// validPresetKey accepts one ASCII letter, either case: the rig's preset
// keys are chars like ?f and ?F.
func validPresetKey(key string) bool {
	if len(key) != 1 {
		return false
	}
	c := key[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func handleSpawn(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 128<<10)
	var req spawnRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.Cwd == "" && req.CloneOf == "" {
		http.Error(w, "cwd or cloneOf is required", http.StatusBadRequest)
		return
	}
	if req.CloneOf != "" && !validSessionBufferName(req.CloneOf) {
		http.Error(w, "invalid cloneOf", http.StatusBadRequest)
		return
	}
	// Preset is a single char key into the rig's mr-x/agent-shell-presets;
	// Emacs resolves it (and errors on unknown keys).
	if req.Preset != "" && !validPresetKey(req.Preset) {
		http.Error(w, "invalid preset", http.StatusBadRequest)
		return
	}

	if req.Settings != nil {
		handleExplicitLaunch(w, r, req)
		return
	}
	handleLaunchBridge(w, r, req, "syzygy-launch-legacy-json")
}

// handlePreview returns the tail of a session's conversation — the
// multiplex socket replays full history to any connection, so we dial,
// drain the replay, and keep the last few user/agent messages.
func handlePreview(w http.ResponseWriter, r *http.Request) {
	pid := r.URL.Query().Get("pid")
	if _, err := strconv.Atoi(pid); err != nil {
		http.Error(w, "invalid pid", http.StatusBadRequest)
		return
	}
	sockPath := findSocket(pid)
	if sockPath == "" {
		http.Error(w, "session not found", http.StatusNotFound)
		return
	}
	conn, err := net.DialTimeout("unix", sockPath, 500*time.Millisecond)
	if err != nil {
		http.Error(w, "connect failed", http.StatusBadGateway)
		return
	}
	defer conn.Close()

	type pvMsg struct {
		Role string `json:"role"`
		Text string `json:"text"`
	}
	var msgs []pvMsg

	appendMsg := func(role, text string) {
		if text == "" {
			return
		}
		if n := len(msgs); n > 0 && msgs[n-1].Role == role {
			msgs[n-1].Text += text
			return
		}
		msgs = append(msgs, pvMsg{Role: role, Text: text})
		// Rolling window: coalesced turns, keep a small tail
		if len(msgs) > 12 {
			msgs = msgs[len(msgs)-12:]
		}
	}

	buf := make([]byte, 0, 64*1024)
	tmp := make([]byte, 256*1024)
	total := 0
	for {
		// Replay has no end marker; a quiet socket means it's drained.
		conn.SetDeadline(time.Now().Add(200 * time.Millisecond))
		n, err := conn.Read(tmp)
		if n > 0 {
			total += n
			buf = append(buf, tmp[:n]...)
			for {
				nl := bytes.IndexByte(buf, '\n')
				if nl < 0 {
					break
				}
				line := buf[:nl]
				buf = buf[nl+1:]
				var msg struct {
					Method string `json:"method"`
					Params struct {
						Update struct {
							SessionUpdate string `json:"sessionUpdate"`
							Content       struct {
								Text string `json:"text"`
							} `json:"content"`
						} `json:"update"`
					} `json:"params"`
				}
				if json.Unmarshal(line, &msg) != nil || msg.Method != "session/update" {
					continue
				}
				switch msg.Params.Update.SessionUpdate {
				case "user_message_chunk":
					appendMsg("user", msg.Params.Update.Content.Text)
				case "agent_message_chunk":
					appendMsg("agent", msg.Params.Update.Content.Text)
				}
			}
		}
		if err != nil || total > 8*1024*1024 {
			break
		}
	}

	// Final trim: last 8 turns, each capped for the sheet
	if len(msgs) > 8 {
		msgs = msgs[len(msgs)-8:]
	}
	for i := range msgs {
		runes := []rune(msgs[i].Text)
		if len(runes) > 700 {
			msgs[i].Text = "…" + string(runes[len(runes)-700:])
		}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"messages": msgs})
}

// --- Transcript history (syzygy-recall) ---

type transcriptInfo struct {
	File      string `json:"file"`
	Project   string `json:"project"`
	Timestamp string `json:"timestamp"`
	// Machine is the id of the machine that holds the transcript.
	Machine   string `json:"machine,omitempty"`
	Agent     string `json:"agent"`
	Preview   string `json:"preview"`
	SessionID string `json:"sessionId"`
	Label     string `json:"label,omitempty"`
	// Resumable/ResumeReason come from syzygy-recall's readiness check;
	// the History resume button keys on them.
	Resumable    bool   `json:"resumable"`
	ResumeReason string `json:"resumeReason,omitempty"`
	// Catalogue state from agent-recall's sidecar: Catalogued is an ISO
	// timestamp when the chat was kept on purpose, else "".  History's
	// Catalogued chip, #tag search and row chips key on these.
	Catalogued string   `json:"catalogued,omitempty"`
	Note       string   `json:"note,omitempty"`
	Tags       []string `json:"tags,omitempty"`
}

type transcriptSearchResult struct {
	transcriptInfo
	Snippet    string `json:"snippet"`
	MatchField string `json:"matchField"`
	MatchCount int    `json:"matchCount"`
	MatchLine  int    `json:"matchLine,omitempty"`
}

const transcriptSearchLimit = 40

type transcriptBodyMatch struct {
	snippet string
	count   int
	line    int
}

// mergeTranscriptLabels overlays the immediate labels.json sidecar onto
// agent-recall's durable metadata.  The copy keeps cached index responses
// immutable between requests.
func mergeTranscriptLabels(transcripts []transcriptInfo, live map[string]string) []transcriptInfo {
	merged := append([]transcriptInfo(nil), transcripts...)
	for i := range merged {
		if label, ok := live[merged[i].SessionID]; ok {
			merged[i].Label = label
		}
	}
	return merged
}

func searchTranscriptRecords(ctx context.Context, query string, transcripts []transcriptInfo) ([]transcriptSearchResult, bool, error) {
	needle := strings.ToLower(strings.TrimSpace(query))
	if needle == "" {
		return []transcriptSearchResult{}, false, nil
	}
	transcripts, err := eligibleTranscriptRecords(transcripts)
	if err != nil {
		return nil, false, err
	}
	bodyMatches, err := searchTranscriptBodies(ctx, query, transcripts)
	if err != nil {
		return nil, false, err
	}
	type rankedResult struct {
		transcriptSearchResult
		rank int
	}
	ranked := make([]rankedResult, 0)
	for _, transcript := range transcripts {
		fields := []struct {
			name  string
			value string
			rank  int
		}{
			{"label", transcript.Label, 0},
			{"preview", transcript.Preview, 1},
			{"project", transcript.Project, 2},
			{"agent", transcript.Agent, 3},
		}
		bestRank := len(fields) + 1
		bestField := ""
		bestSnippet := ""
		matches := 0
		for _, field := range fields {
			count := strings.Count(strings.ToLower(field.value), needle)
			if count == 0 {
				continue
			}
			matches += count
			if field.rank < bestRank {
				bestRank = field.rank
				bestField = field.name
				bestSnippet = field.value
			}
		}
		body, bodyMatched := bodyMatches[filepath.Clean(transcript.File)]
		if bodyMatched {
			matches += body.count
			if bestField == "" {
				bestRank = 4
				bestField = "body"
				bestSnippet = body.snippet
			}
		}
		if bestField == "" {
			continue
		}
		ranked = append(ranked, rankedResult{
			transcriptSearchResult: transcriptSearchResult{
				transcriptInfo: transcript,
				Snippet:        bestSnippet,
				MatchField:     bestField,
				MatchCount:     matches,
				MatchLine:      body.line,
			},
			rank: bestRank,
		})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].rank != ranked[j].rank {
			return ranked[i].rank < ranked[j].rank
		}
		if ranked[i].Timestamp != ranked[j].Timestamp {
			return ranked[i].Timestamp > ranked[j].Timestamp
		}
		return ranked[i].SessionID < ranked[j].SessionID
	})
	truncated := len(ranked) > transcriptSearchLimit
	if truncated {
		ranked = ranked[:transcriptSearchLimit]
	}
	results := make([]transcriptSearchResult, len(ranked))
	for i := range ranked {
		results[i] = ranked[i].transcriptSearchResult
	}
	return results, truncated, nil
}

// catalogueFilter narrows a transcript list to catalogued chats and/or
// chats carrying every tag in tags.  Tags are compared after the same
// normalization the rig applies when storing them.
type catalogueFilter struct {
	catalogued bool
	tags       []string
}

func (f catalogueFilter) active() bool { return f.catalogued || len(f.tags) > 0 }

func (f catalogueFilter) matches(t transcriptInfo) bool {
	if f.catalogued && t.Catalogued == "" {
		return false
	}
	for _, want := range f.tags {
		found := false
		for _, have := range t.Tags {
			if strings.ToLower(have) == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func (f catalogueFilter) apply(transcripts []transcriptInfo) []transcriptInfo {
	if !f.active() {
		return transcripts
	}
	kept := make([]transcriptInfo, 0, len(transcripts))
	for _, t := range transcripts {
		if f.matches(t) {
			kept = append(kept, t)
		}
	}
	return kept
}

// listCatalogued is the no-query branch of transcript search: the
// already-narrowed list, newest save first (a chat that was tagged but
// never saved sorts by its own timestamp after every saved one), capped
// like a ranked search.
func listCatalogued(transcripts []transcriptInfo) ([]transcriptSearchResult, bool, error) {
	transcripts, err := eligibleTranscriptRecords(transcripts)
	if err != nil {
		return nil, false, err
	}
	sorted := append([]transcriptInfo(nil), transcripts...)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Catalogued != sorted[j].Catalogued {
			return sorted[i].Catalogued > sorted[j].Catalogued
		}
		if sorted[i].Timestamp != sorted[j].Timestamp {
			return sorted[i].Timestamp > sorted[j].Timestamp
		}
		return sorted[i].SessionID < sorted[j].SessionID
	})
	truncated := len(sorted) > transcriptSearchLimit
	if truncated {
		sorted = sorted[:transcriptSearchLimit]
	}
	results := make([]transcriptSearchResult, len(sorted))
	for i, t := range sorted {
		results[i] = transcriptSearchResult{transcriptInfo: t, MatchField: "catalogue"}
	}
	return results, truncated, nil
}

func searchTranscriptBodies(ctx context.Context, query string, transcripts []transcriptInfo) (map[string]transcriptBodyMatch, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	home, err = filepath.EvalSymlinks(home)
	if err != nil {
		return nil, err
	}
	allowed := make(map[string]bool)
	dirSet := make(map[string]bool)
	for _, transcript := range transcripts {
		clean := filepath.Clean(transcript.File)
		if !allowedTranscriptPath(clean, home) {
			continue
		}
		info, err := os.Stat(clean)
		if err != nil || info.Size() > 8*1024*1024 {
			continue
		}
		allowed[clean] = true
		dirSet[filepath.Dir(clean)] = true
	}
	if len(dirSet) == 0 {
		return map[string]transcriptBodyMatch{}, nil
	}
	dirs := make([]string, 0, len(dirSet))
	for dir := range dirSet {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	args := append([]string{
		"--files-with-matches", "--null", "--fixed-strings", "--ignore-case",
		"--no-messages", "--glob", "*.md", "--max-filesize", "8M", "--",
		strings.TrimSpace(query),
	}, dirs...)
	out, err := matchingTranscriptFiles(ctx, args)
	if err != nil {
		return nil, err
	}
	matches := make(map[string]transcriptBodyMatch)
	for _, rawPath := range bytes.Split(out, []byte{0}) {
		if len(rawPath) == 0 {
			continue
		}
		path := filepath.Clean(string(rawPath))
		if !allowed[path] {
			continue
		}
		match, err := visibleTranscriptMatches(ctx, path, query)
		if err != nil {
			return nil, err
		}
		if match.count > 0 {
			matches[path] = match
		}
	}
	return matches, nil
}

const (
	transcriptSearchMaxPathOutput = 4 * 1024 * 1024
	// Files are already capped at 8 MiB. Reading one line from one file at a
	// time preserves complete literal matching without rg's JSON amplification.
	transcriptSearchMaxLine = 8 * 1024 * 1024
)

var errTranscriptSearchOutputTooLarge = errors.New("transcript search output too large")

var transcriptRoleHeading = regexp.MustCompile(`^## (User|Agent|Agent's Thoughts) \([^)]*\)\r?$`)

func matchingTranscriptFiles(ctx context.Context, args []string) ([]byte, error) {
	childCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := commandContext(childCtx, "rg", args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	out, readErr := io.ReadAll(io.LimitReader(stdout, transcriptSearchMaxPathOutput+1))
	if readErr != nil {
		cancel()
		_ = cmd.Wait()
		return nil, readErr
	}
	if len(out) > transcriptSearchMaxPathOutput {
		cancel()
		_ = cmd.Wait()
		return nil, errTranscriptSearchOutputTooLarge
	}
	waitErr := cmd.Wait()
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxErr
	}
	if waitErr != nil {
		var exitErr *exec.ExitError
		if !errors.As(waitErr, &exitErr) || exitErr.ExitCode() != 1 {
			return nil, waitErr
		}
	}
	return out, nil
}

func visibleTranscriptMatches(ctx context.Context, path, query string) (transcriptBodyMatch, error) {
	file, err := os.Open(path)
	if err != nil {
		return transcriptBodyMatch{}, err
	}
	defer file.Close()
	reader := bufio.NewReaderSize(file, 64*1024)
	needle := strings.ToLower(strings.TrimSpace(query))
	visible := false
	lineNumber := 0
	match := transcriptBodyMatch{}
	for {
		line, tooLong, err := readBoundedTranscriptLine(reader, transcriptSearchMaxLine)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return transcriptBodyMatch{}, err
		}
		lineNumber++
		if err := ctx.Err(); err != nil {
			return transcriptBodyMatch{}, err
		}
		if tooLong {
			continue
		}
		text := string(line)
		if heading := transcriptRoleHeading.FindStringSubmatch(text); heading != nil {
			visible = heading[1] != "Agent's Thoughts"
			continue
		}
		if !visible {
			continue
		}
		count := strings.Count(strings.ToLower(text), needle)
		if count == 0 {
			continue
		}
		if match.snippet == "" {
			match.snippet = compactTranscriptSnippet(text, query)
			match.line = lineNumber
		}
		match.count += count
	}
	return match, nil
}

func readBoundedTranscriptLine(reader *bufio.Reader, maxBytes int) ([]byte, bool, error) {
	var line []byte
	tooLong := false
	for {
		fragment, more, err := reader.ReadLine()
		if err != nil {
			return nil, tooLong, err
		}
		if !tooLong {
			if len(line)+len(fragment) > maxBytes {
				line = nil
				tooLong = true
			} else {
				line = append(line, fragment...)
			}
		}
		if !more {
			return line, tooLong, nil
		}
	}
}

func compactTranscriptSnippet(s, query string) string {
	s = strings.TrimSpace(s)
	runes := []rune(s)
	const limit = 240
	if len(runes) <= limit {
		return s
	}
	lower := strings.ToLower(s)
	matchByte := strings.Index(lower, strings.ToLower(strings.TrimSpace(query)))
	matchRune := 0
	if matchByte >= 0 {
		matchRune = len([]rune(lower[:matchByte]))
	}
	queryRunes := len([]rune(strings.TrimSpace(query)))
	start := matchRune - (limit-queryRunes)/2
	if start < 0 {
		start = 0
	}
	end := start + limit
	if end > len(runes) {
		end = len(runes)
		start = end - limit
	}
	prefix, suffix := "", ""
	if start > 0 {
		prefix = "…"
	}
	if end < len(runes) {
		suffix = "…"
	}
	return prefix + strings.TrimSpace(string(runes[start:end])) + suffix
}

// pathUnderDir reports whether path lies strictly inside dir, both already
// cleaned and using sep.  fold compares without regard to case.
func pathUnderDir(path, dir, sep string, fold bool) bool {
	prefix := dir + sep
	if len(path) <= len(prefix) {
		return false
	}
	if fold {
		return strings.EqualFold(path[:len(prefix)], prefix)
	}
	return strings.HasPrefix(path, prefix)
}

func allowedTranscriptPath(path, home string) bool {
	clean := filepath.Clean(path)
	sep := string(filepath.Separator)
	// Windows paths are case-insensitive, and Emacs there reports a
	// lower-case drive letter where os.UserHomeDir gives an upper-case one.
	return filepath.IsAbs(clean) &&
		pathUnderDir(clean, filepath.Clean(home), sep, runtime.GOOS == "windows") &&
		strings.Contains(clean, sep+".agent-shell"+sep+"transcripts"+sep) &&
		strings.HasSuffix(clean, ".md")
}

func eligibleTranscriptRecords(transcripts []transcriptInfo) ([]transcriptInfo, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	realHome, err := filepath.EvalSymlinks(home)
	if err != nil {
		return nil, err
	}
	eligible := make([]transcriptInfo, 0, len(transcripts))
	for _, transcript := range transcripts {
		clean := filepath.Clean(transcript.File)
		if !allowedTranscriptPath(clean, home) && !allowedTranscriptPath(clean, realHome) {
			continue
		}
		realPath, err := filepath.EvalSymlinks(clean)
		if err != nil || !allowedTranscriptPath(realPath, realHome) {
			continue
		}
		info, err := os.Stat(realPath)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 8*1024*1024 {
			continue
		}
		transcript.File = realPath
		eligible = append(eligible, transcript)
	}
	return eligible, nil
}

type transcriptIndexLoader func(ctx context.Context, limit int) ([]transcriptInfo, error)

// searchFailure is a search error with the HTTP answer it maps to.
// err is the underlying cause, kept for logs; msg is the safe HTTP text.
type searchFailure struct {
	code int
	msg  string
	err  error
}

func (f *searchFailure) Error() string { return f.msg }
func (f *searchFailure) Unwrap() error { return f.err }

// transcriptSearchBudget bounds the local search and each peer's answer.
const transcriptSearchBudget = 8 * time.Second

type transcriptSearchReq struct {
	Query string `json:"query"`
	// Catalogue narrowing: Catalogued keeps only saved chats,
	// Tags keeps chats carrying every listed tag.  Either one
	// makes an empty Query legal, which then lists the narrowed
	// set newest save first instead of ranking matches.
	Catalogued bool     `json:"catalogued"`
	Tags       []string `json:"tags"`
}

// localTranscriptSearch runs the search against this machine's index and
// tags every result with this machine's id.
func localTranscriptSearch(ctx context.Context, load transcriptIndexLoader, query string, filter catalogueFilter) ([]transcriptSearchResult, bool, *searchFailure) {
	ctx, cancel := context.WithTimeout(ctx, transcriptSearchBudget)
	defer cancel()
	timedOut := func(err error) bool {
		return errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded)
	}
	transcripts, err := load(ctx, 0)
	if err != nil {
		if timedOut(err) {
			return nil, false, &searchFailure{http.StatusGatewayTimeout, "search timed out", err}
		}
		return nil, false, &searchFailure{http.StatusBadGateway, "transcript index unavailable", err}
	}
	transcripts = mergeTranscriptLabels(transcripts, loadLabels())
	transcripts = filter.apply(transcripts)
	var results []transcriptSearchResult
	var truncated bool
	if query == "" {
		results, truncated, err = listCatalogued(transcripts)
	} else {
		results, truncated, err = searchTranscriptRecords(ctx, query, transcripts)
	}
	if err != nil {
		if timedOut(err) {
			return nil, false, &searchFailure{http.StatusGatewayTimeout, "search timed out", err}
		}
		log.Printf("transcript search: %v", err)
		return nil, false, &searchFailure{http.StatusInternalServerError, "search failed", err}
	}
	self := thisMachineID()
	for i := range results {
		results[i].Machine = self
	}
	return results, truncated, nil
}

// mergedTranscriptSearch is this machine's results plus every awake peer's
// (machines with a history gap are not asked), ranked and capped as one
// list.  The peers get the hub's request body unchanged.  The hub's own
// failure is an error only when no machine has any result.
func mergedTranscriptSearch(ctx context.Context, load transcriptIndexLoader, path string, body []byte, query string, filter catalogueFilter) ([]transcriptSearchResult, bool, *searchFailure) {
	fleet.mu.RLock()
	peers := fleet.reg.peers(fleet.self)
	fleet.mu.RUnlock()
	var replies map[string][]byte
	done := make(chan struct{})
	go func() {
		defer close(done)
		replies = fanOutJSON(ctx, path, body, transcriptSearchBudget, hasHistoryGap)
	}()
	type localSearch struct {
		results   []transcriptSearchResult
		truncated bool
	}
	found, err := localWithin(ctx, func(ctx context.Context) (localSearch, error) {
		results, truncated, fail := localTranscriptSearch(ctx, load, query, filter)
		if fail != nil {
			return localSearch{}, fail
		}
		return localSearch{results, truncated}, nil
	})
	local, truncated := found.results, found.truncated
	var fail *searchFailure
	if err != nil {
		if !errors.As(err, &fail) {
			fail = &searchFailure{http.StatusGatewayTimeout, "search timed out", err}
		}
	}
	<-done
	if fail != nil {
		log.Printf("transcripts: %v; using other machines", fail.err)
	}
	merged := append(make([]transcriptSearchResult, 0, len(local)), local...)
	for _, m := range peers {
		raw, answered := replies[m.ID]
		if !answered {
			continue // fanOutJSON logged why
		}
		var reply struct {
			Results   *[]transcriptSearchResult `json:"results"`
			Truncated bool                      `json:"truncated"`
		}
		if err := json.Unmarshal(raw, &reply); err != nil {
			log.Printf("fleet: %s on %s: %v", path, m.ID, err)
			continue
		}
		if reply.Results == nil {
			log.Printf("fleet: %s on %s: reply has no results list", path, m.ID)
			continue
		}
		dropped := 0
		for _, r := range *reply.Results {
			if r.File == "" {
				dropped++
				continue
			}
			r.Machine = m.ID
			merged = append(merged, r)
		}
		if dropped > 0 {
			log.Printf("fleet: %s on %s: dropped %d results without a file", path, m.ID, dropped)
		}
		truncated = truncated || reply.Truncated
	}
	if fail != nil && len(merged) == 0 {
		return nil, false, fail
	}
	sort.SliceStable(merged, func(i, j int) bool {
		a, b := merged[i], merged[j]
		if query == "" {
			// The catalogue listing has no match counts: newest save first.
			if a.Catalogued != b.Catalogued {
				return a.Catalogued > b.Catalogued
			}
		} else if a.MatchCount != b.MatchCount {
			return a.MatchCount > b.MatchCount
		}
		return a.Timestamp > b.Timestamp
	})
	if len(merged) > transcriptSearchLimit {
		merged = merged[:transcriptSearchLimit]
		truncated = true
	}
	return merged, truncated, nil
}

func newTranscriptSearchHandler(load transcriptIndexLoader) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		// The body is read once: the local search and the fan-out share it.
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4096))
		if len(raw) == 0 {
			raw = nil
		}
		var req transcriptSearchReq
		if err == nil {
			err = json.NewDecoder(bytes.NewReader(raw)).Decode(&req)
		}
		if err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		query := strings.TrimSpace(req.Query)
		queryLen := len([]rune(query))
		filter := catalogueFilter{catalogued: req.Catalogued, tags: normalizeCatalogueTags(req.Tags)}
		if len(filter.tags) > catalogueTagsLimit {
			http.Error(w, "too many tags", http.StatusBadRequest)
			return
		}
		if queryLen == 0 && !filter.active() {
			http.Error(w, "query must be between 2 and 200 printable characters", http.StatusBadRequest)
			return
		}
		if queryLen != 0 && (queryLen < 2 || queryLen > 200 || strings.IndexFunc(query, unicode.IsControl) >= 0) {
			http.Error(w, "query must be between 2 and 200 printable characters", http.StatusBadRequest)
			return
		}
		var results []transcriptSearchResult
		var truncated bool
		var fail *searchFailure
		if wantsFleet(r) {
			results, truncated, fail = mergedTranscriptSearch(r.Context(), load, fanOutPath(r), raw, query, filter)
		} else {
			results, truncated, fail = localTranscriptSearch(r.Context(), load, query, filter)
		}
		if fail != nil {
			http.Error(w, fail.msg, fail.code)
			return
		}
		json.NewEncoder(w).Encode(map[string]interface{}{
			"query":     query,
			"results":   results,
			"truncated": truncated,
		})
	})
}

// unquoteElispBase64 strips the quotes from a prin1-printed elisp string
// and base64-decodes the body.  The elisp side ASCII-armors its JSON
// because emacsclient octal-escapes non-ASCII in printed strings.
func unquoteElispBase64(s string) (string, error) {
	if len(s) < 2 || s[0] != '"' || s[len(s)-1] != '"' {
		return "", fmt.Errorf("not an elisp string: %.40s", s)
	}
	data, err := base64.StdEncoding.DecodeString(s[1 : len(s)-1])
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func decodeTranscriptIndexOutputContext(ctx context.Context, out []byte) ([]transcriptInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	jsonString, err := unquoteElispBase64(strings.TrimSpace(string(out)))
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var transcripts []transcriptInfo
	if err := json.Unmarshal([]byte(jsonString), &transcripts); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return transcripts, nil
}

func decodeTranscriptIndexOutput(out []byte) ([]transcriptInfo, error) {
	return decodeTranscriptIndexOutputContext(context.Background(), out)
}

func loadTranscriptIndex(ctx context.Context, limit int) ([]transcriptInfo, error) {
	expr := fmt.Sprintf("(syzygy-recall-transcripts-json %d)", limit)
	out, err := evalElispToFile(ctx, expr)
	if err != nil {
		return nil, fmt.Errorf("emacsclient: %w: %s", err, strings.TrimSpace(string(out)))
	}
	return decodeTranscriptIndexOutputContext(ctx, out)
}

func handleTranscriptSearch(w http.ResponseWriter, r *http.Request) {
	newTranscriptSearchHandler(loadTranscriptIndex).ServeHTTP(w, r)
}

// transcriptsBodyLimit caps a list request body that is fanned out.
const transcriptsBodyLimit = 64 << 10

// readCappedBody reads r's body up to limit bytes (an empty body is nil).  A
// longer body is answered 413 as JSON and reported as not ok: it is refused,
// never truncated.  A body that cannot be read is a 400.
func readCappedBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, bool) {
	body, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		w.Header().Set("Content-Type", "application/json")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		} else {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			json.NewEncoder(w).Encode(map[string]string{"error": "request body too large"})
		}
		return nil, false
	}
	if len(body) == 0 {
		return nil, true
	}
	return body, true
}

// transcriptsFanOutBudget bounds each peer's /api/transcripts answer.
const transcriptsFanOutBudget = 4 * time.Second

// localTranscripts is this machine's recent transcripts, tagged with this
// machine's id.
func localTranscripts(ctx context.Context, load transcriptIndexLoader) ([]transcriptInfo, error) {
	transcripts, err := load(ctx, 100)
	if err != nil {
		return nil, err
	}
	transcripts = mergeTranscriptLabels(transcripts, loadLabels())
	transcripts, err = eligibleTranscriptRecords(transcripts)
	if err != nil {
		return nil, err
	}
	self := thisMachineID()
	for i := range transcripts {
		transcripts[i].Machine = self
	}
	return transcripts, nil
}

// mergedTranscripts is this machine's history plus every awake peer's
// (machines with a history gap are not asked), newest first, each entry
// tagged with its machine.  The hub's own failure is an error only when no
// machine has any entry.
func mergedTranscripts(ctx context.Context, load transcriptIndexLoader, path string, body []byte) ([]transcriptInfo, error) {
	fleet.mu.RLock()
	peers := fleet.reg.peers(fleet.self)
	fleet.mu.RUnlock()
	var replies map[string][]byte
	done := make(chan struct{})
	go func() {
		defer close(done)
		replies = fanOutJSON(ctx, path, body, transcriptsFanOutBudget, hasHistoryGap)
	}()
	local, localErr := localWithin(ctx, func(ctx context.Context) ([]transcriptInfo, error) {
		return localTranscripts(ctx, load)
	})
	<-done
	if localErr != nil {
		log.Printf("transcripts: %v; using other machines", localErr)
	}
	merged := append(make([]transcriptInfo, 0, len(local)), local...)
	for _, m := range peers {
		raw, answered := replies[m.ID]
		if !answered {
			continue // fanOutJSON logged why
		}
		var entries []transcriptInfo
		if err := json.Unmarshal(raw, &entries); err != nil {
			log.Printf("fleet: %s on %s: %v", path, m.ID, err)
			continue
		}
		if entries == nil {
			log.Printf("fleet: %s on %s: reply is not a list", path, m.ID)
			continue
		}
		dropped := 0
		for _, t := range entries {
			if t.File == "" {
				dropped++
				continue
			}
			t.Machine = m.ID
			merged = append(merged, t)
		}
		if dropped > 0 {
			log.Printf("fleet: %s on %s: dropped %d entries without a file", path, m.ID, dropped)
		}
	}
	if localErr != nil && len(merged) == 0 {
		return nil, localErr
	}
	// Timestamps are zero-padded YYYY-MM-DD-HH-MM-SS, so string order is
	// time order.
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].Timestamp > merged[j].Timestamp })
	return merged, nil
}

func newTranscriptsHandler(load transcriptIndexLoader) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var transcripts []transcriptInfo
		var err error
		if wantsFleet(r) {
			// Peers get the request as received, minus the routing
			// parameters; read the body once for them.
			body, ok := readCappedBody(w, r, transcriptsBodyLimit)
			if !ok {
				return
			}
			transcripts, err = mergedTranscripts(r.Context(), load, fanOutPath(r), body)
		} else {
			transcripts, err = localTranscripts(r.Context(), load)
		}
		if err != nil {
			log.Printf("transcripts: %v", err)
			http.Error(w, "history unavailable", http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(transcripts)
	})
}

func handleTranscripts(w http.ResponseWriter, r *http.Request) {
	newTranscriptsHandler(loadTranscriptIndex).ServeHTTP(w, r)
}

func newTranscriptHandler(load transcriptIndexLoader) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
		defer cancel()
		transcripts, err := load(ctx, 0)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				http.Error(w, "transcript lookup timed out", http.StatusGatewayTimeout)
				return
			}
			http.Error(w, "transcript index unavailable", http.StatusBadGateway)
			return
		}
		indexed, err := eligibleTranscriptRecords(transcripts)
		if err != nil {
			http.Error(w, "transcript index unavailable", http.StatusBadGateway)
			return
		}
		requested, err := eligibleTranscriptRecords([]transcriptInfo{{File: r.URL.Query().Get("file")}})
		if err != nil || len(requested) != 1 {
			http.Error(w, "path not allowed", http.StatusForbidden)
			return
		}
		allowed := false
		for _, transcript := range indexed {
			if transcript.File == requested[0].File {
				allowed = true
				break
			}
		}
		if !allowed {
			http.Error(w, "path not allowed", http.StatusForbidden)
			return
		}
		data, err := os.ReadFile(requested[0].File)
		if err != nil {
			http.Error(w, "transcript unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]interface{}{"content": string(data)})
	})
}

func handleTranscript(w http.ResponseWriter, r *http.Request) {
	newTranscriptHandler(loadTranscriptIndex).ServeHTTP(w, r)
}

var (
	resumeTranscriptPollInterval = 100 * time.Millisecond
	resumeTranscriptPollTimeout  = 35 * time.Second
)

type resumeTranscriptResult struct {
	OK         bool   `json:"ok"`
	Status     string `json:"status"`
	Operation  string `json:"operation"`
	BufferName string `json:"bufferName"`
	Error      string `json:"error"`
}

func handleResumeTranscript(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		File string `json:"file"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.File == "" || len(req.File) > 16*1024 {
		http.Error(w, "file is required", http.StatusBadRequest)
		return
	}

	// Only base64's ASCII alphabet crosses the Elisp expression boundary.
	// The daemon then validates the decoded path against agent-recall's index.
	encodedFile := base64.StdEncoding.EncodeToString([]byte(req.File))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	resumeContext, cancelResume := context.WithTimeout(
		r.Context(), resumeTranscriptPollTimeout)
	defer cancelResume()

	writeTimeout := func() {
		w.WriteHeader(http.StatusGatewayTimeout)
		json.NewEncoder(w).Encode(map[string]interface{}{
			"ok":     false,
			"status": "failed",
			"error":  "Timed out waiting for Emacs to resume the conversation.",
		})
	}

	evaluate := func(expr string) (resumeTranscriptResult, string, bool) {
		var result resumeTranscriptResult
		out, err := evalElispToFile(resumeContext, expr)
		if err != nil {
			if resumeContext.Err() != nil {
				if r.Context().Err() == nil {
					writeTimeout()
				}
				return result, "", false
			}
			log.Printf("resume transcript: %v: %s", err, out)
			http.Error(w, strings.TrimSpace(string(out)), http.StatusInternalServerError)
			return result, "", false
		}
		jsonStr, err := unquoteElispBase64(strings.TrimSpace(string(out)))
		if err != nil {
			log.Printf("resume transcript: %v", err)
			http.Error(w, "unexpected emacs output", http.StatusBadGateway)
			return result, "", false
		}
		if err := json.Unmarshal([]byte(jsonStr), &result); err != nil {
			log.Printf("resume transcript: invalid JSON: %v", err)
			http.Error(w, "unexpected emacs output", http.StatusBadGateway)
			return result, "", false
		}
		return result, jsonStr, true
	}

	expr := fmt.Sprintf(`(syzygy-recall-resume-json "%s")`, encodedFile)
	result, jsonStr, ok := evaluate(expr)
	if !ok {
		return
	}

	if result.OK && result.Status == "pending" {
		for result.OK && result.Status == "pending" {
			if result.Operation == "" || len(result.Operation) > 4096 {
				http.Error(w, "unexpected emacs output", http.StatusBadGateway)
				return
			}
			select {
			case <-resumeContext.Done():
				// Emacs owns timeout/cleanup for the asynchronous operation.
				if r.Context().Err() == nil {
					writeTimeout()
				}
				return
			case <-time.After(resumeTranscriptPollInterval):
			}
			encodedOperation := base64.StdEncoding.EncodeToString(
				[]byte(result.Operation))
			statusExpr := fmt.Sprintf(
				`(syzygy-recall-resume-status-json "%s")`, encodedOperation)
			result, jsonStr, ok = evaluate(statusExpr)
			if !ok {
				return
			}
		}
	}

	if !result.OK {
		if result.Error == "" {
			result.Error = "Conversation could not be resumed."
			jsonStr = fmt.Sprintf(
				`{"ok":false,"status":"failed","error":%q}`, result.Error)
		}
		w.WriteHeader(http.StatusConflict)
		io.WriteString(w, jsonStr)
		return
	}
	if (result.Status != "" && result.Status != "ready") || result.BufferName == "" {
		http.Error(w, "unexpected emacs output", http.StatusBadGateway)
		return
	}
	io.WriteString(w, jsonStr)
}

// handleLabel sets/clears a convo label via the Emacs daemon — same
// bridge as handleKill.  Emacs owns the label hash and mirrors it to
// labels.json, so rig and phone always agree.
func handleLabel(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		BufferName string `json:"bufferName"`
		Label      string `json:"label"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.BufferName == "" || !validSessionBufferName(req.BufferName) {
		http.Error(w, "invalid buffer name", http.StatusBadRequest)
		return
	}
	if len(req.Label) > 80 {
		http.Error(w, "label too long", http.StatusBadRequest)
		return
	}

	_, err := callElisp(r.Context(), "mr-x/agent-label-set",
		elispStr(req.BufferName), elispStr(req.Label))
	if writeElispError(w, "label", err, "no such buffer") {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

// handlePush arms/disarms phone push for a convo via the Emacs daemon —
// same bridge as handleLabel.  Emacs owns the buffer-local minor mode and
// mirrors armed session ids to push.json, so rig and phone always agree.
func handlePush(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		BufferName string `json:"bufferName"`
		Enabled    bool   `json:"enabled"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.BufferName == "" || !validSessionBufferName(req.BufferName) {
		http.Error(w, "invalid buffer name", http.StatusBadRequest)
		return
	}

	out, err := callElisp(r.Context(), "agent-shell-push-set",
		elispStr(req.BufferName), elispBool(req.Enabled))
	if writeElispError(w, "push", err, "no such buffer") {
		return
	}
	state := strings.Trim(out, `"`)
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{"ok": true, "push": state == "on"})
}

// handleFork forks a live chat into a new one that shares its history,
// through syzygy-fork-json in the daemon.  GET ?bufferName= only probes
// whether the chat's agent advertises session/fork, so the menu can
// grey the entry out; POST {bufferName} forks and answers with the new
// chat's name.  The bridge refuses with ok:false (unsupported agent,
// fork failed to start), which becomes 409 so the phone explains
// instead of retrying.
func handleFork(w http.ResponseWriter, r *http.Request) {
	var bufferName string
	probe := false
	switch r.Method {
	case http.MethodGet:
		probe = true
		bufferName = r.URL.Query().Get("bufferName")
	case http.MethodPost:
		var req struct {
			BufferName string `json:"bufferName"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
		bufferName = req.BufferName
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if bufferName == "" || !validSessionBufferName(bufferName) {
		http.Error(w, "invalid buffer name", http.StatusBadRequest)
		return
	}

	out, err := callElisp(r.Context(), "syzygy-fork-json",
		elispB64(bufferName), elispBool(probe))
	if writeElispError(w, "fork", err, "no such chat") {
		return
	}
	body, err := unquoteElispBase64(out)
	if err != nil {
		log.Printf("fork: %v", err)
		http.Error(w, "unreadable reply from the daemon", http.StatusInternalServerError)
		return
	}
	var reply struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal([]byte(body), &reply); err != nil {
		log.Printf("fork: %v", err)
		http.Error(w, "unreadable reply from the daemon", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if !reply.OK {
		w.WriteHeader(http.StatusConflict)
	}
	w.Write([]byte(body))
}

// evalEmacs runs an emacsclient-backed command, retrying when the eval
// dies with "*ERROR*: Quit": a desk-side C-g/ESC aborts whatever elisp
// is mid-flight — server evals from this bridge included — and a beat
// later the daemon is fine again.
func evalEmacs(name string, args ...string) ([]byte, error) {
	return evalEmacsContext(context.Background(), name, args...)
}

func evalEmacsContext(ctx context.Context, name string, args ...string) ([]byte, error) {
	var out []byte
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		out, err = commandContext(ctx, name, args...).CombinedOutput()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return out, ctxErr
		}
		if err == nil || !bytes.Contains(out, []byte("*ERROR*: Quit")) {
			return out, err
		}
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
	return out, err
}

func handleKill(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		BufferName string `json:"bufferName"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	if req.BufferName == "" {
		http.Error(w, "bufferName is required", http.StatusBadRequest)
		return
	}

	// Validate the identity before passing it through the escaped Lisp bridge.
	if !validSessionBufferName(req.BufferName) {
		http.Error(w, "invalid buffer name", http.StatusBadRequest)
		return
	}

	_, err := callElisp(r.Context(), "meta-agent-shell-close-session",
		elispStr(req.BufferName))
	if writeElispError(w, "kill", err, "session not found or already closed") {
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]bool{"ok": true})
}

func probeSocket(sockPath string, pid int) sessionInfo {
	info := sessionInfo{Pid: pid}

	info.Cwd = processCwd(pid)
	if info.Cwd != "" {
		info.Project = filepath.Base(info.Cwd)
	}

	conn, err := net.DialTimeout("unix", sockPath, 500*time.Millisecond)
	if err != nil {
		return info
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(500 * time.Millisecond))

	// Read raw bytes instead of scanning lines — much faster for large replays.
	// We only need the first ~2 response messages (initialize + session/new).
	buf := make([]byte, 64*1024)
	var data []byte
	var totalRead int
	gotSessionID := false
	gotTitle := false

	for {
		n, err := conn.Read(buf)
		if n > 0 {
			data = append(data, buf[:n]...)
			// Parse complete lines we have so far
			for {
				nl := bytes.IndexByte(data, '\n')
				if nl < 0 {
					break
				}
				line := data[:nl]
				data = data[nl+1:]

				if len(line) == 0 {
					continue
				}

				var msg struct {
					Result json.RawMessage `json:"result"`
					Method string          `json:"method"`
					Params json.RawMessage `json:"params"`
				}
				if json.Unmarshal(line, &msg) != nil {
					continue
				}

				// Check for acp-multiplex/meta notification
				if msg.Method == "acp-multiplex/meta" && msg.Params != nil {
					var meta struct {
						Name string `json:"name"`
					}
					if json.Unmarshal(msg.Params, &meta) == nil && meta.Name != "" {
						info.BufferName = meta.Name
					}
					continue
				}

				if msg.Method == "session/update" && msg.Params != nil {
					var upd struct {
						SessionID string `json:"sessionId"`
						Update    struct {
							SessionUpdate string `json:"sessionUpdate"`
							Content       struct {
								Text string `json:"text"`
							} `json:"content"`
						} `json:"update"`
					}
					if json.Unmarshal(msg.Params, &upd) == nil {
						// Resumed convos (session/load, session/resume) never
						// replay a session/new response — acp-multiplex only
						// caches initialize + session/new — so the id only
						// rides on notifications.  Without it, labels.json and
						// status.json (both keyed by session id) never match.
						if !gotSessionID && upd.SessionID != "" {
							info.SessionID = upd.SessionID
							gotSessionID = true
						}
						// First user message in the replay becomes the card
						// headline (replay coalesces chunks, so one
						// notification ≈ one full prompt).
						if info.Preview == "" &&
							upd.Update.SessionUpdate == "user_message_chunk" &&
							upd.Update.Content.Text != "" {
							preview := strings.Join(strings.Fields(upd.Update.Content.Text), " ")
							if len(preview) > 120 {
								preview = preview[:120]
							}
							info.Preview = preview
						}
					}
					continue
				}

				if msg.Result == nil {
					continue
				}

				var res struct {
					AgentInfo *struct {
						Title string `json:"title"`
						Name  string `json:"name"`
					} `json:"agentInfo"`
					SessionID string `json:"sessionId"`
					Cwd       string `json:"cwd"`
				}
				if json.Unmarshal(msg.Result, &res) != nil {
					continue
				}

				if res.AgentInfo != nil {
					info.Title = res.AgentInfo.Title
					if info.Title == "" {
						info.Title = res.AgentInfo.Name
					}
					gotTitle = true
				}
				if res.SessionID != "" {
					info.SessionID = res.SessionID
					gotSessionID = true
				}
				if res.Cwd != "" {
					info.Cwd = res.Cwd
					info.Project = filepath.Base(info.Cwd)
				}

				if gotSessionID && gotTitle && info.BufferName != "" && info.Preview != "" {
					return info
				}
			}
		}
		totalRead += n
		// The handshake and first prompt live at the top of the replay;
		// don't chew through megabytes of history for a card headline.
		if totalRead > 512*1024 {
			break
		}
		if err != nil {
			break
		}
	}

	return info
}

// bufferNameProject matches agent-shell's "<agent> @ <project><N>" names.
var bufferNameProject = regexp.MustCompile(`^.*? @ (.+?)(?:<\d+>)?$`)

// projectFromBufferName returns the project part of an agent-shell buffer
// name, or "".  It is the fallback where processCwd finds nothing (Windows
// has neither /proc nor lsof); index.html's parseBufferName is the mirror.
func projectFromBufferName(name string) string {
	name, _, _ = strings.Cut(name, ": ")
	if m := bufferNameProject.FindStringSubmatch(name); m != nil {
		return m[1]
	}
	return ""
}

func processCwd(pid int) string {
	// Try /proc/<pid>/cwd first (Linux)
	if target, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", pid)); err == nil {
		return target
	}
	// Fall back to lsof (macOS)
	out, err := command("lsof", "-a", "-d", "cwd", "-p", strconv.Itoa(pid), "-Fn").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "n/") {
			return line[1:]
		}
	}
	return ""
}

// --- Reverse call handlers ---

// handleReverseCall checks if a JSON line from the socket is a reverse call
// (fs/read_text_file, fs/write_text_file) that we can handle locally.
// Returns the JSON-RPC response to send back, or nil if not a handled method.
func handleReverseCall(line []byte) []byte {
	var env struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params json.RawMessage `json:"params"`
	}
	if json.Unmarshal(line, &env) != nil || env.Method == "" || env.ID == nil {
		return nil
	}

	switch env.Method {
	case "fs/read_text_file":
		return handleFsRead(env.ID, env.Params)
	case "fs/write_text_file":
		return handleFsWrite(env.ID, env.Params)
	default:
		return nil
	}
}

func handleFsRead(id json.RawMessage, params json.RawMessage) []byte {
	var p struct {
		Path  string `json:"path"`
		Line  *int   `json:"line"`
		Limit *int   `json:"limit"`
	}
	if json.Unmarshal(params, &p) != nil || p.Path == "" {
		return jsonRPCError(id, -32602, "invalid params")
	}

	data, err := os.ReadFile(p.Path)
	if err != nil {
		return jsonRPCError(id, -32000, err.Error())
	}

	content := string(data)

	// Handle line/limit offset (1-based line numbers)
	if p.Line != nil || p.Limit != nil {
		lines := strings.Split(content, "\n")
		start := 0
		if p.Line != nil && *p.Line > 1 {
			start = *p.Line - 1
		}
		if start > len(lines) {
			start = len(lines)
		}
		lines = lines[start:]
		if p.Limit != nil && *p.Limit < len(lines) {
			lines = lines[:*p.Limit]
		}
		content = strings.Join(lines, "\n")
	}

	resp, _ := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  map[string]string{"content": content},
	})
	return resp
}

func handleFsWrite(id json.RawMessage, params json.RawMessage) []byte {
	var p struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if json.Unmarshal(params, &p) != nil || p.Path == "" {
		return jsonRPCError(id, -32602, "invalid params")
	}

	if err := os.WriteFile(p.Path, []byte(p.Content), 0644); err != nil {
		return jsonRPCError(id, -32000, err.Error())
	}

	resp, _ := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  map[string]interface{}{},
	})
	return resp
}

func jsonRPCError(id json.RawMessage, code int, message string) []byte {
	resp, _ := json.Marshal(map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]interface{}{"code": code, "message": message},
	})
	return resp
}

// --- WebSocket bridge ---

// bridgeWebSocket connects to the proxy socket and bridges to the browser.
// Reads the replay, keeping only responses and the last N notifications,
// then forwards live traffic.
// Phone-driven turns: the Emacs status sidecar can't see turns the
// phone starts (Emacs isn't the driver), but every one of them flows
// through this bridge — track session/prompt requests and their
// responses so /api/sessions can report "busy" for them too.
var phoneTurns = struct {
	mu sync.Mutex
	m  map[string]int
}{m: map[string]int{}}

func phoneTurnStart(sid string) {
	phoneTurns.mu.Lock()
	defer phoneTurns.mu.Unlock()
	phoneTurns.m[sid]++
}

func phoneTurnEnd(sid string) {
	phoneTurns.mu.Lock()
	defer phoneTurns.mu.Unlock()
	if phoneTurns.m[sid] <= 1 {
		delete(phoneTurns.m, sid)
	} else {
		phoneTurns.m[sid]--
	}
}

// turnCaptureTimeout bounds each side of a turn snapshot. A repository
// too large to stage within it simply has no snapshot for that turn.
const turnCaptureTimeout = 30 * time.Second

// finishTurnCapture completes or aborts a baseline once its prompt
// response arrives. A failed or cancelled prompt leaves no snapshot;
// a completed one is saved in the background so the reply is not held.
func finishTurnCapture(b *turnBaseline, response []byte) {
	var rsp struct {
		Error  json.RawMessage `json:"error"`
		Result struct {
			StopReason string `json:"stopReason"`
		} `json:"result"`
	}
	if json.Unmarshal(response, &rsp) != nil || len(rsp.Error) > 0 || rsp.Result.StopReason == "cancelled" {
		abortTurnReview(b)
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), turnCaptureTimeout)
		defer cancel()
		if _, err := completeTurnReview(ctx, b); err != nil {
			log.Printf("diff-review: turn snapshot for %s failed: %v", b.SessionID, err)
		}
	}()
}

// pingInterval paces the keepalive notification the bridge sends to the
// phone. x/net/websocket has no ping/pong frame API, so the JSON
// notification IS the ping: anything reading the /ws stream must ignore
// "acp-mobile/ping". A var so tests can shorten it.
var pingInterval = 25 * time.Second

const pingMessage = `{"jsonrpc":"2.0","method":"acp-mobile/ping"}`

// keepalive sends pingMessage every pingInterval until done is closed.
// A failed send closes ws, which unblocks the bridge's reader goroutine
// and ends the bridge, so a dead TCP path (iOS backgrounding, a wifi to
// cell handoff on the tailnet) is noticed within about two intervals,
// not never: a path that rejects writes fails the next ping, and a path
// that silently swallows them trips the write deadline armed here once
// the kernel buffer fills. Conn.Write and Codec.Send hold the
// connection's write mutex, so this goroutine may send concurrently
// with the relay loop.
func keepalive(ws *websocket.Conn, done <-chan struct{}) {
	t := time.NewTicker(pingInterval)
	defer t.Stop()
	for {
		select {
		case <-done:
			return
		case <-t.C:
			// Two intervals, refreshed every tick, so the relay loop's own
			// writes always see at least one interval of headroom.
			ws.SetWriteDeadline(time.Now().Add(2 * pingInterval))
			if err := websocket.Message.Send(ws, pingMessage); err != nil {
				log.Printf("ws ping: %v", err)
				ws.Close()
				return
			}
		}
	}
}

func bridgeWebSocket(ws *websocket.Conn, sockPath string) {
	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		log.Printf("ws: connect to %s: %v", sockPath, err)
		errMsg := fmt.Sprintf(`{"jsonrpc":"2.0","id":null,"error":{"code":-32000,"message":"Connection failed","data":{"details":"%s"}}}`, strings.ReplaceAll(err.Error(), `"`, `\"`))
		websocket.Message.Send(ws, errMsg)
		ws.Close()
		return
	}
	defer conn.Close()

	var history *replayHistory
	if ws.Request().URL.Query().Get("history") == "recent" {
		history, err = newReplayHistory()
		if err != nil {
			log.Printf("ws history: %v", err)
			ws.Close()
			return
		}
		defer history.close()
	}

	unregister := registerPhoneSocket(func(frame string) {
		// Conn.Write is mutex-guarded in x/net/websocket; safe from here.
		websocket.Message.Send(ws, frame)
	})
	defer unregister()

	pingDone := make(chan struct{})
	defer close(pingDone)
	go keepalive(ws, pingDone)

	// Replay boundaries and live records share one ordered stream.
	var brMu sync.Mutex
	inflight := map[string]string{}        // request id -> sessionId (this bridge's prompts)
	captures := map[string]*turnBaseline{} // request id -> diff baseline taken before the prompt
	var once sync.Once
	closeAll := func() {
		ws.Close()
		conn.Close()
		// If the phone vanishes mid-turn its response never routes back;
		// don't leave the session stuck "busy", and never let a baseline
		// without its completion become a snapshot.
		brMu.Lock()
		for _, sid := range inflight {
			phoneTurnEnd(sid)
		}
		inflight = map[string]string{}
		for _, b := range captures {
			abortTurnReview(b)
		}
		captures = map[string]*turnBaseline{}
		brMu.Unlock()
	}

	// History downloads may block on a slow phone. Keep them off the inbound
	// command reader so Stop and permission responses still reach the agent.
	historyRequests := make(chan struct{}, 1)
	historyStop := make(chan struct{})
	historyDone := make(chan struct{})
	go func() {
		defer close(historyDone)
		for {
			select {
			case <-historyStop:
				return
			case <-historyRequests:
				var err error
				if history != nil {
					err = history.sendPage(ws, false)
				} else {
					err = historyFrame(ws, "acp-mobile/history_end", map[string]any{"more": false})
				}
				if err != nil {
					once.Do(closeAll)
					return
				}
			}
		}
	}()
	defer func() { close(historyStop); <-historyDone }()

	go func() {
		defer once.Do(closeAll)
		for {
			var msg string
			if err := websocket.Message.Receive(ws, &msg); err != nil {
				if err != io.EOF {
					log.Printf("ws recv: %v", err)
				}
				return
			}
			var internal struct {
				Method string `json:"method"`
			}
			if json.Unmarshal([]byte(msg), &internal) == nil && internal.Method == "acp-mobile/history" {
				select {
				case historyRequests <- struct{}{}:
				default:
				}

				continue
			}

			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params struct {
					SessionID string `json:"sessionId"`
				} `json:"params"`
			}
			if json.Unmarshal([]byte(msg), &req) == nil &&
				req.Method == "session/prompt" &&
				req.Params.SessionID != "" && len(req.ID) > 0 {
				// Capture the tree before the agent sees the prompt, so the
				// turn snapshot is exactly what this prompt changed.
				captureCtx, cancelCapture := context.WithTimeout(context.Background(), turnCaptureTimeout)
				baseline, err := beginTurnReview(captureCtx, req.Params.SessionID, sockPath)
				cancelCapture()
				if err != nil {
					log.Printf("diff-review: no turn snapshot for %s: %v", req.Params.SessionID, err)
				}
				brMu.Lock()
				inflight[string(req.ID)] = req.Params.SessionID
				if baseline != nil {
					captures[string(req.ID)] = baseline
				}
				brMu.Unlock()
				phoneTurnStart(req.Params.SessionID)
			}
			conn.Write([]byte(msg))
			conn.Write([]byte("\n"))
		}
	}()

	func() {
		defer once.Do(closeAll)
		replaying := true
		// forwardOrHandle checks if a line is a reverse call we handle locally.
		// If so, sends the response back to the socket. Otherwise forwards to browser.
		forwardOrHandle := func(line []byte) {
			var rsp struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			decoded := json.Unmarshal(line, &rsp) == nil

			if history != nil && replaying && rsp.Method != "acp-multiplex/replay_start" {
				if rsp.Method == "acp-multiplex/replay_complete" {
					if err := history.sendPage(ws, true); err != nil {
						log.Printf("ws history: %v", err)
						once.Do(closeAll)
						return
					}
				} else {
					if err := history.append(line); err != nil {
						log.Printf("ws history: %v", err)
						once.Do(closeAll)
					}
					return
				}
			}
			if rsp.Method == "acp-multiplex/replay_start" {
				replaying = true
			} else if rsp.Method == "acp-multiplex/replay_complete" {
				replaying = false
			}
			// Replayed requests are history; only live reverse calls may
			// perform filesystem operations or resolve this connection's turns.
			if !replaying {
				if resp := handleReverseCall(line); resp != nil {
					conn.Write(resp)
					conn.Write([]byte("\n"))
					return
				}
			}
			if !replaying && decoded &&
				rsp.Method == "" && len(rsp.ID) > 0 {
				brMu.Lock()
				if sid, ok := inflight[string(rsp.ID)]; ok {
					delete(inflight, string(rsp.ID))
					phoneTurnEnd(sid)
				}
				baseline := captures[string(rsp.ID)]
				delete(captures, string(rsp.ID))
				brMu.Unlock()
				if baseline != nil {
					finishTurnCapture(baseline, line)
				}
			}
			websocket.Message.Send(ws, string(line))
		}
		buf := make([]byte, 0, 64*1024)
		tmp := make([]byte, 256*1024)
		for {
			n, err := conn.Read(tmp)
			buf = append(buf, tmp[:n]...)
			for {
				nl := bytes.IndexByte(buf, '\n')
				if nl < 0 {
					break
				}
				if nl > 0 {
					forwardOrHandle(buf[:nl])
				}
				buf = buf[nl+1:]
			}
			if err != nil {
				if err != io.EOF {
					log.Printf("ws sock read: %v", err)
				}
				return
			}
		}
	}()
}

// --- File browser ---

// allowedRoots returns the cwd of each active session.
func allowedRoots() []string {
	socks := discoverSockets()
	seen := map[string]bool{}
	var roots []string
	for _, s := range socks {
		cwd := processCwd(s.pid)
		if cwd != "" && !seen[cwd] {
			seen[cwd] = true
			roots = append(roots, cwd)
		}
	}
	return roots
}

// isUnderRoots checks if absPath is under one of the allowed roots.
// Resolves symlinks to prevent traversal via symlinked directories.
func isUnderRoots(absPath string, roots []string) bool {
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return false
	}
	for _, root := range roots {
		rootResolved, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rootResolved = filepath.Clean(rootResolved) + string(filepath.Separator)
		if strings.HasPrefix(resolved+string(filepath.Separator), rootResolved) {
			return true
		}
	}
	return false
}

type fileEntry struct {
	Name  string `json:"name"`
	IsDir bool   `json:"isDir"`
	Size  int64  `json:"size,omitempty"`
}

func handleFileList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Path       string `json:"path"`
		ShowHidden bool   `json:"showHidden"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	dirPath := req.Path
	if dirPath == "" {
		dirPath = "."
	}

	absPath, err := filepath.Abs(dirPath)
	if err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	if !isUnderRoots(absPath, allowedRoots()) {
		http.Error(w, "path not allowed", http.StatusForbidden)
		return
	}

	entries, err := os.ReadDir(absPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}

	showHidden := req.ShowHidden
	var files []fileEntry
	for _, e := range entries {
		name := e.Name()
		if !showHidden && strings.HasPrefix(name, ".") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		fe := fileEntry{Name: name, IsDir: e.IsDir()}
		if !e.IsDir() {
			fe.Size = info.Size()
		}
		files = append(files, fe)
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"path":  absPath,
		"files": files,
	})
}

func handleFileRead(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return
	}
	filePath := req.Path
	if filePath == "" {
		http.Error(w, "path required", http.StatusBadRequest)
		return
	}

	absPath, err := filepath.Abs(filePath)
	if err != nil {
		http.Error(w, "invalid path", http.StatusBadRequest)
		return
	}

	if !isUnderRoots(absPath, allowedRoots()) {
		http.Error(w, "path not allowed", http.StatusForbidden)
		return
	}

	info, err := os.Stat(absPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusNotFound)
		return
	}
	if info.IsDir() {
		http.Error(w, "path is a directory", http.StatusBadRequest)
		return
	}
	if info.Size() > 1024*1024 {
		http.Error(w, "file too large", http.StatusRequestEntityTooLarge)
		return
	}

	data, err := os.ReadFile(absPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]interface{}{
		"path":    absPath,
		"content": string(data),
	})
}

func buildAuthHandler(next http.Handler, authKey string, authRL *rateLimiter, allowedHosts map[string]bool, peers *peerAuth) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// DNS rebinding protection
		host := r.Host
		if h, _, err := net.SplitHostPort(host); err == nil {
			host = h
		}
		if !allowedHosts[host] {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		// Extract client IP for rate limiting
		clientIP := r.RemoteAddr
		if h, _, err := net.SplitHostPort(clientIP); err == nil {
			clientIP = h
		}

		// The icon must be public: iOS fetches apple-touch-icon WITHOUT
		// cookies during Add to Home Screen; a 401 silently falls back
		// to a page-screenshot icon. It's just a glyph — no secrets.
		if r.URL.Path == "/apple-touch-icon.png" {
			next.ServeHTTP(w, r)
			return
		}
		// Same for the manifest and service worker: iOS fetches the
		// manifest without credentials, and a 401 on either one silently
		// disables Web Push.  Both are static and secret-free.
		if r.URL.Path == "/manifest.webmanifest" || r.URL.Path == "/sw.js" {
			next.ServeHTTP(w, r)
			return
		}

		// Auth: if authkey query param is present and valid, set cookie and redirect
		if qk := r.URL.Query().Get("authkey"); qk != "" {
			if subtle.ConstantTimeCompare([]byte(qk), []byte(authKey)) != 1 {
				if authRL.check(clientIP) {
					http.Error(w, "too many failed attempts, try again later", http.StatusTooManyRequests)
					return
				}
				authRL.record(clientIP)
				http.Error(w, "invalid authkey", http.StatusForbidden)
				return
			}
			authRL.reset(clientIP)
			http.SetCookie(w, &http.Cookie{
				Name:     "authkey",
				Value:    authKey,
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
				// Persistent: iOS home-screen web clips keep their own
				// cookie jar; a session cookie dies every time the clip
				// closes, forcing re-auth the clip can't perform.
				MaxAge: 365 * 24 * 60 * 60,
			})
			// Serve directly — do NOT redirect-strip the authkey from the
			// URL. "Add to Home Screen" snapshots the post-redirect URL,
			// so stripping produced key-less web clips that landed on
			// "unauthorized" once the session cookie was gone. Keeping
			// the key in the URL makes bookmarks/clips self-authenticating
			// (tailnet-only service; the link file already holds the key).
			next.ServeHTTP(w, r)
			return
		}

		// Auth: a tailnet peer sharing our Tailscale login needs no cookie.
		// Never consult the rate limiter for peer decisions.
		if _, cerr := r.Cookie("authkey"); cerr != nil && peerEligible(r) && isTailnetAddr(clientIP) {
			if peers.allow(clientIP) {
				next.ServeHTTP(w, withPeerFlag(r))
				return
			}
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}

		// Auth: check cookie
		cookie, err := r.Cookie("authkey")
		if err != nil {
			// No cookie at all: a stale bookmark/web clip, not an attack.
			// Don't feed the rate limiter — that was locking users out of
			// the GOOD link after a few opens of a key-less icon.
			http.Error(w, "unauthorized — open the full link (with authkey) from ~/.acp-mobile/link or the Telegram message, then re-add to Home Screen", http.StatusUnauthorized)
			return
		}
		if subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(authKey)) != 1 {
			if authRL.check(clientIP) {
				http.Error(w, "too many failed attempts, try again later", http.StatusTooManyRequests)
				return
			}
			authRL.record(clientIP)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func wsHandshake(config *websocket.Config, r *http.Request) error {
	// Hub-to-node dials come from golang.org/x/net/websocket, which
	// always sends the hub's own Origin; peers are admitted already.
	if isPeerRequest(r) {
		return nil
	}
	origin := r.Header.Get("Origin")
	if origin == "" {
		if testMode {
			return nil
		}
		return fmt.Errorf("missing Origin header")
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host != r.Host {
		return fmt.Errorf("origin %q not allowed", origin)
	}
	config.Origin, _ = websocket.Origin(config, r)
	return nil
}
