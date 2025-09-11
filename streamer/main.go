package main

// Streamer tray app (Windows 11)
// - Tray menu (Open Panel, Start/Pause/Stop, Presets, Quit)
// - Local control UI served from embedded ./static/index.html (same visual feel as Viewer)
// - MediaMTX (LL-HLS) on :18080, config written under %AppData%\TstreamStreamer
// - FFmpeg publishes RTSP to MediaMTX; HLS available at http://<this-ip>:18080/live/
// - Preview page plays the stream via local reverse proxy to :18080
// - Pause = black+silence generator; Stop = kill FFmpeg (keeps MediaMTX up)
// - Presets stored under %AppData%\TstreamStreamer\presets (JSON)
// - Audio path designed for audioshim.exe (WASAPI loopback minus Discord):
//     audioshim.exe --> raw PCM 48k stereo over TCP 127.0.0.1:49200
//     FFmpeg reads that as "-f s16le -ar 48000 -ac 2 -i tcp://127.0.0.1:49200"
//
// NOTE: Streamer DOES NOT use tsnet; it binds to local :18080 and relies on the device/router being on Tailnet.
// NOTE: We’ll add more capture modes (window, MediaFoundation) and the full static UI in a follow-up.
//       This file wires the core lifecycle, tray, web API, proxy, and process management.

import (
	"embed"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/getlantern/systray"
	"golang.org/x/net/websocket"
)

// -------------------- Build-time embeds --------------------

//go:embed static/*
var staticFS embed.FS

// If you already have a tray icon, embed it now and set it below.
//
//go:embed assets/icon.ico
var trayIcon []byte

// -------------------- Constants & types --------------------

const (
	hlsPort     = 18080
	rtspBind    = "127.0.0.1:8554"
	hlsPathName = "live"

	audioShimHost = "127.0.0.1:49200" // audioshim TCP PCM source
)

type streamState string

const (
	stateIdle   streamState = "idle"
	stateActive streamState = "active"
	statePaused streamState = "paused"
)

type configBasic struct {
	Mode         string `json:"mode"`         // "desktop" | "file"
	InputFile    string `json:"inputFile"`    // file path (for file mode)
	Codec        string `json:"codec"`        // "h264" | "av1" | "hevc"
	Resolution   string `json:"resolution"`   // "1920x1080"
	FPS          int    `json:"fps"`          // 30
	VideoBitrate string `json:"videoBitrate"` // "6M"
	AudioBitrate string `json:"audioBitrate"` // "128k"
	LoopFile     bool   `json:"loopFile"`     // loop file input
	AudioSource  string `json:"audioSource"`  // "shim" | "none" (we’ll add "system" later)
}

type preset struct {
	Name   string      `json:"name"`
	Level  string      `json:"level"` // "Basic" | "Advanced" | "Expert"
	Config configBasic `json:"config"`
}

// -------------------- App struct --------------------

type app struct {
	// paths/binaries
	appDataDir    string
	presetsDir    string
	mtxConfig     string
	ffmpegPath    string
	mediamtxPath  string
	audioShimPath string // optional if you name it third_party/audioshim/audioshim.exe

	// processes
	mtxCmd  *exec.Cmd
	ffCmd   *exec.Cmd
	shimCmd *exec.Cmd

	// http ui
	uiSrv    *http.Server
	uiPort   int
	listener net.Listener

	// concurrency
	mu    sync.Mutex
	state streamState
	cfg   configBasic

	// logs to UI
	logMu   sync.Mutex
	clients map[*websocket.Conn]struct{}
}

// -------------------- main --------------------

func main() {
	a := &app{
		state: stateIdle,
		cfg: configBasic{
			Mode:         "desktop",
			Codec:        "h264",
			Resolution:   "1920x1080",
			FPS:          30,
			VideoBitrate: "6M",
			AudioBitrate: "128k",
			LoopFile:     false,
			AudioSource:  "shim", // default: use audioshim (excludes Discord)
		},
		clients: make(map[*websocket.Conn]struct{}),
	}

	// prepare folders & paths (AppData only)
	a.initPaths()

	// start MediaMTX first (LL-HLS on :18080)
	if err := a.ensureMediaMTX(); err != nil {
		a.uiLogf("MediaMTX error: %v", err)
		// keep tray alive so user can quit
	}

	// start tray (blocks)
	systray.Run(a.onTrayReady, a.onTrayExit)
}

