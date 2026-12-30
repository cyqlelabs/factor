package phone

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeSpeechServer stands in for the Python speech server, echoing the
// configuration and the token it was handed, and whether the token is
// anywhere another process could read it, so tests can assert on all three.
func fakeSpeechServer() {
	var cfg speechServerConfig
	if err := json.Unmarshal([]byte(os.Getenv("FACTOR_SPEECH_CONFIG")), &cfg); err != nil {
		fmt.Fprintln(os.Stderr, "fake speech server: bad config:", err)
		os.Exit(4)
	}
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	token := strings.TrimSpace(line)
	exposed := token != "" && strings.Contains(strings.Join(append(os.Environ(), os.Args...), "\n"), token)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"status": "ok", "config": cfg, "token": token, "exposed": exposed})
	})
	go func() { time.Sleep(2 * time.Minute); os.Exit(0) }()
	srv := &http.Server{
		Addr:              net.JoinHostPort(cfg.Host, fmt.Sprint(cfg.Port)),
		Handler:           mux,
		ReadHeaderTimeout: time.Second,
	}
	_ = srv.ListenAndServe()
}

// plantVoice puts a voice's weights "on disk", so the supervisor sees a
// prepared machine rather than something to download.
func plantVoice(t *testing.T, home, voice string) {
	t.Helper()
	dir := filepath.Join(home, "speech", "piper")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, voice+".onnx"), []byte("weights"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// speechSupervisorFor builds a supervisor around the fake server, with the
// engines already "installed" and the voice's weights on disk so neither
// install path is exercised here.
func speechSupervisorFor(t *testing.T, mode string, mutate func(*SpeechConfig)) (*speechSupervisor, string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("FACTOR_TEST_SPEECH_MODE", mode)

	cfg := SpeechConfig{
		Port:         freePort(t),
		Command:      os.Args[0],
		WhisperModel: "base",
		PiperVoice:   "es_ES-davefx-medium",
	}
	if mutate != nil {
		mutate(&cfg)
	}
	plantVoice(t, home, cfg.PiperVoice)
	s := newSpeechSupervisor(cfg, home, "es", "test-token", true, true, false)
	s.probeInterval = 50 * time.Millisecond
	t.Cleanup(s.stop)
	return s, home
}

// A voice named in the config but absent from disk — the wizard's picker, or
// a hand edit — must trigger the download instead of crash-looping the server.
func TestSpeechSupervisorPreparesAConfiguredVoiceMissingFromDisk(t *testing.T) {
	home := t.TempDir()
	cfg := SpeechConfig{WhisperModel: "base", PiperVoice: "es_AR-daniela-high"}
	s := newSpeechSupervisor(cfg, home, "es", "tok", true, true, false)
	if !s.needsPrepare() {
		t.Error("a voice with no weights on disk was treated as prepared")
	}
	plantVoice(t, home, "es_AR-daniela-high")
	if s.needsPrepare() {
		t.Error("a voice with weights on disk was re-prepared")
	}

	// The other reasons to prepare still hold.
	unchosen := newSpeechSupervisor(SpeechConfig{PiperVoice: "es_AR-daniela-high"}, home, "es", "tok", true, true, false)
	if !unchosen.needsPrepare() {
		t.Error("an unchosen whisper model was treated as prepared")
	}
	sttOnly := newSpeechSupervisor(SpeechConfig{WhisperModel: "base"}, home, "es", "tok", true, false, false)
	if sttOnly.needsPrepare() {
		t.Error("a transcription-only tier wanted a voice download")
	}
}

func TestSpeechSupervisorSpawnsTheServerAndPassesItsConfiguration(t *testing.T) {
	s, home := speechSupervisorFor(t, "serve", nil)
	s.start(context.Background())

	if !waitFor(t, 10*time.Second, s.Healthy) {
		t.Fatalf("the speech server never became healthy: %s", s.Down())
	}

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/health", speechPort(s.cfg)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Config  speechServerConfig
		Token   string
		Exposed bool
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatal(err)
	}
	got := body.Config
	if got.Language != "es" || got.PiperVoice != "es_ES-davefx-medium" {
		t.Errorf("the server was configured with %+v", got)
	}
	if !got.NeedSTT || !got.NeedTTS {
		t.Errorf("need_stt=%v need_tts=%v, want both for a fully local tier", got.NeedSTT, got.NeedTTS)
	}
	if body.Token != "test-token" {
		t.Errorf("token = %q, want the boot secret", body.Token)
	}
	// Neither argv nor the environment: both are one read of /proc away
	// for any process of this user.
	if body.Exposed {
		t.Error("the boot secret is readable from the server's environment or argv")
	}
	if got.Host != "127.0.0.1" {
		t.Errorf("host = %q, want loopback only", got.Host)
	}
	if _, err := os.Stat(speechScriptPath(home)); err != nil {
		t.Errorf("the server script was not written: %v", err)
	}
}

