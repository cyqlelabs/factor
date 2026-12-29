package voice

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/channel/phone"
)

// scriptedEnv builds an Env whose machine has exactly the named binaries and
// files; Capture and Play are left nil for the command-selection tests.
func scriptedEnv(goos string, installed ...string) Env {
	bins := map[string]bool{}
	for _, b := range installed {
		bins[b] = true
	}
	return Env{
		GOOS:   goos,
		Has:    func(bin string) bool { return bins[bin] },
		Getenv: func(string) string { return "" },
		Glob:   func(string) ([]string, error) { return nil, nil },
	}
}

func TestCaptureCommandPrefersPulseThenPipewireThenALSA(t *testing.T) {
	cases := []struct {
		installed []string
		wantBin   string
	}{
		{[]string{"parec", "pw-record", "arecord", "rec"}, "parec"},
		{[]string{"pw-record", "arecord", "rec"}, "pw-record"},
		{[]string{"arecord", "rec"}, "arecord"},
		{[]string{"rec"}, "rec"},
	}
	for _, tc := range cases {
		argv, err := captureCommand(scriptedEnv("linux", tc.installed...), "")
		if err != nil {
			t.Fatalf("%v: %v", tc.installed, err)
		}
		if argv[0] != tc.wantBin {
			t.Errorf("with %v the helper is %q, want %q", tc.installed, argv[0], tc.wantBin)
		}
		line := strings.Join(argv, " ")
		if !strings.Contains(line, "16000") {
			t.Errorf("%q does not ask for 16 kHz", line)
		}
	}
}

func TestCaptureCommandPassesTheDevice(t *testing.T) {
	for _, bin := range []string{"parec", "pw-record", "arecord"} {
		argv, err := captureCommand(scriptedEnv("linux", bin), "front-mic")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(strings.Join(argv, " "), "front-mic") {
			t.Errorf("%s invocation lost the device: %v", bin, argv)
		}
	}
}

func TestPlaybackCommandSelection(t *testing.T) {
	cases := []struct {
		installed []string
		wantBin   string
	}{
		{[]string{"paplay", "pw-play", "aplay", "play"}, "paplay"},
		{[]string{"pw-play", "aplay"}, "pw-play"},
		{[]string{"aplay"}, "aplay"},
		{[]string{"play"}, "play"},
	}
	for _, tc := range cases {
		argv, err := playbackCommand(scriptedEnv("linux", tc.installed...), "")
		if err != nil {
			t.Fatalf("%v: %v", tc.installed, err)
		}
		if argv[0] != tc.wantBin {
			t.Errorf("with %v the helper is %q, want %q", tc.installed, argv[0], tc.wantBin)
		}
		if !strings.Contains(strings.Join(argv, " "), "24000") {
			t.Errorf("%v does not ask for 24 kHz", argv)
		}
	}
}

// macOS with nothing installed still plays: afplay ships with the OS. It is
// the last resort because it cannot stream.
func TestPlaybackCommandFallsBackToAfplay(t *testing.T) {
	argv, err := playbackCommand(scriptedEnv("darwin", "afplay"), "")
	if err != nil {
		t.Fatal(err)
	}
	if argv[0] != "afplay" {
		t.Errorf("helper = %q", argv[0])
	}
	preferred, err := playbackCommand(scriptedEnv("darwin", "afplay", "play"), "")
	if err != nil {
		t.Fatal(err)
	}
	if preferred[0] != "play" {
		t.Errorf("helper = %q, want the streaming helper over afplay", preferred[0])
	}
}

