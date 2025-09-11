package main

// Windows tray Viewer:
// - Joins Tailnet (tsnet ephemeral) against your Headscale ControlURL
// - Runs a local HTTP UI (serves ./static/index.html if present; otherwise embedded)
// - Probes peers with tag:streamer and shows active/inactive
// - Plays LL-HLS through a localhost reverse proxy so the browser doesn't need Tailscale
// - Goes to the system tray (right-click > Open Viewer / Exit)
// - Auto-exits when the UI tab closes (WebSocket-based heartbeat)
//
// Build (hide console):
//   go build -ldflags -H=windowsgui -o viewer.exe
//
// NOTE: You approved falling back to the provided ACL-restricted auth key.

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/getlantern/systray"
	"golang.org/x/net/websocket"
	"tailscale.com/ipn/ipnstate"
	"tailscale.com/ipn/store/mem"
	"tailscale.com/tsnet"
	"tailscale.com/types/logger"
)

//go:embed assets/icon.ico
var trayIcon []byte

const (
	controlURL     = "https://tailnet.kaanaldemir.com"
	DefaultAuthKey = "209c80826c19a8fdcb6dffb057b87738d300e234a3a6848d" // safe per your note
	streamerTag    = "tag:streamer"
	hlsPort        = 18080
	hlsPath        = "live"

	peerProbeTimeout  = 1200 * time.Millisecond
	noClientExitAfter = 5 * time.Second // quit if no UI clients for this long
)

//go:embed static/*
var embeddedStatic embed.FS

type app struct {
	srv      *tsnet.Server
	httpc    *http.Client
	httpSrv  *http.Server
	listener net.Listener
	uiPort   int

	// logs to UI
	logMu   sync.Mutex
	clients map[*websocket.Conn]struct{}
	// last active WS time
	lastWSMu   sync.Mutex
	lastWSSeen time.Time

	quitOnce sync.Once
}

func main() {
	// Create the app instance
	a := &app{
		clients: make(map[*websocket.Conn]struct{}),
	}

	// Start tsnet first (so UI can probe peers immediately)
	go a.startTSNet()

	// Start tray UI (blocks)
	systray.Run(a.onTrayReady, a.onTrayExit)
}

func (a *app) startTSNet() {
	auth := os.Getenv("TS_AUTHKEY")
	if auth == "" {
		auth = DefaultAuthKey
	}

	// make all state in-memory (no tailscaled.state on disk)
	quiet := func(string, ...any) {}
	store, _ := mem.New(logger.Logf(quiet), "viewer") // <-- renamed from st -> store

	a.srv = &tsnet.Server{
		Hostname:   "viewer-ephemeral",
		AuthKey:    auth,
		Ephemeral:  true,
		ControlURL: controlURL,
		Store:      store, // <-- use store here
		UserLogf:   quiet,
		Logf:       quiet,
	}

	// Bring it up and keep status fresh
	ctx := context.Background()
	status, err := a.srv.Up(ctx) // <-- renamed from st -> status
	if err != nil {
		a.uiLogf("tsnet Up error: %v", err)
		return
	}
	a.uiLogf("tsnet running. Peers visible: %d", len(status.Peers()))

	// http client for tailnet (used by probes & proxy)
	a.httpc = a.srv.HTTPClient()
	a.httpc.Timeout = peerProbeTimeout
}

func (a *app) onTrayReady() {
	if len(trayIcon) > 0 {
		systray.SetIcon(trayIcon)
	}
	systray.SetTitle("Tstream Viewer")
	systray.SetTooltip("Tstream Viewer")
	systray.SetTitle("Tstream Viewer")
	systray.SetTooltip("Tstream Viewer")

	openItem := systray.AddMenuItem("Open Viewer", "Open the Viewer UI")
	exitItem := systray.AddMenuItem("Exit", "Quit the app")

	// Start local HTTP server
	if err := a.startLocalHTTP(); err != nil {
		// If we fail here, at least let user know
		a.uiLogf("HTTP server failed: %v", err)
	}

	// Open browser to the UI
	a.openBrowser(fmt.Sprintf("http://127.0.0.1:%d/", a.uiPort))

	// Watch for menu clicks
	go func() {
		for {
			select {
			case <-openItem.ClickedCh:
				a.openBrowser(fmt.Sprintf("http://127.0.0.1:%d/", a.uiPort))
			case <-exitItem.ClickedCh:
				a.quit()
				return
			}
		}
	}()

	// Auto-exit when no WebSocket clients (UI tabs) remain for a bit
	go a.noClientWatcher()
}

func (a *app) onTrayExit() {
	a.quit()
}