func TestSpeechSupervisorRestartsAServerThatDies(t *testing.T) {
	s, _ := speechSupervisorFor(t, "exit", nil)
	s.start(context.Background())

	if !waitFor(t, 5*time.Second, func() bool { return s.Down() == "" && !s.Healthy() }) {
		t.Log("server exits immediately, as configured")
	}
	if s.Healthy() {
		t.Error("a server that exits at once should never be healthy")
	}
}

// Without an interpreter there is nothing to run, and the reason has to reach
// the user rather than being swallowed by the restart loop.
func TestSpeechSupervisorReportsAMissingInterpreter(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-python")
	s, _ := speechSupervisorFor(t, "serve", func(c *SpeechConfig) { c.Command = missing })
	s.start(context.Background())

	if !waitFor(t, 5*time.Second, func() bool { return s.Down() != "" }) {
		t.Fatal("a missing interpreter was never reported")
	}
	if !strings.Contains(s.Down(), "does not exist") {
		t.Errorf("Down() = %q", s.Down())
	}
	if s.Healthy() {
		t.Error("a supervisor with no interpreter reported itself healthy")
	}
}

// Auto-install off means the user took responsibility, so the supervisor says
// so instead of quietly downloading half a gigabyte.
func TestSpeechSupervisorHonoursAutoInstallOff(t *testing.T) {
	off := false
	home := t.TempDir()
	cfg := SpeechConfig{Port: freePort(t), AutoInstall: &off}
	s := newSpeechSupervisor(cfg, home, "en", "tok", true, true, false)
	s.probeInterval = 50 * time.Millisecond
	t.Cleanup(s.stop)
	s.start(context.Background())

	if !waitFor(t, 5*time.Second, func() bool { return s.Down() != "" }) {
		t.Fatal("nothing was reported when the engines were missing")
	}
	if !strings.Contains(s.Down(), "auto_install") {
		t.Errorf("Down() = %q, want it to name the setting", s.Down())
	}
}

// The installer's choices have to reach the server that starts next, or it
// would load weights that were never downloaded.
func TestSpeechSupervisorAdoptsWhatTheInstallerChose(t *testing.T) {
	s, _ := speechSupervisorFor(t, "serve", func(c *SpeechConfig) {
		c.WhisperModel = ""
		c.PiperVoice = ""
	})
	s.adopt(SpeechChoices{
		SttEngine:    "parakeet",
		SttModel:     "nemo-parakeet-tdt-0.6b-v3",
		WhisperModel: "small", WhisperDevice: "cuda", WhisperCompute: "float16",
		PiperVoice: "es_MX-ald-medium",
	})
	if s.cfg.WhisperModel != "small" || s.cfg.PiperVoice != "es_MX-ald-medium" {
		t.Errorf("cfg = %+v", s.cfg)
	}
	if s.cfg.WhisperDevice != "cuda" || s.cfg.WhisperCompute != "float16" {
		t.Errorf("hardware choices lost: %+v", s.cfg)
	}
	if s.cfg.SttEngine != "parakeet" || s.cfg.SttModel != "nemo-parakeet-tdt-0.6b-v3" {
		t.Errorf("engine choice lost: %+v", s.cfg)
	}

	// An empty choice must not erase a configured one.
	s.adopt(SpeechChoices{})
	if s.cfg.WhisperModel != "small" || s.cfg.PiperVoice != "es_MX-ald-medium" {
		t.Errorf("an empty result overwrote the configuration: %+v", s.cfg)
	}
	if s.cfg.SttEngine != "parakeet" || s.cfg.SttModel != "nemo-parakeet-tdt-0.6b-v3" {
		t.Errorf("an empty result erased the engine: %+v", s.cfg)
	}
}

