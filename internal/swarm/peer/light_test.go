package peer

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// The package goes into a web page somebody downloads on a phone, and into
// processes that must not hold an agent: it builds for a browser, and nothing
// of Factor's comes with it but the wire format.
func TestStaysLight(t *testing.T) {
	cmd := exec.Command("go", "list", "-deps", ".")
	cmd.Env = append(os.Environ(), "GOOS=js", "GOARCH=wasm", "CGO_ENABLED=0")
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("no go command here: %v", err)
	}
	const module = "github.com/cyqlelabs/factor/"
	for _, dep := range strings.Fields(string(out)) {
		if strings.HasPrefix(dep, module) && dep != module+"internal/swarm/peer" && dep != module+"internal/swarm/wire" {
			t.Errorf("the client package pulls in %s", dep)
		}
	}
}