func (a *app) quit() {
	a.quitOnce.Do(func() {
		if a.httpSrv != nil {
			_ = a.httpSrv.Close()
		}
		if a.listener != nil {
			_ = a.listener.Close()
		}
		if a.srv != nil {
			_ = a.srv.Close()
		}
		os.Exit(0)
	})
}

// ---------- Local HTTP UI ----------

func (a *app) startLocalHTTP() error {
	mux := http.NewServeMux()

	// UI + static assets
	mux.HandleFunc("/", a.serveIndex)
	mux.Handle("/static/", http.HandlerFunc(a.serveStatic))

	// APIs
	mux.HandleFunc("/api/peers", a.handlePeers)
	mux.HandleFunc("/api/quit", a.handleQuit)

	// Logs WebSocket
	mux.Handle("/ws/logs", websocket.Handler(a.wsLogs))

	// Reverse proxy to stream via tsnet: /p/{ip}/{...}
	mux.HandleFunc("/p/", a.handleProxy)

	// health
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200); _, _ = w.Write([]byte("ok")) })

	// Listen on a random localhost port
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	a.listener = ln
	a.uiPort = ln.Addr().(*net.TCPAddr).Port

	a.httpSrv = &http.Server{
		Handler:           logHTTP(mux, a), // tap logs to UI
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		if err := a.httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			a.uiLogf("http serve error: %v", err)
		}
	}()

	a.uiLogf("Local UI on http://127.0.0.1:%d/", a.uiPort)
	return nil
}

