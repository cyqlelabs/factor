package voice

import (
	"testing"
	"time"
)

// A sound that falls with the music when it is ducked was the music: it is
// learned, per point of volume, and the bar from then on sits above it at
// whatever volume the music plays.
func TestMusicGuardLearnsWhatFallsWithTheDuck(t *testing.T) {
	var g musicGuard
	now := time.Now()
	if bar := g.bar(true, 80, now); bar != 0 {
		t.Fatalf("bar before anything is known = %v", bar)
	}
	g.start(4000, 80, 20)
	for i := 0; i < musicProbeSettle; i++ {
		if v := g.step(4000); v != probePending {
			t.Fatalf("frame %d of the settle gave %v", i, v)
		}
	}
	verdict := probePending
	for i := 0; i < musicProbeFrames; i++ {
		verdict = g.step(1000)
	}
	if verdict != probeMusic {
		t.Fatalf("verdict = %v, want music", verdict)
	}
	if bar := g.bar(true, 80, now); bar != 4000*musicMargin {
		t.Errorf("bar at the same volume = %v, want %v", bar, 4000*musicMargin)
	}
	if bar := g.bar(true, 100, now); bar != 5000*musicMargin {
		t.Errorf("bar turned up = %v, want %v", bar, 5000*musicMargin)
	}
}

// A voice in the room does not fall with the music.
func TestMusicGuardLetsAVoiceThrough(t *testing.T) {
	var g musicGuard
	g.start(10000, 80, 20)
	verdict := probePending
	for i := 0; i < musicProbeSettle+musicProbeFrames; i++ {
		verdict = g.step(7000)
	}
	if verdict != probeSpeech {
		t.Fatalf("verdict = %v, want speech", verdict)
	}
	if g.perVolume != 0 {
		t.Error("a voice was learned as the music")
	}
}

// A duck that did not lower the music — somebody else already held it down —
// shows nothing, so nothing is probed.
func TestMusicGuardNeedsADuckThatLanded(t *testing.T) {
	var g musicGuard
	g.start(4000, 20, 20)
	if g.probing || g.step(100) != probeSpeech {
		t.Error("a probe ran on a duck that changed nothing")
	}
}

// A volume drop is believed once it has had time to reach the speakers; a
// rise at once. What was learned is forgotten after a spell without music.
func TestMusicGuardBarFollowsTheSpeakers(t *testing.T) {
	g := musicGuard{perVolume: 50}
	t0 := time.Now()
	g.bar(true, 80, t0)
	if bar := g.bar(true, 20, t0.Add(100*time.Millisecond)); bar != 50*80*musicMargin {
		t.Errorf("bar just after a duck = %v, want it still at the old volume", bar)
	}
	if bar := g.bar(true, 20, t0.Add(100*time.Millisecond+volumeSettle)); bar != 50*20*musicMargin {
		t.Errorf("bar once the duck landed = %v", bar)
	}
	if bar := g.bar(true, 80, t0.Add(time.Second)); bar != 50*80*musicMargin {
		t.Errorf("bar after the music came back up = %v", bar)
	}
	if bar := g.bar(false, 0, t0.Add(2*time.Second)); bar != 0 || g.perVolume == 0 {
		t.Errorf("between songs: bar %v, learned %v", bar, g.perVolume)
	}
	g.bar(false, 0, t0.Add(time.Second+musicForget+time.Second))
	if g.perVolume != 0 {
		t.Error("the music was remembered long after it stopped")
	}
}
