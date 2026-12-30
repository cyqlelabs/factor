package phone

import (
	"context"
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/machine"
	"github.com/cyqlelabs/factor/internal/memory"
)

// The local voice tiers need an OpenAI-compatible speech server, and there is
// no such thing to install: Speaches ships as a container or a git checkout,
// and Piper's own server speaks its own dialect. So Factor runs its own, in a
// private virtualenv beside the voice shell's, and — because a user who picks
// a local tier has asked for local speech, not for homework — installs the
// engines and downloads the weights itself.

//go:embed speechserver.py
var speechServerScript []byte

// tinyasrScript calls TinyASR's library. speechserver.py imports it from its
// own directory.
//
//go:embed tinyasr.py
var tinyasrScript []byte

// voiceprintFiles tell voices apart: a module speechserver.py imports the same
// way, and the graphs that run ReDimNet2's own weight files.
//
//go:embed voiceprint.py redimnet2/*.onnx.gz redimnet2/LICENSE
var voiceprintFiles embed.FS

const (
	// speechPort is where the managed server listens. It sits clear of the
	// voice shell's control port, the webhook port next to it, and the bridge.
	defaultSpeechPort = 8726

	// Pinned because the embedded server is written against these APIs. Bump
	// them together with speechserver.py.
	fasterWhisperSpec = "faster-whisper==1.2.1"
	piperSpec         = "piper-tts==1.9.3"

	// sanotts speaks with voices small enough for a processor Piper is too slow
	// on. It is numpy and Piper's own espeak-ng, which has to be 1.8 or newer.
	sanottsSpec = "sanotts==0.7.1"

	// onnx-asr carries the Parakeet transducer the CPU tier prefers. The cpu
	// extra names onnxruntime (already in the venv under Piper, but depending
	// on it here keeps the resolver honest) and hub is what downloads the
	// weights.
	onnxAsrSpec = "onnx-asr[cpu,hub]==0.12.0"

	// sherpa-onnx serves SenseVoice, the transcriber for Chinese, Cantonese,
	// Japanese and Korean on a CPU. Installed only for that, so the common
	// tiers never pay for it.
	sherpaOnnxSpec = "sherpa-onnx==1.12.40"

	// SpeechInstallTimeout bounds one install. The wheels run to a few hundred
	// megabytes and the model weights follow them, on whatever connection the
	// user has.
	SpeechInstallTimeout = 30 * time.Minute

	// speechPrepareTimeout bounds the weight download alone.
	speechPrepareTimeout = 20 * time.Minute

	// speechReadyTimeout is how long the voice shell waits for the speech
	// server to finish loading its models. It covers a load, not a cold
	// install — the wizard does that — so a first boot that has to install
	// anyway spends this session on the cloud tier and picks local up after.
	speechReadyTimeout = 3 * time.Minute
)

// speechPackages is what the local speech server runs on. audioop carries the
// resampling and was removed from the standard library in 3.13, so it comes
// back as a wheel there — the same marker getpatter itself declares.
func speechPackages() []string {
	return []string{
		fasterWhisperSpec,
		piperSpec,
		sanottsSpec,
		onnxAsrSpec,
		"fastapi>=0.115.0",
		"uvicorn[standard]>=0.30.0",
		"python-multipart>=0.0.20",
		`audioop-lts>=0.2.1; python_version >= "3.13"`,
	}
}

