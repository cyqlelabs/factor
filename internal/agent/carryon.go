package agent

import (
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/bus"
	"github.com/cyqlelabs/factor/internal/ledger"
)

// openTurn is a message this process is answering, as it is written down for
// the one after it.
type openTurn struct {
	Message bus.InboundMessage `json:"message"`
	At      time.Time          `json:"at"`
	// Begun is unset while the message waits for its turn, with nothing done
	// for it yet.
	Begun bool `json:"begun,omitempty"`
	// Reload says that the turn was cut off by a restart of Factor's own, and
	// not by a crash or by somebody who stopped it.
	Reload bool `json:"reload,omitempty"`
}

const (
	// stillFresh is how old a message nobody had begun to answer may be and
	// still be answered as if it had just arrived.
	stillFresh = 15 * time.Minute
	// forgetTurn is when a message left unanswered is no longer brought up.
	forgetTurn = 7 * 24 * time.Hour
)

// KeepTurns writes every message this loop is answering to path until it is
// answered, and takes note of those the process before left there. CarryOn
// deals with them once the chats are up.
//
// A reload waits for the turn in flight, and only so long: a task of several
// minutes was cut off by an edited setting, and the user was left with a chat
// that had stopped answering in the middle of it. So was anybody waiting when
// the machine lost power.
//
// Only the gateway keeps its turns, and only those that came in over the bus:
// somebody on the phone or at the microphone notices, and asks again.
func (l *Loop) KeepTurns(path string) {
	l.open, l.left = ledger.Open[openTurn](path)
	// The names of waiting messages go on from here, clear of those the
	// process before gave.
	l.waiting.Store(time.Now().UnixNano())
}

// Reloading tells the loop that the process is about to end and come straight
// back, so that what is cut off now is carried on with rather than asked about.
func (l *Loop) Reloading() { l.reloading.Store(true) }

// keepUnheard holds a message that no turn has read for the next process, and
// returns it under the name it is held by. Whoever reads it closes that entry.
func (l *Loop) keepUnheard(msg bus.InboundMessage) bus.InboundMessage {
	if l.open == nil {
		return msg
	}
	if msg.Kept == "" {
		msg.Kept = fmt.Sprintf("%s+%d", msg.SessionKey(), l.waiting.Add(1))
	}
	l.open.Put(msg.Kept, openTurn{Message: msg, At: time.Now()})
	return msg
}

// keepQueued does the same for what is still in the queue as the loop stops
// reading it. The chat it came from counts it as delivered.
func (l *Loop) keepQueued() {
	if l.open == nil {
		return
	}
	for {
		select {
		case msg := <-l.bus.Inbound():
			l.keepUnheard(msg)
		default:
			return
		}
	}
}

// CarryOn takes up the messages the last process was answering when it ended.
//
// One cut off by a reload goes on where it was: the user is still waiting, and
// what had been done is in the history. After a crash, or after somebody
// stopped Factor, the same would be wrong. They may have stopped it because of
// what it was doing. So there the model answers what only needs an answer and
// asks before it does anything more. A message that has now seen Factor end
// twice without a reload is not handed to the model a third time, as it may be
// what ends it.
func (l *Loop) CarryOn() {
	now := time.Now()
	for _, entry := range l.left {
		turn := entry.Work
		msg := turn.Message
		age := now.Sub(turn.At)
		if turn.Begun && !turn.Reload {
			msg.Stops++
		}
		switch {
		case age > forgetTurn || (msg.Channel != "cron" && !l.Reachable(msg.Channel)):
			slog.Info("a message left unanswered has nobody to go back to", "session", msg.SessionKey(), "age", age.Round(time.Second))
			l.open.Close(entry.ID)
			continue
		case !turn.Begun && age < stillFresh:
			slog.Info("answering a message the last process did not get to", "session", msg.SessionKey())
		case msg.Stops > 1:
			slog.Warn("giving up on a message that two processes ended on", "session", msg.SessionKey())
			l.open.Close(entry.ID)
			if !l.bus.PublishOutbound(bus.OutboundMessage{Channel: msg.Channel, ChatID: msg.ChatID, Content: gaveUp(msg.Content)}) {
				l.open.Put(entry.ID, turn)
			}
			continue
		default:
			slog.Info("carrying on with a turn the last process left", "session", msg.SessionKey(),
				"reload", turn.Reload, "age", age.Round(time.Second))
			msg.Resume = resumption(turn, l.inHistory(msg), age)
		}
		// Closed first: the turn that takes the message up opens an entry of
		// the same name.
		l.open.Close(entry.ID)
		if !l.bus.PublishInbound(msg) {
			l.open.Put(entry.ID, turn)
		}
	}
	l.left = nil
}

// inHistory reports whether the session already holds the message, which it
// does unless the process ended before the turn wrote it down.
func (l *Loop) inHistory(msg bus.InboundMessage) bool {
	history, err := l.sessions.History(msg.SessionKey())
	if err != nil {
		return false
	}
	said := markSpeaker(msg.Speaker, msg.Content)
	for _, m := range history {
		if m.Role == "user" && m.Content == said {
			return true
		}
	}
	return false
}

// quoted is how much of a message is repeated where the history has all of it.
const quoted = 200

// resumption is what the model is told in place of a message whose first turn
// was cut off.
func resumption(turn openTurn, known bool, age time.Duration) string {
	said := turn.Message.Content
	if runes := []rune(said); known && len(runes) > quoted {
		said = string(runes[:quoted]) + "…"
	}
	var b strings.Builder
	if turn.Reload {
		b.WriteString("[system] Factor restarted while you were working on this message, and the restart cut you off:\n")
	} else {
		fmt.Fprintf(&b, "[system] Factor stopped %s ago, while you were working on this message, and has only now come back:\n", ledger.Ago(age))
	}
	b.WriteString(said)
	b.WriteString("\n\nNothing you wrote after it is sure to have reached the user. If the answer is already above, give it again. ")
	if turn.Reload {
		b.WriteString("Otherwise carry on from where the conversation above leaves off, without starting over. " +
			"If it asked for that restart, the restart is done. ")
	} else {
		b.WriteString("If it only needs an answer, answer it. If it is something to be done, do no more of it yet: " +
			"say in a sentence or two that you were cut off and how far you had got, and ask whether to go on. ")
	}
	b.WriteString("What a call above says it did is done, and one without a result may have been: " +
		"look before you repeat anything that cannot be undone.")
	return b.String()
}

// gaveUp is what the user is told of a message that has been tried enough. No
// model writes it, since a call to one may be what went wrong.
func gaveUp(said string) string {
	if runes := []rune(said); len(runes) > quoted {
		said = string(runes[:quoted]) + "…"
	}
	return fmt.Sprintf("Factor stopped twice while I was working on this, so I have left it there:\n%s\n\nAsk again if you still want it.", said)
}
