package voice

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
)

// Instant commands are the handful of things said to a voice assistant that
// need no understanding: "stop", "pause the music", "next", "louder". Sent to
// the model they cost a round trip and a reply before anything happens — the
// agent keeps talking for the seconds it takes to be told to stop, and then
// says "okay" — when the only answer worth having is the music pausing.
//
// They are matched whole: the utterance, wake word and courtesies aside, must
// be one of the phrases below, so "stop the timer at five" or "next week's
// meeting" is a request and goes to the model as one. And they are matched
// only where they mean something — "stop" while nothing is playing and no
// turn is running is a sentence for the model to make sense of. A command
// that fails (no next track, a player that will not answer) goes to the model
// too, which can say why or find another way.
type instant int

const (
	cmdNone instant = iota
	// cmdHush stops the agent talking and the turn behind it; with neither
	// running, it stops the music.
	cmdHush
	cmdPause
	cmdResume
	cmdNext
	cmdStopMusic
	cmdLouder
	cmdQuieter
)

var instantNames = map[instant]string{
	cmdHush: "hush", cmdPause: "pause", cmdResume: "resume", cmdNext: "next",
	cmdStopMusic: "stop music", cmdLouder: "louder", cmdQuieter: "quieter",
}

// instantPhrases are matched after normalizeCommand: lower case, accents
// folded, punctuation gone. English and Spanish both, whatever the configured
// language — the phrases do not collide, and people switch.
var instantPhrases = map[string]instant{}

func init() {
	for cmd, phrases := range map[instant][]string{
		cmdHush: {
			"stop", "stop it", "stop talking", "be quiet", "quiet", "shut up", "silence",
			"cancel", "cancel that", "never mind", "nevermind", "enough", "that s enough", "thats enough",
			"para", "parar", "basta", "ya basta", "callate", "calla", "silencio",
			"cancela", "cancelar", "olvidalo", "dejalo", "detente", "alto", "ya esta",
		},
		cmdPause: {
			"pause", "pause it", "pause the music", "pause music", "pause the song",
			"pausa", "pausar", "pon pausa", "pausa la musica", "pausa la cancion",
		},
		cmdResume: {
			"resume", "resume the music", "resume music", "continue", "keep playing", "play", "unpause",
			"sigue", "segui", "continua", "continuar", "reanuda", "reanudar", "dale play",
			"sigue la musica", "continua la musica", "quita la pausa",
		},
		cmdNext: {
			"next", "next song", "next track", "skip", "skip it", "skip this", "skip this song",
			"siguiente", "la siguiente", "siguiente cancion", "pasa", "pasala", "salta", "saltala",
			"otra cancion",
		},
		cmdStopMusic: {
			"stop the music", "stop music", "stop the song", "turn off the music", "music off",
			"para la musica", "quita la musica", "apaga la musica", "deten la musica", "para la cancion",
		},
		cmdLouder: {
			"louder", "volume up", "turn it up", "turn up the volume", "turn the volume up", "more volume",
			"sube", "subele", "sube el volumen", "sube la musica", "mas fuerte", "mas alto", "mas volumen",
		},
		cmdQuieter: {
			"quieter", "softer", "volume down", "turn it down", "turn down the volume", "turn the volume down",
			"less volume", "baja", "bajale", "baja el volumen", "baja la musica", "mas bajo", "mas suave",
			"menos volumen",
		},
	} {
		for _, p := range phrases {
			instantPhrases[p] = cmd
		}
	}
}

// courtesies are the words around a command that do not change it.
var (
	leadingCourtesy  = []string{"ok ", "okay ", "hey ", "oye ", "ya ", "please ", "porfa ", "por favor "}
	trailingCourtesy = []string{" please", " porfa", " por favor", " ya", " now", " ahora", " thanks", " gracias"}
)

// volumeStep is how far louder and quieter move the music, in points of 100.
const volumeStep = 15

// commandTimeout bounds what a command may wait on the player for: a next
// track has to open, and a player that does not answer hands the sentence to
// the model instead.
const commandTimeout = 10 * time.Second

// parseInstant matches a whole utterance against the instant commands.
func parseInstant(text string) instant {
	s := normalizeCommand(text)
	for range 2 {
		for _, p := range leadingCourtesy {
			s = strings.TrimPrefix(s, p)
		}
		for _, p := range trailingCourtesy {
			s = strings.TrimSuffix(s, p)
		}
	}
	return instantPhrases[s]
}

var accentFold = strings.NewReplacer("á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u")

func normalizeCommand(text string) string {
	return accentFold.Replace(normalizeWords(text))
}

// instantFor decides whether an accepted utterance is an instant command at
// this moment, and which. It only reads state; runInstant acts.
func (v *Voice) instantFor(text string) instant {
	cmd := parseInstant(text)
	if cmd == cmdNone {
		return cmdNone
	}
	ctl, _ := v.sound.(channel.SoundControl)
	sounding := ctl != nil && ctl.Sounding()
	paused := ctl != nil && ctl.Paused()
	if cmd == cmdHush {
		switch {
		case v.player.busy() || v.turnRunning():
			return cmdHush
		case sounding:
			return cmdStopMusic
		}
		return cmdNone
	}
	switch cmd {
	case cmdPause, cmdNext, cmdLouder, cmdQuieter:
		if !sounding {
			return cmdNone
		}
	case cmdResume:
		if !paused {
			return cmdNone
		}
	case cmdStopMusic:
		if !sounding && !paused {
			return cmdNone
		}
	}
	return cmd
}

// turnRunning reports whether a spoken turn is in flight.
func (v *Voice) turnRunning() bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.turnCancel != nil
}

// runInstant carries out a command instantFor chose. Stopping the agent is
// done here and now; the music's commands wait on the player, so they run on
// their own goroutine and hand the sentence to the model as an ordinary turn
// if the player cannot do what was asked.
func (v *Voice) runInstant(ctx context.Context, cmd instant, fallback func()) {
	if cmd == cmdHush {
		v.player.stop()
		v.cancelTurn()
		return
	}
	ctl, _ := v.sound.(channel.SoundControl)
	if ctl == nil {
		fallback()
		return
	}
	// The agent may have been talking when this was said, and was paused
	// for it. A command about the music is not an interruption of it.
	v.player.resume(ctx)
	v.spawn(func() {
		cctx, cancel := context.WithTimeout(ctx, commandTimeout)
		defer cancel()
		var err error
		switch cmd {
		case cmdPause:
			err = ctl.Pause(cctx)
		case cmdResume:
			err = ctl.Resume(cctx)
		case cmdNext:
			err = ctl.Next(cctx)
		case cmdStopMusic:
			err = ctl.Stop(cctx)
		case cmdLouder:
			err = ctl.SetVolume(cctx, min(100, ctl.Level()+volumeStep))
		case cmdQuieter:
			err = ctl.SetVolume(cctx, max(0, ctl.Level()-volumeStep))
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Info("voice command failed; asking the model instead", "command", instantNames[cmd], "error", err)
			fallback()
		}
	})
}
