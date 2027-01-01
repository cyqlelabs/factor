// Package bus decouples channels from the agent loop with bounded queues.
package bus

import (
	"log/slog"
	"time"
)

const defaultBuffer = 64

type InboundMessage struct {
	Channel  string
	SenderID string
	ChatID   string
	Content  string
	Time     time.Time

	// Speaker names the person who said this, when the channel can tell one
	// person from another — the PC microphone identifying a household voice.
	// It is blank everywhere else, which is every channel whose chat already
	// is one person. It travels beside the content rather than inside it so
	// the prompt and the memory graph can each attribute it their own way.
	Speaker string

	// Audience says who can hear the reply, where the channel knows that
	// somebody besides the user is present — the microphone hearing a second
	// voice in the room. Blank is the ordinary case: the conversation is
	// private to whoever this chat is. Unlike Speaker it is not about
	// attribution but about discretion, which is why the two are separate
	// fields: the owner asking something private with a guest listening is
	// their own turn on every axis except the one that matters.
	Audience string

	// System marks a message a subsystem wrote into the session rather than
	// the user — a background job reporting completion. It steers into a live
	// turn like anything else, but it can never answer a question ask_user
	// has standing on the chat: an answer is something only a person gives.
	System bool

	// Resume is set on a message that was being answered when the process
	// before this one ended. It is what the model is told: where that left
	// things, with the message in it. Content stays what was said, which is
	// what memory and the user's consent go by.
	Resume string

	// Stops is how often Factor ended, other than to reload, while a turn was
	// answering the message.
	Stops int

	// Kept names the entry that holds the message on disk while it waits for a
	// turn to read it. Blank is a message that nothing holds.
	Kept string `json:"-"`
}

// ForModel is the message as the model reads it.
func (m InboundMessage) ForModel() string {
	if m.Resume != "" {
		return m.Resume
	}
	return m.Content
}

type OutboundMessage struct {
	Channel string
	ChatID  string
	Content string
	// Interim marks a note sent while a turn is still running — what the
	// agent is about to do, not its answer. Connectors whose delivery is
	// expensive or interruptive (a phone call) drop these.
	Interim bool
}

// SessionKey identifies the conversation a message belongs to.
func (m InboundMessage) SessionKey() string { return m.Channel + ":" + m.ChatID }

// External reports whether a channel is a conversation that outlives this
// process, and so is somewhere Factor can reach the user on its own
// initiative. The CLI is one process's stdin, system is Factor talking to
// itself, and cron is a schedule rather than an inbox: none of them is an
// address a heartbeat, a job result or a restart notice can be sent to. Nor
// is a2a: it is another agent handing this one work, and making it the last
// chat would send the heartbeat and the restart notices to that agent.
func External(channel string) bool {
	switch channel {
	case "", "cli", "system", "cron", "a2a":
		return false
	}
	return true
}

type MessageBus struct {
	inbound  chan InboundMessage
	outbound chan OutboundMessage
}

func New() *MessageBus {
	return &MessageBus{
		inbound:  make(chan InboundMessage, defaultBuffer),
		outbound: make(chan OutboundMessage, defaultBuffer),
	}
}

func (b *MessageBus) Inbound() <-chan InboundMessage   { return b.inbound }
func (b *MessageBus) Outbound() <-chan OutboundMessage { return b.outbound }

// PendingOutbound counts replies waiting for a connector to deliver them.
// The gateway waits for zero before restarting: a queued message dies with
// the process that holds it.
//
// It is half the answer, not the whole one: a message is invisible here from
// the moment the pump picks it up, while its send, its retries and the
// speakers carrying it are all still ahead. channel.Manager.InFlight counts
// that half, and the reload waits on both.
func (b *MessageBus) PendingOutbound() int { return len(b.outbound) }

// PublishInbound enqueues without blocking; a full queue drops the message
// loudly rather than wedging a connector.
func (b *MessageBus) PublishInbound(msg InboundMessage) bool {
	select {
	case b.inbound <- msg:
		return true
	default:
		slog.Error("inbound queue full, dropping message", "channel", msg.Channel, "chat", msg.ChatID)
		return false
	}
}

func (b *MessageBus) PublishOutbound(msg OutboundMessage) bool {
	select {
	case b.outbound <- msg:
		return true
	default:
		slog.Error("outbound queue full, dropping message", "channel", msg.Channel, "chat", msg.ChatID)
		return false
	}
}