// -------------------- init & paths --------------------

func (a *app) initPaths() {
	roaming := os.Getenv("APPDATA") // e.g. C:\Users\<user>\AppData\Roaming
	if roaming == "" {
		// fallback: local appdata
		roaming = os.TempDir()
	}
	a.appDataDir = filepath.Join(roaming, "TstreamStreamer")
	a.presetsDir = filepath.Join(a.appDataDir, "presets")
	_ = os.MkdirAll(a.presetsDir, 0o755)

	a.mtxConfig = filepath.Join(a.appDataDir, "mediamtx.yml")

	// third_party binaries (next to exe)
	exeDir, _ := os.Executable()
	base := filepath.Dir(exeDir)
	a.ffmpegPath = filepath.Join(base, "third_party", "ffmpeg", "ffmpeg.exe")
	a.mediamtxPath = filepath.Join(base, "third_party", "mediamtx", "mediamtx.exe")
	a.audioShimPath = filepath.Join(base, "third_party", "audioshim", "audioshim.exe") // optional
}

// -------------------- MediaMTX --------------------

func (a *app) ensureMediaMTX() error {
	if err := a.writeMediaMTXConfig(); err != nil {
		return err
	}
	// (re)start mtx if not running
	if a.mtxCmd != nil && a.mtxCmd.Process != nil {
		return nil
	}
	cmd := exec.Command(a.mediamtxPath, "-config", a.mtxConfig)
	cmd.Stdout = a.logWriter("[mediamtx] ")
	cmd.Stderr = a.logWriter("[mediamtx] ")
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start mediamtx: %w", err)
	}
	a.mtxCmd = cmd
	a.uiLogf("MediaMTX pid=%d", cmd.Process.Pid)
	// wait HTTP ready
	url := fmt.Sprintf("http://127.0.0.1:%d/", hlsPort)
	deadline := time.Now().Add(20 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(url) //nolint
		if err == nil && resp.StatusCode < 500 {
			_ = resp.Body.Close()
			a.uiLogf("HLS ready on %s", url)
			return nil
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		time.Sleep(300 * time.Millisecond)
	}
	return fmt.Errorf("mediamtx not ready on %s", url)
}

func (a *app) writeMediaMTXConfig() error {
	yml := fmt.Sprintf(`logLevel: info
rtsp: yes
rtspAddress: :8554
rtspEncryption: "no"

hls: yes
hlsAddress: ":%d"
hlsEncryption: no
hlsVariant: lowLatency
hlsPartDuration: 200ms
hlsSegmentDuration: 1s
hlsSegmentCount: 8
hlsSegmentMaxSize: 50M
hlsAllowOrigin: "*"

rtmp: no
srt: no
webrtc: no

paths:
  %s: {}
`, hlsPort, hlsPathName)
	return os.WriteFile(a.mtxConfig, []byte(yml), 0o644)
}

// -------------------- Tray --------------------