func TestDefaultEnvPlayFileWritesAndCleansTheClip(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sh on windows")
	}
	env := DefaultEnv()
	captured := filepath.Join(t.TempDir(), "path")
	// The helper records the path it was handed and proves the file is there.
	err := env.PlayFile(context.Background(),
		[]string{"sh", "-c", `test -s "$1" && printf %s "$1" > ` + captured, "sh"},
		phone.WAV(toneFrame(1000), playbackRate))
	if err != nil {
		t.Fatalf("PlayFile: %v", err)
	}
	path, err := os.ReadFile(captured)
	if err != nil || len(path) == 0 {
		t.Fatalf("the helper never saw the clip: %v", err)
	}
	if _, err := os.Stat(string(path)); !os.IsNotExist(err) {
		t.Errorf("the temp clip %s was not removed", path)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	start := time.Now()
	if err := env.PlayFile(ctx, []string{"sh", "-c", "sleep 30", "sh"}, []byte("wav")); err == nil {
		t.Error("a cancelled file playback reported success")
	}
	if time.Since(start) > 10*time.Second {
		t.Error("cancel did not kill the player promptly")
	}
}

func TestAudioCommandsReportWhatIsMissing(t *testing.T) {
	if _, err := captureCommand(scriptedEnv("linux"), ""); err == nil || !strings.Contains(err.Error(), "parec") {
		t.Errorf("capture error = %v, want it to name the helpers", err)
	}
	if _, err := playbackCommand(scriptedEnv("linux"), ""); err == nil || !strings.Contains(err.Error(), "paplay") {
		t.Errorf("playback error = %v, want it to name the helpers", err)
	}
	// The unix helpers are not programs a Windows machine can have, so naming
	// them there would send the user after something that does not exist.
	if _, err := captureCommand(scriptedEnv("windows", "parec"), ""); err == nil || !strings.Contains(err.Error(), "SoX") {
		t.Errorf("windows capture error = %v, want it to name SoX", err)
	}
	if _, err := playbackCommand(scriptedEnv("windows", "paplay"), ""); err == nil || !strings.Contains(err.Error(), "SoX") {
		t.Errorf("windows playback error = %v, want it to name SoX", err)
	}
}

// Windows has no PulseAudio, PipeWire or ALSA helper; SoX carries both
// directions there and is the only thing the chain may reach for.
func TestWindowsAudioRunsThroughSox(t *testing.T) {
	argv, err := captureCommand(scriptedEnv("windows", "sox"), "")
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	if argv[0] != "sox" {
		t.Errorf("capture helper = %q, want sox", argv[0])
	}
	// The device is named even when the caller named none: bare rec reports
	// no default audio device on a machine whose default is set and working,
	// while waveaudio "default" records from exactly that device.
	if line := strings.Join(argv, " "); !strings.Contains(line, "-t waveaudio default") {
		t.Errorf("capture %q does not name the default waveaudio device", line)
	}
	if line := strings.Join(argv, " "); !strings.Contains(line, "16000") || !strings.Contains(line, "-t raw") {
		t.Errorf("capture %q does not ask for 16 kHz raw", line)
	}

	argv, err = playbackCommand(scriptedEnv("windows", "sox"), "")
	if err != nil {
		t.Fatalf("playback: %v", err)
	}
	if argv[0] != "sox" {
		t.Errorf("playback helper = %q, want sox", argv[0])
	}
	if line := strings.Join(argv, " "); !strings.Contains(line, "-t waveaudio default") {
		t.Errorf("playback %q does not name the default waveaudio device", line)
	}
	if line := strings.Join(argv, " "); !strings.Contains(line, "24000") {
		t.Errorf("playback %q does not ask for 24 kHz", line)
	}
	// waveaudio's close is a waveOutReset that discards whatever is still
	// queued, so the clip must end in enough padded silence to fill the whole
	// queue — and the queue's capacity is only known because --buffer pins it.
	line := strings.Join(argv, " ")
	if !strings.Contains(line, "--buffer "+soxPlaybackBuffer) || !strings.HasSuffix(line, "pad 0 "+soxPlaybackPadSecs) {
		t.Errorf("playback %q does not pad the tail the waveaudio reset discards", line)
	}
	capture, _ := captureCommand(scriptedEnv("windows", "sox"), "")
	if captureLine := strings.Join(capture, " "); strings.Contains(captureLine, "pad") {
		t.Errorf("capture %q pads audio; the drain problem is playback's alone", captureLine)
	}
}

