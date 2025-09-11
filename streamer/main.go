package main

// Streamer tray app (single EXE)
// - Embeds UI and third-party tools: ffmpeg.exe, mediamtx.exe, audioshim.exe
// - Extracts tools to %LOCALAPPDATA%\Tstream\.run\<hash>\ and cleans up on Exit
// - MediaMTX via env (LL-HLS on :18080), no YAML
// - FFmpeg publish to rtsp://127.0.0.1:8554/live  -> LL-HLS at http://127.0.0.1:18080/live/
// - AudioShim (WASAPI) captures system audio EXCLUDING Discord to \\.\pipe\audioshim (48k s16le stereo)
// - Modes: file | desktop | window (window via gdigrab title=...)
// - Tray: Open UI / Start / Pause (black) / Stop / Settings / Exit
// - Logs: button clicks, config changes, and pipeline choices
// - No files written unless user saves a preset (profiles.json)
//
// Build:
//   go build -ldflags "-H=windowsgui -s -w" -trimpath -o streamer.exe

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/getlantern/systray"
	"golang.org/x/net/websocket"
)

// ---------- Embedded payloads ----------

//go:embed static/*
var staticFS embed.FS

//go:embed assets/icon.ico
var trayIcon []byte

//go:embed third_party/ffmpeg/ffmpeg.exe
var ffmpegBin []byte

//go:embed third_party/mediamtx/mediamtx.exe
var mediamtxBin []byte

//go:embed third_party/audioshim/audioshim.exe
var audioshimBin []byte

const (
	hlsPort       = 18080
	rtspPort      = 8554
	hlsPath       = "live"
	audioPipePath = `\\.\pipe\audioshim`

	readHeaderTO = 5 * time.Second
	killGrace    = 2 * time.Second
)

// ---------- App model ----------

type App struct {
	mu sync.Mutex

	uiSrv  *http.Server
	uiLn   net.Listener
	uiPort int

	ffmpegPath    string
	mediamtxPath  string
	audioshimPath string
	runDir        string

	mtxCmd   *exec.Cmd
	ffCmd    *exec.Cmd
	ashimCmd *exec.Cmd

	state     StreamState
	lastError string

	cfg Config

	logMu   sync.Mutex
	clients map[*websocket.Conn]struct{}
}

type StreamState string

const (
	StateIdle   StreamState = "idle"
	StateLive   StreamState = "live"
	StatePaused StreamState = "paused"
)

type Config struct {
	// Source
	Mode      string `json:"mode"`      // "file" | "desktop" | "window"
	InputFile string `json:"inputFile"` // for file mode
	WinTitle  string `json:"winTitle"`  // for window mode (gdigrab title=...)

	// Video
	Codec    string `json:"codec"`    // h264 | hevc | av1 (intent; may HW fallback)
	Res      string `json:"res"`      // 1920x1080
	FPS      int    `json:"fps"`      // 30
	VideoBit string `json:"videoBit"` // "6M"

	// Audio
	AudioSource string `json:"audioSource"` // "audioshim" | "mic" | "none"
	MicDevice   string `json:"micDevice"`   // dshow device for mic
	AudioBit    string `json:"audioBit"`    // "128k"

	// Preset
	Profile string `json:"profile"`
}

type Status struct {
	State     StreamState `json:"state"`
	Error     string      `json:"error,omitempty"`
	MtxOnline bool        `json:"mtxOnline"`
	FFmpegPID int         `json:"ffmpegPid,omitempty"`
	AudioPID  int         `json:"audioPid,omitempty"`
	Preview   string      `json:"previewURL"`
	Config    Config      `json:"config"`
}

// ---------- Main ----------

