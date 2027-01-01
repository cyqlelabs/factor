package connections

import (
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/swarm/peer"
)

// maxOffer is more than any offer takes, and offerEvery how often an agent may make
// one: each has this machine send a few packets to addresses the agent names.
const (
	maxOffer   = 16 << 10
	offerEvery = 5 * time.Second
)

// paths are the direct paths of the agents, one each.
type paths struct {
	mu  sync.Mutex
	all map[string]path
}

type path struct {
	at  time.Time
	end func()
}

// may reports whether an agent may try for a path now, and ends the one it had.
func (p *paths) may(id string, now time.Time) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	had := p.all[id]
	if now.Sub(had.at) < offerEvery {
		return false
	}
	if had.end != nil {
		had.end()
	}
	if p.all == nil {
		p.all = map[string]path{}
	}
	p.all[id] = path{at: now}
	return true
}

func (p *paths) keep(id string, end func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.all[id] = path{at: p.all[id].at, end: end}
}

// end closes an agent's path, and the one it may be trying for.
func (p *paths) end(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if had := p.all[id]; had.end != nil {
		had.end()
	}
	delete(p.all, id)
}

// serveDirect answers an agent's offer of a direct path. It may come to nothing, and the
// agent goes on through the relay meanwhile.
func (s *Service) serveDirect(w http.ResponseWriter, r *http.Request) {
	id, _ := s.caller(r)
	if !s.cfg.Direct {
		http.Error(w, "this Factor keeps to the rendezvous", http.StatusNotFound)
		return
	}
	offer, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxOffer))
	if err != nil {
		http.Error(w, "that offer is too long", http.StatusRequestEntityTooLarge)
		return
	}
	if !s.paths.may(id, s.now()) {
		http.Error(w, "one direct path at a time", http.StatusTooManyRequests)
		return
	}
	s.mu.Lock()
	link, tunnel := s.link, s.tunnel
	s.mu.Unlock()
	if tunnel == nil {
		http.Error(w, "this Factor is going away", http.StatusServiceUnavailable)
		return
	}
	answer, end, err := peer.AnswerPath(r.Context(), string(offer), link.STUN(), peer.Near(r.Context()), func(p *peer.Path) {
		slog.Debug("connections: a direct path opened", "agent", id)
		tunnel.Accept(p, id)
	})
	if err != nil {
		slog.Debug("connections: an offer of a direct path came to nothing", "agent", id, "error", err)
		http.Error(w, "no direct path", http.StatusBadRequest)
		return
	}
	s.paths.keep(id, end)
	_, _ = io.WriteString(w, answer)
}