// A named device needs the full sox spelling: rec and play only ever open the
// system default, and the Env seam has no environment to carry AUDIODEV in.
func TestWindowsAudioNamesADeviceThroughSox(t *testing.T) {
	argv, err := captureCommand(scriptedEnv("windows", "rec", "sox"), "Microphone (USB)")
	if err != nil {
		t.Fatalf("capture: %v", err)
	}
	line := strings.Join(argv, " ")
	if argv[0] != "sox" || !strings.Contains(line, "-t waveaudio Microphone (USB)") {
		t.Errorf("capture invocation lost the device: %v", argv)
	}

	argv, err = playbackCommand(scriptedEnv("windows", "play", "sox"), "Speakers (USB)")
	if err != nil {
		t.Fatalf("playback: %v", err)
	}
	line = strings.Join(argv, " ")
	if argv[0] != "sox" || !strings.Contains(line, "-t waveaudio Speakers (USB) pad") {
		t.Errorf("playback invocation lost the device: %v", argv)
	}

	// rec and play alone cannot do it, and saying so beats opening the wrong
	// microphone without a word.
	if _, err := captureCommand(scriptedEnv("windows", "rec"), "Microphone (USB)"); err == nil {
		t.Error("a named capture device was accepted without sox")
	}
	if _, err := playbackCommand(scriptedEnv("windows", "play"), "Speakers (USB)"); err == nil {
		t.Error("a named playback device was accepted without sox")
	}
}

func TestMachineHasAudioProbesDevicesNotTheEnvironment(t *testing.T) {
	// A sound card is visible under /dev/snd whether or not this shell can
	// see a sound server — the ssh lesson, restated for audio.
	env := scriptedEnv("linux")
	env.Glob = func(pattern string) ([]string, error) {
		if pattern == "/dev/snd/pcm*" {
			return []string{"/dev/snd/pcmC0D0p"}, nil
		}
		return nil, nil
	}
	if !MachineHasAudio(env) {
		t.Error("a machine with ALSA devices reported no audio")
	}

	deaf := scriptedEnv("linux")
	if MachineHasAudio(deaf) {
		t.Error("a machine with no devices reported audio")
	}

	// A user session's sound server counts too.
	pulse := scriptedEnv("linux")
	pulse.Getenv = func(key string) string {
		if key == "XDG_RUNTIME_DIR" {
			return "/run/user/1000"
		}
		return ""
	}
	pulse.Glob = func(pattern string) ([]string, error) {
		if pattern == filepath.Join("/run/user/1000", "pulse", "native") {
			return []string{pattern}, nil
		}
		return nil, nil
	}
	if !MachineHasAudio(pulse) {
		t.Error("a machine with a pulse socket reported no audio")
	}

	if !MachineHasAudio(scriptedEnv("darwin")) {
		t.Error("macOS always has CoreAudio")
	}
}

func TestMissingHelpersListsEachDirectionOnce(t *testing.T) {
	missing := MissingHelpers(scriptedEnv("linux"))
	if len(missing) != 2 {
		t.Fatalf("missing = %d helpers, want capture and playback", len(missing))
	}
	if missing[0].Bin != "parec" || missing[1].Bin != "paplay" {
		t.Errorf("missing = %v", missing)
	}
	if missing[0].Package("apt") != "pulseaudio-utils" || missing[0].Package("pacman") != "libpulse" {
		t.Errorf("packages = %v", missing[0].Packages)
	}
	if got := MissingHelpers(scriptedEnv("linux", "arecord", "aplay")); len(got) != 0 {
		t.Errorf("ALSA-only machine reported %v missing", got)
	}

	// A Windows report has to name a program a Windows user can install, and
	// SoX ships sox.exe alone there - rec and play are a Unix packaging
	// convention, so asking for them sent people after files that do not
	// exist in the official distribution.
	win := MissingHelpers(scriptedEnv("windows"))
	if len(win) != 2 || win[0].Bin != "sox" || win[1].Bin != "sox" {
		t.Errorf("windows missing = %v, want both directions naming sox", win)
	}
	if win[0].Package("winget") != "ChrisBagwell.SoX" {
		t.Errorf("windows package = %v, want the winget id", win[0].Packages)
	}
	if got := MissingHelpers(scriptedEnv("windows", "sox")); len(got) != 0 {
		t.Errorf("a machine with SoX reported %v missing", got)
	}
}

