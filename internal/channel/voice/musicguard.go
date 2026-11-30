package voice

import (
	"time"
)

// musicGuard keeps the music Factor plays from opening the microphone.
//
// Loud music at the microphone clears the detector's bar like a voice does.
// The detector opened, the music was ducked for the person it took to be
// talking, the room went quiet, the segment closed too short to keep, the
// music came back up and opened it again: on loud music that cycle held the
// song down most of the time, heard as gaps, and the odd lyric that survived
// it was answered as a request.
//
// A level threshold cannot tell the two apart — the music's loudness is what
// has to be learned, and learning it from frames that merely sat under the
// bar learns a voice rising toward it just as readily. Ducking answers the
// question instead: Factor controls the music, and when it drops to a quarter
// a sound that drops with it was the music, while a voice in the room stays
// where it was. So a segment the music may have opened is held for the
// moment the duck takes to reach the speakers, its level is measured, and
// one that fell with the music is dropped unheard while the level that
// opened it is kept as the music's, per unit of volume — the bar it must
// clear from then on scales with the volume it is played at.
type musicGuard struct {
	perVolume float64   // the music's level at the microphone per point of volume; 0 until a duck has shown it
	lastMusic time.Time // the last frame music was sounding
	// heard is the volume the speakers are still playing at: a duck takes
	// a moment to reach them, so a drop is believed only after it has had
	// time to land, while a rise is believed at once.
	heard     int
	loweredAt time.Time

	probing bool
	frames  int     // frames since the duck
	sum     float64 // levels measured once it had landed
	n       int
	opened  float64 // the level that opened the segment
	volume  int     // the volume it opened at
}

const (
	// musicProbeSettle is how long a duck takes to be heard: the player's
	// output buffer and the sound server's between the volume change and
	// the speakers.
	musicProbeSettle = 12 // frames, 360 ms
	// musicProbeFrames are measured once it has landed.
	musicProbeFrames = 8 // 240 ms
	// musicDropRatio splits the verdicts. Ducked to a quarter, the music
	// alone falls to 0.25 of its level; a voice as loud as the music keeps
	// the mix above 0.7, one half as loud above 0.5.
	musicDropRatio = 0.45
	// musicMargin is how much louder than the learned music a sound has to
	// be to open the detector.
	musicMargin = 1.25
	// musicForget is how long without music before what was learned of it
	// is dropped; the next song at least starts from the same speakers.
	musicForget = 30 * time.Second
	// volumeSettle is how long a volume drop takes to reach the speakers.
	volumeSettle = 600 * time.Millisecond
)

// bar is the level a frame has to reach while music plays, or 0 when nothing
// is known of the music or none is playing.
func (g *musicGuard) bar(music bool, volume int, now time.Time) float64 {
	if !music {
		if g.perVolume > 0 && now.Sub(g.lastMusic) > musicForget {
			g.perVolume = 0
		}
		g.heard = 0
		return 0
	}
	g.lastMusic = now
	switch {
	case volume >= g.heard || !g.loweredAt.IsZero() && now.Sub(g.loweredAt) >= volumeSettle:
		g.heard, g.loweredAt = volume, time.Time{}
	case g.loweredAt.IsZero():
		g.loweredAt = now
	}
	return g.perVolume * float64(g.heard) * musicMargin
}

// start begins a probe of a segment that opened at level while the music was
// at before, if the duck that followed lowered it enough to tell anything.
func (g *musicGuard) start(level float64, before, after int) {
	if before <= 0 || after*2 > before {
		return
	}
	g.probing, g.frames, g.sum, g.n = true, 0, 0, 0
	g.opened, g.volume = level, before
}

type probeVerdict int

const (
	probePending probeVerdict = iota
	probeMusic
	probeSpeech
)

// step takes one frame of the segment under probe.
func (g *musicGuard) step(level float64) probeVerdict {
	if !g.probing {
		return probeSpeech
	}
	if g.frames++; g.frames <= musicProbeSettle {
		return probePending
	}
	g.sum += level
	if g.n++; g.n < musicProbeFrames {
		return probePending
	}
	g.probing = false
	if g.sum/float64(g.n) >= musicDropRatio*g.opened {
		return probeSpeech
	}
	if per := g.opened / float64(g.volume); per > g.perVolume {
		g.perVolume = per
	}
	return probeMusic
}

// cancel abandons a probe whose segment ended some other way.
func (g *musicGuard) cancel() { g.probing = false }
