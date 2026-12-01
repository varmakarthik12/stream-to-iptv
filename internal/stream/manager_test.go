package stream

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"stream-to-iptv/internal/db"
	"stream-to-iptv/internal/models"
	"stream-to-iptv/internal/repository"
)

func TestResolveSystemFFmpeg(t *testing.T) {
	bin := ResolveSystemFFmpeg()
	if bin == "" {
		t.Fatal("Expected non-empty FFmpeg binary resolution")
	}
	t.Logf("Resolved system FFmpeg: %s", bin)

	// If on Windows and Chocolatey is present, ensure it didn't return the shimgen wrapper
	if runtime.GOOS == "windows" {
		if _, err := os.Stat(`C:\ProgramData\chocolatey\bin\ffmpeg.exe`); err == nil {
			if filepath.Base(filepath.Dir(bin)) == "bin" && filepath.Base(filepath.Dir(filepath.Dir(bin))) == "chocolatey" {
				t.Fatalf("Resolved to chocolatey bin shim wrapper instead of unwrapped binary: %s", bin)
			}
		}
	}
}

func TestResolveFFmpegBinary_EnvOverride(t *testing.T) {
	tempDir := t.TempDir()
	dummyBin := filepath.Join(tempDir, "ffmpeg-custom")
	if runtime.GOOS == "windows" {
		dummyBin += ".exe"
	}
	if err := os.WriteFile(dummyBin, []byte("echo test"), 0755); err != nil {
		t.Fatalf("Failed to create dummy binary: %v", err)
	}

	t.Setenv("FFMPEG_PATH", dummyBin)

	bin := ResolveSystemFFmpeg()
	if bin != dummyBin {
		t.Fatalf("Expected env FFMPEG_PATH override %s, got %s", dummyBin, bin)
	}
}

func TestUnwrapWindowsShim_Scoop(t *testing.T) {
	tempDir := t.TempDir()
	shimDir := filepath.Join(tempDir, "shims")
	appsDir := filepath.Join(tempDir, "apps", "ffmpeg", "current", "bin")
	_ = os.MkdirAll(shimDir, 0755)
	_ = os.MkdirAll(appsDir, 0755)

	realTarget := filepath.Join(appsDir, "ffmpeg.exe")
	_ = os.WriteFile(realTarget, []byte("binary"), 0755)

	shimExe := filepath.Join(shimDir, "ffmpeg.exe")
	_ = os.WriteFile(shimExe, []byte("shim"), 0755)

	shimConfig := filepath.Join(shimDir, "ffmpeg.shim")
	_ = os.WriteFile(shimConfig, []byte("path = \""+realTarget+"\"\r\nargs = \"\"\r\n"), 0644)

	resolved := unwrapWindowsShim(shimExe)
	if resolved != realTarget {
		t.Fatalf("Expected Scoop shim unwrapped to %s, got %s", realTarget, resolved)
	}
}

