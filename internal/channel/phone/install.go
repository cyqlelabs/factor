package phone

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/childproc"
	"github.com/cyqlelabs/factor/internal/memory"
)

// Patter is a Python package, so the voice shell needs an interpreter Factor
// can trust. Rather than fight whatever Python the machine happens to have,
// the installer builds one private virtualenv under $FACTOR_HOME and pins the
// version it installs there: Patter is young, and an unpinned upgrade must not
// be able to break phone calls overnight.

//go:embed voiceshell.py
var voiceShellScript []byte

// conversationScript holds the conversation of one call. voiceshell.py imports
// it from its own directory.
//
//go:embed phonecall.py
var conversationScript []byte

const (
	// PackageSpec pins the Patter release the embedded shell script is written
	// against. Bump it together with the script. The silero extra is the voice
	// detector that tells the shell where a caller's sentence ends.
	PackageSpec = "getpatter[silero]==0.6.2"

	// PackageName is the distribution PackageSpec installs.
	PackageName = "getpatter"

	// MinPythonMinor is the oldest Python 3.x minor Patter supports.
	MinPythonMinor = 11

	// uvPython is what uv is asked for where the machine's own Python is older
	// than that. The newest release is a poor choice: wheels trail it.
	uvPython = "3.12"

	// unixInstallHint and windowsInstallHint are what a user is told to run
	// when the automatic install is off or has failed. Windows keeps a venv's
	// programs in Scripts, not bin, so one string cannot serve both.
	unixInstallHint    = "python3 -m venv ~/.factor/voice-venv && ~/.factor/voice-venv/bin/pip install '" + PackageSpec + "'"
	windowsInstallHint = `py -m venv %USERPROFILE%\.factor\voice-venv && %USERPROFILE%\.factor\voice-venv\Scripts\pip install "` + PackageSpec + `"`

	// InstallTimeout bounds one install attempt (the wheels are chunky).
	InstallTimeout = 15 * time.Minute
)

// Shelling out goes through these hooks so the whole decision tree is
// unit-testable without touching the machine's Python.
var (
	lookPath = exec.LookPath
	runCmd   = func(ctx context.Context, argv []string) (string, error) {
		// Quiet even for a probe: `import onnxruntime` is one, and the import
		// is when onnxruntime reports the machine.
		return runCmdEnv(ctx, argv, childproc.Quiet(os.Environ()))
	}
	// runCmdEnv is the same, with an environment — the speech installer takes
	// its configuration the way every other child does, through the env, so no
	// secret is visible in argv.
	runCmdEnv = func(ctx context.Context, argv []string, env []string) (string, error) {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Env = env
		cmd.WaitDelay = 5 * time.Second
		out, err := cmd.CombinedOutput()
		return string(out), err
	}
)

// Progress reports installer steps to whoever is watching (wizard, logs).
type Progress func(format string, args ...any)

func (p Progress) emit(format string, args ...any) {
	if p != nil {
		p(format, args...)
	}
}

// VenvDir is the private virtualenv the voice shell runs in.
// InstallHint is the command to run by hand on this platform.
func InstallHint() string {
	if runtime.GOOS == "windows" {
		return windowsInstallHint
	}
	return unixInstallHint
}

func VenvDir(home string) string { return filepath.Join(home, "voice-venv") }

func venvPython(home string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(VenvDir(home), "Scripts", "python.exe")
	}
	return filepath.Join(VenvDir(home), "bin", "python")
}

func venvPip(home string) string {
	if runtime.GOOS == "windows" {
		return filepath.Join(VenvDir(home), "Scripts", "pip.exe")
	}
	return filepath.Join(VenvDir(home), "bin", "pip")
}

// FindVoiceShellPython returns the interpreter that can run the voice shell:
// the private venv, once Patter is actually installed in it. A venv that
// exists but has no Patter is not usable — reporting it as ready would make
// the supervisor restart-loop against an ImportError.
func FindVoiceShellPython(home string) (string, bool) {
	python := venvPython(home)
	if info, err := os.Stat(python); err != nil || info.IsDir() {
		return "", false
	}
	if !hasPatter(python) {
		return "", false
	}
	return python, true
}

// hasPatter asks the interpreter whether everything PackageSpec brings is
// installed: a venv built before the voice detector was asked for has Patter and
// not the runtime under it. Querying distributions (not import names) keeps this
// working across Patter's own module renames.
func hasPatter(python string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := runCmd(ctx, []string{python, "-c",
		"import importlib.metadata as m; [m.version(p) for p in ('" + PackageName + "', 'onnxruntime', 'numpy')]"})
	return err == nil
}

// resolveInterpreter accepts an explicit command from the config: an absolute
// path (or anything with a separator) is used as-is, a bare name is looked up
// on PATH.
func resolveInterpreter(command string) (string, error) {
	if strings.ContainsRune(command, os.PathSeparator) {
		if info, err := os.Stat(command); err == nil && !info.IsDir() {
			return command, nil
		}
		return "", fmt.Errorf("channels.phone.command %q does not exist", command)
	}
	path, err := lookPath(command)
	if err != nil {
		return "", fmt.Errorf("channels.phone.command %q is not on PATH", command)
	}
	return path, nil
}

