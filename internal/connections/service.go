// Package connections lets agents made by others — Claude, ChatGPT, Gemini — reach
// this Factor (docs/connect.md). Each is a guest of a small swarm of its own kind,
// the door, whose only full member is this Factor: a second key and a second
// roster, so nothing that comes in here can find the user's other machines.
package connections

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	fa2a "github.com/cyqlelabs/factor/internal/a2a"
	"github.com/cyqlelabs/factor/internal/activity"
	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/connections/guest"
	"github.com/cyqlelabs/factor/internal/ledger"
	"github.com/cyqlelabs/factor/internal/machine"
	"github.com/cyqlelabs/factor/internal/swarm"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/swarm/wire"
	"github.com/cyqlelabs/factor/internal/tools"
)

// via is how the record names agents that came through the door.
const via = "connections"

// maxRequest is the longest request an agent may send.
const maxRequest = 256 << 10

// minFreeMB is the memory a machine must have free to take a request.
const minFreeMB = 300

// Options are what the door needs from the rest of Factor.
type Options struct {
	// Name is what this Factor calls itself to the agents.
	Name    string
	Version string
	// Rendezvous is where the door is found, until it has one.
	Rendezvous string
	Record     swarm.Recorder

	Bus *bus.MessageBus
	// AwaitNumber asks for a number in a written chat, and Screen is where it is
	// asked for when the user is at the microphone.
	AwaitNumber func(ctx context.Context, channel, chatID, number, question string) (bool, error)
	Screen      Screen
	// Gate is the condition a channel must meet before an agent is let in from it.
	Gate func(channel string) error

	// Registered reports whether a tool exists, Guard resolves the folders an agent
	// may read, and Private are the ones it never may.
	Registered func(tool string) bool
	Guard      *tools.PathGuard
	Private    []string
	// Agreements is what the user has been asked and agreed to.
	Agreements *tools.Agreements
	// Filter takes Factor's own secrets out of a text.
	Filter func(string) string
	// SpentToday is what an agent's requests have cost since midnight.
	SpentToday func(id string) float64
	// Tell has the user told something, in the last chat they used.
	Tell func(text string)
}

// Screen is this machine's own, where a question can be put to whoever is at it.
type Screen interface {
	Ready() error
	tools.Asker
}

// Service is the door.
type Service struct {
	cfg    config.ConnectionsConfig
	opts   Options
	id     *peer.Identity
	book   *book
	store  *fa2a.Store
	server *fa2a.Server

	now func() time.Time
	// life is how long a connection lasts before its agent has to prove its key
	// again, patience how long the user has to type the number, every how often
	// expiry and the roster are looked at, and grace how long an agent has to take
	// an answer before its user is told.
	life, patience, every, grace time.Duration
	// data is what one agent may send and receive in a day.
	data int64

	used   usage
	paths  paths
	unseen unseen

	mu     sync.Mutex
	link   *peer.Link
	tunnel *peer.Tunnel
	hang   context.CancelFunc
	// running marks the one process that connects, the gateway.
	running bool
	pairing int
	// asked is the names, in lower case, of the agents the user is being asked about.
	asked map[string]bool

	settling sync.Mutex
	wake     chan struct{}

	bg     context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// Dir is where the door keeps its key, who was let in, and their requests.
func Dir() string { return filepath.Join(config.Home(), "connections") }

// New reads the door's state in dir, making its key on first use. Nothing opens
// until Start.
func New(cfg config.ConnectionsConfig, dir string, opts Options) (*Service, error) {
	if cfg.Page != "" {
		// A browser gives a page what it takes to encrypt only over https.
		u, err := url.Parse(cfg.Page)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return nil, fmt.Errorf("connections.page has to be an https address, not %q", cfg.Page)
		}
		cfg.Page = strings.TrimRight(cfg.Page, "/#") + "/#"
	}
	id, err := peer.LoadIdentity(dir)
	if err != nil {
		return nil, fmt.Errorf("the key for outside agents: %w", err)
	}
	book, err := openBook(dir)
	if err != nil {
		return nil, fmt.Errorf("the outside agents: %w", err)
	}
	store, err := fa2a.OpenStore(filepath.Join(dir, "tasks"), fa2a.KeepTasks)
	if err != nil {
		return nil, fmt.Errorf("the requests of outside agents: %w", err)
	}
	bg, cancel := context.WithCancel(context.Background())
	s := &Service{cfg: cfg, opts: opts, id: id, book: book, store: store, now: time.Now,
		life: 15 * time.Minute, patience: peer.CodeTTL, every: time.Minute, grace: 20 * time.Second, data: 5 << 20,
		wake: make(chan struct{}, 1), asked: map[string]bool{}, bg: bg, cancel: cancel}
	s.opts.Record.Clean = s.clean
	s.server = fa2a.NewServer(s, store, fa2a.Options{
		Self: id.ID, Concurrent: 2, Queue: 4, OneEach: true, MinFreeMB: minFreeMB,
		FreeMB: func() int {
			if mb, ok := machine.AvailableMB(); ok {
				return mb
			}
			return -1
		},
		Card: fa2a.Card(opts.Name, opts.Version, "https://"+id.ID+peer.HostSuffix+"/"),
	})
	return s, nil
}

