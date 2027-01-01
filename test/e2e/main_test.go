//go:build e2e && linux

// Package e2e holds conversations with a whole Factor: the `factor gateway`
// binary as a user runs it, its voice shell on the real Patter, and nothing in
// the test that knows what crosses between its parts. Only the world outside is
// played by the test — the phone network (carrier_test.go), a room with a
// microphone and speakers (room_test.go), the speech engines (speech_test.go),
// Telegram (telegram_test.go) and the model (model_test.go). Agents made by
// others come in over a real rendezvous, with the real command and the real page
// in a browser (connect_test.go).
//
// The parts have tests of their own, each against a hand-written other side,
// and that is what let a call through in which every sentence was refused:
// each side was right about the other as its test had written it.
//
// Run it with `make e2e`.
package e2e

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/channel/phone"
	"github.com/cyqlelabs/factor/internal/config"
)

// What every test runs, found or built once.
var (
	factorBin    string // the binary under test
	patterPython string // the Python that has Patter
	self         string // this test binary, which also plays parec and paplay
)

func TestMain(m *testing.M) {
	switch filepath.Base(os.Args[0]) {
	case "parec":
		record()
		return
	case "paplay":
		play()
		return
	}
	os.Exit(run(m))
}

func run(m *testing.M) int {
	var err error
	if self, err = os.Executable(); err != nil {
		return failed("this binary's own path", err)
	}
	// Beside this binary: a firewall that asks about every program it has not
	// seen can be told of the directory Go builds tests in, and not of a new
	// path each run.
	dir, err := os.MkdirTemp(filepath.Dir(self), "factor-")
	if err != nil {
		return failed("a place for the binary", err)
	}
	defer func() { _ = os.RemoveAll(dir) }()
	factorBin = filepath.Join(dir, "factor")
	build := exec.Command("go", "build", "-o", factorBin, "github.com/cyqlelabs/factor/cmd/factor")
	if out, err := build.CombinedOutput(); err != nil {
		return failed("building factor", fmt.Errorf("%w\n%s", err, out))
	}
	if patterPython, err = findPatter(); err != nil {
		return failed("Patter", err)
	}
	return m.Run()
}

func failed(what string, err error) int {
	fmt.Fprintf(os.Stderr, "e2e: %s: %v\n", what, err)
	return 1
}

// findPatter returns the Python this machine's own Factor answers calls with,
// or installs one beside the build cache the way Factor would.
func findPatter() (string, error) {
	if python, ok := phone.FindVoiceShellPython(config.Home()); ok {
		return python, nil
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	home := filepath.Join(cache, "factor-e2e")
	if python, ok := phone.FindVoiceShellPython(home); ok {
		return python, nil
	}
	if err := os.MkdirAll(home, 0o755); err != nil {
		return "", err
	}
	return phone.Install(context.Background(), home, func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "e2e: "+format+"\n", args...)
	})
}

// The microphone and the speakers are programs Factor runs, so the room they
// are in is reached the way they reach a sound server: over a socket.
const (
	micSocket     = "FACTOR_E2E_MIC"
	speakerSocket = "FACTOR_E2E_SPEAKERS"
)

// record is parec: what the microphone hears, on stdout, until killed.
func record() {
	conn, err := net.Dial("unix", os.Getenv(micSocket))
	if err != nil {
		os.Exit(1)
	}
	_, _ = io.Copy(os.Stdout, conn)
}

// play is paplay: stdin on the speakers, returning once it has been heard. The
// room answers each piece after it has sounded, so killing this program stops
// the sound where it is.
func play() {
	conn, err := net.Dial("unix", os.Getenv(speakerSocket))
	if err != nil {
		os.Exit(1)
	}
	piece, heard := make([]byte, speakerPiece), make([]byte, 1)
	for {
		n, err := io.ReadFull(os.Stdin, piece)
		if n > 0 {
			clear(piece[n:])
			if _, err := conn.Write(piece); err != nil {
				os.Exit(1)
			}
			if _, err := conn.Read(heard); err != nil {
				os.Exit(1)
			}
		}
		if err != nil {
			return
		}
	}
}

// patience is how long anything that is going to happen may take. It is spent
// only by a test that is failing.
const patience = 30 * time.Second

// eventually waits for something to become true, and says what never did.
func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: it never happened", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