func main() {
	app := &App{
		state:   StateIdle,
		cfg:     defaultConfig(),
		clients: make(map[*websocket.Conn]struct{}),
	}
	if err := app.prepareTools(); err != nil {
		log.Fatalf("tool extraction failed: %v", err)
	}

	go app.startUI()

	systray.Run(func() {
		if len(trayIcon) > 0 {
			systray.SetIcon(trayIcon)
		}
		systray.SetTitle("Tstream Streamer")
		systray.SetTooltip("Tstream Streamer")

		open := systray.AddMenuItem("Open Web UI", "Open Streamer UI")
		start := systray.AddMenuItem("Start", "Start streaming")
		pause := systray.AddMenuItem("Pause (black)", "Send black + silent")
		stop := systray.AddMenuItem("Stop", "Stop streaming")
		systray.AddSeparator()
		settings := systray.AddMenuItem("Settings…", "Open Settings tab")
		quit := systray.AddMenuItem("Exit", "Quit the app")

		time.AfterFunc(600*time.Millisecond, func() {
			app.openBrowser(fmt.Sprintf("http://127.0.0.1:%d/", app.uiPort))
		})

		go func() {
			for {
				select {
				case <-open.ClickedCh:
					app.logf("UI(tray): Open Web UI")
					app.openBrowser(fmt.Sprintf("http://127.0.0.1:%d/", app.uiPort))
				case <-start.ClickedCh:
					app.logf("UI(tray): Start clicked")
					go app.handleStart(app.cfg)
				case <-pause.ClickedCh:
					app.logf("UI(tray): Pause clicked")
					go app.handlePause()
				case <-stop.ClickedCh:
					app.logf("UI(tray): Stop clicked")
					go app.handleStop()
				case <-settings.ClickedCh:
					app.logf("UI(tray): Settings clicked")
					app.openBrowser(fmt.Sprintf("http://127.0.0.1:%d/#settings", app.uiPort))
				case <-quit.ClickedCh:
					app.logf("UI(tray): Exit clicked")
					app.shutdown()
					return
				}
			}
		}()
	}, func() { app.shutdown() })
}

// ---------- Defaults ----------

func defaultConfig() Config {
	return Config{
		Mode:        "desktop",
		InputFile:   "",
		WinTitle:    "",
		Codec:       "h264",
		Res:         "1920x1080",
		FPS:         30,
		VideoBit:    "6M",
		AudioSource: "audioshim", // exclude Discord via AudioShim
		MicDevice:   "",
		AudioBit:    "128k",
		Profile:     "",
	}
}

// ---------- Single-file tool extraction ----------

func (a *App) prepareTools() error {
	root := os.Getenv("LOCALAPPDATA")
	if root == "" {
		return errors.New("LOCALAPPDATA not set")
	}
	// Hash all three payloads to version the run dir
	h := sha256.New()
	h.Write(ffmpegBin)
	h.Write(mediamtxBin)
	h.Write(audioshimBin)
	sum := hex.EncodeToString(h.Sum(nil))[:12]
	runDir := filepath.Join(root, "Tstream", ".run", sum)
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		return err
	}
	a.runDir = runDir

	// Write files if missing or size mismatch
	var err error
	a.ffmpegPath, err = writeOnce(runDir, "ffmpeg.exe", ffmpegBin)
	if err != nil {
		return err
	}
	a.mediamtxPath, err = writeOnce(runDir, "mediamtx.exe", mediamtxBin)
	if err != nil {
		return err
	}
	a.audioshimPath, err = writeOnce(runDir, "audioshim.exe", audioshimBin)
	if err != nil {
		return err
	}

	return nil
}

func writeOnce(dir, name string, data []byte) (string, error) {
	p := filepath.Join(dir, name)
	fi, err := os.Stat(p)
	if err == nil && fi.Size() == int64(len(data)) {
		return p, nil
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, data, 0o755); err != nil {
		return "", err
	}
	if err := os.Rename(tmp, p); err != nil {
		return "", err
	}
	return p, nil
}

// ---------- UI server ----------