// Start lets agents in from here on. The door is connected only while somebody
// may come: an agent that was let in, or one being paired.
func (s *Service) Start() {
	if err := s.store.FailRunning(); err != nil {
		slog.Warn("connections: requests the last process left running could not be failed", "error", err)
	}
	var left []ledger.Entry[finished]
	s.unseen.kept, left = ledger.Open[finished](filepath.Join(filepath.Dir(s.book.path), "unseen.json"))
	for _, e := range left {
		s.waitsFor(e.Work.Agent, e.Work.Name, e.Work.Request, false)
	}
	s.mu.Lock()
	s.running = true
	s.mu.Unlock()
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.keep()
	}()
}

// Close cancels what agents have running here and hangs up.
func (s *Service) Close() {
	s.cancel()
	s.server.Close()
	s.store.Close()
	s.unseen.stop()
	s.wg.Wait()
	s.hangUp()
}

// Status is one line on who is connected, for the tray and /health.
func (s *Service) Status() string {
	var names []string
	for _, a := range s.book.read().Agents {
		if a.live(s.now()) {
			names = append(names, a.Name)
		}
	}
	if len(names) == 0 {
		return "none"
	}
	slices.Sort(names)
	text := strings.Join(names, ", ")
	s.mu.Lock()
	link := s.link
	s.mu.Unlock()
	if link == nil || !link.Online() {
		text += " (the rendezvous is out of reach)"
	}
	return text
}

// keep ends access on its date, tells the rendezvous who may come, and connects
// and hangs up as there is somebody to wait for.
func (s *Service) keep() {
	ticker := time.NewTicker(s.every)
	defer ticker.Stop()
	for {
		s.expire()
		if s.wanted() {
			if s.open().Online() {
				ctx, cancel := context.WithTimeout(s.bg, 20*time.Second)
				if err := s.settle(ctx); err != nil && s.bg.Err() == nil {
					slog.Warn("connections: the rendezvous was not told who may connect", "error", err)
				}
				cancel()
			}
		}
		if !s.wanted() {
			s.hangUp()
		}
		select {
		case <-s.bg.Done():
			return
		case <-ticker.C:
		case <-s.wake:
		}
	}
}

// nudge makes keep look now.
func (s *Service) nudge() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) wanted() bool {
	s.mu.Lock()
	pairing := s.pairing > 0
	s.mu.Unlock()
	return pairing || len(s.book.read().Agents) > 0
}

// home is the rendezvous the door is at.
func (s *Service) home() string {
	if r := s.book.read().Roster; r != nil {
		return r.Home
	}
	return s.opts.Rendezvous
}

// page is where the links of AI apps open, or "" where they have nowhere to.
func (s *Service) page() string {
	if s.cfg.Page == "" && s.home() == config.DefaultRendezvous {
		return config.DefaultPage + "/#"
	}
	return s.cfg.Page
}

