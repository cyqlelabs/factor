//go:build e2e && linux

package e2e

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"sync"
	"testing"
	"time"
)

// telegram is the user's chat: what they write, and what they get back.
type telegram struct {
	*httptest.Server
	journal
	mu      sync.Mutex
	written []string // by update id, from 1
	acked   int      // the last one Factor has asked past
}

const chatID = 42

func newTelegram(t *testing.T) *telegram {
	tg := &telegram{}
	tg.Server = httptest.NewServer(http.HandlerFunc(tg.serve))
	t.Cleanup(func() {
		tg.CloseClientConnections()
		tg.Close()
	})
	return tg
}

func (tg *telegram) write(text string) {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	tg.written = append(tg.written, text)
}

// unread is what was written from an update id on. Telegram gives a message
// again until it is asked for the one after it, which is what keeps one alive
// through a restart.
func (tg *telegram) unread(offset int) []any {
	tg.mu.Lock()
	defer tg.mu.Unlock()
	updates := []any{}
	for i := max(offset-1, tg.acked); i < len(tg.written); i++ {
		who := map[string]any{"id": chatID}
		updates = append(updates, map[string]any{"update_id": i + 1,
			"message": map[string]any{"from": who, "chat": who, "text": tg.written[i]}})
	}
	tg.acked = max(tg.acked, offset-1)
	return updates
}

func (tg *telegram) serve(w http.ResponseWriter, r *http.Request) {
	result := any(map[string]any{})
	switch path.Base(r.URL.Path) {
	case "getUpdates":
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		updates := tg.unread(offset)
		for wait := time.Now().Add(time.Second); len(updates) == 0 && time.Now().Before(wait) && r.Context().Err() == nil; {
			time.Sleep(20 * time.Millisecond)
			updates = tg.unread(offset)
		}
		result = updates
	case "sendMessage":
		var msg struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&msg)
		tg.add(msg.Text)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": result})
}