func (a *app) onTrayReady() {
	if len(trayIcon) > 0 {
		systray.SetIcon(trayIcon)
	}
	systray.SetTitle("Tstream Streamer")
	systray.SetTooltip("Tstream Streamer")

	openItem := systray.AddMenuItem("Open Control Panel", "Open the local control UI")
	startItem := systray.AddMenuItem("Start Streaming", "Start FFmpeg → MediaMTX")
	pauseItem := systray.AddMenuItem("Pause (black+mute)", "Keep stream live but black/silent")
	stopItem := systray.AddMenuItem("Stop Streaming", "Stop FFmpeg, keep app/MediaMTX running")
	systray.AddSeparator()
	presetsItem := systray.AddMenuItem("Presets Folder", "Open AppData presets folder")
	quitItem := systray.AddMenuItem("Quit", "Quit the app")

	// start local HTTP server
	if err := a.startHTTP(); err != nil {
		a.uiLogf("HTTP error: %v", err)
	}

	// Open UI once at boot
	a.openBrowser(fmt.Sprintf("http://127.0.0.1:%d/", a.uiPort))

	// menu handlers
	go func() {
		for {
			select {
			case <-openItem.ClickedCh:
				a.openBrowser(fmt.Sprintf("http://127.0.0.1:%d/", a.uiPort))
			case <-startItem.ClickedCh:
				go a.startStreaming(a.cfg)
			case <-pauseItem.ClickedCh:
				go a.pauseStreaming()
			case <-stopItem.ClickedCh:
				go a.stopStreaming()
			case <-presetsItem.ClickedCh:
				_ = openFolder(a.presetsDir)
			case <-quitItem.ClickedCh:
				a.quit()
				return
			}
		}
	}()
}

func (a *app) onTrayExit() {
	a.quit()
}

func (a *app) quit() {
	a.mu.Lock()
	defer a.mu.Unlock()
	_ = a.stopStreaming()
	if a.mtxCmd != nil && a.mtxCmd.Process != nil {
		_ = a.mtxCmd.Process.Kill()
	}
	if a.shimCmd != nil && a.shimCmd.Process != nil {
		_ = a.shimCmd.Process.Kill()
	}
	if a.uiSrv != nil {
		_ = a.uiSrv.Close()
	}
	if a.listener != nil {
		_ = a.listener.Close()
	}
	os.Exit(0)
}

// -------------------- HTTP UI & API --------------------

func (a *app) startHTTP() error {
	mux := http.NewServeMux()

	// UI
	mux.HandleFunc("/", a.serveIndex)
	mux.Handle("/static/", http.FileServer(http.FS(staticFS)))

	// APIs
	mux.HandleFunc("/api/status", a.handleStatus)
	mux.HandleFunc("/api/start", a.handleStart)
	mux.HandleFunc("/api/pause", a.handlePause)
	mux.HandleFunc("/api/stop", a.handleStop)
	mux.HandleFunc("/api/presets/list", a.handlePresetsList)
	mux.HandleFunc("/api/presets/save", a.handlePresetsSave)
	mux.HandleFunc("/api/quit", func(w http.ResponseWriter, r *http.Request) { go a.quit(); w.WriteHeader(200) })

	// logs
	mux.Handle("/ws/logs", websocket.Handler(a.wsLogs))

	// local reverse proxy to mediamtx (preview)
	mux.HandleFunc("/p/", a.handleProxyLocal)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err
	}
	a.listener = ln
	a.uiPort = ln.Addr().(*net.TCPAddr).Port

	a.uiSrv = &http.Server{
		Handler:           logHTTP(a, mux),
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		if err := a.uiSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			a.uiLogf("http serve: %v", err)
		}
	}()
	a.uiLogf("UI http://127.0.0.1:%d/  (HLS preview proxied under /p/)", a.uiPort)
	return nil
}