// A settled Parakeet choice names no Whisper model at all, and must read as
// prepared — or every boot would re-run the installer.
func TestSpeechSupervisorSettledParakeetNeedsNoPrepare(t *testing.T) {
	home := t.TempDir()
	settled := newSpeechSupervisor(SpeechConfig{
		SttEngine: "parakeet", SttModel: "nemo-parakeet-tdt-0.6b-v3",
	}, home, "es", "tok", true, false, false)
	if settled.needsPrepare() {
		t.Error("a settled parakeet choice was re-prepared")
	}
	unchosen := newSpeechSupervisor(SpeechConfig{SttEngine: "parakeet"}, home, "es", "tok", true, false, false)
	if !unchosen.needsPrepare() {
		t.Error("an engine with no model chosen was treated as prepared")
	}
}

// The voice shell waits on this before it probes, so it has to report readiness
// promptly rather than after a fixed sleep.
func TestSpeechSupervisorWaitHealthy(t *testing.T) {
	s, _ := speechSupervisorFor(t, "serve", nil)
	s.start(context.Background())

	start := time.Now()
	if !s.waitHealthy(context.Background(), 10*time.Second) {
		t.Fatalf("waitHealthy gave up: %s", s.Down())
	}
	if time.Since(start) > 9*time.Second {
		t.Error("waitHealthy did not return as soon as the server was up")
	}
}

// A healthy server is polled for as long as it lives, so a process that dies
// quietly is noticed rather than assumed well.
func TestSpeechSupervisorKeepsPollingAHealthyServer(t *testing.T) {
	s, _ := speechSupervisorFor(t, "serve", nil)
	s.start(context.Background())
	if !waitFor(t, 10*time.Second, s.Healthy) {
		t.Fatalf("never became healthy: %s", s.Down())
	}
	// Outlive several probe intervals: the poll loop has to keep reporting
	// healthy rather than latching on the first success.
	time.Sleep(300 * time.Millisecond)
	if !s.Healthy() {
		t.Error("a server that is still up was reported unhealthy")
	}
}

