package phone

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/cyqlelabs/factor/internal/childproc"
)

// A local tier with no server named is the case the wizard writes, and the one
// that has to work without the user doing anything: it resolves to the server
// Factor runs itself.
func TestLocalTierWithoutABaseURLIsManaged(t *testing.T) {
	cases := []struct {
		name          string
		mutate        func(*Config)
		wantSTTLocal  bool
		wantTTSLocal  bool
		wantTier      int
		wantSTTManage bool
		wantTTSManage bool
	}{
		{
			name:          "fully local audio",
			mutate:        func(c *Config) { c.STT.Provider = providerLocalOpenAI; c.TTS.Provider = providerLocalOpenAI },
			wantTier:      4,
			wantSTTManage: true,
			wantTTSManage: true,
		},
		{
			name:          "local transcription only",
			mutate:        func(c *Config) { c.STT.Provider = providerLocalOpenAI },
			wantTier:      2,
			wantSTTManage: true,
		},
		{
			name:          "local voice only",
			mutate:        func(c *Config) { c.TTS.Provider = providerLocalOpenAI },
			wantTier:      3,
			wantTTSManage: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg := prepared(t, c.mutate)
			if err := cfg.validate(); err != nil {
				t.Fatalf("validate rejected a managed local tier: %v", err)
			}
			if !cfg.managedSpeech() {
				t.Fatal("a local tier with no base_url should be Factor's own server")
			}
			if got := cfg.Tier(); got != c.wantTier {
				t.Errorf("Tier() = %d, want %d", got, c.wantTier)
			}
			want := speechBaseURL(cfg.SpeechServer)
			if c.wantSTTManage && cfg.STT.BaseURL != want {
				t.Errorf("stt.base_url = %q, want the managed server %q", cfg.STT.BaseURL, want)
			}
			if c.wantTTSManage && cfg.TTS.BaseURL != want {
				t.Errorf("tts.base_url = %q, want the managed server %q", cfg.TTS.BaseURL, want)
			}
		})
	}
}

// A user who runs their own server keeps it: nothing is installed or
// supervised on their behalf, and their endpoint is left exactly as written.
func TestAnExplicitBaseURLIsNotManaged(t *testing.T) {
	cfg := prepared(t, func(c *Config) {
		c.STT.Provider = providerLocalOpenAI
		c.STT.BaseURL = "http://127.0.0.1:9999/v1/"
		c.TTS.Provider = providerLocalOpenAI
		c.TTS.BaseURL = "http://127.0.0.1:9999/v1"
	})
	if cfg.managedSpeech() {
		t.Fatal("a base_url the user set should not be treated as Factor's own server")
	}
	if cfg.STT.BaseURL != "http://127.0.0.1:9999/v1" {
		t.Errorf("stt.base_url = %q, want the trailing slash trimmed and nothing else", cfg.STT.BaseURL)
	}
}

// The managed server must never be handed the cloud keys kept for fallback,
// and a server the user runs must never be handed Factor's boot secret.
func TestOnlyTheManagedSpeechServerGetsTheBootSecret(t *testing.T) {
	managed := prepared(t, func(c *Config) {
		c.STT.Provider = providerLocalOpenAI
		c.TTS.Provider = providerLocalOpenAI
	})
	p := &Phone{token: "boot-secret"}
	if got := p.transcriber(managed); got.Token != "boot-secret" {
		t.Errorf("the managed server got %q, want the boot secret", got.Token)
	}

	byo := prepared(t, func(c *Config) {
		c.STT.Provider = providerLocalOpenAI
		c.STT.BaseURL = "http://127.0.0.1:9999/v1"
		c.TTS.Provider = providerLocalOpenAI
		c.TTS.BaseURL = "http://127.0.0.1:9999/v1"
	})
	if up := p.speechUpstream(managed); up.token != "boot-secret" || up.baseURL != managed.TTS.BaseURL {
		t.Errorf("the bridge renders on %+v, want the managed server and its secret", up)
	}
	if up := p.speechUpstream(byo); up.token != "" || up.baseURL != "http://127.0.0.1:9999/v1" {
		t.Errorf("the bridge renders on %+v, want the user's server and no secret", up)
	}
	if got := p.transcriber(byo).Token; got != "" {
		t.Errorf("a transcriber the user runs got %q, want no secret at all", got)
	}

	// One tier on Factor's server does not vouch for the other's.
	mixed := prepared(t, func(c *Config) {
		c.STT.Provider = providerLocalOpenAI
		c.STT.BaseURL = "http://127.0.0.1:9999/v1"
		c.TTS.Provider = providerLocalOpenAI
	})
	if got := p.transcriber(mixed).Token; got != "" {
		t.Errorf("the user's transcriber got %q because the voice is Factor's own", got)
	}
}

// Patter's OpenAI adapter posts whatever model it is given; a blank one would
// put "model": null on the wire, which a stricter server rejects.
func TestLocalVoiceGetsAModelIdTheDialectAccepts(t *testing.T) {
	cfg := prepared(t, func(c *Config) { c.TTS.Provider = providerLocalOpenAI })
	if got := renderShellConfig(cfg, 8724, "t").TTS.Model; got != localTTSModel {
		t.Errorf("tts model = %q, want %q", got, localTTSModel)
	}
	cfg = prepared(t, func(c *Config) {
		c.TTS.Provider = providerLocalOpenAI
		c.TTS.Model = "kokoro"
	})
	if got := renderShellConfig(cfg, 8724, "t").TTS.Model; got != "kokoro" {
		t.Errorf("tts model = %q, want the configured one kept", got)
	}
}

// The speech server only loads the half of the pipeline the tier actually
// uses: a tier-2 machine must not pay for a voice it will never speak.
func TestSpeechServerOnlyLoadsTheHalvesTheTierUses(t *testing.T) {
	cfg := prepared(t, func(c *Config) { c.STT.Provider = providerLocalOpenAI })
	rendered := renderSpeechConfig(cfg.SpeechServer, "/home", cfg.Language,
		cfg.localSTT(), cfg.localTTS(), false)
	if !rendered.NeedSTT || rendered.NeedTTS {
		t.Errorf("need_stt=%v need_tts=%v, want transcription only", rendered.NeedSTT, rendered.NeedTTS)
	}
	if rendered.Port != defaultSpeechPort {
		t.Errorf("port = %d, want %d", rendered.Port, defaultSpeechPort)
	}
	if rendered.DataDir != filepath.Join("/home", "speech") {
		t.Errorf("data_dir = %q, want it under the Factor home", rendered.DataDir)
	}
}

// The language reaches the server, because it is what picks the voice and
// tells the transcriber what it is listening to.
func TestSpeechConfigCarriesTheLanguage(t *testing.T) {
	cfg := prepared(t, func(c *Config) {
		c.Language = "es-MX"
		c.TTS.Provider = providerLocalOpenAI
	})
	rendered := renderSpeechConfig(cfg.SpeechServer, "/home", cfg.Language, false, true, false)
	if rendered.Language != "es-MX" {
		t.Errorf("language = %q, want it passed through untouched", rendered.Language)
	}
}

func TestSpeechChoicesSummary(t *testing.T) {
	cases := []struct {
		choices SpeechChoices
		want    string
	}{
		{SpeechChoices{WhisperModel: "small", WhisperDevice: "cpu", PiperVoice: "es_ES-davefx-medium"},
			"small · es_ES-davefx-medium"},
		{SpeechChoices{WhisperModel: "small", WhisperDevice: "cuda", PiperVoice: "en_US-lessac-medium"},
			"small on cuda · en_US-lessac-medium"},
		{SpeechChoices{WhisperModel: "base", WhisperDevice: "cpu"}, "base"},
		{SpeechChoices{SttEngine: "parakeet", SttModel: "nemo-parakeet-tdt-0.6b-v3",
			PiperVoice: "es_ES-davefx-medium"},
			"nemo-parakeet-tdt-0.6b-v3 · es_ES-davefx-medium"},
		// A parakeet choice with no model named still says which engine runs.
		{SpeechChoices{SttEngine: "parakeet"}, "parakeet"},
		{SpeechChoices{SttEngine: "sensevoice", SttModel: "sense-voice-small-2024-07-17"},
			"sense-voice-small-2024-07-17"},
	}
	for _, c := range cases {
		if got := c.choices.Summary(); got != c.want {
			t.Errorf("Summary() = %q, want %q", got, c.want)
		}
	}
}

// The installer's answer is the last JSON line; everything before it is
// progress the engines write to stderr as they download.
func TestParseSpeechChoices(t *testing.T) {
	out := strings.Join([]string{
		"[speechserver] resolving a voice language=es",
		"Downloading model.onnx: 100%|####| 63.2M/63.2M",
		`{"whisper_model":"small","whisper_device":"cuda","whisper_compute":"float16","piper_voice":"es_ES-davefx-medium"}`,
	}, "\n")
	choices, err := parseSpeechChoices(out)
	if err != nil {
		t.Fatalf("parseSpeechChoices: %v", err)
	}
	if choices.WhisperModel != "small" || choices.PiperVoice != "es_ES-davefx-medium" {
		t.Errorf("parsed %+v", choices)
	}
	if choices.WhisperDevice != "cuda" || choices.WhisperCompute != "float16" {
		t.Errorf("hardware choices lost: %+v", choices)
	}
}