func TestCaptureSourcesFiltersMonitorsAndDegrades(t *testing.T) {
	env := scriptedEnv("linux", "pactl")
	env.Run = func(_ context.Context, argv ...string) (string, error) {
		if argv[0] != "pactl" {
			t.Errorf("unexpected helper %v", argv)
		}
		return "38\txr18_stereo.monitor\tPipeWire\n" +
			"76\talsa_input.pci.analog-stereo\tPipeWire\n" +
			"77\talsa_input.usb-Brio.mono-fallback\tPipeWire\n" +
			"151\talsa_output.hdmi-stereo.monitor\tPipeWire\n" +
			"broken line without fields\n", nil
	}
	sources := CaptureSources(context.Background(), env)
	if len(sources) != 2 || sources[0] != "alsa_input.pci.analog-stereo" || sources[1] != "alsa_input.usb-Brio.mono-fallback" {
		t.Errorf("sources = %v, want the two real inputs with monitors dropped", sources)
	}

	// No pactl, or a failing one, means no menu — never an error.
	if got := CaptureSources(context.Background(), scriptedEnv("linux")); got != nil {
		t.Errorf("without pactl: %v", got)
	}
	env.Run = func(context.Context, ...string) (string, error) { return "", io.ErrUnexpectedEOF }
	if got := CaptureSources(context.Background(), env); got != nil {
		t.Errorf("with a failing pactl: %v", got)
	}
}

func TestMeasureMicReportsThePeakAndTheDevice(t *testing.T) {
	var captured []string
	env := scriptedEnv("linux", "parec")
	env.Capture = func(_ context.Context, argv []string) (io.ReadCloser, error) {
		captured = argv
		return io.NopCloser(endlessTone(700)), nil
	}
	peak, err := MeasureMic(context.Background(), env, "the-brio", 50*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if peak < 699 || peak > 701 {
		t.Errorf("peak = %v", peak)
	}
	if !strings.Contains(strings.Join(captured, " "), "the-brio") {
		t.Errorf("the device was not passed to the helper: %v", captured)
	}

	// A dead source reads as exactly zero.
	env.Capture = func(context.Context, []string) (io.ReadCloser, error) {
		return io.NopCloser(endlessTone(0)), nil
	}
	if peak, err := MeasureMic(context.Background(), env, "", 50*time.Millisecond); err != nil || peak != 0 {
		t.Errorf("silent source: peak=%v err=%v", peak, err)
	}

	// A stream that dies early says so.
	env.Capture = func(context.Context, []string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("short")), nil
	}
	if _, err := MeasureMic(context.Background(), env, "", 50*time.Millisecond); err == nil {
		t.Error("an early-ending stream reported no error")
	}
	if _, err := MeasureMic(context.Background(), scriptedEnv("linux"), "", time.Millisecond); err == nil {
		t.Error("a machine with no capture helper reported no error")
	}
}

// endlessTone streams frames of one amplitude forever.
func endlessTone(amplitude int16) io.Reader {
	return &toneReader{frame: toneFrame(amplitude)}
}

type toneReader struct {
	frame []byte
	pos   int
}

func (r *toneReader) Read(b []byte) (int, error) {
	n := copy(b, r.frame[r.pos:])
	r.pos = (r.pos + n) % len(r.frame)
	return n, nil
}

// The real executors, driven through /bin/sh so no audio hardware is needed:
// capture streams a helper's stdout and Close kills it; playback feeds stdin
// and a cancelled context kills it mid-stream.
func TestDefaultEnvCaptureStreamsAndCloseKills(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sh on windows")
	}
	env := DefaultEnv()
	stream, err := env.Capture(context.Background(),
		[]string{"sh", "-c", "printf hello; while :; do sleep 1; done"})
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(stream, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("read %q, %v", buf, err)
	}
	done := make(chan struct{})
	go func() { _ = stream.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not kill the resident helper")
	}
	if _, err := stream.Read(buf); err == nil {
		t.Error("reads after Close should fail")
	}
}