// open is the link to the rendezvous, connected now if it was not.
func (s *Service) open() *peer.Link {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.link != nil {
		return s.link
	}
	link := peer.NewLink(s.home(), s.id, func() string {
		if r := s.book.read().Roster; r != nil {
			return r.Swarm
		}
		return ""
	})
	link.OnRostered(func() bool { return s.book.read().Roster != nil })
	link.OnRoster(s.adopt)
	link.OnLetIn(s.nudge)
	tunnel := peer.NewTunnel(s.id, link, s.lets, s.handler())
	tunnel.SetLimits(peer.Limits{Life: s.life, Conns: 4, Spend: func(id string, n int) bool {
		// Past its allowance an agent is told so, which takes a little more.
		return s.used.add(id, s.now(), n) < s.data+s.data/20
	}})
	ctx, cancel := context.WithCancel(s.bg)
	s.link, s.tunnel, s.hang = link, tunnel, cancel
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		link.Run(ctx)
	}()
	return link
}

func (s *Service) hangUp() {
	s.mu.Lock()
	tunnel, hang := s.tunnel, s.hang
	s.link, s.tunnel, s.hang = nil, nil, nil
	s.mu.Unlock()
	if hang != nil {
		hang()
		tunnel.Close()
	}
}

// maxRemoved is how many agents a door remembers having removed before it makes
// way for a new one. A roster of many more would not fit in a message.
const maxRemoved = 1000

// found opens the door at the rendezvous if there is none yet, or if the one
// there is has nobody in it, nor another about to come, and the user has moved to
// another rendezvous or has removed too many agents from it.
func (s *Service) found(ctx context.Context) error {
	st := s.book.read()
	s.mu.Lock()
	empty := s.pairing <= 1 && len(st.Agents) == 0
	s.mu.Unlock()
	if st.Roster != nil && empty && (st.Roster.Home != s.opts.Rendezvous || len(st.Roster.Removed) > maxRemoved) {
		s.hangUp()
		if err := s.book.update(func(st *state) error { st.Roster = nil; return nil }); err != nil {
			return err
		}
		st.Roster = nil
	}
	link := s.open()
	if err := link.WaitOnline(ctx); err != nil {
		state, _ := link.Status()
		return fmt.Errorf("the rendezvous at %s is not reachable: %s", link.URL(), state)
	}
	if st.Roster != nil {
		return nil
	}
	first := wire.Genesis(s.id, wire.NewDoorID(), link.URL())
	if err := link.Commit(ctx, first); err != nil {
		return err
	}
	return s.book.update(func(st *state) error { st.Roster = first; return nil })
}

// adopt takes the roster the rendezvous holds when it is ahead of this one, as
// it is when a change went through and its answer did not. Only this Factor signs
// them, so a later one is always its own.
func (s *Service) adopt(r *wire.Roster) {
	_ = s.book.update(func(st *state) error {
		if st.Roster == nil || r.Swarm != st.Roster.Swarm || r.Epoch <= st.Roster.Epoch ||
			r.Signer != wire.EncodeKey(s.id.Public) {
			return errors.New("not news")
		}
		if err := r.VerifySig(); err != nil {
			return err
		}
		st.Roster = r
		return nil
	})
}

// settle makes the rendezvous list the agents that may come, and no others.
func (s *Service) settle(ctx context.Context) error {
	s.settling.Lock()
	defer s.settling.Unlock()
	st, now := s.book.read(), s.now()
	if st.Roster == nil {
		return nil
	}
	s.mu.Lock()
	link := s.link
	s.mu.Unlock()
	if link == nil {
		return peer.ErrOffline
	}
	mine := wire.EncodeKey(s.id.Public)
	live := st.keys(now)
	var notices []wire.Notice
	next := st.Roster.Next(s.id, func(r *wire.Roster) {
		for _, m := range st.Roster.Members {
			if m.Key != mine && !live[m.Key] {
				r.Remove(m.Key)
				notices = append(notices, wire.NewNotice(s.id, r.Swarm, m.Key))
			}
		}
		for key := range live {
			r.Add(key, wire.RoleGuest)
		}
	})
	if len(notices) > 0 || len(next.Members) != len(st.Roster.Members) {
		if err := link.Commit(ctx, next, notices...); err != nil {
			return err
		}
	} else {
		next = st.Roster
	}
	return s.book.update(func(st *state) error {
		if next.Epoch > st.Roster.Epoch {
			st.Roster = next
		}
		for id, a := range st.Agents {
			if a.Gone && !st.Roster.HasKey(a.Key) {
				delete(st.Agents, id)
			}
		}
		return nil
	})
}