// A Parakeet result names no Whisper model at all — the config must not claim
// weights the disk does not have — so the parser accepts stt_model as the
// sign that the installer answered.
func TestParseSpeechChoicesAcceptsAParakeetResult(t *testing.T) {
	out := `{"stt_engine":"parakeet","stt_model":"nemo-parakeet-tdt-0.6b-v3","whisper_model":"","piper_voice":"es_ES-davefx-medium"}`
	choices, err := parseSpeechChoices(out)
	if err != nil {
		t.Fatalf("parseSpeechChoices: %v", err)
	}
	if choices.SttEngine != "parakeet" || choices.SttModel != "nemo-parakeet-tdt-0.6b-v3" {
		t.Errorf("parsed %+v", choices)
	}
	if choices.WhisperModel != "" {
		t.Errorf("a whisper model appeared from nowhere: %+v", choices)
	}
}

func TestParseSpeechChoicesRejectsSilence(t *testing.T) {
	if _, err := parseSpeechChoices("Traceback (most recent call last):\nOSError: no space left"); err == nil {
		t.Fatal("an installer that printed no result should be an error")
	}
}

// A venv without the engines is not a usable interpreter: reporting it as
// ready would make the supervisor restart-loop against an ImportError.
func TestFindSpeechPythonRequiresTheEngines(t *testing.T) {
	home := t.TempDir()
	if _, ok := FindSpeechPython(home); ok {
		t.Fatal("an empty home should have no speech interpreter")
	}

	python := speechVenvPython(home)
	if err := os.MkdirAll(filepath.Dir(python), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(python, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	restore := runCmd
	t.Cleanup(func() { runCmd = restore })
	runCmd = func(context.Context, []string) (string, error) {
		return "", errors.New("ModuleNotFoundError: faster_whisper")
	}
	if _, ok := FindSpeechPython(home); ok {
		t.Error("a venv missing the engines should not be reported as usable")
	}

	var probe string
	runCmd = func(_ context.Context, argv []string) (string, error) {
		probe = strings.Join(argv, " ")
		return "", nil
	}
	if _, ok := FindSpeechPython(home); !ok {
		t.Error("a venv with the engines should be usable")
	}
	// All three engines are load-bearing: a venv from before Parakeet existed
	// must read as not-installed, so the upgrade path reinstalls it.
	for _, want := range []string{"faster-whisper", "piper-tts", "onnx-asr"} {
		if !strings.Contains(probe, want) {
			t.Errorf("the engine probe does not check %q: %s", want, probe)
		}
	}
}

// The pinned set is what the embedded server is written against, so the
// resampling wheel that 3.13 needs has to be in it.
func TestSpeechPackagesPinTheEngines(t *testing.T) {
	joined := strings.Join(speechPackages(), " ")
	for _, want := range []string{fasterWhisperSpec, piperSpec, sanottsSpec, onnxAsrSpec, "audioop-lts", "python_version"} {
		if !strings.Contains(joined, want) {
			t.Errorf("speechPackages() is missing %q: %v", want, speechPackages())
		}
	}
}

// The whole unattended install, from an empty home to a reported result: a
// virtualenv, the pinned engines, and the weights for the language.
func TestInstallSpeechBuildsTheVenvAndFetchesTheModels(t *testing.T) {
	home := t.TempDir()

	restorePath, restoreCmd, restoreEnv := lookPath, runCmd, runCmdEnv
	t.Cleanup(func() { lookPath, runCmd, runCmdEnv = restorePath, restoreCmd, restoreEnv })
	lookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }

	var ran [][]string
	runCmd = func(_ context.Context, argv []string) (string, error) {
		ran = append(ran, argv)
		// The version probe that decides whether an interpreter is new enough,
		// and the one that reports whether the engines are importable.
		if len(argv) > 1 && argv[1] == "-c" {
			if strings.Contains(argv[2], "version_info") {
				return "", nil
			}
			// Not installed until pip has run.
			for _, prior := range ran {
				if len(prior) > 1 && prior[1] == "install" {
					return "", nil
				}
			}
			return "", errors.New("ModuleNotFoundError")
		}
		if len(argv) > 2 && argv[1] == "-m" && argv[2] == "venv" {
			// Materialise the interpreter the installer will look for next.
			python := speechVenvPython(home)
			if err := os.MkdirAll(filepath.Dir(python), 0o755); err != nil {
				return "", err
			}
			return "", os.WriteFile(python, []byte("#!/bin/sh\n"), 0o755)
		}
		return "", nil
	}
	runCmdEnv = func(_ context.Context, argv []string, _ []string) (string, error) {
		ran = append(ran, argv)
		return `{"whisper_model":"tiny","whisper_device":"cpu","whisper_compute":"int8","piper_voice":"sw_CD-lanfrica-medium"}`, nil
	}

	var steps []string
	choices, err := InstallSpeech(context.Background(), home, "sw", SpeechConfig{}, true, true, false,
		func(format string, args ...any) { steps = append(steps, fmt.Sprintf(format, args...)) })
	if err != nil {
		t.Fatalf("InstallSpeech: %v", err)
	}
	if choices.PiperVoice != "sw_CD-lanfrica-medium" || choices.WhisperModel != "tiny" {
		t.Errorf("choices = %+v", choices)
	}

	var sawVenv, sawPip, sawPrepare bool
	for _, argv := range ran {
		joined := strings.Join(argv, " ")
		switch {
		case strings.Contains(joined, "-m venv"):
			sawVenv = true
		case strings.Contains(joined, "install"):
			sawPip = true
			for _, want := range []string{fasterWhisperSpec, piperSpec} {
				if !strings.Contains(joined, want) {
					t.Errorf("pip was not asked for %q: %s", want, joined)
				}
			}
		case strings.Contains(joined, "--prepare"):
			sawPrepare = true
		}
	}
	if !sawVenv || !sawPip || !sawPrepare {
		t.Errorf("venv=%v pip=%v prepare=%v — the install skipped a step", sawVenv, sawPip, sawPrepare)
	}
	if len(steps) == 0 {
		t.Error("the install reported no progress at all")
	}
}

// A machine with no usable Python cannot be fixed by downloading more, so it
// has to say so rather than half-building a virtualenv.
func TestInstallSpeechWithoutAPython(t *testing.T) {
	restore := lookPath
	t.Cleanup(func() { lookPath = restore })
	lookPath = func(string) (string, error) { return "", errors.New("not found") }

	_, err := InstallSpeech(context.Background(), t.TempDir(), "en", SpeechConfig{}, true, true, false, nil)
	if err == nil {
		t.Fatal("an install with no interpreter should fail")
	}
	if !strings.Contains(err.Error(), "Python") {
		t.Errorf("error = %q, want it to name the missing thing", err)
	}
}

// The installer takes its configuration through the environment, like every
// other child Factor spawns, so no secret is visible in argv.
func TestPrepareSpeechPassesConfigThroughTheEnvironment(t *testing.T) {
	home := t.TempDir()
	python := speechVenvPython(home)
	if err := os.MkdirAll(filepath.Dir(python), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(python, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	restoreCmd, restoreEnv := runCmd, runCmdEnv
	t.Cleanup(func() { runCmd, runCmdEnv = restoreCmd, restoreEnv })
	runCmd = func(context.Context, []string) (string, error) { return "", nil }

	var sawArgv []string
	var sawConfig speechServerConfig
	runCmdEnv = func(_ context.Context, argv []string, env []string) (string, error) {
		sawArgv = argv
		for _, entry := range env {
			if blob, ok := strings.CutPrefix(entry, "FACTOR_SPEECH_CONFIG="); ok {
				if err := json.Unmarshal([]byte(blob), &sawConfig); err != nil {
					return "", err
				}
			}
		}
		return fmt.Sprintf(`{"whisper_model":"base","whisper_device":"cpu","whisper_compute":"int8","piper_voice":%q}`,
			"es_ES-davefx-medium"), nil
	}

	choices, err := PrepareSpeech(context.Background(), home, "es", SpeechConfig{}, true, true, false, nil)
	if err != nil {
		t.Fatalf("PrepareSpeech: %v", err)
	}
	if choices.PiperVoice != "es_ES-davefx-medium" {
		t.Errorf("voice = %q", choices.PiperVoice)
	}
	if sawConfig.Language != "es" || !sawConfig.NeedTTS {
		t.Errorf("the installer was not told what to fetch: %+v", sawConfig)
	}
	if len(sawArgv) < 3 || sawArgv[2] != "--prepare" {
		t.Errorf("argv = %v, want the script run with --prepare", sawArgv)
	}
	for _, arg := range sawArgv {
		if strings.Contains(arg, "es_ES") || strings.Contains(arg, "{") {
			t.Errorf("configuration leaked into argv: %v", sawArgv)
		}
	}
	if _, err := os.Stat(speechScriptPath(home)); err != nil {
		t.Errorf("the speech server script was not written: %v", err)
	}
}

// The engine choice has to reach the server process, or prepare would decide
// Parakeet and the runtime would load Whisper.
func TestRenderSpeechConfigCarriesTheEngine(t *testing.T) {
	cfg := SpeechConfig{
		SttEngine: "parakeet",
		SttModel:  "nemo-parakeet-tdt-0.6b-v3",
	}
	rendered := renderSpeechConfig(cfg, t.TempDir(), "es", true, false, false)
	if rendered.SttEngine != "parakeet" || rendered.SttModel != "nemo-parakeet-tdt-0.6b-v3" {
		t.Errorf("rendered = %+v", rendered)
	}
}

// The embedded server is where the engine ladder actually lives; these are the
// load-bearing pieces whose silent loss the Go side would never notice.
func TestEmbeddedSpeechServerKnowsItsEngines(t *testing.T) {
	script := string(speechServerScript)
	for _, want := range []string{
		// The transducer, its pinned default, and the quantization the RAM
		// budget in the docs is measured against.
		"import onnx_asr",
		`PARAKEET_MODEL = "nemo-parakeet-tdt-0.6b-v3"`,
		`PARAKEET_QUANTIZATION = "int8"`,
		// The GPU spends its headroom on accuracy, not on keeping up.
		`return "large-v3-turbo", device, compute`,
		// with_timestamps is the adapter that carries token log-probabilities:
		// without it, verbose_json would answer Patter's confidence read-back
		// with a number nobody computed.
		".with_timestamps()",
		// The transcriber for the languages Parakeet does not speak.
		"OfflineRecognizer.from_sense_voice(",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("speechserver.py lost %q", want)
		}
	}
	// Parakeet emits no tokens over silence, so a segment that exists was
	// heard — but Whisper's thresholds must not be applied to a transducer's
	// logprob scale.
	if !strings.Contains(script, "def transcribe_parakeet") {
		t.Error("the parakeet transcription path is gone")
	}
}

// The local speech tier is chosen by people who do not want their machine
// talking to anyone. onnxruntime, which both speech engines run on, posts the
// machine to Microsoft as it initializes, and its own disable_telemetry_events()
// cannot stop that — the events are logged while the environment is created,
// before any call can be made against it (microsoft/onnxruntime#25573). Only
// ORT_DISABLE_TELEMETRY, read before initialization, keeps the uploader and
// the persistent device id from existing.
func TestSpeechProcessIsBornWithTelemetryOff(t *testing.T) {
	env := speechEnv()
	for _, kv := range childproc.NoTelemetry {
		if !slices.Contains(env, kv) {
			t.Errorf("%s missing from the speech process environment", kv)
		}
	}
}

// And the script sets it too, for a run that did not come from Factor. It has
// to be module-level and above the third-party imports: onnxruntime arrives
// transitively through them, and a switch thrown after that is a switch
// thrown too late.
func TestEmbeddedSpeechServerSetsTelemetryOffBeforeAnyImport(t *testing.T) {
	script := string(speechServerScript)
	// Column zero, so it runs when the module is imported rather than when
	// some function is eventually called.
	switchAt := strings.Index(script, "\nfor _switch in (\"ORT_DISABLE_TELEMETRY\", \"HF_HUB_DISABLE_TELEMETRY\", \"DO_NOT_TRACK\"):\n    os.environ.setdefault(_switch, \"1\")\n")
	if switchAt < 0 {
		t.Fatal("the script does not disable onnxruntime and huggingface_hub telemetry at module level")
	}
	// The first third-party import in the file: everything that can reach
	// onnxruntime comes at or after this point.
	firstThirdParty := strings.Index(script, "\nfrom fastapi import")
	if firstThirdParty < 0 {
		t.Fatal("the import block has changed shape; this test needs rewriting")
	}
	if switchAt > firstThirdParty {
		t.Error("telemetry is switched off after the third-party imports have already run")
	}
	// The call that cannot work must not come back and look like protection.
	// Naming it in a comment is how the next reader learns why, so only an
	// actual call counts.
	if strings.Contains(script, ".disable_telemetry_events(") {
		t.Error("the script calls disable_telemetry_events, which cannot stop initialization telemetry")
	}
}

// loadCall is one call the scripted onnx-asr saw.
type loadCall struct {
	Model        string `json:"model"`
	Path         string `json:"path"`
	Quantization string `json:"quantization"`
	Existed      bool   `json:"existed"`
}

// runLoadParakeet executes the embedded server's load_parakeet against a
// scripted onnx-asr (and a scripted FastAPI, so the script imports on a
// machine that has neither), returning what the loader was handed and the
// data directory it worked in. leftover, when set, is written into the target
// as the half-finished download of an install that was cut short.
func runLoadParakeet(t *testing.T, failWhenExists bool, leftover []byte) ([]loadCall, string) {
	t.Helper()
	python, err := systemPython()
	if err != nil {
		t.Skip("no Python interpreter this machine can run the voice shell with")
	}

	dir := t.TempDir()
	script := filepath.Join(dir, "speechserver.py")
	if err := WriteSpeechScript(script); err != nil {
		t.Fatal(err)
	}
	stubs := filepath.Join(dir, "stubs")
	for name, body := range map[string]string{
		"fastapi/__init__.py":  stubFastAPI,
		"fastapi/responses.py": stubFastAPIResponses,
		"onnx_asr/__init__.py": stubOnnxAsr,
		"onnx_asr/utils.py":    stubOnnxAsrUtils,
	} {
		path := filepath.Join(stubs, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	data := filepath.Join(dir, "data")
	target := filepath.Join(data, "parakeet", "nemo-parakeet-tdt-0.6b-v3")
	if leftover != nil {
		if err := os.MkdirAll(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(target, "encoder-model.int8.onnx.incomplete"), leftover, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	calls := filepath.Join(dir, "calls.jsonl")
	cmd := exec.Command(python, "-c", `
import importlib.util, os, sys
spec = importlib.util.spec_from_file_location("speechserver", os.environ["SCRIPT"])
mod = importlib.util.module_from_spec(spec)
sys.modules["speechserver"] = mod
spec.loader.exec_module(mod)
mod.load_parakeet(mod.PARAKEET_MODEL)
`)
	cfg, err := json.Marshal(map[string]any{"data_dir": data, "stt_engine": "parakeet"})
	if err != nil {
		t.Fatal(err)
	}
	cmd.Env = append(os.Environ(),
		"PYTHONPATH="+stubs,
		"SCRIPT="+script,
		"ONNX_ASR_CALLS="+calls,
		"ONNX_ASR_FAIL_WHEN_EXISTS="+map[bool]string{true: "1", false: "0"}[failWhenExists],
		"FACTOR_SPEECH_CONFIG="+string(cfg))
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), "No module named 'audioop'") {
		t.Skip("this python has no audioop and the server's resampler needs it")
	}
	if err != nil {
		t.Fatalf("load_parakeet failed: %v\n%s", err, out)
	}

	recorded, err := os.ReadFile(calls)
	if err != nil {
		t.Fatalf("the scripted loader recorded nothing: %v\n%s", err, out)
	}
	var seen []loadCall
	for _, line := range strings.Split(strings.TrimSpace(string(recorded)), "\n") {
		var call loadCall
		if err := json.Unmarshal([]byte(line), &call); err != nil {
			t.Fatalf("recorded line %q: %v", line, err)
		}
		seen = append(seen, call)
	}
	return seen, data
}

// The weights are downloaded by loading the model, and onnx-asr reads a
// directory that already exists as "they are already here" — it goes offline
// and looks for files nobody fetched. A load_parakeet that creates its target
// first is therefore a transducer that never downloads on any machine that
// does not already have it, which is every fresh install.
func TestLoadParakeetLeavesTheTargetForOnnxAsrToCreate(t *testing.T) {
	calls, _ := runLoadParakeet(t, false, nil)
	if len(calls) != 1 {
		t.Fatalf("want one load, got %d: %+v", len(calls), calls)
	}
	if calls[0].Existed {
		t.Error("the target directory was made before onnx-asr saw it, so the weights would never download")
	}
	if calls[0].Model != "nemo-parakeet-tdt-0.6b-v3" || calls[0].Quantization != "int8" {
		t.Errorf("loaded %+v", calls[0])
	}
}

// A download cut short leaves a directory that exists and cannot be loaded
// from — the one state onnx-asr answers the same way for good. It is cleared
// and fetched again rather than left wedged behind an error about a missing
// file the user never had.
func TestLoadParakeetClearsAnIncompleteDownload(t *testing.T) {
	calls, data := runLoadParakeet(t, true, []byte("half an encoder"))
	if len(calls) != 2 {
		t.Fatalf("want a retry after the incomplete load, got %d: %+v", len(calls), calls)
	}
	if !calls[0].Existed {
		t.Error("the incomplete download was not the state the loader saw first")
	}
	if calls[1].Existed {
		t.Error("the retry ran against the same unloadable directory")
	}
	stale := filepath.Join(data, "parakeet", "nemo-parakeet-tdt-0.6b-v3", "encoder-model.int8.onnx.incomplete")
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("the half-finished download survived: %v", err)
	}
}

const stubOnnxAsr = `
import json, os


class _Adapter:
    def with_timestamps(self):
        return self


def load_model(model, path=None, *, quantization=None, **kwargs):
    existed = path is not None and os.path.exists(path)
    with open(os.environ["ONNX_ASR_CALLS"], "a") as f:
        f.write(json.dumps({"model": model, "path": str(path),
                            "quantization": quantization, "existed": existed}) + "\n")
    if existed and os.environ.get("ONNX_ASR_FAIL_WHEN_EXISTS") == "1":
        from onnx_asr.utils import ModelFileNotFoundError

        raise ModelFileNotFoundError("no model files in " + str(path))
    return _Adapter()
`

const stubOnnxAsrUtils = `
class ModelLoadingError(Exception):
    pass


class ModelFileNotFoundError(ModelLoadingError, FileNotFoundError):
    pass
`

const stubFastAPI = `
class FastAPI:
    def __init__(self, *args, **kwargs):
        pass

    def get(self, *args, **kwargs):
        return lambda fn: fn

    def post(self, *args, **kwargs):
        return lambda fn: fn


class HTTPException(Exception):
    def __init__(self, *args, **kwargs):
        super().__init__(*args)


class UploadFile:
    pass


def _param(default=None, **kwargs):
    return default


Body = File = Form = Header = _param
`

const stubPiper = `
class SynthesisConfig:
    def __init__(self, speaker_id=None, length_scale=None, noise_scale=None,
                 noise_w_scale=None, normalize_audio=True, volume=1.0):
        self.speaker_id = speaker_id
        self.length_scale = length_scale
        self.noise_scale = noise_scale
        self.noise_w_scale = noise_w_scale
        self.normalize_audio = normalize_audio
        self.volume = volume
`

const stubFastAPIResponses = `
class JSONResponse:
    def __init__(self, *args, **kwargs):
        pass


class Response:
    def __init__(self, *args, **kwargs):
        pass
`

// need_speaker has to reach the server process, or the embedding endpoint
// would answer 503 forever while Go keeps asking it for vectors.
func TestRenderSpeechConfigCarriesNeedSpeaker(t *testing.T) {
	rendered := renderSpeechConfig(SpeechConfig{}, t.TempDir(), "es", true, false, true)
	if !rendered.NeedSpeaker {
		t.Error("need_speaker was dropped on the way to the server")
	}
}

// The filter that makes a microphone sound like a phone keeps the voice and
// drops what no phone line carries.
func TestEmbeddedSpeechServerFiltersToThePhoneBand(t *testing.T) {
	out := strings.TrimSpace(runSpeechSnippet(t, `
try:
    import numpy as np
except ImportError:
    print("no numpy")
else:
    at = np.arange(16000) / 16000
    level = lambda hertz: float(np.std(mod.phone_band(np.sin(2 * np.pi * hertz * at).astype(np.float32)))) * 2 ** 0.5
    print(*(round(level(h), 2) for h in (300, 1000, 3400, 4200, 6000)), mod.phone_band(np.zeros(1601, np.float32)).shape[0])
`))
	if out == "no numpy" {
		t.Skip("this python has no numpy")
	}
	if out != "1.0 1.0 1.0 0.0 0.0 1601" {
		t.Errorf("levels through the filter = %s", out)
	}
}

// Go names the model that tells voices apart, looks for its files, and leaves
// the rest to the script: the two have to mean the same model and the same
// files, or it would be fetched again on every start.
func TestBothHalvesAgreeOnTheSpeakerModel(t *testing.T) {
	home := t.TempDir()
	for _, model := range []string{speakerModelBest, speakerModelGood, speakerModelSmall,
		"3dspeaker_speech_campplus_sv_zh_en_16k-common_advanced"} {
		cfg := SpeechConfig{SpeakerModel: model}
		out := runSpeechSnippetWith(t, map[string]any{"need_speaker": true, "speaker_model": model}, `
print(mod.SPEAKER_FILE.relative_to(mod.DATA_DIR), mod.SEPARATOR_FILE.relative_to(mod.DATA_DIR))
`)
		var want []string
		for _, path := range []string{speakerModelPath(cfg, home), separatorModelPath(cfg, home)} {
			rel, err := filepath.Rel(speechDataDir(cfg, home), path)
			if err != nil {
				t.Fatal(err)
			}
			want = append(want, rel)
		}
		if got := lastLine(out); got != strings.Join(want, " ") {
			t.Errorf("%s: the script keeps %s, Go looks for %s", model, got, want)
		}
		if _, err := voiceprintFiles.ReadFile("redimnet2/" + model + ".onnx.gz"); (err == nil) != strings.HasPrefix(model, "redimnet2-") {
			t.Errorf("%s: its graph is not where it should be: %v", model, err)
		}
	}
}

// The largest model that answers while somebody waits, and the smallest where
// even that is a stretch.
func TestTheSpeakerModelFitsTheMachine(t *testing.T) {
	for _, tc := range []struct {
		what  string
		avx2  bool
		cpus  int
		mb    int
		known bool
		want  string
	}{
		{"a desktop", true, 24, 64000, true, speakerModelBest},
		{"a machine sold with 8 GB", true, 8, 7700, true, speakerModelBest},
		{"a Mac, whose memory is not read", true, 8, 0, false, speakerModelBest},
		{"many cores and little memory", true, 8, 3900, true, speakerModelGood},
		{"four cores", true, 4, 16000, true, speakerModelGood},
		{"a dual core", true, 2, 8000, true, speakerModelSmall},
		{"no AVX2", false, 16, 64000, true, speakerModelSmall},
	} {
		if got := pickSpeakerModel(tc.avx2, tc.cpus, tc.mb, tc.known); got != tc.want {
			t.Errorf("%s gets %s, want %s", tc.what, got, tc.want)
		}
	}
	if got := speakerModel(SpeechConfig{SpeakerModel: "nemo_en_titanet_small"}); got != "nemo_en_titanet_small" {
		t.Errorf("the config's model gave way to %s", got)
	}
	if got := renderSpeechConfig(SpeechConfig{}, t.TempDir(), "es", true, true, true).SpeakerModel; got != speakerModel(SpeechConfig{}) || got == "" {
		t.Errorf("the server was told to run %q", got)
	}
}

// numpySnippet runs a snippet that needs numpy, which the speech engines bring
// and a bare Python lacks.
func numpySnippet(t *testing.T, snippet string) string {
	t.Helper()
	out := runSpeechSnippet(t, `
try:
    import numpy as np
except ImportError:
    print("no numpy")
    raise SystemExit
import voiceprint
from pathlib import Path
`+snippet)
	if lastLine(out) == "no numpy" {
		t.Skip("this python has no numpy")
	}
	return lastLine(out)
}

// 3D-Speaker trained on sound up to 8,000 Hz, and a filter bank that stops
// short of that hears less of a voice than the model expects.
func TestVoiceprintHearsUpToEightThousandHertz(t *testing.T) {
	got := numpySnippet(t, `
filters, _ = voiceprint.kaldi_filters()
at = np.arange(16000) / 16000
sound = np.where(at < 0.5, np.sin(2 * np.pi * 440 * at), np.sin(2 * np.pi * 7900 * at)).astype(np.float32)
heard = voiceprint.kaldi_features(sound)[0]
print(heard.shape, round(voiceprint.FEATURES["redimnet2-b2"](sound).shape[2]), bool(filters[253:].max() > 0.1), int(heard[-20].argmax()))
`)
	if want := "(98, 80) 72 True 79"; got != want {
		t.Errorf("features = %s, want %s", got, want)
	}
}

// Both repairs are made on the bytes of a model: an average that counted
// samples past the end of a clip, and a signed kernel older runtimes refuse.
func TestVoiceprintRepairsTheModelsItLoads(t *testing.T) {
	got := numpySnippet(t, `
import gzip
folder = mod.DATA_DIR
folder.mkdir(parents=True)
pads = b"\x11count_include_pad\x18"
(folder / "old.onnx").write_bytes(b"a" + pads + b"\x01b")
print("pads", voiceprint.loadable("old", folder) == b"a" + pads + b"\x00b")
graph = Path(voiceprint.loadable("redimnet2-b2", folder))
packed = Path(voiceprint.__file__).parent / "redimnet2" / "redimnet2-b2.onnx.gz"
print("graph", graph.parent == folder, graph.read_bytes() == gzip.decompress(packed.read_bytes()), len(list(folder.iterdir())))

zero = b"\x10\x03*\x01\x00B&model.upsampler.conv.weight_zero_point"
name = b"\x10\x03B%model.upsampler.conv.weight_quantizedJ\x80\x806"
weights = np.resize(np.arange(-127, 128), 884736).astype(np.int8)
model = folder / "separator.onnx"
model.write_bytes(b"head" + name + weights.tobytes() + b"between" + zero + b"tail")
voiceprint.run_on_older_runtimes(model)
now = model.read_bytes()
at = now.index(name[2:]) + len(name) - 2
unsigned = np.frombuffer(now[at:at + weights.size], np.uint8)
print(now[4:6] == b"\x10\x02", b"\x10\x02*\x01\x7fB&model" in now, bool((unsigned.astype(int) - 127 == weights).all()), now.endswith(b"tail"))
`)
	if want := "True True True True"; got != want {
		t.Errorf("repairs = %s", got)
	}
}

// Who spoke when, off what the model says of every ten milliseconds.
func TestVoiceprintReadsWhoSpokeWhen(t *testing.T) {
	got := numpySnippet(t, `
said = np.full((1, 400, 8), -5.0, np.float32)
said[0, 10:100, 0] = said[0, 130:200, 0] = 5  # a breath between them
said[0, 250:390, 1] = 5
said[0, 50:55, 2] = 5  # a click
asked = {}
class Session:
    def run(self, _, feed):
        asked.update({k: v.shape for k, v in feed.items()})
        return [said]
separator = object.__new__(voiceprint.Separator)
separator._session = Session()
print(separator(np.zeros(64000, np.float32)), asked["input_features"], asked["attention_mask"])
`)
	if want := "[(0.1, 2.0, 0), (2.5, 3.9, 1)] (1, 401, 128) (1, 51)"; got != want {
		t.Errorf("who spoke when = %s, want %s", got, want)
	}
}

// What the server answers from: one stretch per person who said something
// nobody else was saying, with the shared part left out of both.
func TestEmbeddedSpeechServerSplitsARecordingByPerson(t *testing.T) {
	got := numpySnippet(t, `
sound = np.arange(80000, dtype=np.float32)
mod._separator = lambda _: [(0.0, 2.0, 3), (0.5, 0.9, 1), (1.5, 4.0, 0)]
print([(who[0], who[1], len(who[2])) for who in mod.diarize(sound)], end=" ")
mod._separator = lambda _: []
print(mod.diarize(sound), end=" ")
mod._separator = None
print([who[:2] for who in mod.diarize(sound)])
`)
	if want := "[(0.0, 2.0, 24000), (1.5, 4.0, 32000)] [] [(0.0, 5.0)]"; got != want {
		t.Errorf("split = %s, want %s", got, want)
	}
}

// runSpeechSnippet imports the real speechserver.py — with the same stubs the
// loader tests use, so no model is touched — and runs snippet against it as
// `mod`, returning what it printed. Testing the module itself is the point:
// a restatement of these rules in Go would agree with a broken script.
func runSpeechSnippet(t *testing.T, snippet string) string {
	t.Helper()
	return runSpeechSnippetWith(t, nil, snippet)
}

// runSpeechSnippetWith is runSpeechSnippet with settings folded into the
// server's configuration, which it reads once at import.
func runSpeechSnippetWith(t *testing.T, settings map[string]any, snippet string) string {
	t.Helper()
	python, err := systemPython()
	if err != nil {
		t.Skip("no Python interpreter this machine can run the voice shell with")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "speechserver.py")
	if err := WriteSpeechScript(script); err != nil {
		t.Fatal(err)
	}
	stubs := filepath.Join(dir, "stubs")
	for name, body := range map[string]string{
		"fastapi/__init__.py":  stubFastAPI,
		"fastapi/responses.py": stubFastAPIResponses,
		"onnx_asr/__init__.py": stubOnnxAsr,
		"onnx_asr/utils.py":    stubOnnxAsrUtils,
		"piper/__init__.py":    stubPiper,
	} {
		path := filepath.Join(stubs, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	settings = maps.Clone(settings)
	if settings == nil {
		settings = map[string]any{}
	}
	settings["data_dir"] = filepath.Join(dir, "data")
	cfg, err := json.Marshal(settings)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(python, "-c", `
import importlib.util, os, sys
spec = importlib.util.spec_from_file_location("speechserver", os.environ["SCRIPT"])
mod = importlib.util.module_from_spec(spec)
sys.modules["speechserver"] = mod
spec.loader.exec_module(mod)
exec(os.environ["SNIPPET"])
`)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"PYTHONPATH="+stubs, "SCRIPT="+script, "SNIPPET="+snippet,
		"FACTOR_SPEECH_CONFIG="+string(cfg))
	out, err := cmd.CombinedOutput()
	if strings.Contains(string(out), "No module named 'audioop'") {
		t.Skip("this python has no audioop and the server's resampler needs it")
	}
	if err != nil {
		t.Fatalf("snippet failed: %v\n%s", err, out)
	}
	// Python on Windows ends every printed line with \r\n.
	return strings.ReplaceAll(string(out), "\r\n", "\n")
}

// Three signals, each catching what the others wave through. The repetition
// loop is the one the two confidence scores cannot see: the decoder means
// every word of "no, no, no, no…", so it scores as clean speech.
func TestEmbeddedSpeechServerRejectsWhatNobodySaid(t *testing.T) {
	out := runSpeechSnippet(t, `
class Seg:
    def __init__(self, **kw):
        self.__dict__.update(kw)

def seg(**kw):
    base = dict(no_speech_prob=0.1, avg_logprob=-0.2, compression_ratio=1.4)
    base.update(kw)
    return Seg(**base)

cases = [
    seg(),                            # a person, plainly
    seg(no_speech_prob=0.9),          # invented over silence
    seg(avg_logprob=-1.5),            # mumbled out of line noise
    seg(compression_ratio=3.1),       # the repetition loop
]
print(",".join(str(mod.is_hallucination(s)) for s in cases))
`)
	if got := strings.TrimSpace(out); got != "False,True,True,True" {
		t.Errorf("is_hallucination verdicts = %q, want False,True,True,True", got)
	}
}

// speedSnippet is a scripted Piper: it records the synthesis configuration it
// was handed, which is the only place the pace actually lives.
const speedSnippet = `
class Chunk:
    audio_int16_bytes = b"\x00\x00" * 8
    sample_rate = mod.OUTPUT_RATE
    sample_width = 2
    sample_channels = 1

class Voice:
    # A voice whose own configuration holds it back, so a speed applied
    # against 1.0 rather than against the voice would show up here.
    class config:
        length_scale = 1.2

    def __init__(self):
        self.seen = []

    def synthesize(self, text, syn_config=None):
        self.seen.append(syn_config)
        yield Chunk()

mod._tts = Voice()
`

// Piper's own knob is length_scale — how long each phoneme is held — and it is
// the reciprocal of a speed. Reaching for the audio instead would be the bug
// this guards: resampling slows the words down and drops the pitch with them,
// which is a different voice rather than a slower one.
func TestEmbeddedSpeechServerPacesTheVoiceByPhonemeLength(t *testing.T) {
	out := runSpeechSnippetWith(t, map[string]any{"speech_speed": 0.9}, speedSnippet+`
mod.speech({"input": "hola"})                 # the configured pace
mod.speech({"input": "hola", "speed": 1.5})   # what the request asked for
mod.synthesize("hola", 1.0)                   # nothing to say about the pace

seen = mod._tts.seen
print(round(seen[0].length_scale, 4), round(seen[1].length_scale, 4), seen[2])
`)
	if got := strings.TrimSpace(out); got != "1.3333 0.8 None" {
		t.Errorf("length scales = %q, want 1.3333 0.8 None (1.2 ÷ the speed, and the voice's own where there is none)", got)
	}
}

// The pace arrives from a hand-edited config file and from callers Factor does
// not write, so it is read defensively: anything unusable is the configured
// pace rather than an error mid-sentence, and zero is a division.
func TestEmbeddedSpeechServerReadsAPaceItCanSpeakAt(t *testing.T) {
	out := runSpeechSnippet(t, `
values = [None, "", "0.9", 0.9, 0, -1, 9.0, 0.01, float("nan")]
print(",".join(str(mod.read_speed(v, 1.0)) for v in values))
`)
	want := "1.0,1.0,0.9,0.9,1.0,1.0,4.0,0.25,1.0"
	if got := strings.TrimSpace(out); got != want {
		t.Errorf("read_speed = %q, want %q", got, want)
	}
}

// The knob is the server's, so it has to survive the trip to the server.
func TestRenderSpeechConfigCarriesTheSpeechSpeed(t *testing.T) {
	rendered := renderSpeechConfig(SpeechConfig{SpeechSpeed: 0.92}, t.TempDir(), "es", false, true, false)
	if rendered.SpeechSpeed != 0.92 {
		t.Errorf("speech_speed = %v, dropped on the way to the server", rendered.SpeechSpeed)
	}
}

// A tier that keeps one half in the cloud must not pay for the other half's
// weights or memory: the server loads the engines its flags ask for and
// nothing else, reports itself ready without them, and refuses their routes
// by name rather than claiming to be still loading.
func TestEmbeddedSpeechServerLoadsOnlyWhatTheTierAskedFor(t *testing.T) {
	out := runSpeechSnippetWith(t, map[string]any{
		"need_stt": false, "need_tts": false, "stt_engine": "whisper", "piper_voice": "es_ES-davefx-medium",
	}, `
mod.load_models()
ids = [m["id"] for m in mod.models()["data"]]
refused = []
for route, call in (("stt", lambda: mod.transcriptions(file=None)), ("tts", lambda: mod.speech({"input": "hola"}))):
    try:
        call()
    except mod.HTTPException as err:
        refused.append(route)
print(mod._stt is None, mod._tts is None, ids, "|".join(refused))
`)
	// The last line: the ready line above it says what was loaded, and
	// that is the log's.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if got := lines[len(lines)-1]; got != "True True [] stt|tts" {
		t.Errorf("with nothing asked for: %q, want no engine loaded, no model listed, both routes refused", got)
	}
}

// The transducer decodes whatever it is handed and returns text, so the
// speech detector in front of it is the only thing that tells a cough from
// a word. Nothing the detector heard nobody in reaches the decoder, and what
// does reach it is cut to where the speech was.
func TestEmbeddedSpeechServerGatesTheTransducerOnSpeech(t *testing.T) {
	out := runSpeechSnippet(t, `
import sys, types

spans = []
vad = types.ModuleType("faster_whisper.vad")
vad.get_speech_timestamps = lambda audio, *a, **k: spans
pkg = types.ModuleType("faster_whisper")
pkg.vad = vad
sys.modules["faster_whisper"] = pkg
sys.modules["faster_whisper.vad"] = vad

class Result:
    text = " hola "
    logprobs = [-0.2, -0.4]

class Transducer:
    def __init__(self):
        self.heard = []
    def recognize(self, waveform, sample_rate=16000):
        self.heard.append(len(waveform))
        return Result()

mod._stt = Transducer()
mod.wav_to_float32 = lambda raw: list(range(48000))  # three seconds, as samples

def heard():
    text, avg = mod.transcribe_parakeet(b"wav")
    return text, round(avg, 4), mod._stt.heard

print(heard())
spans[:] = [{"start": 8000, "end": 20000}, {"start": 24000, "end": 30000}]
print(heard())
`)
	want := "('', 0.0, [])\n('hola', -0.3, [22000])"
	if got := strings.TrimSpace(out); got != want {
		t.Errorf("transcribe_parakeet:\n got %q\nwant %q", got, want)
	}
}

// Weights are named by an address and checked against a digest, and the two
// have to be about the same file for good. A GitHub release is not such an
// address: its assets can be replaced under the same name, which is what
// happened to the speaker models and stopped every new install at the
// checksum. A repository at a commit is. ReDimNet2 is the exception: its
// authors publish it nowhere else.
func TestEmbeddedSpeechServerFetchesWeightsFromAFixedCommit(t *testing.T) {
	out := runSpeechSnippet(t, `
print(*(url for name, (url, _) in mod.SPEAKER_MODELS.items() if not name.startswith("redimnet2-")))
print(mod.SEPARATOR_URL)
print(mod.SENSEVOICE_SOURCE)
print(mod.TINYASR_SOURCE)
print(mod.SMALL_VOICE_SOURCE)
`)
	atCommit := regexp.MustCompile(`^https://huggingface\.co/[^/]+/[^/]+/resolve/[0-9a-f]{40}/`)
	lines := strings.Fields(out)
	if len(lines) != 7 {
		t.Fatalf("printed %q, want seven addresses", out)
	}
	for _, url := range lines {
		if !atCommit.MatchString(url) {
			t.Errorf("%s can change under its digest; name a commit", url)
		}
	}
}

// What does not match its digest is not installed, and is not left where the
// next start would take it for a finished download.
func TestEmbeddedSpeechServerRefusesTheWrongBytes(t *testing.T) {
	out := runSpeechSnippet(t, `
import hashlib, pathlib
source = mod.DATA_DIR / "source.onnx"
source.parent.mkdir(parents=True)
source.write_bytes(b"weights")
right, wrong = mod.DATA_DIR / "a" / "right.onnx", mod.DATA_DIR / "b" / "wrong.onnx"
mod.fetch_pinned(source.as_uri(), right, hashlib.sha256(b"weights").hexdigest(), "model")
try:
    mod.fetch_pinned(source.as_uri(), wrong, "0" * 64, "model")
    refused = False
except SystemExit:
    refused = True
print(right.read_bytes() == b"weights", refused, list(wrong.parent.iterdir()))
`)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if got := lines[len(lines)-1]; got != "True True []" {
		t.Errorf("fetch_pinned = %q, want the match kept, the mismatch refused, and nothing left behind", got)
	}
}

// Whisper is handed samples, never the file. Given a file, faster-whisper
// decodes it through PyAV at whatever version pip resolved, and PyAV 19
// dropped an argument it passes: every transcription on a new install was an
// HTTP 500, behind a health check that said ok.
func TestEmbeddedSpeechServerDecodesTheAudioItself(t *testing.T) {
	out := runSpeechSnippetWith(t, map[string]any{"stt_engine": "whisper", "language": "ja"}, `
import io, types

class Seg:
    text, no_speech_prob, avg_logprob, compression_ratio = " hola", 0.1, -0.2, 1.4

class Whisper:
    def transcribe(self, audio, **kw):
        self.audio, self.language = audio, kw["language"]
        return [Seg()], types.SimpleNamespace()

mod._stt = Whisper()
mod.wav_to_float32 = lambda raw: ["samples of", raw]
mod.wav_duration = lambda raw: 1.0
answer = mod.transcriptions(file=types.SimpleNamespace(file=io.BytesIO(b"wav")), language="", response_format="json", authorization=None)
print(answer, mod._stt.audio, mod._stt.language)
`)
	want := `{'text': 'hola'} ['samples of', b'wav'] ja`
	if got := strings.TrimSpace(out); got != want {
		t.Errorf("transcriptions:\n got %s\nwant %s", got, want)
	}
}

// The ladder, one machine and language at a time. An engine is only a better
// choice where it speaks the language and the machine can hold it, and a
// choice somebody made by hand outranks all of it.
func TestEmbeddedSpeechServerPicksAnEngine(t *testing.T) {
	const ladder = `
gpu = ("cuda", "float16")
def pick(ram=16.0, device=("cpu", "int8"), sherpa=True, tiny=True, flags="avx2 sse4_1", engine="", whisper="", model=""):
    mod.total_ram_gb = lambda: ram
    mod.whisper_device = lambda: device
    mod.has_sherpa = lambda: sherpa
    mod.has_tinyasr = lambda: tiny
    mod.cpu_flags = lambda: set(flags.split())
    return " ".join(mod.pick_stt(engine, whisper, model)[:2])
print(eval(os.environ["PICK"]))
`
	const senseVoice, parakeet = "sensevoice sense-voice-small-2024-07-17", "parakeet nemo-parakeet-tdt-0.6b-v3"
	for _, c := range []struct{ name, language, pick, want string }{
		{"chinese on a cpu", "zh-CN", `pick()`, senseVoice},
		{"cantonese on a cpu", "yue", `pick()`, senseVoice},
		{"japanese on a cpu", "ja", `pick()`, senseVoice},
		{"korean on a small cpu", "ko-KR", `pick(ram=2.5)`, senseVoice},
		{"korean on a tiny one", "ko", `pick(ram=1.0)`, "tinyasr ko"},
		{"korean on a tiny one TinyASR has no build for", "ko", `pick(ram=1.0, tiny=False)`, "whisper tiny"},
		{"no sherpa-onnx in the virtualenv", "ja", `pick(sherpa=False)`, "tinyasr ja"},
		{"a gpu keeps whisper", "ja", `pick(device=gpu)`, "whisper large-v3-turbo"},
		{"a gpu, and a language whisper hears badly", "lv", `pick(device=gpu)`, "tinyasr lt-lv"},
		{"a gpu, and cantonese", "yue", `pick(device=gpu)`, senseVoice},
		{"a gpu, and no TinyASR", "lv", `pick(device=gpu, tiny=False)`, "whisper large-v3-turbo"},
		{"a language of parakeet's it hears badly", "el", `pick()`, "tinyasr el"},
		{"the same without TinyASR", "el", `pick(tiny=False)`, parakeet},
		{"spanish on a small cpu", "es", `pick(ram=2.5)`, "tinyasr en-es-it-pt"},
		{"spanish on an old cpu", "es-AR", `pick(flags="sse4a ssse3")`, "tinyasr en-es-it-pt"},
		{"chinese on an old cpu", "zh", `pick(flags="sse4a ssse3")`, "tinyasr zh"},
		{"an engine named by hand on an old cpu", "es", `pick(flags="ssse3", engine="parakeet")`, parakeet},
		{"tinyasr by hand, over another engine's model", "en",
			`pick(engine="tinyasr", model="nemo-parakeet-tdt-0.6b-v3")`, "tinyasr en-es-it-pt"},
		{"no word on the cpu", "es", `pick(flags="")`, parakeet},
		{"spanish is parakeet's", "es-AR", `pick()`, parakeet},
		{"english is parakeet's", "en", `pick()`, parakeet},
		{"nobody else's language", "th", `pick()`, "tinyasr th-lo"},
		{"nobody's at all", "cy", `pick()`, "whisper base"},
		{"a whisper size named by hand", "ja", `pick(whisper="small")`, "whisper small"},
		{"whisper named by hand", "zh", `pick(engine="whisper")`, "whisper base"},
		{"sensevoice by hand, over another engine's model", "ja",
			`pick(engine="sensevoice", model="nemo-parakeet-tdt-0.6b-v3")`, senseVoice},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("PICK", c.pick)
			out := runSpeechSnippetWith(t, map[string]any{"language": c.language}, ladder)
			if got := strings.TrimSpace(out); got != c.want {
				t.Errorf("%s for %s = %q, want %q", c.pick, c.language, got, c.want)
			}
		})
	}
}

// Both halves hold the list of languages SenseVoice is picked for: the script
// decides, and Go installs the wheel the decision needs. One without the
// other is a language that silently stays on Whisper.
func TestSenseVoiceLanguagesMatchTheScript(t *testing.T) {
	out := runSpeechSnippet(t, `print(" ".join(sorted(mod.SENSEVOICE_LANGUAGES)))`)
	want := slices.Clone(senseVoiceLanguages)
	slices.Sort(want)
	if got := strings.Fields(out); !slices.Equal(got, want) {
		t.Errorf("speechserver.py picks SenseVoice for %v, Go installs it for %v", got, want)
	}
}

// Loading is also what downloads, so a data directory that was cleared heals
// itself; what is already there is not fetched twice.
func TestEmbeddedSpeechServerLoadsSenseVoice(t *testing.T) {
	out := runSpeechSnippetWith(t, map[string]any{"stt_engine": "sensevoice", "language": "ja-JP"}, `
import types
loaded, fetched = {}, []
class Recognizer:
    @staticmethod
    def from_sense_voice(**kw):
        loaded.update(kw)
        return "recognizer"
sys.modules["sherpa_onnx"] = types.SimpleNamespace(OfflineRecognizer=Recognizer)
def fetch(url, target, digest, what):
    fetched.append((url.rsplit("/", 1)[1], len(digest)))
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_bytes(b"x")
mod.fetch_pinned = fetch
mod.get_vad_model = lambda: None
first, again = mod.load_stt(), mod.load_stt()
import pathlib
print(first, again, fetched, pathlib.Path(loaded["model"]).name, loaded["language"], loaded["use_itn"], mod.stt_name())
`)
	lines := strings.Split(strings.TrimSpace(out), "\n")
	want := "recognizer recognizer [('model.int8.onnx', 64), ('tokens.txt', 64)] model.int8.onnx ja True sense-voice-small-2024-07-17"
	if got := lines[len(lines)-1]; got != want {
		t.Errorf("load_stt:\n got %s\nwant %s", got, want)
	}
}

// SenseVoice sits behind the transducer's speech detector, for the same
// reason, and reports no score, because it has none: Patter takes a segment
// without one at its word, where a made-up number would be acted on.
func TestEmbeddedSpeechServerTranscribesWithSenseVoice(t *testing.T) {
	out := runSpeechSnippetWith(t, map[string]any{"stt_engine": "sensevoice", "language": "ko", "need_stt": true}, `
import io, types

span = [None]
mod.speech_span = lambda waveform: span[0]
mod.wav_to_float32 = lambda raw: list(range(48000))
mod.wav_duration = lambda raw: 3.0

class Stream:
    def accept_waveform(self, rate, waveform):
        self.heard = (rate, len(waveform))

class Recognizer:
    decoded = []
    def create_stream(self):
        return Stream()
    def decode_stream(self, stream):
        self.decoded.append(stream.heard)
        stream.result = types.SimpleNamespace(text=says[0])

says = [" 안녕 "]

mod._stt = Recognizer()
def ask(fmt):
    return mod.transcriptions(file=types.SimpleNamespace(file=io.BytesIO(b"wav")), language="", response_format=fmt, authorization=None)

print(ascii(ask("json")), ask("verbose_json")["segments"], Recognizer.decoded)
span[0] = (8000, 30000)
print(ascii(ask("json")), Recognizer.decoded)
print(sorted(ask("verbose_json")["segments"][0]), mod.models()["data"][0]["owned_by"])
says[0] = "。"  # what a door is heard as
print(ask("json"), ask("verbose_json")["segments"])
`)
	want := strings.Join([]string{
		`{'text': ''} [] []`,
		`{'text': '\uc548\ub155'} [(16000, 22000)]`,
		`['end', 'id', 'no_speech_prob', 'start', 'text'] sherpa-onnx`,
		`{'text': ''} []`,
	}, "\n")
	if got := strings.TrimSpace(out); got != want {
		t.Errorf("sensevoice:\n got %s\nwant %s", got, want)
	}
}

// Asked for by name in a language it was never trained on, an engine answers
// in nonsense. The installer does as it is told and says so.
func TestEmbeddedSpeechServerWarnsAboutAnEngineInTheWrongLanguage(t *testing.T) {
	out := runSpeechSnippetWith(t, map[string]any{"stt_engine": "sensevoice", "language": "es"}, `mod.prepare()`)
	choices, err := parseSpeechChoices(out)
	if err != nil {
		t.Fatal(err)
	}
	if choices.SttEngine != "sensevoice" || choices.SttModel == "" || choices.WhisperModel != "" {
		t.Errorf("choices = %+v, want SenseVoice and no Whisper weights claimed", choices)
	}
	if !strings.Contains(choices.Warning, "SenseVoice") || !strings.Contains(choices.Warning, "'es'") {
		t.Errorf("warning = %q, want the engine and the language named", choices.Warning)
	}
}

func TestWantsSenseVoice(t *testing.T) {
	for _, c := range []struct {
		cfg      SpeechConfig
		language string
		want     bool
	}{
		{SpeechConfig{}, "zh-CN", true},
		{SpeechConfig{}, " YUE", true},
		{SpeechConfig{}, "es", false},
		{SpeechConfig{}, "", false},
		{SpeechConfig{SttEngine: "SenseVoice"}, "es", true},
		{SpeechConfig{SttEngine: "whisper"}, "ja", false},
		{SpeechConfig{WhisperModel: "base"}, "ja", false},
	} {
		if got := c.cfg.wantsSenseVoice(c.language); got != c.want {
			t.Errorf("%+v in %q: wantsSenseVoice = %v, want %v", c.cfg, c.language, got, c.want)
		}
	}
}

// The wheel follows the language: a Japanese install needs sherpa-onnx for its
// transcriber, a Spanish one does not pay for it, and neither does a tier
// that transcribes in the cloud.
func TestInstallSpeechAddsSherpaForSenseVoice(t *testing.T) {
	restorePath, restoreCmd, restoreEnv := lookPath, runCmd, runCmdEnv
	t.Cleanup(func() { lookPath, runCmd, runCmdEnv = restorePath, restoreCmd, restoreEnv })
	lookPath = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	runCmdEnv = func(context.Context, []string, []string) (string, error) {
		return `{"stt_engine":"sensevoice","stt_model":"m"}`, nil
	}
	for _, c := range []struct {
		language string
		needSTT  bool
		want     bool
	}{{"ja", true, true}, {"es", true, false}, {"ja", false, false}} {
		home := t.TempDir()
		python := speechVenvPython(home)
		if err := os.MkdirAll(filepath.Dir(python), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(python, nil, 0o755); err != nil {
			t.Fatal(err)
		}
		var installed []string
		runCmd = func(_ context.Context, argv []string) (string, error) {
			if len(argv) > 1 && argv[1] == "install" {
				installed = argv
			}
			return "", nil
		}
		if _, err := InstallSpeech(context.Background(), home, c.language, SpeechConfig{}, c.needSTT, true, false, nil); err != nil {
			t.Fatal(err)
		}
		if got := slices.Contains(installed, sherpaOnnxSpec); got != c.want {
			t.Errorf("%s, local transcription %v: sherpa-onnx installed = %v, want %v", c.language, c.needSTT, got, c.want)
		}
	}
}

// Everything TinyASR runs on is fetched once: the library as it is, the weights
// for the language and the speech detector out of their gzip.
func TestEmbeddedSpeechServerLoadsTinyASR(t *testing.T) {
	out := runSpeechSnippetWith(t, map[string]any{"stt_engine": "tinyasr", "language": "es-AR"}, `
import types
loaded, fetched = [], []
class TinyASR:
    def __init__(self, *args):
        loaded.append(args)
sys.modules["tinyasr"] = types.SimpleNamespace(TinyASR=TinyASR)
mod.has_tinyasr = lambda: True
def fetch(url, target, digest, what=""):
    fetched.append((url.rsplit("/", 1)[1], target.name, len(digest)))
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_bytes(b"x")
mod.fetch_pinned = mod.fetch_gzipped = fetch
mod.load_stt(), mod.load_stt()
library, weights, vad, language, threads = loaded[1]
print(fetched, os.path.basename(library), os.path.basename(weights), os.path.basename(vad), language, threads > 0, mod.stt_name())
`)
	want := "[('libtinyasr-linux-x86_64.so', 'libtinyasr-linux-x86_64.so', 64), " +
		"('silero_vad.onnx.gz', 'silero_vad.onnx', 64), ('en-es-it-pt.tzf.gz', 'en-es-it-pt.tzf', 64)] " +
		"libtinyasr-linux-x86_64.so en-es-it-pt.tzf silero_vad.onnx es True tinyasr-en-es-it-pt"
	if got := lastLine(out); got != want {
		t.Errorf("load_stt:\n got %s\nwant %s", got, want)
	}
}

func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	return lines[len(lines)-1]
}

func TestEmbeddedSpeechServerUnpacksWhatIsPublishedGzipped(t *testing.T) {
	out := runSpeechSnippet(t, `
import gzip, hashlib
source = mod.DATA_DIR / "source.gz"
source.parent.mkdir(parents=True)
source.write_bytes(gzip.compress(b"weights"))
target = mod.DATA_DIR / "tinyasr" / "es.tzf"
mod.fetch_gzipped(source.as_uri(), target, hashlib.sha256(source.read_bytes()).hexdigest())
print(target.read_bytes(), [p.name for p in target.parent.iterdir()])
`)
	if got := lastLine(out); got != "b'weights' ['es.tzf']" {
		t.Errorf("fetch_gzipped = %q, want the weights unpacked and nothing beside them", got)
	}
}

// The transcript is the library's words, put together the way it says they
// join, and every recording is given back to it, the ones that fail too.
func TestTinyASRReadsARecording(t *testing.T) {
	out := runSpeechSnippet(t, `
import ctypes, json, types
import tinyasr
class Call:
    def __init__(self, do):
        self.do = do
    def __call__(self, *args):
        return self.do(*args)
freed, heard = [], []
pieces = [json.dumps([{"text": "¿Qué"}, {"text": "hora"}]).encode(), json.dumps([{"text": "es?"}, {"text": "!", "join": True}]).encode()]
class Library:
    def __init__(self, path):
        self.tinyasr_load_file = Call(lambda weights, vad, why, size: 0 if b"broken" in weights else 7)
        self.tinyasr_free = Call(lambda model: None)
        self.tinyasr_set_threads = Call(lambda model, n: None)
        self.tinyasr_file_new = Call(lambda model, language, beam, why, size: 8 if language == b"es" else 0)
        self.tinyasr_file_push = Call(lambda f, samples, n: heard.append(n))
        self.tinyasr_file_finish = Call(lambda f: None)
        self.tinyasr_file_next = Call(lambda f: pieces.pop(0) if pieces else None)
        self.tinyasr_file_free = Call(freed.append)
ctypes.CDLL = Library
class Samples(list):
    ctypes = types.SimpleNamespace(data_as=lambda kind: None)
said = tinyasr.TinyASR("lib", "es.tzf", "vad", "es", 2).read(Samples(range(16000)))
refused = 0
for weights, language in (("broken", "es"), ("es.tzf", "xx")):
    try:
        tinyasr.TinyASR("lib", weights, "vad", language, 2).read(Samples())
    except RuntimeError:
        refused += 1
print(ascii(said), heard, freed, refused)
`)
	if got := lastLine(out); got != `'\xbfQu\xe9 hora es?!' [16000] [8] 2` {
		t.Errorf("read = %s", got)
	}
}

// Like SenseVoice it keeps no score, and a made-up one would be acted on.
func TestEmbeddedSpeechServerTranscribesWithTinyASR(t *testing.T) {
	out := runSpeechSnippetWith(t, map[string]any{"stt_engine": "tinyasr", "language": "es", "need_stt": true}, `
import io, types
mod.wav_to_float32 = lambda raw: ["samples of", raw]
mod.wav_duration = lambda raw: 3.0
mod._stt = types.SimpleNamespace(read=lambda waveform: "hola" if waveform == ["samples of", b"wav"] else "?")
def ask(fmt):
    return mod.transcriptions(file=types.SimpleNamespace(file=io.BytesIO(b"wav")), language="", response_format=fmt, authorization=None)
segment = ask("verbose_json")["segments"][0]
print(ask("json"), "avg_logprob" in segment, mod.models()["data"])
`)
	want := `{'text': 'hola'} False [{'id': 'tinyasr-en-es-it-pt', 'object': 'model', 'owned_by': 'tinyasr'}]`
	if got := lastLine(out); got != want {
		t.Errorf("transcriptions:\n got %s\nwant %s", got, want)
	}
}

// Whisper's runtime dies of an illegal instruction on a processor without
// SSE4.1, which would be a server that restarts forever.
func TestEmbeddedSpeechServerRefusesWhisperOnAProcessorItCrashesOn(t *testing.T) {
	out := runSpeechSnippetWith(t, map[string]any{"language": "cy", "stt_engine": "whisper"}, `
mod.cpu_flags = lambda: {"ssse3"}
mod.CFG.update(need_stt=True)
for start in (mod.load_stt, mod.prepare):
    try:
        start()
    except SystemExit:
        print("refused")
`)
	if strings.Count(out, "refused") != 2 || strings.Count(out, "too old to run Whisper") != 2 {
		t.Errorf("Whisper on an old processor = %q, want it refused by name", out)
	}
}

// A processor too old for Piper's voices gets a small one where the language
// has it, and Piper's smallest where it does not.
func TestEmbeddedSpeechServerPicksAVoiceAnOldProcessorKeepsUpWith(t *testing.T) {
	const pick = `
import types
fetched = []
def fetch(url, target, *rest):
    fetched.append("/".join(url.split("/")[-2:]))
    target.parent.mkdir(parents=True, exist_ok=True)
    target.write_bytes(b"x")
mod.fetch = fetch
mod.fetch_small_voice = lambda voice: fetched.append(voice)
def voice(name, quality):
    return {"key": name, "quality": quality, "language": {"code": "ca_ES", "family": "ca"}}
mod.fetch_catalogue = lambda: {v["key"]: v for v in (voice("ca_ES-upc_ona-medium", "medium"), voice("ca_ES-upc_ona-x_low", "x_low"))}
def download(name, target):
    fetched.append(name)
sys.modules["piper.download_voices"] = types.SimpleNamespace(download_voice=download)
mod.has_sanotts = lambda: True
mod.cpu_flags = lambda: set(os.environ["FLAGS"].split())
mod.CFG.update(need_tts=True)
mod.prepare()
print(fetched[-1])
`
	for _, c := range []struct{ name, language, flags, want string }{
		{"one with a small voice", "es-AR", "ssse3", "es-davefx-nano"},
		{"one without", "ca", "ssse3", "ca_ES-upc_ona-x_low"},
		{"a processor that keeps up", "ca", "avx2 sse4_1", "ca_ES-upc_ona-medium"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("FLAGS", c.flags)
			out := runSpeechSnippetWith(t, map[string]any{"language": c.language, "need_stt": false}, pick)
			if got := lastLine(out); got != c.want {
				t.Errorf("voice for %s = %q, want %q", c.language, got, c.want)
			}
		})
	}
}

