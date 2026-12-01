package stream

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"stream-to-iptv/internal/db"
	"stream-to-iptv/internal/models"
	"stream-to-iptv/internal/repository"

	"github.com/sirupsen/logrus"
)

// ResolveFFmpegBinary dynamically finds the direct FFmpeg binary executable without hardcoded machine paths.
// Resolution order:
// 1. App configuration setting ("ffmpeg_path") in database
// 2. Environment variables ("FFMPEG_PATH" or "FFMPEG_BIN")
// 3. System PATH lookup (exec.LookPath)
// 4. Dynamic unwrapping of Windows package manager shims/symlinks (Scoop, Chocolatey, WinGet)
// 5. Fallback to "ffmpeg"
func (m *Manager) ResolveFFmpegBinary() string {
	if m != nil && m.repo != nil {
		if customPath, err := m.repo.GetSetting("ffmpeg_path", ""); err == nil && strings.TrimSpace(customPath) != "" {
			customPath = strings.TrimSpace(customPath)
			if fileExistsAndExec(customPath) {
				return customPath
			}
		}
	}

	return ResolveSystemFFmpeg()
}

// ResolveSystemFFmpeg discovers the true FFmpeg executable on the system without hardcoded paths.
func ResolveSystemFFmpeg() string {
	// 1. Check environment variables
	for _, envKey := range []string{"FFMPEG_PATH", "FFMPEG_BIN"} {
		if val := strings.TrimSpace(os.Getenv(envKey)); val != "" {
			if fileExistsAndExec(val) {
				return val
			}
		}
	}

	// 2. Lookup in system PATH
	candidate, err := exec.LookPath("ffmpeg")
	if err != nil && runtime.GOOS == "windows" {
		candidate, err = exec.LookPath("ffmpeg.exe")
	}

	if err == nil && candidate != "" {
		// Unwrap symlinks / junctions
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil && resolved != "" {
			candidate = resolved
		}

		// On Windows, dynamically unwrap shims from package managers (Scoop, Chocolatey, WinGet)
		if runtime.GOOS == "windows" {
			if realBin := unwrapWindowsShim(candidate); realBin != "" {
				return realBin
			}
		}
		return candidate
	}

	// 3. Common system fallbacks if not found on PATH
	if runtime.GOOS != "windows" {
		for _, fallback := range []string{"/usr/bin/ffmpeg", "/usr/local/bin/ffmpeg", "/opt/homebrew/bin/ffmpeg"} {
			if fileExistsAndExec(fallback) {
				return fallback
			}
		}
	}

	return "ffmpeg"
}

// ResolveFFprobeBinary discovers the matching ffprobe binary alongside FFmpeg or on PATH.
func (m *Manager) ResolveFFprobeBinary() string {
	ffmpegBin := m.ResolveFFmpegBinary()
	probeName := "ffprobe"
	if runtime.GOOS == "windows" {
		probeName = "ffprobe.exe"
	}
	if ffmpegBin != "" && ffmpegBin != "ffmpeg" && ffmpegBin != "ffmpeg.exe" {
		sibling := filepath.Join(filepath.Dir(ffmpegBin), probeName)
		if fileExistsAndExec(sibling) {
			return sibling
		}
	}
	if candidate, err := exec.LookPath(probeName); err == nil && candidate != "" {
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil && resolved != "" {
			candidate = resolved
		}
		if runtime.GOOS == "windows" {
			if realBin := unwrapWindowsShimFor(candidate, "ffprobe.exe"); realBin != "" {
				return realBin
			}
		}
		return candidate
	}
	return "ffprobe"
}

var bareIPv4PortPattern = regexp.MustCompile(`^\d{1,3}(?:\.\d{1,3}){3}:\d+(?:[/?].*)?$`)

// NormalizeMediaURL sanitizes common user entry typos in stream URLs and validates incomplete schemes.
func NormalizeMediaURL(raw string) (string, error) {
	u := strings.TrimSpace(raw)
	if u == "" {
		return "", fmt.Errorf("media URL is required")
	}

	lower := strings.ToLower(u)
	switch lower {
	case "udp", "udp:", "udp://", "http", "http:", "http://", "https", "https:", "https://",
		"rtsp", "rtsp:", "rtsp://", "rtmp", "rtmp:", "rtmp://", "srt", "srt:", "srt://":
		return "", fmt.Errorf("incomplete media URL %q: missing host and port", u)
	}

	// Fix common typo "udp:.//239.x.x.x:port" -> "udp://239.x.x.x:port"
	if strings.HasPrefix(lower, "udp:.//") {
		u = "udp://" + strings.TrimLeft(u[len("udp:.//"):], "/")
	} else if strings.HasPrefix(lower, "udp:") && !strings.HasPrefix(lower, "udp://") {
		// Fix missing slashes or extra colons "udp:239.x.x.x:port" / "udp:://239..." -> "udp://239.x.x.x:port"
		u = "udp://" + strings.TrimLeft(u[len("udp:"):], ":/")
	} else if bareIPv4PortPattern.MatchString(u) {
		// Fix bare multicast/unicast address "239.x.x.x:5555" -> "udp://239.x.x.x:5555"
		u = "udp://" + u
	}

	// Validate host presence for network scheme URLs after normalization
	lowerNorm := strings.ToLower(u)
	for _, scheme := range []string{"udp://", "http://", "https://", "rtsp://", "rtmp://", "srt://"} {
		if strings.HasPrefix(lowerNorm, scheme) {
			parsed, err := url.Parse(u)
			if err != nil || strings.TrimSpace(parsed.Hostname()) == "" {
				return "", fmt.Errorf("incomplete media URL %q: missing host", raw)
			}
			break
		}
	}

	return u, nil
}

func fileExistsAndExec(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return true
}

func unwrapWindowsShim(candidate string) string {
	return unwrapWindowsShimFor(candidate, "ffmpeg.exe")
}

