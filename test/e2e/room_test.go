//go:build e2e && linux

package e2e

import (
	"encoding/binary"
	"io"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// room is where the computer stands: its microphone hears whoever talks in it,
// and its speakers sound in it.
type room struct {
	*speech
	t        *testing.T
	dir      string
	said     chan []byte
	recorded atomic.Bool  // somebody is listening to the microphone
	sounding atomic.Int32 // clips on the speakers now
	pieces   atomic.Int64 // pieces the speakers have sounded
}

// speakerPiece is a twentieth of a second at the speakers' rate.
const speakerPiece = speechRate * 2 / 20

func newRoom(t *testing.T, speech *speech) *room {
	// Not t.TempDir: a socket's path has to be short.
	dir, err := os.MkdirTemp("", "room-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	r := &room{speech: speech, t: t, dir: dir, said: make(chan []byte, 8)}
	r.serve("mic", r.microphone)
	r.serve("speakers", r.speakers)
	return r
}

func (r *room) env() []string {
	return []string{micSocket + "=" + filepath.Join(r.dir, "mic"),
		speakerSocket + "=" + filepath.Join(r.dir, "speakers")}
}

func (r *room) serve(name string, handle func(net.Conn)) {
	ln, err := net.Listen("unix", filepath.Join(r.dir, name))
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				handle(conn)
			}()
		}
	}()
}

// microphone is a quiet room as it happens, with whatever is said in it.
func (r *room) microphone(conn net.Conn) {
	const frame = 160 // samples of the clip in twenty milliseconds
	heard := 0
	var talking []byte
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	for range tick.C {
		if len(talking) < frame {
			select {
			case talking = <-r.said:
			default:
			}
		}
		pcm := make([]byte, 0, frame*4)
		for i := range frame {
			sample := int16(rand.IntN(60) - 30)
			if len(talking) >= frame {
				sample += ulaw(talking[i]) / 2
			}
			// The clip is at half the microphone's rate.
			pcm = binary.LittleEndian.AppendUint16(pcm, uint16(sample))
			pcm = binary.LittleEndian.AppendUint16(pcm, uint16(sample))
		}
		if len(talking) >= frame {
			talking = talking[frame:]
		}
		if _, err := conn.Write(pcm); err != nil {
			return
		}
		// Factor learns what the room sounds like empty before anybody talks.
		if heard++; heard == 25 {
			r.recorded.Store(true)
		}
	}
}

// speakers sounds a clip as it happens. Its program is killed to stop it.
func (r *room) speakers(conn net.Conn) {
	r.sounding.Add(1)
	defer r.sounding.Add(-1)
	piece := make([]byte, speakerPiece)
	for {
		if _, err := io.ReadFull(conn, piece); err != nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
		r.pieces.Add(1)
		if _, err := conn.Write([]byte{1}); err != nil {
			return
		}
	}
}

// says speaks in the room. It does not wait for Factor to finish first.
func (r *room) says(words string) {
	r.hear(words)
	r.said <- speechClip
}

// pause is the silence that ends a sentence in the room.
const pause = 700 * time.Millisecond

// saysAside says something Factor is to make nothing of, and returns once it
// has been heard out: it is read in the pause that ends it, and may be again
// when it has ended. What is said next is answered after it, so the answer to
// that is when to look at what came of this.
func (r *room) saysAside(words string) {
	r.t.Helper()
	before := r.understood.Load()
	r.says(words)
	eventually(r.t, "somebody hearing "+words, func() bool { return r.understood.Load() > before })
	time.Sleep(2 * pause)
}

// hears waits for Factor's next sentences and for the speakers to sound them.
func (r *room) hears(parts ...string) {
	r.t.Helper()
	for _, part := range parts {
		before := r.pieces.Load()
		r.next(r.t, "the room", part)
		eventually(r.t, "the sound of "+part, func() bool { return r.pieces.Load() > before })
	}
}

// isQuiet waits for the speakers to have stopped.
func (r *room) isQuiet() {
	r.t.Helper()
	quiet := time.Now()
	eventually(r.t, "silence in the room", func() bool {
		if r.sounding.Load() > 0 {
			quiet = time.Now()
		}
		return time.Since(quiet) > 600*time.Millisecond
	})
}