func TestEmbeddedSpeechServerSpeaksWithASmallVoice(t *testing.T) {
	out := runSpeechSnippetWith(t, map[string]any{"piper_voice": "es-davefx-nano", "need_tts": true, "speech_speed": 0.8}, `
import types
paces = []
class Audio(list):
    def __mul__(self, by):
        return Audio(int(x * by) for x in self)
    def astype(self, kind):
        return types.SimpleNamespace(tobytes=lambda: (kind + str(list(self))).encode())
class Synthesizer:
    def __init__(self, voice, voice_dir):
        self.where = (voice, voice_dir.parent.name, voice_dir.name)
    def synthesize(self, text, duration_length_scale):
        paces.append(duration_length_scale)
        return types.SimpleNamespace(audio=Audio([0.5, -1.0]), sample_rate=24000)
sys.modules["sanotts"] = types.SimpleNamespace(Synthesizer=Synthesizer)
mod.load_models()
print(mod._tts.where, mod.synthesize("hola", 0.8), paces, mod.models()["data"][0]["owned_by"])
`)
	want := "('es-davefx-nano', 'small', 'es-davefx-nano') (b'<i2[16383, -32767]', 24000, 2, 1) [1.0, 1.25] sanotts"
	if got := lastLine(out); got != want {
		t.Errorf("a small voice:\n got %s\nwant %s", got, want)
	}
}