// unwrapWindowsShimFor inspects whether candidate is a known Windows shim (Scoop, Chocolatey)
// and dynamically resolves the real binary target without hardcoding paths.
func unwrapWindowsShimFor(candidate string, targetExe string) string {
	dir := filepath.Dir(candidate)

	// A. Check for Scoop shim (.shim text file next to .exe)
	baseName := strings.TrimSuffix(filepath.Base(candidate), filepath.Ext(candidate))
	shimFile := filepath.Join(dir, baseName+".shim")
	if data, err := os.ReadFile(shimFile); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(strings.ToLower(line), "path") && strings.Contains(line, "=") {
				parts := strings.SplitN(line, "=", 2)
				if len(parts) == 2 {
					target := strings.Trim(strings.TrimSpace(parts[1]), `"'`)
					if fileExistsAndExec(target) {
						return target
					}
				}
			}
		}
	}

	// B. Check for Chocolatey shim
	// In Chocolatey, shims reside in <ChocoRoot>\bin. The real package binaries reside in
	// <ChocoRoot>\lib\ffmpeg\tools\**\ffmpeg.exe.
	var chocoRoots []string
	if envRoot := os.Getenv("ChocolateyInstall"); envRoot != "" {
		chocoRoots = append(chocoRoots, envRoot)
	}
	if strings.EqualFold(filepath.Base(dir), "bin") {
		chocoRoots = append(chocoRoots, filepath.Dir(dir))
	}

	for _, chocoRoot := range chocoRoots {
		pkgDir := filepath.Join(chocoRoot, "lib", "ffmpeg")
		if info, err := os.Stat(pkgDir); err == nil && info.IsDir() {
			var realBin string
			_ = filepath.WalkDir(pkgDir, func(path string, d os.DirEntry, err error) error {
				if err != nil {
					return nil
				}
				if !d.IsDir() && strings.EqualFold(d.Name(), targetExe) {
					realBin = path
					return filepath.SkipAll
				}
				return nil
			})
			if realBin != "" && fileExistsAndExec(realBin) {
				return realBin
			}
		}
	}

	return ""
}

// killProcessTree terminates the given PID and all its descendant processes.
func killProcessTree(pid int) {
	if pid <= 0 {
		return
	}
	if runtime.GOOS == "windows" {
		_ = exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
	} else {
		_ = exec.Command("kill", "-9", strconv.Itoa(pid)).Run()
	}
}

// killStreamProcessesBySlug cleans up any lingering ffmpeg processes operating on the stream's slug
func killStreamProcessesBySlug(slug string) {
	if slug == "" {
		return
	}
	if runtime.GOOS == "windows" {
		pattern := fmt.Sprintf("*%s*", slug)
		_ = exec.Command("powershell", "-NoProfile", "-Command", fmt.Sprintf(
			`Get-CimInstance Win32_Process -Filter "Name LIKE 'ffmpeg%%'" | Where-Object { $_.CommandLine -like '%s' } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force -ErrorAction SilentlyContinue }`,
			pattern,
		)).Run()
	} else {
		_ = exec.Command("pkill", "-f", fmt.Sprintf("ffmpeg.*%s", slug)).Run()
	}
}

type ProcessState struct {
	StreamID        string
	Slug            string
	Pid             int
	Status          string // idle, starting, running, error, stopped
	ErrorMessage    string
	VideoCodec      string
	AudioCodec      string
	Resolution      string
	StartedAt       time.Time
	LastActivity    time.Time
	ErrorStartedAt  time.Time
	ColdStarting    bool
	TransitionUntil time.Time
	BumperNextSeq   int
	LiveSeqOffset   int
	generation      uint64
	loopDone        chan struct{}
	CancelFunc      context.CancelFunc
	Logs            []models.StreamLogEntry
	mu              sync.RWMutex
}

type StreamRuntimeInfo struct {
	Status       string
	ErrorMessage string
	VideoCodec   string
	AudioCodec   string
	Resolution   string
}

func (ps *ProcessState) AddLog(msg string) {
	ps.mu.Lock()
	defer ps.mu.Unlock()

	// Keep max 500 entries
	if len(ps.Logs) >= 500 {
		ps.Logs = ps.Logs[1:]
	}
	ps.Logs = append(ps.Logs, models.StreamLogEntry{
		Timestamp: time.Now(),
		Message:   strings.TrimSpace(msg),
	})
}

func (ps *ProcessState) GetLogs() []models.StreamLogEntry {
	ps.mu.RLock()
	defer ps.mu.RUnlock()
	res := make([]models.StreamLogEntry, len(ps.Logs))
	copy(res, ps.Logs)
	return res
}

type Manager struct {
	repo      *repository.Repository
	processes map[string]*ProcessState
	mu        sync.RWMutex
	stopChan  chan struct{}
}

var GlobalManager *Manager

func NewManager(repo *repository.Repository) *Manager {
	m := &Manager{
		repo:      repo,
		processes: make(map[string]*ProcessState),
		stopChan:  make(chan struct{}),
	}
	GlobalManager = m
	go m.idleSweeper()
	return m
}

func (m *Manager) getOrCreateState(stream *models.Stream) *ProcessState {
	m.mu.Lock()
	defer m.mu.Unlock()

	state, exists := m.processes[stream.Slug]
	if !exists {
		state = &ProcessState{
			StreamID:     stream.ID,
			Slug:         stream.Slug,
			Status:       "idle",
			LastActivity: time.Now(),
			Logs:         make([]models.StreamLogEntry, 0, 100),
		}
		m.processes[stream.Slug] = state
	}
	return state
}

func (m *Manager) GetStreamStatus(slug string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if state, ok := m.processes[slug]; ok {
		state.mu.RLock()
		defer state.mu.RUnlock()
		return state.Status
	}
	return "idle"
}

func (m *Manager) GetStreamErrorMessage(slug string) string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if state, ok := m.processes[slug]; ok {
		state.mu.RLock()
		defer state.mu.RUnlock()
		return state.ErrorMessage
	}
	return ""
}

func (m *Manager) GetStreamState(slug string) (status string, errMsg string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if state, ok := m.processes[slug]; ok {
		state.mu.RLock()
		defer state.mu.RUnlock()
		return state.Status, state.ErrorMessage
	}
	return "idle", ""
}

func (m *Manager) GetStreamMediaInfo(slug string) (videoCodec, audioCodec, resolution string) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if state, ok := m.processes[slug]; ok {
		state.mu.RLock()
		defer state.mu.RUnlock()
		return state.VideoCodec, state.AudioCodec, state.Resolution
	}
	return "", "", ""
}

func (m *Manager) GetStreamRuntimeInfo(slug string) StreamRuntimeInfo {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if state, ok := m.processes[slug]; ok {
		state.mu.RLock()
		defer state.mu.RUnlock()
		return StreamRuntimeInfo{
			Status:       state.Status,
			ErrorMessage: state.ErrorMessage,
			VideoCodec:   state.VideoCodec,
			AudioCodec:   state.AudioCodec,
			Resolution:   state.Resolution,
		}
	}
	return StreamRuntimeInfo{Status: "idle"}
}

func (m *Manager) GetLiveSeqOffset(slug string) int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if state, ok := m.processes[slug]; ok {
		state.mu.RLock()
		defer state.mu.RUnlock()
		return state.LiveSeqOffset
	}
	return 0
}

func (m *Manager) GetStreamLogs(slug string) []models.StreamLogEntry {
	m.mu.RLock()
	state, ok := m.processes[slug]
	m.mu.RUnlock()
	if ok {
		return state.GetLogs()
	}
	return nil
}