func (a *App) startUI() {
	mux := http.NewServeMux()
	mux.HandleFunc("/", a.serveIndex)
	mux.Handle("/static/", http.HandlerFunc(a.serveStatic))

	// Control API
	mux.HandleFunc("/api/status", a.apiStatus)
	mux.HandleFunc("/api/start", a.apiStart)
	mux.HandleFunc("/api/pause", a.apiPause)
	mux.HandleFunc("/api/stop", a.apiStop)
	mux.HandleFunc("/api/quit", a.apiQuit)

	// Presets
	mux.HandleFunc("/api/presets/save", a.apiPresetSave)
	mux.HandleFunc("/api/presets/list", a.apiPresetList)

	// Client event logs
	mux.HandleFunc("/api/log", a.apiLog)

	// Logs
	mux.Handle("/ws/logs", websocket.Handler(a.wsLogs))

	// Proxy to preview (optional)
	mux.HandleFunc("/p/", a.handleProxy)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		a.logf("UI listen error: %v", err)
		return
	}
	a.uiLn = ln
	a.uiPort = ln.Addr().(*net.TCPAddr).Port

	a.uiSrv = &http.Server{
		Handler:           a.logMiddleware(mux),
		ReadHeaderTimeout: readHeaderTO,
	}
	a.logf("UI http://127.0.0.1:%d/", a.uiPort)

	go func() {
		if err := a.uiSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
			a.logf("UI serve error: %v", err)
		}
	}()
}