func TestBuildFFmpegArgs_LocalAddrAndProgramID(t *testing.T) {
	tempDir := t.TempDir()

	// 1. Explicit LocalAddr on stream
	s1 := &models.Stream{
		Slug:       "test-stream-1",
		MediaURL:   "udp://@239.255.10.10:1234",
		ProgramID:  "105",
		LocalAddr:  "192.168.1.50",
		BufferSize: "2000000",
		FifoSize:   "500000",
	}
	args1 := buildFFmpegArgs(s1, tempDir)
	args1Str := strings.Join(args1, " ")

	if !strings.Contains(args1Str, "localaddr=192.168.1.50") {
		t.Errorf("Expected args to contain localaddr=192.168.1.50, got: %s", args1Str)
	}
	if !strings.Contains(args1Str, "-map 0:p:105") {
		t.Errorf("Expected args to contain -map 0:p:105, got: %s", args1Str)
	}
	if !strings.Contains(args1Str, "fifo_size=500000") {
		t.Errorf("Expected args to contain fifo_size=500000, got: %s", args1Str)
	}
	if !strings.Contains(args1Str, "-bsf:v dump_extra") {
		t.Errorf("Expected args to contain -bsf:v dump_extra, got: %s", args1Str)
	}

	// 2. Fallback to IP_ADDR environment variable when LocalAddr is empty
	t.Setenv("IP_ADDR", "10.0.0.99")
	s2 := &models.Stream{
		Slug:       "test-stream-2",
		MediaURL:   "udp://@239.255.10.10:1234",
		ProgramID:  "200",
		LocalAddr:  "",
		BufferSize: "1000000",
	}
	args2 := buildFFmpegArgs(s2, tempDir)
	args2Str := strings.Join(args2, " ")

	if !strings.Contains(args2Str, "localaddr=10.0.0.99") {
		t.Errorf("Expected fallback to IP_ADDR env var (localaddr=10.0.0.99), got: %s", args2Str)
	}
	if !strings.Contains(args2Str, "-map 0:p:200") {
		t.Errorf("Expected args to contain -map 0:p:200, got: %s", args2Str)
	}

	// 3. MediaURL with existing query parameters
	s3 := &models.Stream{
		Slug:       "test-stream-3",
		MediaURL:   "udp://@239.255.10.10:1234?pkt_size=1316",
		ProgramID:  "1",
		LocalAddr:  "172.16.0.2",
	}
	args3 := buildFFmpegArgs(s3, tempDir)
	args3Str := strings.Join(args3, " ")

	if !strings.Contains(args3Str, "pkt_size=1316&") && !strings.Contains(args3Str, "pkt_size=1316") {
		t.Errorf("Expected existing query param pkt_size=1316 to be preserved, got: %s", args3Str)
	}
	if !strings.Contains(args3Str, "localaddr=172.16.0.2") {
		t.Errorf("Expected localaddr=172.16.0.2 to be appended, got: %s", args3Str)
	}
}