// Touch is called whenever an IPTV player requests a playlist or TS segment.
// It atomically claims the "starting" status and sets ColdStarting before spawning
// the FFmpeg goroutine, ensuring no two goroutines ever start for the same stream.
func (m *Manager) Touch(slug string) {
	m.mu.RLock()
	state, exists := m.processes[slug]
	m.mu.RUnlock()

	if exists {
		state.mu.Lock()
		state.LastActivity = time.Now()
		status := state.Status
		errorStarted := state.ErrorStartedAt
		state.mu.Unlock()

		if status == "running" || status == "starting" {
			return
		}
		if status == "error" {
			// Do not thrash on every rapid HTTP poll during error state.
			// Allow Auto-Recovery or manual restart to handle it, or retry after threshold.
			timeoutSec := 30
			if st, err := m.repo.GetStreamBySlug(slug); err == nil && st.RecoverTimeoutSec > 0 {
				timeoutSec = st.RecoverTimeoutSec
			}
			if time.Since(errorStarted) < time.Duration(timeoutSec)*time.Second {
				return
			}
		}
	}

	// Stream is not currently active, fetch definition and start if enabled
	stream, err := m.repo.GetStreamBySlug(slug)
	if err != nil || !stream.Enabled {
		return
	}

	state = m.getOrCreateState(stream)
	state.mu.Lock()
	state.LastActivity = time.Now()
	if state.Status == "running" || state.Status == "starting" {
		state.mu.Unlock()
		return
	}
	// Claim the starting slot atomically. Setting ColdStarting=true here means
	// IsStreamReady will correctly open a discontinuity window even if StartStream
	// bails out because another goroutine already set status="starting".
	state.Status = "starting"
	state.ColdStarting = true
	state.TransitionUntil = time.Time{}
	state.BumperNextSeq = 0
	state.LiveSeqOffset = 0
	state.mu.Unlock()

	go m.StartStream(stream)
}

// StartStream initializes and launches FFmpeg for the given stream.
// It guarantees at most one active runFFmpegLoop goroutine owns this stream at a time.
func (m *Manager) StartStream(stream *models.Stream) error {
	state := m.getOrCreateState(stream)

	state.mu.Lock()
	// Guard: if a loop goroutine is already actively starting/running this stream, do not spawn a duplicate.
	if state.loopDone != nil && (state.Status == "running" || state.Status == "starting") {
		state.mu.Unlock()
		return nil
	}
	// If a previous loop is still winding down (e.g. sleeping in always_on backoff), cancel and wait briefly.
	if state.loopDone != nil {
		prevCancel := state.CancelFunc
		prevDone := state.loopDone
		state.generation++
		state.CancelFunc = nil
		state.mu.Unlock()
		if prevCancel != nil {
			prevCancel()
		}
		select {
		case <-prevDone:
		case <-time.After(3 * time.Second):
		}
		state.mu.Lock()
		if state.loopDone != nil && (state.Status == "running" || state.Status == "starting") {
			state.mu.Unlock()
			return nil
		}
	}

	state.generation++
	myGen := state.generation
	done := make(chan struct{})
	state.loopDone = done
	state.Status = "starting"
	state.StartedAt = time.Now()
	state.LastActivity = time.Now()
	state.ColdStarting = true
	state.TransitionUntil = time.Time{}
	state.BumperNextSeq = 0
	state.LiveSeqOffset = 0
	state.ErrorStartedAt = time.Time{}
	state.ErrorMessage = ""
	state.VideoCodec = ""
	state.AudioCodec = ""
	state.Resolution = ""

	ctx, cancel := context.WithCancel(context.Background())
	state.CancelFunc = cancel
	state.mu.Unlock()

	state.AddLog(fmt.Sprintf("Preparing FFmpeg for stream: %s (%s)", stream.Name, stream.Slug))

	streamDir := filepath.Join(db.GetStreamsDir(), stream.Slug)
	m.cleanupStreamDir(stream.Slug)
	if err := os.MkdirAll(streamDir, 0755); err != nil {
		errMsg := fmt.Sprintf("Failed to create stream folder: %v", err)
		state.mu.Lock()
		if state.generation == myGen {
			state.Status = "error"
			state.ErrorMessage = errMsg
			state.CancelFunc = nil
			state.loopDone = nil
		}
		state.mu.Unlock()
		cancel()
		close(done)
		state.AddLog("ERROR: " + errMsg)
		return err
	}

	go m.runFFmpegLoop(ctx, stream, state, streamDir, myGen, done)
	return nil
}

func (m *Manager) StopStream(slug string) {
	m.mu.RLock()
	state, exists := m.processes[slug]
	m.mu.RUnlock()

	if !exists {
		return
	}

	state.mu.Lock()
	pid := state.Pid
	cancel := state.CancelFunc
	done := state.loopDone
	state.generation++
	state.CancelFunc = nil
	state.Pid = 0
	state.Status = "stopped"
	state.ErrorStartedAt = time.Time{}
	state.ErrorMessage = ""
	state.VideoCodec = ""
	state.AudioCodec = ""
	state.Resolution = ""
	state.ColdStarting = false
	state.TransitionUntil = time.Time{}
	state.BumperNextSeq = 0
	state.LiveSeqOffset = 0
	state.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if pid > 0 {
		killProcessTree(pid)
	}
	killStreamProcessesBySlug(slug)

	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
		state.mu.Lock()
		if state.loopDone == done {
			state.loopDone = nil
		}
		state.mu.Unlock()
	}

	state.AddLog("Stream stopped by user/system")
	m.cleanupStreamDir(slug)
}

func (m *Manager) cleanupStreamDir(slug string) {
	streamDir := filepath.Join(db.GetStreamsDir(), slug)
	// Give the operating system a moment to release file handles after killing FFmpeg, with retry
	for attempt := 0; attempt < 3; attempt++ {
		entries, err := os.ReadDir(streamDir)
		if err != nil {
			return
		}
		if len(entries) == 0 {
			return
		}
		allRemoved := true
		for _, entry := range entries {
			if !entry.IsDir() {
				target := filepath.Join(streamDir, entry.Name())
				if err := os.Remove(target); err != nil {
					allRemoved = false
				}
			}
		}
		if allRemoved {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
}

type ffmpegRunOptions struct {
	AnalyzeDuration string
	ProbeSize       string
	AudioMode       string // "", "index", "none"
	AudioStreamIdx  int
}

const maxCollectorLines = 250

type runLogCollector struct {
	mu    sync.Mutex
	lines []string
}

func (c *runLogCollector) Add(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.lines) >= maxCollectorLines {
		// Retain sliding tail window so exit diagnostics and late failures are never truncated
		copy(c.lines, c.lines[1:])
		c.lines[len(c.lines)-1] = line
		return
	}
	c.lines = append(c.lines, line)
}

func (c *runLogCollector) Snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	res := make([]string, len(c.lines))
	copy(res, c.lines)
	return res
}