func (a *app) serveIndex(w http.ResponseWriter, r *http.Request) {
	// Use embedded file for now; we’ll replace with your finished page later.
	f, err := staticFS.Open("static/index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.Copy(w, f)
}

func (a *app) handleStatus(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	resp := map[string]any{
		"state": a.state,
		"cfg":   a.cfg,
		"hls":   fmt.Sprintf("http://127.0.0.1:%d/%s/index.m3u8", hlsPort, hlsPathName),
	}
	writeJSON(w, 200, resp)
}

func (a *app) handleStart(w http.ResponseWriter, r *http.Request) {
	var cfg configBasic
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	go a.startStreaming(cfg)
	writeJSON(w, 200, map[string]string{"status": "starting"})
}

func (a *app) handlePause(w http.ResponseWriter, r *http.Request) {
	go a.pauseStreaming()
	writeJSON(w, 200, map[string]string{"status": "pausing"})
}

func (a *app) handleStop(w http.ResponseWriter, r *http.Request) {
	go a.stopStreaming()
	writeJSON(w, 200, map[string]string{"status": "stopping"})
}

func (a *app) handlePresetsList(w http.ResponseWriter, r *http.Request) {
	files, _ := os.ReadDir(a.presetsDir)
	out := []preset{}
	for _, f := range files {
		if f.IsDir() || !strings.HasSuffix(strings.ToLower(f.Name()), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(a.presetsDir, f.Name()))
		if err != nil {
			continue
		}
		var p preset
		if json.Unmarshal(b, &p) == nil {
			out = append(out, p)
		}
	}
	writeJSON(w, 200, out)
}

func (a *app) handlePresetsSave(w http.ResponseWriter, r *http.Request) {
	var p preset
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || p.Name == "" {
		writeJSON(w, 400, map[string]string{"error": "bad preset"})
		return
	}
	fn := filepath.Join(a.presetsDir, sanitize(p.Name)+".json")
	_ = os.WriteFile(fn, mustJSON(p), 0o644)
	writeJSON(w, 200, map[string]string{"status": "saved", "file": fn})
}

// preview proxy: /p/<rest> → http://127.0.0.1:18080/<rest>
func (a *app) handleProxyLocal(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/p/")
	if rest == "" {
		http.NotFound(w, r)
		return
	}
	target := &url.URL{
		Scheme: "http",
		Host:   fmt.Sprintf("127.0.0.1:%d", hlsPort),
		Path:   "/" + rest,
	}
	rp := httputil.NewSingleHostReverseProxy(target)
	old := rp.Director
	rp.Director = func(req *http.Request) {
		old(req)
		req.Host = target.Host
	}
	rp.FlushInterval = 50 * time.Millisecond
	rp.ServeHTTP(w, r)
}

// -------------------- Streaming lifecycle --------------------

func (a *app) startStreaming(c configBasic) {
	a.mu.Lock()
	defer a.mu.Unlock()

	// keep MediaMTX up
	if err := a.ensureMediaMTX(); err != nil {
		a.uiLogf("mediamtx not ready: %v", err)
		return
	}

	// stop existing ffmpeg/shim if any
	_ = a.stopStreamingLocked()

	// maybe start audioshim if AudioSource == "shim"
	if strings.EqualFold(c.AudioSource, "shim") {
		if err := a.startAudioShim(); err != nil {
			a.uiLogf("audioshim error: %v", err)
			// we proceed with no audio if shim didn’t come up
		} else {
			a.uiLogf("audioshim active on %s", audioShimHost)
		}
	}

	// spawn ffmpeg for chosen mode
	args, err := a.ffmpegArgsForConfig(c)
	if err != nil {
		a.uiLogf("ffmpeg args error: %v", err)
		return
	}
	a.uiLogf("[ffmpeg] %s %s", a.ffmpegPath, strings.Join(args, " "))

	cmd := exec.Command(a.ffmpegPath, args...)
	cmd.Stdout = a.logWriter("[ffmpeg] ")
	cmd.Stderr = a.logWriter("[ffmpeg] ")

	if err := cmd.Start(); err != nil {
		a.uiLogf("ffmpeg start failed: %v", err)
		return
	}
	a.ffCmd = cmd
	a.state = stateActive
	a.cfg = c
	a.uiLogf("Streaming started. pid=%d", cmd.Process.Pid)

	// reaper
	go func() {
		err := cmd.Wait()
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.ffCmd == cmd {
			a.ffCmd = nil
			// if we didn’t call stop explicitly, reflect that
			if a.state == stateActive || a.state == statePaused {
				a.state = stateIdle
			}
			a.uiLogf("ffmpeg exited: %v", err)
		}
	}()
}

func (a *app) pauseStreaming() {
	a.mu.Lock()
	defer a.mu.Unlock()

	// killing current ffmpeg, then start black+mute generator
	_ = a.stopStreamingLocked()

	// generator: color=black + anullsrc → RTSP
	args := a.ffmpegArgsBlackSilence(a.cfg)
	a.uiLogf("[ffmpeg/pause] %s", strings.Join(args, " "))
	cmd := exec.Command(a.ffmpegPath, args...)
	cmd.Stdout = a.logWriter("[ffmpeg] ")
	cmd.Stderr = a.logWriter("[ffmpeg] ")
	if err := cmd.Start(); err != nil {
		a.uiLogf("ffmpeg pause failed: %v", err)
		return
	}
	a.ffCmd = cmd
	a.state = statePaused

	go func() {
		err := cmd.Wait()
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.ffCmd == cmd {
			a.ffCmd = nil
			if a.state == statePaused {
				a.state = stateIdle
			}
			a.uiLogf("pause generator exited: %v", err)
		}
	}()
}

func (a *app) stopStreaming() error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stopStreamingLocked()
}