// SpeechConfig is channels.phone.speech_server: the knobs on the speech server
// Factor manages. Every one is optional — the installer picks defaults that
// suit the machine and the language, and writes them back here.
type SpeechConfig struct {
	Port int `json:"port,omitempty"`

	// SttEngine picks the transcription engine: "parakeet" (the TDT
	// transducer, best accuracy a CPU can afford, 25 languages), "sensevoice"
	// (the same bargain for Chinese, Cantonese, Japanese and Korean), "tinyasr"
	// (73 languages, and light enough for a processor from 2011; Linux on
	// x86-64 only) or "whisper" (every language). Blank lets the installer
	// choose for this machine and language. Setting whisper_model alone also
	// forces Whisper, so a config written before engines existed keeps meaning
	// what it meant.
	SttEngine string `json:"stt_engine,omitempty"`

	// SttModel names the Parakeet model. Blank means the installer's default
	// (nemo-parakeet-tdt-0.6b-v3). SenseVoice and TinyASR leave nothing to
	// choose, and the installer records here what it installed.
	SttModel string `json:"stt_model,omitempty"`

	// WhisperModel is a faster-whisper size ("tiny", "base", "small", …) or a
	// Hugging Face repo. Blank lets the installer choose for this machine.
	WhisperModel   string `json:"whisper_model,omitempty"`
	WhisperDevice  string `json:"whisper_device,omitempty"`
	WhisperCompute string `json:"whisper_compute,omitempty"`

	// PiperVoice names the voice, e.g. "es_MX-ald-medium", or one of the small
	// ones in speechserver.py, e.g. "es-davefx-nano". Blank resolves one from
	// the language: against Piper's catalogue, or a small one where the
	// processor is too old for Piper's to keep up.
	PiperVoice string `json:"piper_voice,omitempty"`

	// SpeechSpeed paces that voice: 1.0 (the default) is the pace the voice
	// was built at, below it slower, above it faster. It rides Piper's
	// length_scale — how long each phoneme is held — which is the one way to
	// change the pace and keep the voice: resampling the audio instead would
	// slow the words down and drop the pitch with them. A small step is the
	// point, 1.05 to 1.10 the other way for a voice that rushes; past about
	// 1.2 either way it stops sounding like a person. It is a server-wide
	// default, so it reaches everything the server speaks for — the phone as
	// well as the PC voice — and a request naming its own OpenAI-style
	// "speed" overrides it.
	SpeechSpeed float64 `json:"speech_speed,omitempty"`

	// SpeakerModel names the voice-embedding model behind /v1/audio/voices.
	// Blank picks the best one this machine keeps up with: redimnet2-b6,
	// redimnet2-b3 or redimnet2-b2. speechserver.py also knows
	// 3dspeaker_speech_campplus_sv_zh_en_16k-common_advanced,
	// 3dspeaker_speech_eres2net_sv_en_voxceleb_16k and nemo_en_titanet_small.
	// Profiles cannot be compared across models, so each keeps its own, and
	// everybody is introduced again to a new one.
	SpeakerModel string `json:"speaker_model,omitempty"`

	// DataDir holds the downloaded weights. Blank means ~/.factor/speech.
	DataDir string `json:"data_dir,omitempty"`

	Command     string `json:"command,omitempty"`
	AutoInstall *bool  `json:"auto_install,omitempty"`
}

func (s SpeechConfig) autoInstall() bool { return s.AutoInstall == nil || *s.AutoInstall }

// stt_engine's names for them, here and in speechserver.py.
const (
	engineSenseVoice = "sensevoice"
	engineWhisper    = "whisper"
)

// senseVoiceLanguages is what the installer picks SenseVoice for: the
// languages it speaks and Parakeet does not. speechserver.py holds the same
// set, and decides; this side only has to know whose wheel to install.
var senseVoiceLanguages = []string{"zh", "yue", "ja", "ko"}

// wantsSenseVoice reports whether transcription here would run SenseVoice: it
// was asked for by name, or nothing has been settled and the language is one
// of its own. The machine still has a say — a GPU keeps Whisper — and only
// the script can see that, so this answers yes a little too often.
func (s SpeechConfig) wantsSenseVoice(language string) bool {
	if s.SttEngine != "" {
		return s.asksForSenseVoice()
	}
	if s.WhisperModel != "" {
		return false
	}
	base, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(language)), "-")
	return slices.Contains(senseVoiceLanguages, base)
}

// asksForSenseVoice is the explicit half: with it, no other engine will do.
func (s SpeechConfig) asksForSenseVoice() bool {
	return strings.EqualFold(s.SttEngine, engineSenseVoice)
}

// The pace the server will carry, which is OpenAI's documented range for the
// field. Well outside it the words stop being words, and the server clamps to
// the same bounds — this is only so a typo is answered at startup rather than
// silently rounded on the first thing the agent says.
const (
	minSpeechSpeed = 0.25
	maxSpeechSpeed = 4.0
)

// Validate checks the knobs a user sets by hand. It is exported because the
// voice channel carries this same section and has to hold it to the same
// bounds. Zero is "unset", which the server reads as the voice's own pace.
func (s SpeechConfig) Validate() error {
	if s.SpeechSpeed != 0 && (s.SpeechSpeed < minSpeechSpeed || s.SpeechSpeed > maxSpeechSpeed) {
		return fmt.Errorf("speech_server.speech_speed %g is out of range (want %g–%g, and near 1.0 to still sound like a person)",
			s.SpeechSpeed, minSpeechSpeed, maxSpeechSpeed)
	}
	return nil
}

