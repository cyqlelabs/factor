package connections

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/cyqlelabs/factor/internal/swarm/wire"
	"github.com/rogpeppe/go-internal/robustio"
)

// state is who was let in. It decides who may come in; the roster only tells the
// rendezvous whom to connect, and can be behind while that is out of reach.
type state struct {
	Roster *wire.Roster      `json:"roster,omitempty"`
	Agents map[string]*Agent `json:"agents,omitempty"` // by id
}

// clone copies what an edit can change. A roster is replaced, never edited.
func (s state) clone() state {
	c := state{Roster: s.Roster, Agents: map[string]*Agent{}}
	for id, a := range s.Agents {
		dup := *a
		c.Agents[id] = &dup
	}
	return c
}

// keys are those of the agents that may come.
func (s state) keys(now time.Time) map[string]bool {
	live := map[string]bool{}
	for _, a := range s.Agents {
		if a.live(now) {
			live[a.Key] = true
		}
	}
	return live
}

// name is what to call an agent that says it is called raw: one line with no
// digits in it, which the user could take for the number to type, and not what
// another agent goes by, nor one of those the user is being asked about.
func (s state) name(raw string, asked map[string]bool) string {
	name := peer.CleanName(strings.Map(func(r rune) rune {
		if unicode.IsNumber(r) {
			return -1
		}
		return r
	}, raw))
	if name == "" || strings.EqualFold(name, "Factor") {
		name = "An agent"
	}
	taken := func(name string) bool {
		if asked[strings.ToLower(name)] {
			return true
		}
		for _, a := range s.Agents {
			if strings.EqualFold(a.Name, name) {
				return true
			}
		}
		return false
	}
	free := name
	for letter := 'B'; taken(free) && letter <= 'Z'; letter++ {
		free = name + " " + string(letter)
	}
	return free
}

// find is the one agent that goes by name, or whose name holds it.
func (s state) find(name string) (string, *Agent, error) {
	name = strings.ToLower(strings.TrimSpace(name))
	var names, hits []string
	for _, id := range slices.Sorted(maps.Keys(s.Agents)) {
		a := s.Agents[id]
		if a.Gone {
			continue
		}
		names = append(names, a.Name)
		if strings.ToLower(a.Name) == name {
			return id, a, nil
		}
		if name != "" && strings.Contains(strings.ToLower(a.Name), name) {
			hits = append(hits, id)
		}
	}
	switch {
	case len(hits) == 1:
		return hits[0], s.Agents[hits[0]], nil
	case len(names) == 0:
		return "", nil, errors.New("no outside agent is connected")
	}
	return "", nil, fmt.Errorf("say which agent: %s", strings.Join(names, ", "))
}

// book keeps state on disk.
type book struct {
	path string
	mu   sync.Mutex
	st   state
	data []byte // what is in the file
}

func openBook(dir string) (*book, error) {
	b := &book{path: filepath.Join(dir, "state.json")}
	data, err := os.ReadFile(b.path)
	if errors.Is(err, os.ErrNotExist) {
		return b, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &b.st); err != nil {
		return nil, fmt.Errorf("%s: %w", b.path, err)
	}
	b.data = data
	return b, nil
}

// read returns a copy of the state.
func (b *book) read() state {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.st.clone()
}

// update changes the state and saves it, or leaves both alone on an error.
func (b *book) update(edit func(*state) error) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	next := b.st.clone()
	if err := edit(&next); err != nil {
		return err
	}
	data, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return err
	}
	if bytes.Equal(data, b.data) {
		return nil
	}
	tmp := b.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := robustio.Rename(tmp, b.path); err != nil {
		return err
	}
	b.st, b.data = next, data
	return nil
}
