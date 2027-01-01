//go:build netns

package guest_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/connections/doortest"
	"github.com/cyqlelabs/factor/internal/connections/guest"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
)

// TestNetnsDoor is one end of the check in test/netns/door.sh: home is the Factor, and
// lap the outside agent, each behind its own NAT. They meet through files in a directory
// they share.
func TestNetnsDoor(t *testing.T) {
	role, dir := os.Getenv("NETNS_ROLE"), os.Getenv("NETNS_DIR")
	if role == "" || dir == "" {
		t.Skip("run by test/netns/door.sh")
	}
	put := func(name, content string) {
		tmp := filepath.Join(dir, "."+name)
		_ = os.WriteFile(tmp, []byte(content), 0o644)
		_ = os.Rename(tmp, filepath.Join(dir, name))
	}
	await := func(name string) string {
		for end := time.Now().Add(50 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			if b, err := os.ReadFile(filepath.Join(dir, name)); err == nil {
				return string(b)
			}
		}
		t.Fatalf("%s never came", name)
		return ""
	}
	url := os.Getenv("NETNS_RENDEZVOUS")
	if role == "home" {
		d := doortest.At(t, "Office", url)
		code, asked := d.Code()
		put("code", code)
		(<-asked).Let <- true
		await("done")
		return
	}
	defer put("done", "")
	id, _ := peer.NewIdentity()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Second)
	defer cancel()
	k, err := guest.Enter(ctx, url, await("code"), id, "Claude")
	if err != nil {
		t.Fatal(err)
	}
	c, err := k.Wait(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ask := func(what string) {
		t.Helper()
		start := time.Now()
		got, err := c.Ask(ctx, what, "", nil)
		took := time.Since(start)
		if err != nil || got.Text != "you said "+what {
			t.Fatalf("%s: %+v, %v", what, got, err)
		}
		t.Logf("%s took %s, direct: %v", what, took.Round(time.Millisecond), c.Direct())
		if took > 1500*time.Millisecond {
			t.Errorf("%s waited", what)
		}
	}
	ask("the first request")
	start := time.Now()
	if os.Getenv("NETNS_UDP") == "drop" {
		for time.Since(start) < 20*time.Second {
			ask("a request with UDP blocked")
			time.Sleep(4 * time.Second)
		}
		if c.Direct() {
			t.Error("a direct path without UDP")
		}
		return
	}
	for !c.Direct() && time.Since(start) < 15*time.Second {
		time.Sleep(20 * time.Millisecond)
	}
	if !c.Direct() {
		t.Fatal("no direct path opened")
	}
	t.Logf("the direct path took %s more", time.Since(start).Round(time.Millisecond))
	ask("the second request")
	put("cut", "")
	await("gone")
	ask("a request with the rendezvous gone")
}