// Telling voices apart takes an old processor as long as the sentence, so it
// has to stay out of the way of hearing the next one.
func TestEmbeddedSpeechServerTellsVoicesApartBehindEverythingElse(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("only Linux gives a thread a priority of its own")
	}
	for flags, want := range map[string]string{"ssse3": "19", "avx2": "0"} {
		t.Setenv("FLAGS", flags)
		out := runSpeechSnippet(t, `
import threading
mod.cpu_flags = lambda: set(os.environ["FLAGS"].split())
mine = os.getpriority(os.PRIO_PROCESS, threading.get_native_id())
theirs = mod._telling_apart.submit(lambda: os.getpriority(os.PRIO_PROCESS, threading.get_native_id())).result()
print(theirs - mine if theirs != 19 else 19, os.getpriority(os.PRIO_PROCESS, threading.get_native_id()) == mine)
`)
		if got := lastLine(out); got != want+" True" {
			t.Errorf("with %s: %q, want the voices at %s and everything else where it was", flags, got, want)
		}
	}
}

// Both halves know a small voice from Piper's by its name, and where each
// keeps its files.
func TestASmallVoiceIsLookedForWhereTheScriptPutsIt(t *testing.T) {
	home := t.TempDir()
	s := &speechSupervisor{home: home, needTTS: true, cfg: SpeechConfig{PiperVoice: "es-davefx-nano"}}
	if !s.needsPrepare() {
		t.Error("a small voice that is not on disk was taken as ready")
	}
	path := filepath.Join(speechDataDir(s.cfg, home), "small", "es-davefx-nano", "meta.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if s.needsPrepare() {
		t.Error("a small voice on disk was going to be fetched again")
	}
	out := runSpeechSnippet(t, `print(all(v.endswith("-nano") for v in mod.SMALL_VOICES))`)
	if !strings.HasPrefix(out, "True") {
		t.Errorf("speechserver.py names a small voice Go would look for among Piper's: %s", out)
	}
}