// lets reports whether an agent may come in, which the door decides by itself:
// access ends when it ends, with the rendezvous in reach or not.
func (s *Service) lets(id string) bool { return s.book.read().Agents[id].live(s.now()) }

// caller is the agent behind a request, as its connection proved.
func (s *Service) caller(r *http.Request) (string, bool) {
	if r.TLS == nil {
		return "", false
	}
	id, ok := peer.PeerID(*r.TLS)
	return id, ok && s.lets(id)
}

// handler serves the agents: A2A, and what each may ask about itself.
func (s *Service) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /"+guest.PassPath, s.servePass)
	mux.HandleFunc("POST /"+guest.LeavePath, s.serveLeave)
	mux.HandleFunc("POST /"+guest.DirectPath, s.serveDirect)
	mux.HandleFunc("POST /"+guest.SeenPath, func(_ http.ResponseWriter, r *http.Request) {
		id, _ := s.caller(r)
		s.unseen.seen(id, r.URL.Query().Get("task"))
	})
	mux.Handle("/", s.server.Handler(s.caller))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := s.caller(r)
		if !ok {
			http.Error(w, "this agent's access has ended", http.StatusForbidden)
			return
		}
		if s.used.add(id, s.now(), 0) >= s.data {
			http.Error(w, "this agent has used its data for today; it can go on tomorrow", http.StatusTooManyRequests)
			return
		}
		s.saw(id)
		r.Body = http.MaxBytesReader(w, r.Body, maxRequest)
		mux.ServeHTTP(w, r)
	})
}

// saw notes that an agent came, to the minute.
func (s *Service) saw(id string) {
	now := s.now()
	a := s.book.read().Agents[id]
	if a == nil || now.Sub(a.Seen) < time.Minute {
		return
	}
	if a.Seen.IsZero() {
		s.note(activity.Connected, id, "")
	}
	_ = s.book.update(func(st *state) error {
		if a := st.Agents[id]; a != nil {
			a.Seen = now
		}
		return nil
	})
}

func (s *Service) servePass(w http.ResponseWriter, r *http.Request) {
	id, _ := s.caller(r)
	a := s.book.read().Agents[id]
	if a == nil {
		http.Error(w, "this agent's access has ended", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(guest.Pass{Factor: s.opts.Name, Access: a.access(), Until: a.Until})
}

// serveLeave lets an agent give up its own access. It is refused from here on,
// and its connection ends once it has the answer.
func (s *Service) serveLeave(w http.ResponseWriter, r *http.Request) {
	id, _ := s.caller(r)
	s.note(activity.Removed, id, "at its own request")
	s.refuse(id)
	w.Header().Set("Connection", "close")
}

// expire ends the access whose date has come.
func (s *Service) expire() {
	now := s.now()
	for id, a := range s.book.read().Agents {
		if !a.Gone && !a.live(now) {
			s.end(id, activity.Expired)
		}
	}
}

// end refuses an agent from now on and stops what it has running. The rendezvous
// hears of it when it is next in reach.
func (s *Service) end(id, event string) {
	s.note(event, id, "")
	s.refuse(id)
	s.drop(id)
}

func (s *Service) refuse(id string) {
	_ = s.book.update(func(st *state) error {
		if a := st.Agents[id]; a != nil {
			a.Gone = true
		}
		return nil
	})
	s.server.CancelPeer(id)
	s.nudge()
}

// drop closes the connections an agent has open.
func (s *Service) drop(id string) {
	s.mu.Lock()
	tunnel := s.tunnel
	s.mu.Unlock()
	if tunnel != nil {
		tunnel.Drop(id)
	}
	s.paths.end(id)
}

// note adds something that happened to an agent to the record.
func (s *Service) note(event, id, reason string) {
	e := activity.Entry{Via: via, Event: event, Agent: id, Reason: reason}
	if a := s.book.read().Agents[id]; a != nil {
		e.Name, e.Access = a.Name, a.access()
	}
	s.opts.Record.Log.Add(e)
}