func (m *Manager) runFFmpegLoop(ctx context.Context, stream *models.Stream, state *ProcessState, streamDir string, myGen uint64, done chan struct{}) {
	defer func() {
		state.mu.Lock()
		if state.generation == myGen {
			state.CancelFunc = nil
			state.Pid = 0
			if state.loopDone == done {
				state.loopDone = nil
			}
		}
		state.mu.Unlock()
		close(done)
	}()

	retryCount := 0
	maxRetries := 5
	probeEscalated := false
	audioFallbackApplied := false
	opts := ffmpegRunOptions{}

	for {
		state.mu.Lock()
		if state.generation != myGen {
			state.mu.Unlock()
			return
		}
		state.VideoCodec = ""
		state.AudioCodec = ""
		state.Resolution = ""
		state.mu.Unlock()

		select {
		case <-ctx.Done():
			state.mu.Lock()
			if state.generation == myGen && state.Status != "stopped" {
				state.Status = "idle"
			}
			state.mu.Unlock()
			state.AddLog("Stream process stopped")
			return
		default:
		}

		preparedURL, _, normErr := prepareInputURL(stream)
		if normErr != nil {
			errMsg := normErr.Error()
			state.mu.Lock()
			if state.generation == myGen {
				state.Status = "error"
				state.ErrorMessage = errMsg
				if state.ErrorStartedAt.IsZero() {
					state.ErrorStartedAt = time.Now()
				}
			}
			state.mu.Unlock()
			state.AddLog("ERROR: " + errMsg)
			return
		}

		args := buildFFmpegArgsWithOptions(stream, streamDir, opts)
		ffmpegBin := m.ResolveFFmpegBinary()
		state.AddLog("Executing: " + ffmpegBin + " " + strings.Join(args, " "))

		cmd := exec.CommandContext(ctx, ffmpegBin, args...)
		cmd.WaitDelay = 3 * time.Second
		cmd.Cancel = func() error {
			if cmd.Process != nil && cmd.Process.Pid > 0 {
				killProcessTree(cmd.Process.Pid)
			}
			return nil
		}

		// Capture combined output for logging
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			state.AddLog(fmt.Sprintf("Failed to pipe stdout: %v", err))
		}
		stderr, err := cmd.StderrPipe()
		if err != nil {
			state.AddLog(fmt.Sprintf("Failed to pipe stderr: %v", err))
		}

		attemptStarted := time.Now()
		if err := cmd.Start(); err != nil {
			errMsg := fmt.Sprintf("Failed to start FFmpeg: %v", err)
			state.mu.Lock()
			if state.generation == myGen {
				state.Status = "error"
				state.ErrorMessage = errMsg
				if state.ErrorStartedAt.IsZero() {
					state.ErrorStartedAt = time.Now()
				}
			}
			state.mu.Unlock()
			state.AddLog("ERROR: " + errMsg)
			return
		}

		pid := cmd.Process.Pid
		state.mu.Lock()
		if state.generation != myGen {
			state.mu.Unlock()
			killProcessTree(pid)
			return
		}
		state.Pid = pid
		state.Status = "running"
		state.ErrorStartedAt = time.Time{}
		state.mu.Unlock()

		collector := &runLogCollector{}
		var pipeWG sync.WaitGroup
		pipeWG.Add(2)
		go func() {
			defer pipeWG.Done()
			m.pipeLogs(stdout, state, collector)
		}()
		go func() {
			defer pipeWG.Done()
			m.pipeLogs(stderr, state, collector)
		}()

		// Drain pipes before Wait() per os/exec.Cmd contract so all stderr diagnostics are captured
		pipeWG.Wait()
		err = cmd.Wait()

		state.mu.Lock()
		if state.generation == myGen {
			state.Pid = 0
		}
		wasStopped := state.generation != myGen || state.Status == "stopped" || ctx.Err() != nil
		state.mu.Unlock()

		if wasStopped {
			state.mu.Lock()
			if state.generation == myGen && state.Status != "stopped" {
				state.Status = "idle"
				state.ErrorStartedAt = time.Time{}
				state.ErrorMessage = ""
			}
			state.mu.Unlock()
			state.AddLog("Stream process stopped")
			return
		}

		attemptElapsed := time.Since(attemptStarted)
		logLines := collector.Snapshot()

		// Fast adaptive fallback if Tier-1 MPTS probing or broken audio PID caused early header/probe failure
		if attemptElapsed < 20*time.Second && ctx.Err() == nil {
			if !probeEscalated && strings.TrimSpace(stream.AnalyzeDuration) == "" && strings.TrimSpace(stream.ProbeSize) == "" && hasProbeFailure(logLines) {
				probeEscalated = true
				opts.AnalyzeDuration = "5000000"
				opts.ProbeSize = "10000000"
				state.AddLog("[Adaptive Probe] Initial fast probe failed to detect full stream parameters; retrying with extended probe (5s / 10MB)...")
				m.cleanupStreamDir(stream.Slug)
				continue
			}
			if !audioFallbackApplied && hasHeaderAudioFailure(logLines) {
				excludeIdx := -1
				if opts.AudioMode == "" {
					excludeIdx = 0
				} else if opts.AudioMode == "index" {
					excludeIdx = opts.AudioStreamIdx
				}
				audioFallbackApplied = true
				if workingIdx, ok := m.probeWorkingAudioIndex(ctx, stream, preparedURL, excludeIdx); ok {
					opts.AudioMode = "index"
					opts.AudioStreamIdx = workingIdx
					state.AddLog(fmt.Sprintf("[Adaptive Audio] Default audio track lacked codec parameters; switching to audio stream index %d...", workingIdx))
				} else {
					opts.AudioMode = "none"
					state.AddLog("[Adaptive Audio] No valid audio parameters detected; retrying video-only stream...")
				}
				m.cleanupStreamDir(stream.Slug)
				continue
			}
		}

		errMsg := formatFFmpegExitError(err, logLines)
		state.mu.Lock()
		if state.generation == myGen {
			state.Status = "error"
			if state.ErrorStartedAt.IsZero() {
				state.ErrorStartedAt = time.Now()
			}
			state.ErrorMessage = errMsg
		}
		state.mu.Unlock()

		state.AddLog(errMsg)

		// Check if we should retry
		if stream.Mode == "always_on" {
			retryCount++
			if retryCount > maxRetries {
				state.AddLog(fmt.Sprintf("Max retries (%d) reached for always-on stream. Pausing...", maxRetries))
				select {
				case <-ctx.Done():
					return
				case <-time.After(30 * time.Second):
				}
				retryCount = 0
			} else {
				state.AddLog(fmt.Sprintf("Retrying always-on stream in 5 seconds (attempt %d)...", retryCount))
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
			// Reset transient fallback state between always_on reconnect cycles so temporary glitches
			// don't lock the stream into extended probe or video-only fallback permanently.
			probeEscalated = false
			audioFallbackApplied = false
			opts = ffmpegRunOptions{}
			continue
		}

		// In on-demand mode, do not endlessly loop on error; wait for next touch
		return
	}
}