// SpeechVenvDir is the private virtualenv the speech server runs in. It is
// deliberately not the voice shell's: the speech engines drag in a large,
// version-sensitive native stack, and a resolver conflict there must not be
// able to take the phone down with it.
func SpeechVenvDir(home string) string { return filepath.Join(home, "speech-venv") }

func speechVenvPython(home string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(SpeechVenvDir(home), "Scripts", "python.exe")
	}
	return filepath.Join(SpeechVenvDir(home), "bin", "python")
}

func speechVenvPip(home string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(SpeechVenvDir(home), "Scripts", "pip.exe")
	}
	return filepath.Join(SpeechVenvDir(home), "bin", "pip")
}

// speechDataDir is where the weights live, so a reinstall of the virtualenv
// does not re-download gigabytes.
func speechDataDir(cfg SpeechConfig, home string) string {
	if cfg.DataDir != "" {
		return cfg.DataDir
	}
	return filepath.Join(home, "speech")
}

// The voice-embedding models a machine is given, best first. What each scored
// is beside the catalogue in speechserver.py.
const (
	speakerModelBest  = "redimnet2-b6"
	speakerModelGood  = "redimnet2-b3"
	speakerModelSmall = "redimnet2-b2"
)

// pickSpeakerModel is the best of them that answers while somebody waits. The
// largest reads three seconds of speech in a third of a second on four cores,
// twice what the next one takes. A dual core, or a processor
// without AVX2, keeps up with a conversation only on the smallest.
func pickSpeakerModel(avx2 bool, cpus, totalMB int, known bool) string {
	switch {
	case !avx2 || cpus < 4:
		return speakerModelSmall
	case cpus >= 8 && (!known || totalMB >= 7500): // what a machine sold with 8 GB reports
		return speakerModelBest
	}
	return speakerModelGood
}

// voicePath is a file of the configured voice that is there once all of it is.
func voicePath(cfg SpeechConfig, home string) string {
	if strings.HasSuffix(cfg.PiperVoice, "-nano") {
		return filepath.Join(speechDataDir(cfg, home), "small", cfg.PiperVoice, "meta.json")
	}
	return filepath.Join(speechDataDir(cfg, home), "piper", cfg.PiperVoice+".onnx")
}

// speakerModel is the voice-embedding model this machine runs.
func speakerModel(cfg SpeechConfig) string {
	if cfg.SpeakerModel != "" {
		return cfg.SpeakerModel
	}
	total, known := machine.TotalMB()
	return pickSpeakerModel(machine.HasAVX2(), runtime.NumCPU(), total, known)
}

// speakerModelPath is where prepare puts the embedding model and the server
// loads it from. Both halves of speaker identification live under the same
// directory, and both have to be there before the server can start.
func speakerModelPath(cfg SpeechConfig, home string) string {
	name := speakerModel(cfg)
	if strings.HasPrefix(name, "redimnet2-") {
		name += ".pt" // the weights as their authors published them
	} else {
		name += ".onnx"
	}
	return filepath.Join(speechDataDir(cfg, home), "speaker", name)
}

// separatorModelPath is the model that says how many people are in a recording
// and when each of them was talking.
func separatorModelPath(cfg SpeechConfig, home string) string {
	return filepath.Join(speechDataDir(cfg, home), "speaker", "nemotron-3-diarization.onnx")
}

// FindSpeechPython returns the interpreter that can run the speech server —
// the private venv, once both engines are actually installed in it. A venv
// that exists but cannot import them is not usable: reporting it as ready
// would make the supervisor restart-loop against an ImportError.
func FindSpeechPython(home string) (string, bool) {
	python := speechVenvPython(home)
	if info, err := os.Stat(python); err != nil || info.IsDir() {
		return "", false
	}
	if !hasSpeechEngines(python) {
		return "", false
	}
	return python, true
}

func hasSpeechEngines(python string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, err := runCmd(ctx, []string{python, "-c",
		"import importlib.metadata as m; m.version('faster-whisper'); m.version('piper-tts'); m.version('onnx-asr')"})
	return err == nil
}