// systemPython returns the first interpreter on the machine new enough for
// Patter, and says which ones it rejected when there is none.
func systemPython() (string, error) {
	var seen []string
	for _, candidate := range pythonCandidates() {
		path, err := lookPath(candidate)
		if err != nil {
			continue
		}
		seen = append(seen, candidate)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		_, err = runCmd(ctx, []string{path, "-c",
			fmt.Sprintf("import sys; sys.exit(0 if sys.version_info >= (3, %d) else 1)", MinPythonMinor)})
		cancel()
		if err == nil {
			return path, nil
		}
	}
	if len(seen) == 0 {
		return "", fmt.Errorf("no Python interpreter found (Patter needs Python 3.%d or newer)", MinPythonMinor)
	}
	return "", fmt.Errorf("found %s but none is Python 3.%d or newer",
		strings.Join(seen, ", "), MinPythonMinor)
}

func pythonCandidates() []string {
	names := []string{"python3.14", "python3.13", "python3.12", "python3.11", "python3", "python"}
	if runtime.GOOS == "windows" {
		// None of the versioned names exist on Windows, and neither does
		// python3: the python.org installer lays down python.exe and the py
		// launcher, nothing else. python.exe is also the weakest candidate
		// there, because Windows ships App Execution Alias stubs for it that
		// resolve and then exit 9009 advertising the Microsoft Store, and the
		// installer leaves "Add python.exe to PATH" unticked by default - so
		// on a stock machine every name above misses even with Python
		// installed. py.exe is installed to C:\Windows, which is always on
		// PATH, and picks the newest Python 3 it can find.
		names = append(names, "py")
	}
	return names
}

// createVenv builds a private virtualenv at dir unless python is already in it.
// A machine whose own Python is too old, which is what a box from 2011 still
// runs, gets one from uv.
func createVenv(ctx context.Context, dir, python string, progress Progress) error {
	if _, err := os.Stat(python); err == nil {
		return nil
	}
	system, err := systemPython()
	build := []string{system, "-m", "venv", dir}
	if err != nil {
		uv, missing := lookPath("uv")
		if missing != nil {
			return err
		}
		progress.emit("%v; letting uv fetch Python %s…", err, uvPython)
		// uv leaves pip out unless told, and refuses a directory an
		// interrupted install left behind.
		build = []string{uv, "venv", "--seed", "--allow-existing", "--python", uvPython, dir}
	}
	progress.emit("creating the virtualenv at %s…", dir)
	if out, err := runCmd(ctx, build); err != nil {
		return fmt.Errorf("could not create %s: %v\n%s", dir, err, lastLines(out, 8))
	}
	return nil
}

// Install builds the private venv and installs the pinned Patter release into
// it, returning the interpreter to run the voice shell with.
func Install(ctx context.Context, home string, progress Progress) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, InstallTimeout)
	defer cancel()

	if err := createVenv(ctx, VenvDir(home), venvPython(home), progress); err != nil {
		return "", err
	}
	progress.emit("installing %s…", PackageSpec)
	install := append([]string{venvPip(home), "install", "--upgrade"}, memory.Pinned(PackageSpec)...)
	if out, err := runCmd(ctx, install); err != nil {
		return "", fmt.Errorf("could not install %s: %v\n%s", PackageSpec, err, lastLines(out, 12))
	}
	path, ok := FindVoiceShellPython(home)
	if !ok {
		return "", fmt.Errorf("pip reported success but %s is still not importable", PackageName)
	}
	progress.emit("Patter ready (%s)", path)
	return path, nil
}

// EnsurePatter returns the voice shell interpreter, installing Patter when it
// is missing and allowed. installed reports whether this call did the work.
func EnsurePatter(ctx context.Context, home string, autoInstall bool, progress Progress) (path string, installed bool, err error) {
	if p, ok := FindVoiceShellPython(home); ok {
		return p, false, nil
	}
	if !autoInstall {
		return "", false, fmt.Errorf("the Patter voice shell is not installed and auto_install is off — %s", InstallHint())
	}
	p, err := Install(ctx, home, progress)
	if err != nil {
		return "", false, err
	}
	return p, true, nil
}

// WriteScript materializes the embedded voice shell next to the config, and
// refreshes it whenever Factor is upgraded. The script is the only
// Patter-facing surface in the whole channel, so keeping it on disk also makes
// it inspectable when a call misbehaves.
func WriteScript(path string) error {
	if err := writeScript(filepath.Join(filepath.Dir(path), "phonecall.py"), conversationScript); err != nil {
		return err
	}
	return writeScript(path, voiceShellScript)
}

// writeScript materializes an embedded script, leaving an unchanged one alone
// so an upgrade does not disturb a file a running child is reading.
func writeScript(path string, content []byte) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, content) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		return fmt.Errorf("write %s: %w", filepath.Base(path), err)
	}
	return nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
