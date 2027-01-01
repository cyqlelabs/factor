package connections

import (
	"fmt"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/skills"
)

// DailyUSD is what an agent's requests may spend in a day, and whether the agent
// came in by this door at all.
func (s *Service) DailyUSD(id string) (float64, bool) {
	a := s.book.read().Agents[id]
	if a == nil {
		return 0, false
	}
	if a.DailyUSD > 0 {
		return a.DailyUSD, true
	}
	return s.cfg.DailyUSD, true
}

// clean takes out of a text what no outside agent is sent, and counts it: this
// Factor's own secrets always, and private details unless the user has that off.
func (s *Service) clean(text string) (string, int) {
	n := 0
	if s.opts.Filter != nil {
		if filtered := s.opts.Filter(text); filtered != text {
			text, n = filtered, 1
		}
	}
	if !s.cfg.Redact {
		return text, n
	}
	text, found := skills.Redact(text)
	return text, n + len(found)
}

// usage is the bytes each agent has moved today.
type usage struct {
	mu    sync.Mutex
	day   string
	bytes map[string]int64
}

// add counts n more bytes for an agent and returns its total for the day.
func (u *usage) add(id string, now time.Time, n int) int64 {
	u.mu.Lock()
	defer u.mu.Unlock()
	if day := now.Format(time.DateOnly); day != u.day {
		u.day, u.bytes = day, map[string]int64{}
	}
	u.bytes[id] += int64(n)
	return u.bytes[id]
}

// unseen is the answers and questions their agents have yet to say they have.
type unseen struct {
	mu      sync.Mutex
	waiting map[string]*time.Timer // by agent and request
	told    map[string]time.Time   // by agent, when its user last heard of one
}

// quiet is how long an agent's user is left alone after hearing that something
// waits for them: what they come for then is all there.
const quiet = 5 * time.Minute

// expect has tell run unless the agent says within grace that it has what request
// ended with or asks.
func (u *unseen) expect(id, request string, grace time.Duration, now func() time.Time, tell func()) {
	key := id + "/" + request
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.waiting == nil {
		u.waiting, u.told = map[string]*time.Timer{}, map[string]time.Time{}
	}
	if t := u.waiting[key]; t != nil {
		t.Stop()
	}
	u.waiting[key] = time.AfterFunc(grace, func() {
		u.mu.Lock()
		_, still := u.waiting[key]
		delete(u.waiting, key)
		last, heard := u.told[id]
		still = still && (!heard || now().Sub(last) >= quiet)
		if still {
			u.told[id] = now()
		}
		u.mu.Unlock()
		if still {
			tell()
		}
	})
}

// seen is the agent saying that it has it.
func (u *unseen) seen(id, request string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if t := u.waiting[id+"/"+request]; t != nil {
		t.Stop()
		delete(u.waiting, id+"/"+request)
	}
}

// waitsFor has the user told, in the last chat they used, that an agent's request
// needs them, unless the agent turns out to be there.
func (s *Service) waitsFor(id, name, request string, question bool) {
	what := "finished, and the agent was not there to take the answer"
	if question {
		what = fmt.Sprintf("has a question for the user and waits %d minutes for the answer", int(answerWait.Minutes()))
	}
	s.unseen.expect(id, request, s.grace, s.now, func() {
		s.opts.Tell(fmt.Sprintf("[system] A request from the outside agent %q %s. Tell the user in one line; to see it, they go back "+
			"to where they sent the request from, or ask that agent for it.", name, what))
	})
}