// hasSherpa probes for sherpa-onnx alone. It is deliberately not part of
// hasSpeechEngines: a venv built without it is still a working speech venv,
// and must not be reported broken for lacking an engine that only SenseVoice
// needs.
func hasSherpa(python string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	_, err := runCmd(ctx, []string{python, "-c",
		"import importlib.metadata as m; m.version('sherpa-onnx')"})
	return err == nil
}

// SpeechChoices is what the installer settled on, which Factor writes back
// into the config so a call never has to rediscover it.
type SpeechChoices struct {
	SttEngine      string `json:"stt_engine"`
	SttModel       string `json:"stt_model"`
	WhisperModel   string `json:"whisper_model"`
	WhisperDevice  string `json:"whisper_device"`
	WhisperCompute string `json:"whisper_compute"`
	PiperVoice     string `json:"piper_voice"`

	// Warning is what the installer wants the user to know about the stack it
	// just built — a machine with no GPU gets a slower, less accurate
	// transcriber, and finding that out on a call is worse than being told.
	Warning string `json:"warning,omitempty"`
}

// InstallSpeech builds the virtualenv, installs the engines, and downloads the
// weights for a language — everything a local tier needs before it can take a
// call. needSTT and needTTS follow the tier, so a user who only wanted local
// transcription does not wait on a voice download.
func InstallSpeech(ctx context.Context, home, language string, cfg SpeechConfig,
	needSTT, needTTS, needSpeaker bool, progress Progress) (SpeechChoices, error) {

	ctx, cancel := context.WithTimeout(ctx, SpeechInstallTimeout)
	defer cancel()

	if err := createVenv(ctx, SpeechVenvDir(home), speechVenvPython(home), progress); err != nil {
		return SpeechChoices{}, err
	}

	progress.emit("installing the speech engines (a few hundred megabytes)…")
	packages := speechPackages()
	if needSTT && cfg.wantsSenseVoice(language) {
		packages = append(packages, sherpaOnnxSpec)
	}
	args := append([]string{speechVenvPip(home), "install", "--upgrade"}, memory.Pinned(packages...)...)
	if out, err := runCmd(ctx, args); err != nil {
		return SpeechChoices{}, fmt.Errorf("could not install the speech engines: %v\n%s",
			err, lastLines(out, 12))
	}

	return PrepareSpeech(ctx, home, language, cfg, needSTT, needTTS, needSpeaker, progress)
}

// PrepareSpeech downloads the weights and reports what the installer chose for
// this machine and language. It is separate from the virtualenv build so a
// language change re-downloads a voice without reinstalling everything.
func PrepareSpeech(ctx context.Context, home, language string, cfg SpeechConfig,
	needSTT, needTTS, needSpeaker bool, progress Progress) (SpeechChoices, error) {

	python, ok := FindSpeechPython(home)
	if !ok {
		return SpeechChoices{}, fmt.Errorf("the speech engines are not installed in %s", SpeechVenvDir(home))
	}
	// pip reporting success is not the same as the engines loading: on Windows
	// they need a C++ runtime the machine may not have, and every path to the
	// models runs through here.
	if err := ensureSpeechRuntime(ctx, python, progress); err != nil {
		return SpeechChoices{}, err
	}
	script := speechScriptPath(home)
	if err := WriteSpeechScript(script); err != nil {
		return SpeechChoices{}, err
	}

	blob, err := json.Marshal(renderSpeechConfig(cfg, home, language, needSTT, needTTS, needSpeaker))
	if err != nil {
		return SpeechChoices{}, err
	}

	progress.emit("downloading the speech models for %s…", language)
	ctx, cancel := context.WithTimeout(ctx, speechPrepareTimeout)
	defer cancel()
	out, err := runCmdEnv(ctx, []string{python, script, "--prepare"},
		append(speechEnv(), "FACTOR_SPEECH_CONFIG="+string(blob)))
	if err != nil {
		return SpeechChoices{}, fmt.Errorf("could not prepare the speech models: %v\n%s",
			err, lastLines(out, 12))
	}

	choices, err := parseSpeechChoices(out)
	if err != nil {
		return SpeechChoices{}, err
	}
	progress.emit("speech ready (%s)", choices.Summary())
	return choices, nil
}