func hasProbeFailure(lines []string) bool {
	for _, l := range lines {
		if strings.Contains(l, "Could not find codec parameters") ||
			strings.Contains(l, "unspecified size") ||
			strings.Contains(l, "unspecified sample format") ||
			strings.Contains(l, "sample rate not set") ||
			strings.Contains(l, "not enough frames to estimate rate") ||
			strings.Contains(l, "Consider increasing the value for the 'analyzeduration'") {
			return true
		}
	}
	return false
}

func hasHeaderAudioFailure(lines []string) bool {
	hasWriteHeader := false
	hasAudioStream := false
	for _, l := range lines {
		if strings.Contains(l, "sample rate not set") ||
			strings.Contains(l, "unspecified sample format") {
			return true
		}
		if strings.Contains(l, "Could not write header") {
			hasWriteHeader = true
		}
		if outputAudioCodecRegex.MatchString(l) || strings.Contains(l, "Audio:") {
			hasAudioStream = true
		}
	}
	return hasWriteHeader && hasAudioStream
}

func formatFFmpegExitError(err error, lines []string) string {
	for i := len(lines) - 1; i >= 0; i-- {
		l := lines[i]
		lower := strings.ToLower(l)
		switch {
		case strings.Contains(lower, "timed out") || strings.Contains(l, "Immediate exit requested"):
			return "No signal received from upstream source (UDP timed out)"
		case strings.Contains(l, "Protocol not found") || strings.Contains(l, "No such file or directory"):
			return "Invalid or unreachable media source URL"
		case strings.Contains(lower, "sample rate not set"):
			return "Audio track missing sample rate / codec parameters (exit 234)"
		case strings.Contains(l, "getaddrinfo"):
			return "Unable to resolve media source host address"
		}
	}
	if err != nil {
		return fmt.Sprintf("FFmpeg exited with error: %v", err)
	}
	return "FFmpeg process finished unexpectedly"
}

type ffprobeOutput struct {
	Programs []struct {
		ProgramID int `json:"program_id"`
		Streams   []struct {
			Index      int    `json:"index"`
			CodecType  string `json:"codec_type"`
			SampleRate string `json:"sample_rate"`
			Channels   int    `json:"channels"`
		} `json:"streams"`
	} `json:"programs"`
	Streams []struct {
		Index      int    `json:"index"`
		CodecType  string `json:"codec_type"`
		SampleRate string `json:"sample_rate"`
		Channels   int    `json:"channels"`
	} `json:"streams"`
}

func (m *Manager) probeWorkingAudioIndex(ctx context.Context, stream *models.Stream, preparedURL string, excludeIdx int) (int, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, 7*time.Second)
	defer cancel()

	ffprobeBin := m.ResolveFFprobeBinary()
	args := []string{"-v", "quiet", "-analyzeduration", "5000000", "-probesize", "10000000", "-print_format", "json", "-show_programs", "-show_streams"}
	if isUDPURL(preparedURL) {
		args = append(args, "-f", "mpegts")
	}
	args = append(args, preparedURL)
	cmd := exec.CommandContext(probeCtx, ffprobeBin, args...)
	out, err := cmd.Output()
	if err != nil || len(out) == 0 {
		return 0, false
	}

	var parsed ffprobeOutput
	if err := json.Unmarshal(out, &parsed); err != nil {
		return 0, false
	}

	programID := strings.TrimSpace(stream.ProgramID)
	if programID != "" && programID != "0" {
		pidNum, convErr := strconv.Atoi(programID)
		if convErr != nil {
			return 0, false
		}
		for _, p := range parsed.Programs {
			if p.ProgramID == pidNum {
				audioIdx := 0
				for _, s := range p.Streams {
					if s.CodecType == "audio" {
						sr, _ := strconv.Atoi(s.SampleRate)
						if audioIdx != excludeIdx && sr > 0 && s.Channels > 0 {
							return audioIdx, true
						}
						audioIdx++
					}
				}
			}
		}
		return 0, false
	}

	audioIdx := 0
	for _, s := range parsed.Streams {
		if s.CodecType == "audio" {
			sr, _ := strconv.Atoi(s.SampleRate)
			if audioIdx != excludeIdx && sr > 0 && s.Channels > 0 {
				return audioIdx, true
			}
			audioIdx++
		}
	}
	return 0, false
}

var (
	outputVideoCodecRegex = regexp.MustCompile(`Stream #\d+:\d+.*?: Video:\s*([a-zA-Z0-9_]+)`)
	outputAudioCodecRegex = regexp.MustCompile(`Stream #\d+:\d+.*?: Audio:\s*([a-zA-Z0-9_]+)`)
	outputResRegex        = regexp.MustCompile(`\b(\d{3,4}x\d{3,4})\b`)
)

func classifyFloodKey(line string) string {
	switch {
	case strings.Contains(line, "non-existing PPS"):
		return "non-existing PPS"
	case strings.Contains(line, "non-existing SPS"):
		return "non-existing SPS"
	case strings.Contains(line, "decode_slice_header error"):
		return "decode_slice_header"
	case strings.Contains(line, "no frame!"):
		return "no frame"
	case strings.Contains(line, "timestamp discontinuity"):
		return "timestamp discontinuity"
	case strings.Contains(line, "Non-monotonic DTS"):
		return "Non-monotonic DTS"
	case strings.Contains(line, "data partitioning is not implemented"):
		return "data partitioning"
	case strings.Contains(line, "out of range"):
		return "sps_id out of range"
	default:
		return ""
	}
}

func (m *Manager) pipeLogs(reader io.Reader, state *ProcessState, collector *runLogCollector) {
	if reader == nil {
		return
	}

	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
	floodCounts := make(map[string]int)
	inOutputSection := false

	for scanner.Scan() {
		rawText := scanner.Text()
		text := strings.TrimSpace(rawText)
		if text == "" {
			continue
		}

		// Filter noisy per-segment HLS open lines and progress status lines before recording
		if strings.HasPrefix(text, "[hls @") && strings.Contains(text, "Opening '") {
			continue
		}
		if strings.HasPrefix(text, "frame=") && strings.Contains(text, "bitrate=") {
			continue
		}

		// Track Output #0 section (FFmpeg indents child Metadata/Stream lines under Output #0)
		if strings.HasPrefix(text, "Output #0") {
			inOutputSection = true
		} else if !strings.HasPrefix(rawText, " ") && !strings.HasPrefix(rawText, "\t") {
			inOutputSection = false
		}

		if inOutputSection {
			if vm := outputVideoCodecRegex.FindStringSubmatch(text); len(vm) == 2 {
				codec := strings.ToLower(vm[1])
				res := ""
				if rm := outputResRegex.FindStringSubmatch(text); len(rm) == 2 {
					res = rm[1]
				}
				state.mu.Lock()
				state.VideoCodec = codec
				if res != "" {
					state.Resolution = res
				}
				state.mu.Unlock()
			} else if am := outputAudioCodecRegex.FindStringSubmatch(text); len(am) == 2 {
				codec := strings.ToLower(am[1])
				state.mu.Lock()
				state.AudioCodec = codec
				state.mu.Unlock()
			}
		}

		// Collapse repetitive high-frequency warnings so startup & error logs are preserved
		if fk := classifyFloodKey(text); fk != "" {
			floodCounts[fk]++
			count := floodCounts[fk]
			if count > 3 {
				if count%200 == 0 {
					state.AddLog(fmt.Sprintf("[Log Summary] Suppressed %d repeated '%s' warnings", count-3, fk))
				}
				continue
			}
		}

		if collector != nil {
			collector.Add(text)
		}
		state.AddLog(text)
	}

	if err := scanner.Err(); err != nil {
		state.AddLog(fmt.Sprintf("Log scanner stopped with error: %v", err))
	}
}