func TestDefaultEnvPlayFeedsStdinAndHonoursCancel(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no sh on windows")
	}
	env := DefaultEnv()
	if err := env.Play(context.Background(), []string{"sh", "-c", "cat >/dev/null"},
		strings.NewReader("pcm-bytes")); err != nil {
		t.Fatalf("a clean playback errored: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(100 * time.Millisecond); cancel() }()
	start := time.Now()
	err := env.Play(ctx, []string{"sh", "-c", "cat >/dev/null; sleep 30"}, neverEndingReader{})
	if err == nil {
		t.Error("a cancelled playback reported success")
	}
	if time.Since(start) > 10*time.Second {
		t.Error("cancel did not kill the player promptly")
	}
}

type neverEndingReader struct{}

func (neverEndingReader) Read(b []byte) (int, error) {
	time.Sleep(10 * time.Millisecond)
	for i := range b {
		b[i] = 0
	}
	return len(b), nil
}

// macOS has no PulseAudio. Reporting parec and paplay there named two programs
// that cannot be installed on the machine, against package managers it does
// not run — and because afplay ships with the system, the report claimed the
// speakers were fine and only the microphone was missing.
func TestMissingHelpersNamesSoxOnMacOS(t *testing.T) {
	e := Env{GOOS: "darwin", Has: func(string) bool { return false }}
	missing := MissingHelpers(e)
	if len(missing) != 2 {
		t.Fatalf("missing = %+v, want both directions", missing)
	}
	for _, h := range missing {
		if h.Bin != "rec" && h.Bin != "play" {
			t.Errorf("helper %q is not a program a Mac can install", h.Bin)
		}
		if got := h.Package("brew"); got != "sox" {
			t.Errorf("Package(brew) = %q, want sox", got)
		}
	}
}

// SoX is pointed at a device through AUDIODEV, which the Env seam has no way
// to set, so a named device was accepted and then quietly ignored.
func TestSoxHonoursANamedDeviceOnMacOS(t *testing.T) {
	e := Env{GOOS: "darwin", Has: func(bin string) bool { return bin == "rec" || bin == "play" || bin == "sox" }}

	capture, err := captureCommand(e, "Scarlett Solo")
	if err != nil {
		t.Fatal(err)
	}
	if capture[0] != "sox" || !slices.Contains(capture, "coreaudio") || !slices.Contains(capture, "Scarlett Solo") {
		t.Errorf("capture = %v", capture)
	}

	playback, err := playbackCommand(e, "Scarlett Solo")
	if err != nil {
		t.Fatal(err)
	}
	if playback[0] != "sox" || !slices.Contains(playback, "coreaudio") {
		t.Errorf("playback = %v", playback)
	}

	// With no device named, the short spelling is still the one used.
	bare, err := captureCommand(e, "")
	if err != nil {
		t.Fatal(err)
	}
	if bare[0] != "rec" {
		t.Errorf("capture with no device = %v", bare)
	}
}

// The voice is its own stream in the mixer, opened at full volume every
// time, so a slider the user moved during music never mutes an answer.
func TestPlaybackStreamIsFactorsOwnAtFullVolume(t *testing.T) {
	argv, err := playbackCommand(scriptedEnv("linux", "paplay"), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--client-name=Factor", "--volume=65536"} {
		if !hasArg(argv, want) {
			t.Errorf("paplay argv %v lacks %s", argv, want)
		}
	}
	argv, err = playbackCommand(scriptedEnv("linux", "pw-play"), "")
	if err != nil {
		t.Fatal(err)
	}
	if !hasArg(argv, "--volume=1.0") || !hasArg(argv, `{ application.name = "Factor", media.name = "Factor voice" }`) {
		t.Errorf("pw-play argv %v does not name the stream at full volume", argv)
	}
}

func hasArg(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