// parseSpeechChoices reads the installer's answer, which is the last line of
// its output: everything before it is progress written to stderr.
func parseSpeechChoices(out string) (SpeechChoices, error) {
	var choices SpeechChoices
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "{") {
			continue
		}
		if err := json.Unmarshal([]byte(line), &choices); err == nil &&
			(choices.WhisperModel != "" || choices.SttModel != "") {
			return choices, nil
		}
	}
	return SpeechChoices{}, fmt.Errorf("the speech installer reported no result\n%s", lastLines(out, 12))
}

// Summary describes the installed stack in one line, for the wizard and status.
func (c SpeechChoices) Summary() string {
	stt := c.WhisperModel
	if c.SttEngine != "" && c.SttEngine != engineWhisper {
		stt = c.SttModel
		if stt == "" {
			stt = c.SttEngine
		}
	} else if c.WhisperDevice != "" && c.WhisperDevice != "cpu" {
		stt += " on " + c.WhisperDevice
	}
	if c.PiperVoice == "" {
		return stt
	}
	return stt + " · " + c.PiperVoice
}

// speechScriptPath is where the embedded server lands, next to the voice shell
// so a misbehaving call has both scripts to read.
func speechScriptPath(home string) string { return filepath.Join(home, "speechserver.py") }

// WriteSpeechScript materializes the embedded speech server, refreshing it
// whenever Factor is upgraded.
func WriteSpeechScript(path string) error {
	dir := filepath.Dir(path)
	if err := writeScript(filepath.Join(dir, "tinyasr.py"), tinyasrScript); err != nil {
		return err
	}
	err := fs.WalkDir(voiceprintFiles, ".", func(name string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		content, err := voiceprintFiles.ReadFile(name)
		if err != nil {
			return err
		}
		return writeScript(filepath.Join(dir, filepath.FromSlash(name)), content)
	})
	if err != nil {
		return err
	}
	return writeScript(path, speechServerScript)
}

// speechServerConfig is the JSON the server reads out of its environment. It
// holds no secret: the boot token rides stdin (see speechSupervisor.run).
type speechServerConfig struct {
	Host string `json:"host"`
	Port int    `json:"port"`

	DataDir  string `json:"data_dir"`
	Language string `json:"language"`

	SttEngine      string  `json:"stt_engine,omitempty"`
	SttModel       string  `json:"stt_model,omitempty"`
	WhisperModel   string  `json:"whisper_model,omitempty"`
	WhisperDevice  string  `json:"whisper_device,omitempty"`
	WhisperCompute string  `json:"whisper_compute,omitempty"`
	PiperVoice     string  `json:"piper_voice,omitempty"`
	SpeechSpeed    float64 `json:"speech_speed,omitempty"`
	SpeakerModel   string  `json:"speaker_model,omitempty"`

	// NeedSTT and NeedTTS follow the tier: a tier that keeps one half in the
	// cloud must not pay for the other half's weights or memory. NeedSpeaker
	// loads the two models behind /v1/audio/voices.
	NeedSTT     bool `json:"need_stt"`
	NeedTTS     bool `json:"need_tts"`
	NeedSpeaker bool `json:"need_speaker,omitempty"`
}

func renderSpeechConfig(cfg SpeechConfig, home, language string, needSTT, needTTS, needSpeaker bool) speechServerConfig {
	return speechServerConfig{
		Host:           "127.0.0.1",
		Port:           speechPort(cfg),
		DataDir:        speechDataDir(cfg, home),
		Language:       language,
		SttEngine:      cfg.SttEngine,
		SttModel:       cfg.SttModel,
		WhisperModel:   cfg.WhisperModel,
		WhisperDevice:  cfg.WhisperDevice,
		WhisperCompute: cfg.WhisperCompute,
		PiperVoice:     cfg.PiperVoice,
		SpeechSpeed:    cfg.SpeechSpeed,
		SpeakerModel:   speakerModel(cfg),
		NeedSTT:        needSTT,
		NeedTTS:        needTTS,
		NeedSpeaker:    needSpeaker,
	}
}

func speechPort(cfg SpeechConfig) int {
	if cfg.Port > 0 {
		return cfg.Port
	}
	return defaultSpeechPort
}

// speechBaseURL is the endpoint the managed server answers on — what an empty
// stt.base_url or tts.base_url resolves to.
func speechBaseURL(cfg SpeechConfig) string {
	return fmt.Sprintf("http://127.0.0.1:%d/v1", speechPort(cfg))
}