func hasQueryParam(rawURL, key string) bool {
	idx := strings.Index(rawURL, "?")
	if idx == -1 {
		return false
	}
	prefix := key + "="
	for _, part := range strings.Split(rawURL[idx+1:], "&") {
		if strings.HasPrefix(part, prefix) {
			return true
		}
	}
	return false
}

func isUDPURL(rawURL string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "udp://")
}

// prepareInputURL normalizes the stream source URL and appends protocol-appropriate
// FFmpeg/FFprobe input parameters (localaddr, fifo_size, buffer_size, overrun_nonfatal, timeout).
func prepareInputURL(stream *models.Stream) (preparedURL string, isUDP bool, err error) {
	input, err := NormalizeMediaURL(stream.MediaURL)
	if err != nil {
		return "", false, err
	}

	var inputParams []string
	// FFmpeg's UDP -fifo_size is measured in 188-byte TS packets (FFmpeg default: 28672 ~= 5.4 MB).
	// Defaulting to 131072 packets (~24.6 MB) absorbs burst jitter on high-bitrate MPTS muxes without
	// allocating 188 MB per stream.
	fifoSize := strings.TrimSpace(stream.FifoSize)
	if fifoSize == "" {
		fifoSize = "131072"
	}

	// 4 MB kernel UDP receive buffer avoids silent packet drops on busy shared multicast muxes.
	bufferSize := strings.TrimSpace(stream.BufferSize)
	if bufferSize == "" {
		bufferSize = "4194304"
	}

	isUDP = isUDPURL(input)

	if isUDP {
		localAddr := strings.TrimSpace(stream.LocalAddr)
		if localAddr == "" {
			localAddr = strings.TrimSpace(os.Getenv("IP_ADDR"))
		}
		if localAddr != "" && !hasQueryParam(input, "localaddr") {
			inputParams = append(inputParams, fmt.Sprintf("localaddr=%s", localAddr))
		}
		if !hasQueryParam(input, "fifo_size") {
			inputParams = append(inputParams, fmt.Sprintf("fifo_size=%s", fifoSize))
		}
		if !hasQueryParam(input, "buffer_size") {
			inputParams = append(inputParams, fmt.Sprintf("buffer_size=%s", bufferSize))
		}
		if !hasQueryParam(input, "overrun_nonfatal") {
			inputParams = append(inputParams, "overrun_nonfatal=1")
		}
		if !hasQueryParam(input, "timeout") {
			inputParams = append(inputParams, "timeout=5000000")
		}
	} else {
		if fifoSize := strings.TrimSpace(stream.FifoSize); fifoSize != "" && !hasQueryParam(input, "fifo_size") {
			inputParams = append(inputParams, fmt.Sprintf("fifo_size=%s", fifoSize))
		}
		if stream.OverrunNonfatal && !hasQueryParam(input, "overrun_nonfatal") {
			inputParams = append(inputParams, "overrun_nonfatal=1")
		}
	}

	if len(inputParams) > 0 {
		sep := "?"
		if strings.Contains(input, "?") {
			sep = "&"
		}
		input = fmt.Sprintf("%s%s%s", input, sep, strings.Join(inputParams, "&"))
	}

	return input, isUDP, nil
}

func buildFFmpegArgs(stream *models.Stream, streamDir string) []string {
	return buildFFmpegArgsWithOptions(stream, streamDir, ffmpegRunOptions{})
}

func buildFFmpegArgsWithOptions(stream *models.Stream, streamDir string, opts ffmpegRunOptions) []string {
	var args []string

	input, isUDP, err := prepareInputURL(stream)
	if err != nil {
		input = stream.MediaURL
		isUDP = isUDPURL(input)
	}

	// Global / input options: info level captures mapped stream codecs without progress spam
	args = append(args, "-hide_banner", "-nostats", "-loglevel", "info")

	// Probing settings:
	// Default to 2000000 / 2000000 (2s / 2MB) for SPTS and 2000000 / 5000000 (2s / 5MB) for MPTS cold-start,
	// so large 25+ PID multicast muxes gather full SPS/PPS & FPS before muxing begins,
	// escalating automatically to 5000000 / 10000000 if codec parameters are incomplete.
	// Explicit stream settings (AnalyzeDuration / ProbeSize) or run options override defaults.
	programID := strings.TrimSpace(stream.ProgramID)
	hasProgramID := programID != "" && programID != "0"

	analyzeDuration := "2000000"
	probeSize := "2000000"
	if hasProgramID {
		analyzeDuration = "2000000"
		probeSize = "5000000"
	}
	if opts.AnalyzeDuration != "" {
		analyzeDuration = opts.AnalyzeDuration
	}
	if opts.ProbeSize != "" {
		probeSize = opts.ProbeSize
	}
	if customAnalyze := strings.TrimSpace(stream.AnalyzeDuration); customAnalyze != "" {
		analyzeDuration = customAnalyze
	}
	if customProbe := strings.TrimSpace(stream.ProbeSize); customProbe != "" {
		probeSize = customProbe
	}

	// Keep FFmpeg's default FPS probing and default 10s dts_delta_threshold so broadcast B-frames
	// and MPEG-TS PCR/PTS wraps recover cleanly instead of causing multi-hundred-second HLS gaps.
	args = append(args,
		"-analyzeduration", analyzeDuration,
		"-probesize", probeSize,
	)

	if stream.UseGPU {
		args = append(args, "-hwaccel", "cuda")
	}

	// Skip FFmpeg's 1 MB format-guessing pass on raw UDP feeds (always MPEG-TS)
	if isUDP {
		args = append(args, "-f", "mpegts")
	}

	// Input URL
	args = append(args, "-i", input)

	// Stream mapping: select primary video + audio and strip data/subtitle/broken extra PIDs
	if hasProgramID {
		args = append(args, "-map", fmt.Sprintf("0:p:%s:v:0?", programID))
		switch opts.AudioMode {
		case "none":
			args = append(args, "-an")
		case "index":
			args = append(args, "-map", fmt.Sprintf("0:p:%s:a:%d?", programID, opts.AudioStreamIdx))
		default:
			args = append(args, "-map", fmt.Sprintf("0:p:%s:a:0?", programID))
		}
	} else {
		args = append(args, "-map", "0:v:0?")
		switch opts.AudioMode {
		case "none":
			args = append(args, "-an")
		case "index":
			args = append(args, "-map", fmt.Sprintf("0:a:%d?", opts.AudioStreamIdx))
		default:
			args = append(args, "-map", "0:a:0?")
		}
	}
	args = append(args, "-sn", "-dn", "-ignore_unknown")

	// Codec copy, extradata injection for keyframe segment headers, & timestamp generation/corruption handling.
	// -bsf:v dump_extra ensures each segment beginning with a keyframe includes SPS/PPS parameter sets,
	// preventing decode errors (e.g. non-existing PPS 0, MEDIA_ERR_DECODE) on Apple AVPlayer and mobile decoders.
	args = append(args, "-c", "copy", "-bsf:v", "dump_extra", "-fflags", "+genpts+discardcorrupt")

	// Uniform 2-second HLS segments keep cold-start fast (~2s) without the 1s->3s buffer starvation cliff.
	// temp_file: FFmpeg writes to a temp file then atomically renames to the final .m3u8,
	// preventing IsStreamReady from reading a partially-written playlist.
	args = append(args, "-hls_time", "2", "-hls_list_size", "12", "-hls_flags", "delete_segments+temp_file")

	segmentPattern := filepath.Join(streamDir, "segment_%03d.ts")
	playlistPath := filepath.Join(streamDir, stream.Slug+".m3u8")

	args = append(args, "-hls_segment_filename", segmentPattern, playlistPath)
	return args
}

