package agent

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"

	"github.com/cyqlelabs/factor/internal/bus"
)

// awaited is a number the user is asked to type in a chat with no turn behind
// the question: an agent that wants to connect shows it, minutes after the turn
// that made the code has ended.
type awaited struct {
	number string
	typed  chan bool // whether it was this number
}

// AwaitNumber puts question in a chat and waits for the user to type the
// four-digit number there, reporting whether they did. Any other four digits are
// a wrong answer; any other message is an ordinary one, and the question stands.
// The digits go no further: no model reads them and no history keeps them.
func (l *Loop) AwaitNumber(ctx context.Context, channel, chatID, number, question string) (bool, error) {
	key := bus.InboundMessage{Channel: channel, ChatID: chatID}.SessionKey()
	a := &awaited{number: number, typed: make(chan bool, 1)}
	l.mu.Lock()
	if slices.ContainsFunc(l.awaiting[key], func(b *awaited) bool { return b.number == number }) {
		l.mu.Unlock()
		return false, errors.New("another agent is waiting under the same number")
	}
	l.awaiting[key] = append(l.awaiting[key], a)
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.awaiting[key] = slices.DeleteFunc(l.awaiting[key], func(b *awaited) bool { return a == b })
		if len(l.awaiting[key]) == 0 {
			delete(l.awaiting, key)
		}
	}()
	if !l.bus.PublishOutbound(bus.OutboundMessage{Channel: channel, ChatID: chatID, Content: question}) {
		return false, errors.New("could not send the question: the outbound queue is full")
	}
	select {
	case right := <-a.typed:
		return right, nil
	case <-ctx.Done():
		return false, ctx.Err()
	}
}

// numberTyped hands a message that is four digits and nothing else to whoever
// waits for a number in that chat. With several waiting, each has its own. A
// number nobody waits for is a wrong answer to all of them, unless the running
// turn has a question of its own standing there, which it may well answer.
func (l *Loop) numberTyped(key string, msg bus.InboundMessage) bool {
	typed := strings.TrimSpace(msg.Content)
	if msg.System || msg.Resume != "" || len(typed) != 4 || strings.Trim(typed, "0123456789") != "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	waiting := l.awaiting[key]
	right := slices.IndexFunc(waiting, func(a *awaited) bool { return a.number == typed })
	live := l.active[key]
	switch {
	case right >= 0:
		waiting = waiting[right : right+1]
	case len(waiting) == 0, live != nil && live.ask != nil:
		return false
	}
	for _, a := range waiting {
		select {
		case a.typed <- right >= 0:
		default: // answered already, and on its way out
		}
	}
	slog.Info("a number typed in a chat answers a waiting question", "session", key, "right", right >= 0)
	return true
}