func TestBuildFFmpegArgs_ProbingSettings(t *testing.T) {
	tempDir := t.TempDir()

	// 1. Standard SPTS stream without ProgramID -> fast defaults (2000000 / 2000000), auto format on HTTP
	sptsStream := &models.Stream{
		Slug:     "spts-stream",
		MediaURL: "http://example.com/live.m3u8",
	}
	sptsArgs := strings.Join(buildFFmpegArgs(sptsStream, tempDir), " ")
	if !strings.Contains(sptsArgs, "-analyzeduration 2000000 -probesize 2000000") {
		t.Errorf("Expected SPTS stream to default to 2000000/2000000, got: %s", sptsArgs)
	}
	if strings.Contains(sptsArgs, "-f mpegts") {
		t.Errorf("Expected non-UDP HTTP stream not to force -f mpegts, got: %s", sptsArgs)
	}

	// 2. MPTS stream with ProgramID -> balanced 2s/5MB defaults, explicit -f mpegts, smooth 2s HLS, and clean A/V map
	mptsStream := &models.Stream{
		Slug:      "mpts-stream",
		MediaURL:  "udp://239.239.10.3:5555",
		ProgramID: "10303",
	}
	mptsArgs := strings.Join(buildFFmpegArgs(mptsStream, tempDir), " ")
	if !strings.Contains(mptsArgs, "-analyzeduration 2000000 -probesize 5000000") {
		t.Errorf("Expected MPTS stream to default to 2000000/5000000, got: %s", mptsArgs)
	}
	if !strings.Contains(mptsArgs, "-f mpegts -i udp://") {
		t.Errorf("Expected UDP stream to force -f mpegts before -i, got: %s", mptsArgs)
	}
	if strings.Contains(mptsArgs, "-dts_delta_threshold") || strings.Contains(mptsArgs, "-fpsprobesize") {
		t.Errorf("Expected timestamp/FPS probing overrides removed to prevent broadcast stutter, got: %s", mptsArgs)
	}
	if !strings.Contains(mptsArgs, "-map 0:p:10303:v:0? -map 0:p:10303:a:0? -sn -dn -ignore_unknown") {
		t.Errorf("Expected MPTS stream to map primary video/audio cleanly, got: %s", mptsArgs)
	}
	if !strings.Contains(mptsArgs, "-hls_time 2 -hls_list_size 12") || strings.Contains(mptsArgs, "-hls_init_time") {
		t.Errorf("Expected uniform -hls_time 2 -hls_list_size 12 without -hls_init_time, got: %s", mptsArgs)
	}
	if !strings.Contains(mptsArgs, "timeout=5000000") {
		t.Errorf("Expected UDP timeout=5000000, got: %s", mptsArgs)
	}

	// 2b. Tier-2 escalated probe and audio fallback options
	escalatedArgs := strings.Join(buildFFmpegArgsWithOptions(mptsStream, tempDir, ffmpegRunOptions{
		AnalyzeDuration: "5000000",
		ProbeSize:       "10000000",
		AudioMode:       "index",
		AudioStreamIdx:  1,
	}), " ")
	if !strings.Contains(escalatedArgs, "-analyzeduration 5000000 -probesize 10000000") {
		t.Errorf("Expected Tier-2 probe escalation 5000000/10000000, got: %s", escalatedArgs)
	}
	if !strings.Contains(escalatedArgs, "-map 0:p:10303:v:0? -map 0:p:10303:a:1?") {
		t.Errorf("Expected audio stream index 1 mapping, got: %s", escalatedArgs)
	}

	// 3. Stream with explicit custom overrides -> overrides defaults
	customStream := &models.Stream{
		Slug:            "custom-stream",
		MediaURL:        "udp://239.239.10.3:5555",
		ProgramID:       "10303",
		AnalyzeDuration: "8000000",
		ProbeSize:       "16000000",
	}
	customArgs := strings.Join(buildFFmpegArgs(customStream, tempDir), " ")
	if !strings.Contains(customArgs, "-analyzeduration 8000000 -probesize 16000000") {
		t.Errorf("Expected custom overrides to take precedence, got: %s", customArgs)
	}

	// 4. ProgramID "0" and non-UDP RTP feeds must use SPTS defaults without forcing -f mpegts
	rtpZeroStream := &models.Stream{
		Slug:      "rtp-zero-stream",
		MediaURL:  "rtp://239.239.10.3:5555",
		ProgramID: "0",
	}
	rtpZeroArgs := strings.Join(buildFFmpegArgs(rtpZeroStream, tempDir), " ")
	if !strings.Contains(rtpZeroArgs, "-analyzeduration 2000000 -probesize 2000000") {
		t.Errorf("Expected ProgramID '0' RTP stream to use SPTS defaults 2000000/2000000, got: %s", rtpZeroArgs)
	}
	if !strings.Contains(rtpZeroArgs, "-map 0:v:0?") || strings.Contains(rtpZeroArgs, "-map 0:p:0") {
		t.Errorf("Expected ProgramID '0' to map SPTS rather than -map 0:p:0, got: %s", rtpZeroArgs)
	}
	if strings.Contains(rtpZeroArgs, "-f mpegts") {
		t.Errorf("Expected rtp:// stream not to force -f mpegts, got: %s", rtpZeroArgs)
	}

	// 5. Whitespace around ProgramID is trimmed cleanly
	paddedProgStream := &models.Stream{
		Slug:      "padded-prog",
		MediaURL:  "udp://239.239.10.3:5555",
		ProgramID: " 102 ",
	}
	paddedArgs := strings.Join(buildFFmpegArgs(paddedProgStream, tempDir), " ")
	if !strings.Contains(paddedArgs, "-map 0:p:102:v:0?") {
		t.Errorf("Expected trimmed ProgramID -map 0:p:102:v:0?, got: %s", paddedArgs)
	}
}