// idleSweeper checks periodically for idle on-demand streams and auto-recovers failed streams
func (m *Manager) idleSweeper() {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-m.stopChan:
			return
		case <-ticker.C:
			m.checkIdleStreams()
			m.checkAutoRecover()
		}
	}
}

func (m *Manager) checkAutoRecover() {
	m.mu.RLock()
	var errorSlugs []string
	for slug, state := range m.processes {
		state.mu.RLock()
		if state.Status == "error" && !state.ErrorStartedAt.IsZero() {
			errorSlugs = append(errorSlugs, slug)
		}
		state.mu.RUnlock()
	}
	m.mu.RUnlock()

	for _, slug := range errorSlugs {
		stream, err := m.repo.GetStreamBySlug(slug)
		if err != nil || !stream.Enabled || !stream.AutoRecover {
			continue
		}

		timeout := stream.RecoverTimeoutSec
		if timeout <= 0 {
			timeout = 30
		}

		m.mu.RLock()
		state := m.processes[slug]
		m.mu.RUnlock()

		if state != nil {
			state.mu.RLock()
			durationInError := time.Since(state.ErrorStartedAt)
			isErr := state.Status == "error"
			lastActivity := state.LastActivity
			state.mu.RUnlock()

			// For on-demand streams, only auto-recover if there has been active viewer interest
			// within the idle timeout window. If the stream has exceeded its idle timeout,
			// it is considered idle with no active viewers: transition to idle and do not restart.
			if stream.Mode != "always_on" {
				idleTimeoutSec := stream.IdleTimeoutSec
				if idleTimeoutSec <= 0 {
					idleTimeoutSec = 180
				}
				if time.Since(lastActivity) >= time.Duration(idleTimeoutSec)*time.Second {
					state.mu.Lock()
					state.Status = "idle"
					state.ErrorStartedAt = time.Time{}
					state.ErrorMessage = ""
					state.mu.Unlock()
					continue
				}
			}

			if isErr && durationInError >= time.Duration(timeout)*time.Second {
				logrus.Infof("Auto-recovery: stream %s has been in error for %v. Initiating auto-restart...", slug, durationInError.Round(time.Second))
				state.AddLog(fmt.Sprintf("[Auto-Recovery] Stream in error state for %v (threshold: %ds). Attempting automated restart...", durationInError.Round(time.Second), timeout))

				state.mu.Lock()
				state.ErrorStartedAt = time.Time{}
				state.mu.Unlock()

				go m.StartStream(stream)
			}
		}
	}
}

func (m *Manager) GetActiveCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	count := 0
	for _, state := range m.processes {
		state.mu.RLock()
		if state.Status == "running" || state.Status == "starting" {
			count++
		}
		state.mu.RUnlock()
	}
	return count
}

func (m *Manager) GetProblemCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	count := 0
	for _, state := range m.processes {
		state.mu.RLock()
		if state.Status == "error" || (state.Status == "starting" && state.ErrorMessage != "") {
			count++
		}
		state.mu.RUnlock()
	}
	return count
}

func (m *Manager) checkIdleStreams() {
	m.mu.RLock()
	var activeSlugs []string
	for slug, state := range m.processes {
		state.mu.RLock()
		if state.Status == "running" || state.Status == "starting" || state.Status == "error" {
			activeSlugs = append(activeSlugs, slug)
		}
		state.mu.RUnlock()
	}
	m.mu.RUnlock()

	for _, slug := range activeSlugs {
		stream, err := m.repo.GetStreamBySlug(slug)
		if err != nil {
			continue
		}

		if stream.Mode != "always_on" {
			timeoutSec := stream.IdleTimeoutSec
			if timeoutSec <= 0 {
				timeoutSec = 180
			}

			m.mu.RLock()
			state := m.processes[slug]
			m.mu.RUnlock()

			if state != nil {
				state.mu.RLock()
				inactiveDuration := time.Since(state.LastActivity)
				currentStatus := state.Status
				state.mu.RUnlock()

				if inactiveDuration > time.Duration(timeoutSec)*time.Second {
					if currentStatus == "error" {
						// Stream in error exceeded idle timeout: clear error and transition to idle
						state.mu.Lock()
						state.Status = "idle"
						state.ErrorStartedAt = time.Time{}
						state.ErrorMessage = ""
						state.mu.Unlock()
					} else {
						logrus.Infof("Stream %s reached idle timeout (%v), stopping FFmpeg", slug, inactiveDuration)
						state.AddLog(fmt.Sprintf("Stream reached idle timeout (%v). Stopping FFmpeg.", inactiveDuration.Round(time.Second)))
						m.StopStream(slug)
					}
				}
			}
		}
	}
}