func (a *app) stopStreamingLocked() error {
	if a.ffCmd != nil && a.ffCmd.Process != nil {
		_ = a.ffCmd.Process.Kill()
		a.ffCmd = nil
	}
	if a.shimCmd != nil && a.shimCmd.Process != nil {
		_ = a.shimCmd.Process.Kill()
		a.shimCmd = nil
	}
	a.state = stateIdle
	a.uiLogf("Streaming stopped.")
	return nil
}

// -------------------- FFmpeg args --------------------

func (a *app) ffmpegArgsForConfig(c configBasic) ([]string, error) {
	// codec → NVENC mapping (Windows 11 + RTX)
	var vcodec string
	switch strings.ToLower(c.Codec) {
	case "h264":
		vcodec = "h264_nvenc"
	case "av1":
		vcodec = "av1_nvenc"
	case "hevc":
		vcodec = "hevc_nvenc"
	default:
		return nil, fmt.Errorf("unsupported codec: %s", c.Codec)
	}

	g := c.FPS * 2 // ~2s GOP
	enc := []string{
		"-c:v", vcodec,
		"-preset", "p5",
		"-tune", "ll",
		"-rc", "vbr",
		"-b:v", c.VideoBitrate,
		"-maxrate", c.VideoBitrate,
		"-bufsize", c.VideoBitrate,
		"-g", strconv.Itoa(g),
		"-bf", "0",
		"-pix_fmt", "yuv420p",
		"-r", strconv.Itoa(c.FPS),
		"-s", c.Resolution,
	}

	audio := []string{"-c:a", "aac", "-b:a", c.AudioBitrate, "-ar", "48000"}

	dst := fmt.Sprintf("rtsp://%s/%s?rtsptransport=tcp", rtspBind, hlsPathName)

	switch strings.ToLower(c.Mode) {
	case "file":
		in := []string{"-re"}
		if c.LoopFile {
			in = append(in, "-stream_loop", "-1")
		}
		in = append(in, "-i", c.InputFile)
		args := append(in, enc...)
		// audio input
		if strings.EqualFold(c.AudioSource, "shim") {
			args = append(args, "-f", "s16le", "-ar", "48000", "-ac", "2", "-i", "tcp://"+audioShimHost)
			args = append(args, "-map", "0:v:0", "-map", "1:a:0")
			args = append(args, audio...)
		} else {
			// no audio
			args = append(args, "-an")
		}
		args = append(args, "-f", "rtsp", dst)
		return args, nil

	case "desktop":
		// MVP: gdigrab full desktop
		in := []string{"-f", "gdigrab", "-framerate", strconv.Itoa(c.FPS), "-video_size", c.Resolution, "-i", "desktop"}
		args := append(in, enc...)
		if strings.EqualFold(c.AudioSource, "shim") {
			args = append(args, "-f", "s16le", "-ar", "48000", "-ac", "2", "-i", "tcp://"+audioShimHost)
			args = append(args, "-map", "0:v:0", "-map", "1:a:0")
			args = append(args, audio...)
		} else {
			args = append(args, "-an")
		}
		args = append(args, "-f", "rtsp", dst)
		return args, nil
	default:
		return nil, fmt.Errorf("unknown mode: %s", c.Mode)
	}
}