func (a *App) serveIndex(w http.ResponseWriter, r *http.Request) {
	f, err := staticFS.Open("static/index.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	io.Copy(w, f)
}

func (a *App) serveStatic(w http.ResponseWriter, r *http.Request) {
	http.FileServer(http.FS(staticFS)).ServeHTTP(w, r)
}

func (a *App) handleProxy(w http.ResponseWriter, r *http.Request) {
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

// ---------- API ----------

func (a *App) apiStatus(w http.ResponseWriter, r *http.Request) {
	a.logf("UI(http): Status requested")
	writeJSON(w, 200, a.buildStatus())
}

func (a *App) apiStart(w http.ResponseWriter, r *http.Request) {
	var req Config
	_ = json.NewDecoder(r.Body).Decode(&req)
	a.logf("UI(http): Start clicked with cfg=%s", cfgSummary(req))
	if req.Mode != "" {
		a.mergeConfig(req)
	}
	go a.handleStart(a.cfg)
	writeJSON(w, 202, map[string]string{"status": "starting"})
}

func (a *App) apiPause(w http.ResponseWriter, r *http.Request) {
	a.logf("UI(http): Pause clicked")
	go a.handlePause()
	writeJSON(w, 200, map[string]string{"status": "pausing"})
}

func (a *App) apiStop(w http.ResponseWriter, r *http.Request) {
	a.logf("UI(http): Stop clicked")
	go a.handleStop()
	writeJSON(w, 200, map[string]string{"status": "stopping"})
}

func (a *App) apiQuit(w http.ResponseWriter, r *http.Request) {
	a.logf("UI(http): Quit clicked")
	go func() {
		time.Sleep(250 * time.Millisecond)
		a.shutdown()
	}()
	writeJSON(w, 200, map[string]string{"status": "quitting"})
}

// client-side event log sink (button presses, field changes)
func (a *App) apiLog(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Event string      `json:"event"`
		Data  interface{} `json:"data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err == nil {
		b, _ := json.Marshal(p.Data)
		a.logf("UI(client): %s %s", p.Event, string(b))
	}
	writeJSON(w, 200, map[string]string{"ok": "1"})
}

// Presets
func (a *App) apiPresetSave(w http.ResponseWriter, r *http.Request) {
	var p struct {
		Name string `json:"name"`
		Config
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil || strings.TrimSpace(p.Name) == "" {
		writeJSON(w, 400, map[string]string{"error": "invalid payload"})
		return
	}
	a.logf("UI(http): Save preset name=%q cfg=%s", p.Name, cfgSummary(p.Config))
	if err := savePreset(p.Name, p.Config); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"status": "saved"})
}

func (a *App) apiPresetList(w http.ResponseWriter, r *http.Request) {
	a.logf("UI(http): List presets")
	m, err := loadPresets()
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, m)
}

// ---------- Streaming control ----------

func (a *App) handleStart(cfg Config) {
	a.mu.Lock()
	defer a.mu.Unlock()

	// Start MediaMTX if needed
	if a.mtxCmd == nil || !a.procAlive(a.mtxCmd) {
		if err := a.startMediaMTX(); err != nil {
			a.lastError = err.Error()
			a.logf("MediaMTX error: %v", err)
			return
		}
	}

	// Restart pipeline
	a.killFFmpegLocked()
	a.killAudioShimLocked()

	// Start AudioShim if selected
	if strings.EqualFold(cfg.AudioSource, "audioshim") {
		if err := a.startAudioShim(); err != nil {
			a.lastError = "AudioShim: " + err.Error()
			a.logf("AudioShim error: %v", err)
		}
	}

	// Resolve encoder with auto-fallback
	enc := a.resolveEncoder(cfg.Codec)

	args, err := a.buildFFmpegArgs(cfg, false, enc)
	if err != nil {
		a.lastError = err.Error()
		a.logf("ffmpeg args: %v", err)
		return
	}
	a.logf("[ffmpeg] launching encoder=%s args: %s %s", enc, a.ffmpegPath, strings.Join(args, " "))
	cmd := exec.Command(a.ffmpegPath, args...)
	a.ffCmd = attachLogs(cmd, a)
	if err := cmd.Start(); err != nil {
		a.lastError = "ffmpeg: " + err.Error()
		a.logf("ffmpeg start: %v", err)
		return
	}
	a.state = StateLive
	a.lastError = ""
}

func (a *App) handlePause() {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.mtxCmd == nil || !a.procAlive(a.mtxCmd) {
		if err := a.startMediaMTX(); err != nil {
			a.lastError = err.Error()
			a.logf("MediaMTX error: %v", err)
			return
		}
	}

	a.killFFmpegLocked()
	a.killAudioShimLocked()

	// Resolve encoder for pause (still encodes black frames)
	enc := a.resolveEncoder(a.cfg.Codec)

	args, err := a.buildFFmpegArgs(a.cfg, true /*paused*/, enc)
	if err != nil {
		a.lastError = err.Error()
		a.logf("ffmpeg args: %v", err)
		return
	}
	a.logf("[ffmpeg] launching (paused) encoder=%s args: %s %s", enc, a.ffmpegPath, strings.Join(args, " "))
	cmd := exec.Command(a.ffmpegPath, args...)
	a.ffCmd = attachLogs(cmd, a)
	if err := cmd.Start(); err != nil {
		a.lastError = "ffmpeg: " + err.Error()
		a.logf("ffmpeg start: %v", err)
		return
	}
	a.state = StatePaused
	a.lastError = ""
}

func (a *App) handleStop() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.killFFmpegLocked()
	a.killAudioShimLocked()
	a.state = StateIdle
	a.lastError = ""
	// Keep MediaMTX running for quick re-start & preview
}

func (a *App) shutdown() {
	a.mu.Lock()
	defer a.mu.Unlock()

	if a.uiSrv != nil {
		_ = a.uiSrv.Close()
	}
	if a.uiLn != nil {
		_ = a.uiLn.Close()
	}
	a.killFFmpegLocked()
	a.killAudioShimLocked()
	if a.mtxCmd != nil {
		_ = killProcess(a.mtxCmd)
	}

	// cleanup extracted tools
	if a.runDir != "" {
		_ = os.RemoveAll(a.runDir)
	}
	os.Exit(0)
}

// ---------- Tool runners ----------

func (a *App) startMediaMTX() error {
	env := os.Environ()
	add := func(k, v string) { env = append(env, k+"="+v) }
	add("MTX_RTSP", "yes")
	add("MTX_RTSPADDRESS", fmt.Sprintf(":%d", rtspPort))
	add("MTX_HLS", "yes")
	add("MTX_HLSADDRESS", fmt.Sprintf(":%d", hlsPort))
	add("MTX_HLSVARIANT", "lowLatency")
	add("MTX_HLSPARTDURATION", "200ms")
	add("MTX_HLSSEGMENTDURATION", "1s")
	add("MTX_HLSSEGMENTCOUNT", "8")
	add("MTX_RTMP", "no")
	add("MTX_SRT", "no")
	add("MTX_WEBRTC", "no")

	cmd := exec.Command(a.mediamtxPath)
	cmd.Env = env
	a.mtxCmd = attachLogs(cmd, a)
	if err := cmd.Start(); err != nil {
		return err
	}
	a.logf("MediaMTX pid=%d (LL-HLS :%d)", cmd.Process.Pid, hlsPort)

	// wait briefly for HLS
	deadline := time.Now().Add(12 * time.Second)
	ok := false
	for time.Now().Before(deadline) {
		if resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/", hlsPort)); err == nil {
			resp.Body.Close()
			ok = true
			break
		}
		time.Sleep(300 * time.Millisecond)
	}
	if !ok {
		a.logf("HLS not ready yet (continuing)")
	}
	return nil
}

func (a *App) startAudioShim() error {
	if a.audioshimPath == "" {
		return errors.New("audioshim not found")
	}
	cmd := exec.Command(a.audioshimPath,
		"--pipe", audioPipePath,
		"--rate", "48000",
		"--channels", "2",
		"--exclude", "Discord",
	)
	a.ashimCmd = attachLogs(cmd, a)
	return cmd.Start()
}

// ---------- Encoder selection & ffmpeg args ----------

// resolveEncoder picks a concrete encoder name and auto-fallbacks to SW if HW unavailable.
func (a *App) resolveEncoder(codec string) string {
	want := strings.ToLower(strings.TrimSpace(codec))
	var hw, sw string
	switch want {
	case "h264", "":
		hw, sw = "h264_nvenc", "libx264"
	case "hevc":
		hw, sw = "hevc_nvenc", "libx265"
	case "av1":
		hw, sw = "av1_nvenc", "libaom-av1"
	default:
		hw, sw = "h264_nvenc", "libx264"
	}
	if a.encoderAvailable(hw) {
		return hw
	}
	a.logf("Encoder %s not available; falling back to %s", hw, sw)
	return sw
}

// encoderAvailable does a tiny self-test encode to NULL. Timeout ~2s.
func (a *App) encoderAvailable(enc string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// 1 frame 16x16 black through the encoder to null muxer.
	args := []string{
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "color=c=black:s=16x16",
		"-frames:v", "1",
		"-c:v", enc,
		"-f", "null", "-",
	}
	cmd := exec.CommandContext(ctx, a.ffmpegPath, args...)
	if err := cmd.Run(); err != nil {
		return false
	}
	return true
}

func (a *App) buildFFmpegArgs(cfg Config, paused bool, encoder string) ([]string, error) {
	dst := fmt.Sprintf("rtsp://127.0.0.1:%d/%s?rtsptransport=tcp", rtspPort, hlsPath)

	// GOP ≈ 2s
	g := cfg.FPS * 2
	if g <= 0 {
		g = 60
	}

	enc := []string{
		"-c:v", encoder,
		"-preset", "p5",
		"-tune", "ll",
		"-rc", "vbr",
		"-b:v", cfg.VideoBit,
		"-maxrate", cfg.VideoBit,
		"-bufsize", cfg.VideoBit,
		"-g", fmt.Sprint(g),
		"-bf", "0",
		"-pix_fmt", "yuv420p",
		"-r", fmt.Sprint(cfg.FPS),
		"-s", cfg.Res,
	}

	audio := []string{"-c:a", "aac", "-b:a", cfg.AudioBit, "-ar", "48000"}

	var in []string

	if paused {
		in = append(in,
			"-f", "lavfi", "-r", fmt.Sprint(cfg.FPS), "-i", "color=black:s="+cfg.Res,
			"-f", "lavfi", "-i", "anullsrc=r=48000:cl=stereo",
			"-shortest",
		)
	} else {
		switch strings.ToLower(cfg.Mode) {
		case "file":
			if strings.TrimSpace(cfg.InputFile) == "" {
				return nil, errors.New("input file required (file mode)")
			}
			in = append(in, "-re", "-stream_loop", "-1", "-i", cfg.InputFile)

		case "desktop":
			in = append(in,
				"-f", "gdigrab",
				"-framerate", fmt.Sprint(cfg.FPS),
				"-video_size", cfg.Res,
				"-i", "desktop",
			)

		case "window":
			title := strings.TrimSpace(cfg.WinTitle)
			if title == "" {
				return nil, errors.New("window title required (window mode)")
			}
			in = append(in,
				"-f", "gdigrab",
				"-framerate", fmt.Sprint(cfg.FPS),
				"-video_size", cfg.Res,
				"-i", "title="+title,
			)

		default:
			return nil, fmt.Errorf("unknown mode: %s", cfg.Mode)
		}

		switch strings.ToLower(cfg.AudioSource) {
		case "audioshim":
			in = append(in, "-f", "s16le", "-ac", "2", "-ar", "48000", "-i", audioPipePath)
		case "mic":
			dev := strings.TrimSpace(cfg.MicDevice)
			if dev != "" {
				in = append(in, "-f", "dshow", "-i", "audio="+dev)
			}
		case "none":
			// no audio
		default:
			in = append(in, "-f", "s16le", "-ac", "2", "-ar", "48000", "-i", audioPipePath)
		}
	}

	args := append([]string{}, in...)
	args = append(args, enc...)

	if paused {
		args = append(args, "-map", "0:v:0", "-map", "1:a:0")
		args = append(args, audio...)
	} else {
		hasAudio := strings.EqualFold(cfg.AudioSource, "audioshim") || strings.EqualFold(cfg.AudioSource, "mic")
		if hasAudio {
			args = append(args, "-map", "0:v:0", "-map", "1:a:0")
			args = append(args, audio...)
		} else {
			args = append(args, "-an")
		}
	}

	args = append(args, "-f", "rtsp", dst)
	return args, nil
}

// ---------- Status & helpers ----------

func (a *App) buildStatus() Status {
	a.mu.Lock()
	defer a.mu.Unlock()
	st := Status{
		State:     a.state,
		Error:     a.lastError,
		MtxOnline: a.mtxCmd != nil && a.procAlive(a.mtxCmd),
		Preview:   fmt.Sprintf("http://127.0.0.1:%d/%s/index.m3u8", hlsPort, hlsPath),
		Config:    a.cfg,
	}
	if a.ffCmd != nil && a.procAlive(a.ffCmd) {
		st.FFmpegPID = a.ffCmd.Process.Pid
	}
	if a.ashimCmd != nil && a.procAlive(a.ashimCmd) {
		st.AudioPID = a.ashimCmd.Process.Pid
	}
	return st
}

func cfgSummary(c Config) string {
	return fmt.Sprintf("{mode:%s file:%q title:%q codec:%s %s@%dfps vbit:%s asrc:%s mic:%q abit:%s profile:%q}",
		c.Mode, c.InputFile, c.WinTitle, c.Codec, c.Res, c.FPS, c.VideoBit, c.AudioSource, c.MicDevice, c.AudioBit, c.Profile)
}

func (a *App) mergeConfig(in Config) {
	if in.Mode != "" {
		a.cfg.Mode = in.Mode
	}
	if in.InputFile != "" {
		a.cfg.InputFile = in.InputFile
	}
	if in.WinTitle != "" {
		a.cfg.WinTitle = in.WinTitle
	}
	if in.Codec != "" {
		a.cfg.Codec = in.Codec
	}
	if in.Res != "" {
		a.cfg.Res = in.Res
	}
	if in.FPS > 0 {
		a.cfg.FPS = in.FPS
	}
	if in.VideoBit != "" {
		a.cfg.VideoBit = in.VideoBit
	}
	if in.AudioSource != "" {
		a.cfg.AudioSource = in.AudioSource
	}
	if in.MicDevice != "" {
		a.cfg.MicDevice = in.MicDevice
	}
	if in.AudioBit != "" {
		a.cfg.AudioBit = in.AudioBit
	}
	if in.Profile != "" {
		a.cfg.Profile = in.Profile
	}
}

func (a *App) procAlive(cmd *exec.Cmd) bool {
	if cmd == nil || cmd.Process == nil {
		return false
	}
	return cmd.ProcessState == nil
}

func (a *App) killFFmpegLocked() {
	if a.ffCmd != nil {
		_ = killProcess(a.ffCmd)
		a.ffCmd = nil
	}
}

func (a *App) killAudioShimLocked() {
	if a.ashimCmd != nil {
		_ = killProcess(a.ashimCmd)
		a.ashimCmd = nil
	}
}

func killProcess(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	_ = cmd.Process.Kill()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(killGrace):
	}
	return nil
}

func (a *App) openBrowser(url string) {
	switch runtime.GOOS {
	case "windows":
		_ = exec.Command("rundll32", "url.dll,FileProtocolHandler", url).Start()
	case "darwin":
		_ = exec.Command("open", url).Start()
	default:
		_ = exec.Command("xdg-open", url).Start()
	}
}

// ---------- Logs ----------

func (a *App) logMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a.logf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}

func attachLogs(cmd *exec.Cmd, a *App) *exec.Cmd {
	stdout, _ := cmd.StdoutPipe()
	stderr, _ := cmd.StderrPipe()
	go pipeLogs(stdout, "[out] ", a)
	go pipeLogs(stderr, "[err] ", a)
	return cmd
}

func pipeLogs(r io.Reader, pfx string, a *App) {
	buf := make([]byte, 4096)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			a.logf("%s%s", pfx, strings.TrimRight(string(buf[:n]), "\n"))
		}
		if err != nil {
			return
		}
	}
}

func (a *App) wsLogs(ws *websocket.Conn) {
	a.logMu.Lock()
	if a.clients == nil {
		a.clients = make(map[*websocket.Conn]struct{})
	}
	a.clients[ws] = struct{}{}
	a.logMu.Unlock()

	io.Copy(io.Discard, ws)

	a.logMu.Lock()
	delete(a.clients, ws)
	a.logMu.Unlock()
}

func (a *App) logf(format string, args ...any) {
	msg := time.Now().Format("15:04:05 ") + fmt.Sprintf(format, args...)
	_, _ = fmt.Fprintln(os.Stderr, msg)
	a.logBroadcast(msg)
}

func (a *App) logBroadcast(msg string) {
	a.logMu.Lock()
	defer a.logMu.Unlock()
	for ws := range a.clients {
		_ = websocket.Message.Send(ws, msg)
	}
}

// ---------- Presets (on-demand only) ----------

func presetsPath() (string, error) {
	appdata := os.Getenv("APPDATA")
	if appdata == "" {
		return "", errors.New("APPDATA not found")
	}
	dir := filepath.Join(appdata, "Tstream", "streamer")
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
	}
	return filepath.Join(dir, "profiles.json"), nil
}

func savePreset(name string, cfg Config) error {
	path, err := presetsPath()
	if err != nil {
		return err
	}
	m, _ := loadPresets()
	if m == nil {
		m = map[string]Config{}
	}
	m[name] = cfg
	b, _ := json.MarshalIndent(m, "", "  ")
	return os.WriteFile(path, b, 0o644)
}

func loadPresets() (map[string]Config, error) {
	path, err := presetsPath()
	if err != nil {
		return nil, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return map[string]Config{}, nil
		}
		return nil, err
	}
	var m map[string]Config
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// ---------- JSON helper ----------

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