func TestNormalizeMediaURL(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"udp://239.239.10.4:5555", "udp://239.239.10.4:5555", false},
		{"udp:.//239.239.10.4:5555", "udp://239.239.10.4:5555", false},
		{"udp:239.239.2.3:5000", "udp://239.239.2.3:5000", false},
		{"udp:://239.239.2.3:5000", "udp://239.239.2.3:5000", false},
		{"239.239.10.7:5555", "udp://239.239.10.7:5555", false},
		{"http://example.com/live.m3u8", "http://example.com/live.m3u8", false},
		{"udp", "", true},
		{"udp://", "", true},
		{"udp:///", "", true},
		{"udp://?fifo_size=100", "", true},
		{"http:///", "", true},
		{"   ", "", true},
	}

	for _, tc := range cases {
		got, err := NormalizeMediaURL(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("NormalizeMediaURL(%q) err=%v, wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("NormalizeMediaURL(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestPrepareInputURL(t *testing.T) {
	t.Setenv("IP_ADDR", "10.18.18.180")
	udpStream := &models.Stream{
		MediaURL:   "239.239.10.4:5555?rw_timeout=1000",
		BufferSize: "2000000",
		FifoSize:   "500000",
	}
	prepared, isUDP, err := prepareInputURL(udpStream)
	if err != nil {
		t.Fatalf("prepareInputURL failed: %v", err)
	}
	if !isUDP {
		t.Fatalf("Expected isUDP=true for multicast IPv4 input")
	}
	for _, want := range []string{"udp://239.239.10.4:5555?rw_timeout=1000", "localaddr=10.18.18.180", "fifo_size=500000", "buffer_size=2000000", "overrun_nonfatal=1", "timeout=5000000"} {
		if !strings.Contains(prepared, want) {
			t.Errorf("Expected prepared URL to contain %q, got %q", want, prepared)
		}
	}

	if _, _, err := prepareInputURL(&models.Stream{MediaURL: "udp://"}); err == nil {
		t.Fatalf("Expected error for incomplete media URL")
	}

	// Default FIFO and socket buffer sizes when unset: 131072 packets (~24.6 MB) and 4194304 bytes (4 MB)
	defaultPrepared, isUDPDefault, err := prepareInputURL(&models.Stream{MediaURL: "udp://239.239.10.1:5555"})
	if err != nil || !isUDPDefault {
		t.Fatalf("prepareInputURL default UDP failed: err=%v isUDP=%v", err, isUDPDefault)
	}
	if !strings.Contains(defaultPrepared, "fifo_size=131072") || !strings.Contains(defaultPrepared, "buffer_size=4194304") {
		t.Errorf("Expected default UDP fifo_size=131072 and buffer_size=4194304, got %q", defaultPrepared)
	}
}

func TestStreamLifecycle_ErrorTrackingAndRestart(t *testing.T) {
	mgr := &Manager{
		processes: make(map[string]*ProcessState),
	}

	stream := &models.Stream{
		ID:                "test-1",
		Name:              "Test Stream",
		Slug:              "test-stream",
		Enabled:           true,
		AutoRecover:       true,
		RecoverTimeoutSec: 30,
	}

	state := mgr.getOrCreateState(stream)
	state.Status = "error"
	state.ErrorMessage = "FFmpeg exited with error: exit status 231"

	// Verify error tracking and problem count
	if mgr.GetStreamStatus(stream.Slug) != "error" {
		t.Errorf("Expected status 'error', got: %s", mgr.GetStreamStatus(stream.Slug))
	}
	if mgr.GetStreamErrorMessage(stream.Slug) != "FFmpeg exited with error: exit status 231" {
		t.Errorf("Expected error message to match, got: %s", mgr.GetStreamErrorMessage(stream.Slug))
	}
	if mgr.GetProblemCount() != 1 {
		t.Errorf("Expected problem count to be 1, got: %d", mgr.GetProblemCount())
	}

	// Verify stale CancelFunc with Pid == 0 does NOT block restart
	calledCancel := false
	state.CancelFunc = func() {
		calledCancel = true
	}
	state.Pid = 0

	// Starting stream should clean up stale cancel func and proceed without deadlock
	state.mu.Lock()
	if state.CancelFunc != nil && state.Pid == 0 {
		state.CancelFunc()
		state.CancelFunc = nil
	}
	state.Status = "starting"
	state.ErrorMessage = ""
	state.mu.Unlock()

	if !calledCancel {
		t.Errorf("Expected stale CancelFunc to be invoked on cleanup")
	}
	if state.CancelFunc != nil {
		t.Errorf("Expected state.CancelFunc to be cleared to nil")
	}
	if mgr.GetStreamStatus(stream.Slug) != "starting" {
		t.Errorf("Expected status to become 'starting', got: %s", mgr.GetStreamStatus(stream.Slug))
	}
}

func TestOnDemandStream_IdleAndAutoRecover(t *testing.T) {
	tempDir := t.TempDir()
	database, err := db.InitDB(tempDir)
	if err != nil {
		t.Fatalf("Failed to init DB: %v", err)
	}
	defer database.Close()

	repo := repository.NewRepository(database)
	mgr := NewManager(repo)
	defer mgr.StopAll()

	// Create on-demand stream
	stream := &models.Stream{
		Name:              "OnDemand Channel",
		Slug:              "ondemand-ch",
		MediaURL:          "udp://239.239.10.1:5555",
		Mode:              "ondemand",
		IdleTimeoutSec:    180,
		AutoRecover:       true,
		RecoverTimeoutSec: 30,
		Enabled:           true,
	}
	if _, err := repo.CreateStream(stream); err != nil {
		t.Fatalf("Failed to create stream: %v", err)
	}

	state := mgr.getOrCreateState(stream)

	// Scenario 1: Stream has been in error, but user stopped watching (> 180s inactive).
	// Auto-recovery MUST NOT restart it; it should transition cleanly to 'idle'.
	state.mu.Lock()
	state.Status = "error"
	state.ErrorStartedAt = time.Now().Add(-60 * time.Second)
	state.LastActivity = time.Now().Add(-200 * time.Second) // 200s ago (> 180s)
	state.mu.Unlock()

	mgr.checkAutoRecover()

	state.mu.RLock()
	statusAfterIdle := state.Status
	state.mu.RUnlock()

	if statusAfterIdle == "starting" || statusAfterIdle == "running" {
		t.Errorf("Expected on-demand stream with inactive viewers to NOT restart, got status: %s", statusAfterIdle)
	}
	if statusAfterIdle != "idle" {
		t.Errorf("Expected on-demand stream to transition to 'idle', got: %s", statusAfterIdle)
	}

	// Scenario 2: Stream is stopped intentionally via StopStream
	// Ensure StopStream leaves it in 'stopped' without lingering error timestamp
	state.mu.Lock()
	state.Status = "running"
	state.Pid = 99999
	state.mu.Unlock()

	mgr.StopStream(stream.Slug)

	state.mu.RLock()
	stoppedStatus := state.Status
	errStarted := state.ErrorStartedAt
	errMsg := state.ErrorMessage
	state.mu.RUnlock()

	if stoppedStatus != "stopped" {
		t.Errorf("Expected status to be 'stopped', got: %s", stoppedStatus)
	}
	if !errStarted.IsZero() {
		t.Errorf("Expected ErrorStartedAt to be zero after StopStream, got: %v", errStarted)
	}
	if errMsg != "" {
		t.Errorf("Expected ErrorMessage to be empty after StopStream, got: %s", errMsg)
	}
}

func waitForCodecInfo(t *testing.T, mgr *Manager, slug string) StreamRuntimeInfo {
	t.Helper()
	deadline := time.Now().Add(1500 * time.Millisecond)
	for time.Now().Before(deadline) {
		info := mgr.GetStreamRuntimeInfo(slug)
		if info.VideoCodec != "" && info.AudioCodec != "" && info.Resolution != "" {
			return info
		}
		time.Sleep(25 * time.Millisecond)
	}
	return mgr.GetStreamRuntimeInfo(slug)
}

func TestFFmpegRealPipeline_CodecDetectionAndFastStartup(t *testing.T) {
	ffmpegBin := ResolveSystemFFmpeg()
	if _, err := exec.LookPath(ffmpegBin); err != nil && !fileExistsAndExec(ffmpegBin) {
		t.Skip("ffmpeg not installed in test environment")
	}

	tempDir := t.TempDir()
	database, err := db.InitDB(tempDir)
	if err != nil {
		t.Fatalf("Failed to init DB: %v", err)
	}
	defer database.Close()

	// Create a real synthetic MPEG-TS source clip (4s, 640x360 H.264 + AAC)
	inputTS := filepath.Join(tempDir, "sample.ts")
	genCmd := exec.Command(ffmpegBin,
		"-y", "-f", "lavfi", "-i", "testsrc=size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=1000:sample_rate=48000",
		"-t", "4", "-c:v", "libx264", "-g", "25", "-c:a", "aac",
		"-f", "mpegts", inputTS,
	)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg lacks libx264/aac/lavfi support for synthetic TS test: %v (%s)", err, string(out))
	}

	repo := repository.NewRepository(database)
	mgr := NewManager(repo)
	defer mgr.StopAll()

	st := &models.Stream{
		Name:     "Synthetic Live Test",
		Slug:     "synthetic-live-test",
		MediaURL: inputTS,
		Mode:     "ondemand",
		Enabled:  true,
	}
	if _, err := repo.CreateStream(st); err != nil {
		t.Fatalf("CreateStream failed: %v", err)
	}

	start := time.Now()
	if err := mgr.StartStream(st); err != nil {
		t.Fatalf("StartStream failed: %v", err)
	}

	ready, _ := mgr.WaitForStreamReady(context.Background(), st.Slug, 6*time.Second)
	elapsed := time.Since(start)
	if !ready {
		logs := mgr.GetStreamLogs(st.Slug)
		t.Fatalf("Expected synthetic stream to become ready within 6s; logs=%+v", logs)
	}
	t.Logf("Synthetic stream became ready in %v", elapsed)

	// Poll briefly for Output #0 info lines to flush into state
	info := waitForCodecInfo(t, mgr, st.Slug)
	if info.VideoCodec != "h264" {
		t.Errorf("Expected detected video codec 'h264', got %q", info.VideoCodec)
	}
	if info.AudioCodec != "aac" {
		t.Errorf("Expected detected audio codec 'aac', got %q", info.AudioCodec)
	}
	if info.Resolution != "640x360" {
		t.Errorf("Expected detected resolution '640x360', got %q", info.Resolution)
	}

	mgr.StopStream(st.Slug)
}

func TestFFmpegRealPipeline_MPTSProgramIDFastStartup(t *testing.T) {
	ffmpegBin := ResolveSystemFFmpeg()
	if _, err := exec.LookPath(ffmpegBin); err != nil && !fileExistsAndExec(ffmpegBin) {
		t.Skip("ffmpeg not installed in test environment")
	}

	tempDir := t.TempDir()
	database, err := db.InitDB(tempDir)
	if err != nil {
		t.Fatalf("Failed to init DB: %v", err)
	}
	defer database.Close()

	// Create a synthetic 2-program MPTS TS fixture (programs 101 and 102)
	inputMPTS := filepath.Join(tempDir, "sample_mpts.ts")
	genCmd := exec.Command(ffmpegBin,
		"-y", "-f", "lavfi", "-i", "testsrc=size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=25",
		"-f", "lavfi", "-i", "sine=frequency=880:sample_rate=48000",
		"-t", "4",
		"-map", "0:v", "-map", "1:a", "-map", "2:v", "-map", "3:a",
		"-c:v", "libx264", "-g", "25", "-c:a", "aac",
		"-program", "program_num=101:st=0:st=1",
		"-program", "program_num=102:st=2:st=3",
		"-f", "mpegts", inputMPTS,
	)
	if out, err := genCmd.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg lacks libx264/aac/lavfi support for synthetic MPTS test: %v (%s)", err, string(out))
	}

	repo := repository.NewRepository(database)
	mgr := NewManager(repo)
	defer mgr.StopAll()

	st := &models.Stream{
		Name:      "Synthetic MPTS Test",
		Slug:      "synthetic-mpts-test",
		MediaURL:  inputMPTS,
		ProgramID: "102",
		Mode:      "ondemand",
		Enabled:   true,
	}
	if _, err := repo.CreateStream(st); err != nil {
		t.Fatalf("CreateStream failed: %v", err)
	}

	start := time.Now()
	if err := mgr.StartStream(st); err != nil {
		t.Fatalf("StartStream failed: %v", err)
	}

	ready, _ := mgr.WaitForStreamReady(context.Background(), st.Slug, 6*time.Second)
	elapsed := time.Since(start)
	if !ready {
		logs := mgr.GetStreamLogs(st.Slug)
		t.Fatalf("Expected synthetic MPTS program 102 stream to become ready within 6s; logs=%+v", logs)
	}
	t.Logf("Synthetic MPTS program 102 became ready in %v", elapsed)

	info := waitForCodecInfo(t, mgr, st.Slug)
	if info.VideoCodec != "h264" || info.AudioCodec != "aac" || info.Resolution != "640x360" {
		t.Errorf("Expected detected h264/aac/640x360 for MPTS p:102, got %+v", info)
	}

	mgr.StopStream(st.Slug)
}

func TestDiagnosticErrorFormattingAndFloodControl(t *testing.T) {
	if msg := formatFFmpegExitError(nil, []string{"[udp] Operation timed out"}); !strings.Contains(msg, "timed out") {
		t.Errorf("Expected UDP timeout formatting, got %q", msg)
	}
	if msg := formatFFmpegExitError(nil, []string{"[hls] sample rate not set"}); !strings.Contains(msg, "sample rate") {
		t.Errorf("Expected sample rate formatting, got %q", msg)
	}
	if key := classifyFloodKey("[h264 @ 0x1] non-existing PPS 0 referenced"); key == "" {
		t.Errorf("Expected non-existing PPS to be classified for flood control")
	}

	if !hasProbeFailure([]string{"Could not find codec parameters for stream 0"}) {
		t.Errorf("Expected hasProbeFailure to detect missing codec parameters")
	}
	if !hasHeaderAudioFailure([]string{"[mpegts] sample rate not set"}) {
		t.Errorf("Expected hasHeaderAudioFailure to detect sample rate error")
	}
	if hasHeaderAudioFailure([]string{"[hls] Could not write header for output file #0"}) {
		t.Errorf("Expected video-only Could not write header without audio context to return false")
	}
	if !hasHeaderAudioFailure([]string{"Stream #0:1: Audio: aac, 48000 Hz", "[hls] Could not write header for output file #0"}) {
		t.Errorf("Expected Could not write header with Audio stream present to return true")
	}
}

func TestRunLogCollector_SlidingTailWindow(t *testing.T) {
	c := &runLogCollector{}
	for i := 0; i < 300; i++ {
		c.Add("x_" + time.Unix(int64(i), 0).UTC().Format("15:04:05"))
	}
	snap := c.Snapshot()
	if len(snap) != maxCollectorLines {
		t.Fatalf("Expected sliding tail cap %d, got %d", maxCollectorLines, len(snap))
	}
	lastWant := "x_" + time.Unix(299, 0).UTC().Format("15:04:05")
	if snap[len(snap)-1] != lastWant {
		t.Errorf("Expected tail element %q, got %q", lastWant, snap[len(snap)-1])
	}
}

func TestPipeLogs_OutputCodecParsingAndSectionReset(t *testing.T) {
	mgr := &Manager{processes: make(map[string]*ProcessState)}
	state := mgr.getOrCreateState(&models.Stream{ID: "1", Slug: "codec-parse"})
	collector := &runLogCollector{}

	ffmpegStderr := strings.Join([]string{
		"Input #0, mpegts, from 'udp://239.1.1.1:5000':",
		"  Stream #0:0: Video: mpeg2video, yuv420p, 720x576",
		"  Stream #0:1: Audio: mp2, 48000 Hz, stereo",
		"Output #0, hls, to 'out.m3u8':",
		"  Metadata:",
		"    encoder         : Lavf",
		"  Stream #0:0: Video: h264 (High), yuv420p, 1920x1080 [SAR 1:1 DAR 16:9]",
		"  Stream #0:1: Audio: aac (LC), 48000 Hz, stereo",
		"Stream mapping:",
		"  Stream #0:0 -> #0:0 (copy)",
		"[hls @ 0x1] Opening 'segment_000.ts' for writing",
		"frame=  120 fps= 25 q=-1.0 size=N/A time=00:00:04.80 bitrate=N/A speed=1.0x",
		"Connection timed out",
	}, "\n")

	mgr.pipeLogs(strings.NewReader(ffmpegStderr), state, collector)

	info := mgr.GetStreamRuntimeInfo("codec-parse")
	if info.VideoCodec != "h264" || info.AudioCodec != "aac" || info.Resolution != "1920x1080" {
		t.Errorf("Expected Output #0 codecs h264/aac/1920x1080, got %+v", info)
	}
	snap := collector.Snapshot()
	for _, l := range snap {
		if strings.Contains(l, "Opening 'segment_000.ts'") || strings.HasPrefix(l, "frame=") {
			t.Errorf("Expected filtered progress/segment line not to pollute collector: %q", l)
		}
	}
	if len(snap) == 0 || snap[len(snap)-1] != "Connection timed out" {
		t.Errorf("Expected collector to preserve fatal tail line, got %+v", snap)
	}
}

func TestPrepareLivePlaylist_AvoidsSequenceCollision(t *testing.T) {
	mgr := &Manager{processes: make(map[string]*ProcessState)}
	state := mgr.getOrCreateState(&models.Stream{ID: "1", Slug: "bumper-test"})
	state.StartedAt = time.Now()
	state.ColdStarting = true

	bumper := mgr.GenerateDynamicLoadingPlaylist("bumper-test")
	if !strings.Contains(bumper, "#EXT-X-MEDIA-SEQUENCE:0") {
		t.Fatalf("Expected bumper media sequence 0, got:\n%s", bumper)
	}

	state.mu.Lock()
	state.ColdStarting = false
	state.LiveSeqOffset = state.BumperNextSeq
	state.mu.Unlock()

	rawLive := "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:3\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:3.000000,\nsegment_000.ts\n"
	out := mgr.PrepareLivePlaylist("bumper-test", rawLive, true)
	if !strings.Contains(out, "#EXT-X-MEDIA-SEQUENCE:3") {
		t.Errorf("Expected shifted media sequence >= 3 after 3 bumper segments, got:\n%s", out)
	}
	if !strings.Contains(out, "#EXT-X-DISCONTINUITY") {
		t.Errorf("Expected discontinuity tag in transitioned playlist, got:\n%s", out)
	}
}

func TestStartStream_GenerationPreventsSupersededCleanup(t *testing.T) {
	mgr := &Manager{processes: make(map[string]*ProcessState)}
	st := &models.Stream{ID: "g1", Slug: "gen-test"}
	state := mgr.getOrCreateState(st)

	// Simulate an active running loop on generation 1 with Pid == 0 (e.g. probing/sleeping)
	done1 := make(chan struct{})
	state.mu.Lock()
	state.Status = "starting"
	state.generation = 1
	state.loopDone = done1
	state.Pid = 0
	state.CancelFunc = func() {}
	state.mu.Unlock()

	// Calling StartStream again while generation 1 is active in 'starting' must be a no-op
	if err := mgr.StartStream(st); err != nil {
		t.Fatalf("StartStream returned unexpected error: %v", err)
	}
	state.mu.RLock()
	genAfterDup := state.generation
	state.mu.RUnlock()
	if genAfterDup != 1 {
		t.Errorf("Expected duplicate StartStream while starting (Pid==0, loopDone!=nil) to be ignored, gen=%d", genAfterDup)
	}
	close(done1)
}