func (a *app) serveIndex(w http.ResponseWriter, r *http.Request) {
	f, err := embeddedStatic.Open("static/index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.Copy(w, f)
}

func (a *app) serveStatic(w http.ResponseWriter, r *http.Request) {
	http.FileServer(http.FS(embeddedStatic)).ServeHTTP(w, r)
}

// ---------- API: peers & quit ----------

type peerDTO struct {
	Name   string   `json:"name"`
	IPs    []string `json:"ips"`
	Active bool     `json:"active"`
	IPBest string   `json:"ipBest"`
}

func (a *app) handlePeers(w http.ResponseWriter, r *http.Request) {
	// Get fresh status from tsnet (if tsnet not up yet, return empty)
	if a.srv == nil {
		writeJSON(w, http.StatusOK, []peerDTO{})
		return
	}
	st, err := a.srv.Up(r.Context())
	if err != nil {
		writeJSON(w, http.StatusOK, []peerDTO{})
		return
	}
	peers := a.filterTaggedStreamers(st)

	// active probe
	active := a.activeStreamers(r.Context(), peers)
	amap := map[string]bool{}
	for _, p := range active {
		amap[p.Name] = true
	}

	out := make([]peerDTO, 0, len(peers))
	for _, p := range peers {
		ips := make([]string, len(p.IPs))
		for i, ip := range p.IPs {
			ips[i] = ip.String()
		}
		out = append(out, peerDTO{
			Name:   p.Name,
			IPs:    ips,
			IPBest: pickBestIP(p.IPs).String(),
			Active: amap[p.Name],
		})
	}

	writeJSON(w, 200, out)
}

func (a *app) handleQuit(w http.ResponseWriter, r *http.Request) {
	go func() {
		time.Sleep(200 * time.Millisecond)
		a.quit()
	}()
	writeJSON(w, 200, map[string]string{"status": "quitting"})
}

// ---------- Reverse proxy: /p/{ip}/{rest} ----------

func (a *app) handleProxy(w http.ResponseWriter, r *http.Request) {
	if a.httpc == nil {
		http.Error(w, "tsnet not ready", http.StatusServiceUnavailable)
		return
	}
	// Expect path: /p/<ip>/<rest>
	parts := strings.SplitN(strings.TrimPrefix(r.URL.Path, "/p/"), "/", 2)
	if len(parts) < 2 {
		http.NotFound(w, r)
		return
	}
	ipStr := parts[0]
	rest := parts[1]

	target := &url.URL{
		Scheme: "http",
		Host:   fmt.Sprintf("%s:%d", ipStr, hlsPort),
		Path:   "/" + rest,
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	// Use tsnet transport
	if tr := a.httpc.Transport; tr != nil {
		rp.Transport = tr
	}
	// Keep Director adjusting to our target (path varies per request)
	oldDirector := rp.Director
	rp.Director = func(req *http.Request) {
		oldDirector(req)
		req.Host = target.Host // preserve Host for some servers
	}
	// Lower timeouts for LL-HLS partials
	rp.FlushInterval = 50 * time.Millisecond
	rp.ServeHTTP(w, r)
}

// ---------- Logs WebSocket & helpers ----------

func (a *app) wsLogs(ws *websocket.Conn) {
	a.regClient(ws)
	defer a.unregClient(ws)

	// keep the connection open; we don't read anything
	io.Copy(io.Discard, ws) // when client disconnects, this returns
}

func (a *app) regClient(ws *websocket.Conn) {
	a.logMu.Lock()
	a.clients[ws] = struct{}{}
	a.logMu.Unlock()
	a.touchWS()
	a.uiLogf("UI connected (%d tabs)", a.clientCount())
}

func (a *app) unregClient(ws *websocket.Conn) {
	a.logMu.Lock()
	delete(a.clients, ws)
	a.logMu.Unlock()
	_ = ws.Close()
	a.touchWS()
	a.uiLogf("UI disconnected (%d tabs)", a.clientCount())
}

func (a *app) clientCount() int {
	a.logMu.Lock()
	defer a.logMu.Unlock()
	return len(a.clients)
}

func (a *app) broadcast(msg string) {
	a.logMu.Lock()
	defer a.logMu.Unlock()
	for ws := range a.clients {
		_ = websocket.Message.Send(ws, msg)
	}
}

func (a *app) uiLogf(format string, args ...any) {
	msg := time.Now().Format("15:04:05 ") + fmt.Sprintf(format, args...)
	// Also log to stderr (useful when running from terminal build)
	_, _ = fmt.Fprintln(os.Stderr, msg)
	a.broadcast(msg)
}

func (a *app) touchWS() {
	a.lastWSMu.Lock()
	a.lastWSSeen = time.Now()
	a.lastWSMu.Unlock()
}

func (a *app) lastWSSince() time.Duration {
	a.lastWSMu.Lock()
	defer a.lastWSMu.Unlock()
	if a.lastWSSeen.IsZero() {
		return 999 * time.Hour
	}
	return time.Since(a.lastWSSeen)
}

func (a *app) noClientWatcher() {
	// The page opens a WebSocket on load; when the tab closes, WS closes.
	// If we see no clients for a little while, exit.
	for {
		time.Sleep(1 * time.Second)
		if a.clientCount() == 0 && a.lastWSSince() > noClientExitAfter {
			a.uiLogf("No UI tab connected for %s — exiting.", noClientExitAfter)
			a.quit()
			return
		}
	}
}

// ---------- Discovery & probing ----------

type peerInfo struct {
	Name string
	IPs  []netip.Addr
}

func (a *app) filterTaggedStreamers(st *ipnstate.Status) []peerInfo {
	out := []peerInfo{}
	if st == nil {
		return out
	}
	for _, pk := range st.Peers() {
		ps := st.Peer[pk]
		if ps == nil || len(ps.TailscaleIPs) == 0 {
			continue
		}
		has := false
		if ps.Tags != nil {
			for i := 0; i < ps.Tags.Len(); i++ {
				if strings.EqualFold(ps.Tags.At(i), streamerTag) {
					has = true
					break
				}
			}
		}
		if !has {
			continue
		}
		name := ps.DNSName
		if name == "" {
			name = ps.HostName
		}
		out = append(out, peerInfo{Name: name, IPs: ps.TailscaleIPs})
	}
	return out
}

func (a *app) activeStreamers(ctx context.Context, peers []peerInfo) []peerInfo {
	if a.httpc == nil {
		return nil
	}
	active := make([]peerInfo, 0, len(peers))
	for _, p := range peers {
		ip := pickBestIP(p.IPs)
		url := fmt.Sprintf("http://%s:%d/%s/index.m3u8", ip, hlsPort, hlsPath)
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		resp, err := a.httpc.Do(req)
		if err != nil {
			continue
		}
		func() {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				return
			}
			buf := make([]byte, 16)
			n, _ := io.ReadFull(resp.Body, buf)
			if n > 0 && strings.HasPrefix(string(buf[:n]), "#EXTM3U") {
				active = append(active, p)
			}
		}()
	}
	return active
}

func pickBestIP(ips []netip.Addr) netip.Addr {
	for _, a := range ips {
		if a.Is4() {
			return a
		}
	}
	if len(ips) > 0 {
		return ips[0]
	}
	return netip.Addr{}
}

// ---------- tiny helpers ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func (a *app) openBrowser(url string) {
	switch runtime.GOOS {
	case "windows":
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		_ = exec.Command("open", url).Start()
	default:
		_ = exec.Command("xdg-open", url).Start()
	}
}

// Log every request path (to the logs panel)
func logHTTP(next http.Handler, a *app) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.uiLogf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}
