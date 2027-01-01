package wire

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"strings"
)

// A door is a swarm of one Factor and the agents its user let in from outside
// (docs/connect.md): the Factor is the only member, and they are guests who must
// not learn of each other. Its id says what it is, since the id is the one thing
// in a roster that can never change, and a rendezvous older than doors stores it
// like any other.
const doorPrefix = "connections"

// NewDoorID makes the id of a new door.
func NewDoorID() string { return doorPrefix + NewSwarmID() }

// IsDoor reports whether a swarm is a door.
func IsDoor(swarm string) bool { return strings.HasPrefix(swarm, doorPrefix) }

// Notice tells an agent that it was removed from a door. A swarm's removed
// member is shown the roster that left it out; at a door that would show it every
// other agent, so it gets this, which names nobody else. It never goes stale,
// because a removed key never comes back.
type Notice struct {
	Swarm  string `json:"swarm"`
	Key    string `json:"key"`
	Signer string `json:"signer"`
	Sig    string `json:"sig"`
}

func noticeText(swarm, key string) []byte {
	return []byte("factor-removed-v1\x00" + swarm + "\x00" + key)
}

// NewNotice says that id, the door's Factor, removed key.
func NewNotice(id Signer, swarm, key string) Notice {
	return Notice{Swarm: swarm, Key: key, Signer: EncodeKey(id.PublicKey()),
		Sig: base64.StdEncoding.EncodeToString(id.Sign(noticeText(swarm, key)))}
}

// Verify checks that the key it names as its signer wrote it.
func (n Notice) Verify() error {
	pub, err := DecodeKey(n.Signer)
	if err != nil {
		return err
	}
	sig, err := base64.StdEncoding.DecodeString(n.Sig)
	if err != nil || !ed25519.Verify(pub, noticeText(n.Swarm, n.Key), sig) {
		return errors.New("the notice's signature does not verify")
	}
	return nil
}