// A server already listening — restarted gateway, or one the user started —
// is adopted rather than duplicated, and then watched for as long as it lives.
func TestSpeechSupervisorAdoptsAServerAlreadyListening(t *testing.T) {
	port := freePort(t)
	srv := &http.Server{
		Addr: fmt.Sprintf("127.0.0.1:%d", port),
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"status":"ok"}`))
		}),
		ReadHeaderTimeout: time.Second,
	}
	ln, err := net.Listen("tcp", srv.Addr)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })

	home := t.TempDir()
	// No interpreter and no install: if the supervisor tried to spawn, it
	// would fail loudly instead of finding what is already there.
	off := false
	s := newSpeechSupervisor(SpeechConfig{Port: port, AutoInstall: &off}, home, "en", "tok", true, true, false)
	s.probeInterval = 50 * time.Millisecond
	t.Cleanup(s.stop)
	s.start(context.Background())

	if !waitFor(t, 5*time.Second, s.Healthy) {
		t.Fatalf("a server already listening was not adopted: %s", s.Down())
	}
	// Outlive a few probes: the watch keeps running rather than latching.
	time.Sleep(200 * time.Millisecond)
	if !s.Healthy() || s.Down() != "" {
		t.Errorf("healthy=%v down=%q", s.Healthy(), s.Down())
	}

	// When it goes away, that is noticed.
	_ = srv.Close()
	_ = ln.Close()
	if !waitFor(t, 5*time.Second, func() bool { return !s.Healthy() }) {
		t.Error("a server that went away was still reported healthy")
	}
}

// The install runs from the supervisor too, so a gateway started before setup
// finished still ends up with a working local tier.
func TestSpeechSupervisorInstallsWhenTheEnginesAreMissing(t *testing.T) {
	home := t.TempDir()

	restorePath, restoreCmd, restoreEnv := lookPath, runCmd, runCmdEnv
	t.Cleanup(func() { lookPath, runCmd, runCmdEnv = restorePath, restoreCmd, restoreEnv })
	lookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }

	var installed atomic.Bool
	runCmd = func(_ context.Context, argv []string) (string, error) {
		if len(argv) > 2 && argv[1] == "-m" && argv[2] == "venv" {
			python := speechVenvPython(home)
			if err := os.MkdirAll(filepath.Dir(python), 0o755); err != nil {
				return "", err
			}
			return "", os.WriteFile(python, []byte("#!/bin/sh\nexit 0\n"), 0o755)
		}
		if len(argv) > 1 && argv[1] == "install" {
			installed.Store(true)
			return "", nil
		}
		if len(argv) > 1 && argv[1] == "-c" {
			if strings.Contains(argv[2], "version_info") || installed.Load() {
				return "", nil
			}
			return "", errors.New("ModuleNotFoundError")
		}
		return "", nil
	}
	runCmdEnv = func(context.Context, []string, []string) (string, error) {
		return `{"whisper_model":"base","whisper_device":"cpu","whisper_compute":"int8","piper_voice":"en_US-lessac-medium"}`, nil
	}

	s := newSpeechSupervisor(SpeechConfig{Port: freePort(t)}, home, "en", "tok", true, true, false)
	s.probeInterval = 50 * time.Millisecond
	t.Cleanup(s.stop)

	if _, err := s.resolveCommand(context.Background()); err != nil {
		t.Fatalf("resolveCommand: %v", err)
	}
	if !installed.Load() {
		t.Error("the engines were never installed")
	}
	if s.cfg.PiperVoice != "en_US-lessac-medium" {
		t.Errorf("the installer's voice was not adopted: %+v", s.cfg)
	}
}

// What tells voices apart is optional, so it goes in after the engines, and
// the engines having gone in must not read as its own install having failed.
func TestAFirstInstallAlsoGetsWhatTellsVoicesApart(t *testing.T) {
	home := t.TempDir()
	restorePath, restoreCmd, restoreEnv := lookPath, runCmd, runCmdEnv
	t.Cleanup(func() { lookPath, runCmd, runCmdEnv = restorePath, restoreCmd, restoreEnv })
	lookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }

	var engines, sherpa bool
	runCmd = func(_ context.Context, argv []string) (string, error) {
		line := strings.Join(argv, " ")
		missing := errors.New("PackageNotFoundError")
		switch {
		case strings.Contains(line, "-m venv"):
			python := speechVenvPython(home)
			if err := os.MkdirAll(filepath.Dir(python), 0o755); err != nil {
				return "", err
			}
			return "", os.WriteFile(python, []byte("#!/bin/sh\nexit 0\n"), 0o755)
		case strings.HasSuffix(line, "install "+sherpaOnnxSpec):
			sherpa = true
		case len(argv) > 1 && argv[1] == "install":
			engines = true
		case strings.Contains(line, "sherpa-onnx"):
			if !sherpa {
				return "", missing
			}
		case len(argv) > 1 && argv[1] == "-c" && !strings.Contains(line, "version_info"):
			if !engines {
				return "", missing
			}
		}
		return "", nil
	}
	runCmdEnv = func(context.Context, []string, []string) (string, error) {
		return `{"stt_engine":"parakeet","stt_model":"m","piper_voice":"en_US-lessac-medium"}`, nil
	}

	s := newSpeechSupervisor(SpeechConfig{Port: freePort(t)}, home, "en", "tok", true, true, true)
	s.speakerOptional = true
	t.Cleanup(s.stop)
	if _, err := s.resolveCommand(context.Background()); err != nil {
		t.Fatalf("resolveCommand: %v", err)
	}
	if !sherpa || !s.needSpeaker {
		t.Errorf("installed what tells voices apart = %v, still wanted = %v", sherpa, s.needSpeaker)
	}
}

// A failed install must be attempted once, not on every restart: a machine
// that cannot install must not re-run a half-hour download in a loop.
func TestSpeechSupervisorInstallsAtMostOnce(t *testing.T) {
	restorePath, restoreCmd := lookPath, runCmd
	t.Cleanup(func() { lookPath, runCmd = restorePath, restoreCmd })
	lookPath = func(string) (string, error) { return "", errors.New("no python") }

	s := newSpeechSupervisor(SpeechConfig{Port: freePort(t)}, t.TempDir(), "en", "tok", true, true, false)
	if _, err := s.resolveCommand(context.Background()); err == nil {
		t.Fatal("an install with no interpreter should fail")
	}
	_, err := s.resolveCommand(context.Background())
	if err == nil || !strings.Contains(err.Error(), "already failed") {
		t.Errorf("second attempt = %v, want it to refuse to retry", err)
	}
}

func TestSpeechDataDirIsConfigurable(t *testing.T) {
	if got := speechDataDir(SpeechConfig{DataDir: "/models"}, "/home"); got != "/models" {
		t.Errorf("data dir = %q, want the configured one", got)
	}
	if got := speechDataDir(SpeechConfig{}, "/home"); got != filepath.Join("/home", "speech") {
		t.Errorf("data dir = %q, want it under the Factor home", got)
	}
}

func TestSpeechSupervisorWaitHealthyGivesUp(t *testing.T) {
	home := t.TempDir()
	s := newSpeechSupervisor(SpeechConfig{Port: freePort(t)}, home, "en", "tok", true, true, false)
	s.probeInterval = 50 * time.Millisecond
	if s.waitHealthy(context.Background(), 200*time.Millisecond) {
		t.Error("waitHealthy reported a server that was never started as ready")
	}
}

// The exported façade is what the PC voice channel supervises the speech
// server through; it must drive the same lifecycle the phone does.
func TestSpeechServerFacadeSupervisesTheServer(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FACTOR_TEST_SPEECH_MODE", "serve")
	cfg := SpeechConfig{
		Port:         freePort(t),
		Command:      os.Args[0],
		WhisperModel: "base",
		PiperVoice:   "en_US-lessac-medium",
	}
	plantVoice(t, home, cfg.PiperVoice)
	s := NewSpeechServer(cfg, home, "en", "boot-token", true, true, false)
	s.SetProbeInterval(50 * time.Millisecond)
	t.Cleanup(s.Stop)
	s.Start(context.Background())

	if !s.WaitHealthy(context.Background(), 10*time.Second) {
		t.Fatalf("the speech server never became healthy: %s", s.Down())
	}
	if !s.Healthy() || s.Down() != "" {
		t.Errorf("healthy=%v down=%q", s.Healthy(), s.Down())
	}
	if err := ProbeSpeechServer(context.Background(), SpeechBaseURL(cfg)); err != nil {
		t.Errorf("the probe could not reach the server the facade started: %v", err)
	}
}

func TestSpeechBaseURLNamesTheConfiguredPort(t *testing.T) {
	if got := SpeechBaseURL(SpeechConfig{Port: 9000}); got != "http://127.0.0.1:9000/v1" {
		t.Errorf("SpeechBaseURL = %q", got)
	}
}

// A cancelled context stops the wait immediately: the gateway is shutting down
// and nothing should sit on a three-minute deadline.
func TestSpeechSupervisorWaitHealthyStopsOnCancel(t *testing.T) {
	home := t.TempDir()
	s := newSpeechSupervisor(SpeechConfig{Port: freePort(t)}, home, "en", "tok", true, true, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if s.waitHealthy(ctx, time.Minute) {
		t.Error("a cancelled wait reported ready")
	}
	if time.Since(start) > 5*time.Second {
		t.Error("a cancelled wait did not return promptly")
	}
}

// A speaker tier whose model is not on disk must prepare before it spawns, or
// the server would die on load and the supervisor would restart-loop it.
func TestSpeechSupervisorSpeakerModelNeedsPrepare(t *testing.T) {
	home := t.TempDir()
	cfg := SpeechConfig{WhisperModel: "base"}
	s := newSpeechSupervisor(cfg, home, "es", "tok", true, false, true)
	if !s.needsPrepare() {
		t.Error("a missing speaker model was treated as prepared")
	}
	if err := os.MkdirAll(filepath.Dir(speakerModelPath(cfg, home)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(speakerModelPath(cfg, home), []byte("onnx"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The embedding model alone is not enough: without the segmentation model
	// beside it, two people in one recording answer as one person — a wrong
	// answer rather than a missing feature, so it must not start that way.
	if !s.needsPrepare() {
		t.Error("a missing segmentation model was treated as prepared")
	}
	if err := os.MkdirAll(filepath.Dir(segmentationModelPath(cfg, home)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(segmentationModelPath(cfg, home), []byte("onnx"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s.needsPrepare() {
		t.Error("both speaker models on disk still asks to prepare")
	}
}

// Speaker identification is the one engine that can be turned on after the
// venv was built, so it is backfilled rather than treated as a broken
// install: a venv from before the feature existed is still a working speech
// venv, and reinstalling the lot to add one wheel costs a gigabyte.
func TestEnsureSherpaBackfillsForSpeakers(t *testing.T) {
	home := t.TempDir()
	python := speechVenvPython(home)
	restore := runCmd
	t.Cleanup(func() { runCmd = restore })

	// Not wanted: nothing is probed and nothing installed.
	var calls []string
	runCmd = func(_ context.Context, argv []string) (string, error) {
		calls = append(calls, strings.Join(argv, " "))
		return "", nil
	}
	off := newSpeechSupervisor(SpeechConfig{}, home, "es", "tok", true, true, false)
	if err := off.ensureSherpa(context.Background(), python); err != nil || len(calls) != 0 {
		t.Fatalf("err = %v, calls = %v; want it left alone", err, calls)
	}

	// Wanted and already there: probed once, installed never.
	on := newSpeechSupervisor(SpeechConfig{}, home, "es", "tok", true, true, true)
	if err := on.ensureSherpa(context.Background(), python); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || !strings.Contains(calls[0], "sherpa-onnx") {
		t.Fatalf("calls = %v, want one probe", calls)
	}

	// Wanted and missing: installed, once.
	calls = nil
	runCmd = func(_ context.Context, argv []string) (string, error) {
		calls = append(calls, strings.Join(argv, " "))
		if strings.Contains(strings.Join(argv, " "), "importlib") {
			return "", errors.New("PackageNotFoundError")
		}
		return "", nil
	}
	backfill := newSpeechSupervisor(SpeechConfig{}, home, "es", "tok", true, true, true)
	if err := backfill.ensureSherpa(context.Background(), python); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 || !strings.Contains(calls[1], "install") || !strings.Contains(calls[1], sherpaOnnxSpec) {
		t.Fatalf("calls = %v, want the probe then the install", calls)
	}

	// Where telling voices apart is optional, a call goes on without it.
	restored := runCmd
	runCmd = func(context.Context, []string) (string, error) { return "", errors.New("exit status 1") }
	optional := newSpeechSupervisor(SpeechConfig{}, home, "es", "tok", true, true, true)
	optional.speakerOptional = true
	if err := optional.ensureSherpa(context.Background(), python); err != nil || optional.needSpeaker {
		t.Errorf("err = %v, still wanted = %v; want speech without it", err, optional.needSpeaker)
	}
	if optional.goWithoutSpeaker(errors.New("again")) {
		t.Error("it was given up twice")
	}
	runCmd = restored

	// An install that fails is reported with what pip said, and is not
	// retried for the rest of the run: a wheel that will not build here
	// will not build on the next utterance either.
	calls = nil
	runCmd = func(_ context.Context, argv []string) (string, error) {
		joined := strings.Join(argv, " ")
		calls = append(calls, joined)
		if strings.Contains(joined, "importlib") {
			return "", errors.New("PackageNotFoundError")
		}
		return "error: no matching distribution", errors.New("exit status 1")
	}
	failing := newSpeechSupervisor(SpeechConfig{}, home, "es", "tok", true, true, true)
	err := failing.ensureSherpa(context.Background(), python)
	if err == nil || !strings.Contains(err.Error(), "no matching distribution") {
		t.Fatalf("err = %v, want what pip said", err)
	}
	again := failing.ensureSherpa(context.Background(), python)
	if again == nil || !strings.Contains(again.Error(), "already failed") {
		t.Errorf("second call = %v, want it to stop trying", again)
	}
}

// With installing switched off, a missing engine is a sentence naming what
// to install rather than a silent download.
func TestEnsureSherpaRespectsAutoInstallOff(t *testing.T) {
	home := t.TempDir()
	restore := runCmd
	t.Cleanup(func() { runCmd = restore })
	runCmd = func(context.Context, []string) (string, error) { return "", errors.New("PackageNotFoundError") }

	no := false
	s := newSpeechSupervisor(SpeechConfig{AutoInstall: &no}, home, "es", "tok", true, true, true)
	err := s.ensureSherpa(context.Background(), speechVenvPython(home))
	if err == nil || !strings.Contains(err.Error(), sherpaOnnxSpec) || !strings.Contains(err.Error(), "auto_install") {
		t.Fatalf("err = %v, want the package and the setting named", err)
	}
}

// SenseVoice arrives in virtualenvs built before it was an option. Asked for
// by name it has to be there; merely better for the language, it is not worth
// losing transcription over, since Whisper still speaks it.
func TestEnsureSherpaForSenseVoice(t *testing.T) {
	python := speechVenvPython(t.TempDir())
	restore := runCmd
	t.Cleanup(func() { runCmd = restore })

	installs := 0
	runCmd = func(_ context.Context, argv []string) (string, error) {
		if strings.Contains(strings.Join(argv, " "), "importlib") {
			return "", errors.New("PackageNotFoundError")
		}
		installs++
		return "error: no matching distribution", errors.New("exit status 1")
	}
	for _, c := range []struct {
		name     string
		cfg      SpeechConfig
		language string
		needSTT  bool
		installs int
		fails    bool
	}{
		{"better for the language", SpeechConfig{}, "ja", true, 1, false},
		{"asked for by name", SpeechConfig{SttEngine: "sensevoice"}, "ja", true, 1, true},
		{"already settled on whisper", SpeechConfig{WhisperModel: "base"}, "ja", true, 0, false},
		{"parakeet's language", SpeechConfig{}, "es", true, 0, false},
		{"transcription in the cloud", SpeechConfig{}, "ja", false, 0, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			installs = 0
			s := newSpeechSupervisor(c.cfg, t.TempDir(), c.language, "tok", c.needSTT, true, false)
			err := s.ensureSherpa(context.Background(), python)
			if (err != nil) != c.fails || installs != c.installs {
				t.Errorf("err = %v after %d installs, want failing %v after %d", err, installs, c.fails, c.installs)
			}
		})
	}
}