func (m *Manager) StartAllAlwaysOnStreams() {
	streams, err := m.repo.GetAllStreams()
	if err != nil {
		logrus.Errorf("Failed to retrieve streams for always_on init: %v", err)
		return
	}

	for _, s := range streams {
		if s.Enabled && s.Mode == "always_on" {
			logrus.Infof("Auto-starting always-on stream: %s", s.Name)
			streamCopy := s
			go func() {
				_ = m.StartStream(&streamCopy)
			}()
		}
	}
}

func (m *Manager) StopAll() {
	close(m.stopChan)
	m.mu.Lock()
	type stopTarget struct {
		slug   string
		pid    int
		cancel context.CancelFunc
		done   chan struct{}
	}
	var targets []stopTarget
	for slug, state := range m.processes {
		state.mu.Lock()
		pid := state.Pid
		cancel := state.CancelFunc
		done := state.loopDone
		state.generation++
		state.CancelFunc = nil
		state.Pid = 0
		state.Status = "stopped"
		state.mu.Unlock()
		targets = append(targets, stopTarget{slug: slug, pid: pid, cancel: cancel, done: done})
	}
	m.mu.Unlock()

	for _, t := range targets {
		if t.cancel != nil {
			t.cancel()
		}
		if t.pid > 0 {
			killProcessTree(t.pid)
		}
		killStreamProcessesBySlug(t.slug)
		if t.done != nil {
			select {
			case <-t.done:
			case <-time.After(2 * time.Second):
			}
		}
		m.cleanupStreamDir(t.slug)
	}
}

// Slugify converts channel name to URL-safe alphanumeric slug
func Slugify(name string) string {
	reg := regexp.MustCompile("[^a-zA-Z0-9]+")
	slug := strings.ToLower(reg.ReplaceAllString(name, "-"))
	slug = strings.Trim(slug, "-")
	if slug == "" {
		slug = "stream"
	}
	return slug
}

// IsStreamReady checks whether FFmpeg has written a valid playlist with actual segments
// and at least one playable TS segment on disk. Both must be true before serving live content.
func (m *Manager) IsStreamReady(slug string) (ready bool, shouldInjectDiscontinuity bool) {
	m.mu.RLock()
	state, exists := m.processes[slug]
	m.mu.RUnlock()

	if !exists {
		return false, false
	}

	streamDir := filepath.Join(db.GetStreamsDir(), slug)
	playlistPath := filepath.Join(streamDir, slug+".m3u8")

	// Read the manifest and verify it has at least one #EXTINF entry.
	// A non-zero file that only contains the header is not yet playable.
	data, err := os.ReadFile(playlistPath)
	if err != nil || !strings.Contains(string(data), "#EXTINF") {
		return false, false
	}

	// Verify that at least one real (non-loading) TS segment exists on disk with size > 0.
	entries, err := os.ReadDir(streamDir)
	if err != nil {
		return false, false
	}

	hasTS := false
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".ts") && e.Name() != "loading.ts" {
			fi, err := e.Info()
			if err == nil && fi.Size() > 0 {
				hasTS = true
				break
			}
		}
	}

	if !hasTS {
		return false, false
	}

	// Both playlist and segments exist on disk — stream is live.
	// Manage the cold-start → live discontinuity transition window.
	state.mu.Lock()
	defer state.mu.Unlock()

	now := time.Now()
	if state.ColdStarting {
		// Very first time real segments are detected after this cold-start.
		// Freeze sequence offset beyond any loading bumper segments already served,
		// and open a 10-second discontinuity transition window if a bumper was served.
		state.ColdStarting = false
		if state.BumperNextSeq > 0 {
			state.LiveSeqOffset = state.BumperNextSeq
			state.TransitionUntil = now.Add(10 * time.Second)
		}
	}

	shouldDiscontinuity := !state.TransitionUntil.IsZero() && now.Before(state.TransitionUntil)
	return true, shouldDiscontinuity
}

// WaitForStreamReady polls until the stream has written its playlist and at least one segment,
// or until timeout/context cancellation/error.
func (m *Manager) WaitForStreamReady(ctx context.Context, slug string, timeout time.Duration) (ready bool, shouldDiscontinuity bool) {
	if ready, disc := m.IsStreamReady(slug); ready {
		return true, disc
	}
	status, _ := m.GetStreamState(slug)
	if status == "error" || status == "stopped" {
		return false, false
	}

	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return false, false
		case <-timer.C:
			return false, false
		case <-ticker.C:
			if ready, disc := m.IsStreamReady(slug); ready {
				return true, disc
			}
			status, _ := m.GetStreamState(slug)
			if status == "error" || status == "stopped" {
				return false, false
			}
		}
	}
}

// GenerateDynamicLoadingPlaylist generates an RFC 8216 compliant HLS playlist pointing to the loading bumper
// with an advancing media sequence so players do not stall after 6 seconds, and records the highest served
// sequence so live transition shifts MEDIA-SEQUENCE strictly forward.
func (m *Manager) GenerateDynamicLoadingPlaylist(slug string) string {
	m.mu.RLock()
	state := m.processes[slug]
	m.mu.RUnlock()

	seq := 0
	if state != nil {
		state.mu.Lock()
		if !state.StartedAt.IsZero() {
			seq = int(time.Since(state.StartedAt).Seconds() / 2)
		}
		if endSeq := seq + 3; endSeq > state.BumperNextSeq {
			state.BumperNextSeq = endSeq
		}
		state.mu.Unlock()
	}

	return fmt.Sprintf(
		"#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:%d\n#EXTINF:2.000000,\n/stream/%s/loading.ts\n#EXT-X-DISCONTINUITY\n#EXTINF:2.000000,\n/stream/%s/loading.ts\n#EXT-X-DISCONTINUITY\n#EXTINF:2.000000,\n/stream/%s/loading.ts\n",
		seq, slug, slug, slug,
	)
}

// PrepareLivePlaylist applies any loading-bumper sequence offset and initial discontinuity marker
// so live FFmpeg segments never collide with previously served loading.ts media sequence numbers.
func (m *Manager) PrepareLivePlaylist(slug, content string, shouldDiscontinuity bool) string {
	offset := m.GetLiveSeqOffset(slug)
	if offset > 0 {
		lines := strings.Split(content, "\n")
		for i, line := range lines {
			if strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:") {
				valStr := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"))
				if baseSeq, err := strconv.Atoi(valStr); err == nil {
					lines[i] = fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d", baseSeq+offset)
				}
				break
			}
		}
		content = strings.Join(lines, "\n")
	}

	if shouldDiscontinuity && !strings.Contains(content, "#EXT-X-DISCONTINUITY") {
		if idx := strings.Index(content, "#EXTINF"); idx != -1 {
			content = content[:idx] + "#EXT-X-DISCONTINUITY\n" + content[idx:]
		}
	}
	return content
}

// GenerateLoadingPlaylist generates a fallback HLS playlist
func (m *Manager) GenerateLoadingPlaylist() string {
	return "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:2.000000,\nloading.ts\n"
}


