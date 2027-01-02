package connections

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/connections/guest"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
)

// onNetwork skips a machine with no network at all: a direct path never uses loopback.
func onNetwork(t *testing.T) {
	t.Helper()
	o, err := peer.OfferPath(t.Context(), "")
	if errors.Is(err, peer.ErrNoPath) {
		t.Skip("this build keeps to the relay")
	}
	if err != nil {
		t.Fatal(err)
	}
	o.Close()
	all, _ := net.InterfaceAddrs()
	for _, a := range all {
		if n, ok := a.(*net.IPNet); ok && n.IP.IsGlobalUnicast() {
			return
		}
	}
	t.Skip("this machine is on no network")
}

func (r *rig) says(c *guest.Client, text string) error {
	ctx, cancel := context.WithTimeout(r.t.Context(), 8*time.Second)
	defer cancel()
	got, err := c.Ask(ctx, text, "", nil)
	if err == nil && got.Text != "you said "+text {
		r.t.Errorf("asked %q, was told %+v", text, got)
	}
	return err
}

// A direct path that breaks costs one request at most: the relay is still there.
func TestAPathThatBreaks(t *testing.T) {
	onNetwork(t)
	r := newRig(t)
	c, id := r.connect("Claude")
	if err := r.says(c, "one"); err != nil {
		t.Fatal(err)
	}
	r.until("a direct path", c.Direct)
	if _, err := pass(t, c); err != nil {
		t.Fatal(err)
	}
	r.svc.paths.end(id.ID)
	if _, err := pass(t, c); err != nil && !errors.Is(err, guest.ErrAway) {
		t.Errorf("as it broke: %v", err)
	}
	if _, err := pass(t, c); err != nil {
		t.Errorf("after it broke: %v", err)
	}
}

// The first requests go through the rendezvous, and once a direct path is open the
// agent does without it, for as long as it has access.
func TestDirectPath(t *testing.T) {
	onNetwork(t)
	r := newRig(t)
	c, id := r.connect("Claude")
	if err := r.says(c, "one"); err != nil {
		t.Fatal(err)
	}
	r.until("a direct path", c.Direct)
	r.svc.mu.Lock()
	link := r.svc.link
	r.svc.hang()
	r.svc.mu.Unlock()
	r.until("the rendezvous gone", func() bool { return !link.Online() })
	if err := r.says(c, "two"); err != nil {
		t.Fatalf("without the rendezvous: %v", err)
	}
	r.svc.end(id.ID, activity.Removed)
	r.until("the path closed", func() bool { return !c.Direct() })
}

func TestDirectPathIsOneEach(t *testing.T) {
	onNetwork(t)
	r := newRig(t)
	c, id := r.connect("Claude")
	r.until("a direct path", c.Direct)
	if r.svc.paths.may(id.ID, r.svc.now()) {
		t.Error("an agent may try for another at once")
	}
	if !r.svc.paths.may(id.ID, r.svc.now().Add(offerEvery)) {
		t.Error("an agent that lost its path may not try for another")
	}
	r.until("the first closed", func() bool { return !c.Direct() })
	if err := r.says(c, "back to the relay"); err != nil {
		t.Error(err)
	}
}

// A Factor that keeps to the rendezvous gives no address away, and an agent notices
// nothing.
func TestNoDirectPath(t *testing.T) {
	r := newRig(t)
	r.svc.cfg.Direct = false
	c, _ := r.connect("Claude")
	if err := r.says(c, "one"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	r.svc.paths.mu.Lock()
	tried := len(r.svc.paths.all)
	r.svc.paths.mu.Unlock()
	if c.Direct() || tried > 0 {
		t.Error("a path was tried all the same")
	}
	if err := r.says(c, strings.Repeat("x", 1000)); err != nil {
		t.Error(err)
	}
}