func (a *app) ffmpegArgsBlackSilence(c configBasic) []string {
	dst := fmt.Sprintf("rtsp://%s/%s?rtsptransport=tcp", rtspBind, hlsPathName)
	args := []string{
		"-f", "lavfi", "-i", fmt.Sprintf("color=c=black:s=%s:r=%d", c.Resolution, c.FPS),
		"-f", "lavfi", "-i", "anullsrc=channel_layout=stereo:sample_rate=48000",
		"-shortest",
		"-c:v", "h264_nvenc",
		"-preset", "p5", "-tune", "ll",
		"-b:v", c.VideoBitrate, "-maxrate", c.VideoBitrate, "-bufsize", c.VideoBitrate,
		"-g", strconv.Itoa(c.FPS * 2), "-bf", "0", "-pix_fmt", "yuv420p", "-r", strconv.Itoa(c.FPS),
		"-c:a", "aac", "-b:a", c.AudioBitrate, "-ar", "48000",
		"-f", "rtsp", dst,
	}
	return args
}

// -------------------- Audio shim launcher --------------------

func (a *app) startAudioShim() error {
	// If audioshim.exe exists, launch it; otherwise, warn and continue headless
	if _, err := os.Stat(a.audioShimPath); err != nil {
		a.uiLogf("audioshim.exe not found at %s (continuing without shim audio)", a.audioShimPath)
		return nil
	}
	// audioshim responsibilities (implemented in C++ later):
	// - WASAPI loopback capture of system audio
	// - Exclude Discord.exe sessions using Win11 process loopback exclusion
	// - Stream 48kHz stereo 16-bit PCM over TCP 127.0.0.1:49200
	cmd := exec.Command(a.audioShimPath,
		"-tcp", audioShimHost,
		"-exclude", "Discord.exe",
		"-rate", "48000",
		"-channels", "2",
	)
	cmd.Stdout = a.logWriter("[audioshim] ")
	cmd.Stderr = a.logWriter("[audioshim] ")
	if err := cmd.Start(); err != nil {
		return err
	}
	a.shimCmd = cmd
	return nil
}

// -------------------- Logs → UI --------------------

func (a *app) logWriter(prefix string) io.Writer {
	pr, pw := io.Pipe()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := pr.Read(buf)
			if n > 0 {
				a.uiLogf("%s%s", prefix, strings.TrimRight(string(buf[:n]), "\r\n"))
			}
			if err != nil {
				return
			}
		}
	}()
	return pw
}

func (a *app) wsLogs(ws *websocket.Conn) {
	a.logMu.Lock()
	a.clients[ws] = struct{}{}
	a.logMu.Unlock()
	defer func() {
		a.logMu.Lock()
		delete(a.clients, ws)
		a.logMu.Unlock()
		_ = ws.Close()
	}()
	// keep open
	io.Copy(io.Discard, ws)
}

func (a *app) uiLogf(format string, args ...any) {
	msg := time.Now().Format("15:04:05 ") + fmt.Sprintf(format, args...)
	// local stderr (useful if launched from terminal build)
	_, _ = fmt.Fprintln(os.Stderr, msg)
	// broadcast
	a.logMu.Lock()
	for ws := range a.clients {
		_ = websocket.Message.Send(ws, msg)
	}
	a.logMu.Unlock()
}

// -------------------- Helpers --------------------

func openFolder(path string) error {
	switch runtime.GOOS {
	case "windows":
		return exec.Command("explorer.exe", path).Start()
	case "darwin":
		return exec.Command("open", path).Start()
	default:
		return exec.Command("xdg-open", path).Start()
	}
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

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func sanitize(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, ":", "_")
	s = strings.ReplaceAll(s, "\\", "_")
	s = strings.ReplaceAll(s, "/", "_")
	s = strings.ReplaceAll(s, "\"", "_")
	return s
}

func mustJSON(v any) []byte {
	b, _ := json.MarshalIndent(v, "", "  ")
	return b
}

func logHTTP(a *app, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.uiLogf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}