// The voice's own list says what its weights must be, and that list goes into
// its place only once everything it lists is there.
func TestEmbeddedSpeechServerFetchesASmallVoiceWhole(t *testing.T) {
	out := runSpeechSnippet(t, `
import hashlib, json
sha = lambda b: hashlib.sha256(b).hexdigest()
published = mod.DATA_DIR / "published" / "es-davefx-nano"
published.mkdir(parents=True)
digests = {}
for name, digest in mod.SMALL_VOICE_WEIGHTS.items():
    (published / name).write_bytes(name.encode())
    digests[digest] = sha(name.encode())
(published / "piper-phoneme-config.json").write_text("{}")
(published / "meta.json").write_text(json.dumps(digests))
mod.SMALL_VOICE_SOURCE = published.parent.as_uri() + "/"
mod.SMALL_VOICES["es-davefx-nano"] = sha((published / "meta.json").read_bytes())

target = mod.DATA_DIR / "small" / "es-davefx-nano"
(published / "nano_q8_meta.h").write_bytes(b"not what the list says")
try:
    mod.fetch_small_voice("es-davefx-nano")
except SystemExit:
    print("refused", (target / "meta.json").exists())
(published / "nano_q8_meta.h").write_bytes(b"nano_q8_meta.h")
mod.fetch_small_voice("es-davefx-nano")
print(sorted(p.name for p in target.iterdir()))
`)
	if !strings.Contains(out, "refused False") {
		t.Errorf("a file that is not what the voice lists was taken: %s", out)
	}
	want := "['dsp_decoder.npz', 'front_q8.bin', 'meta.json', 'nano_q8_meta.h', 'piper-phoneme-config.json']"
	if got := lastLine(out); got != want {
		t.Errorf("a small voice on disk = %s, want %s", got, want)
	}
}
