package media

import (
	"context"
	"errors"
	"net/url"
	"strings"
)

// app is a music application Factor drives in place of mpv. Spotify is the
// one it exists for: it streams only to its own clients, so no URL mpv can
// open reaches its catalogue, and a request to play something "on Spotify"
// used to end in the agent putting on YouTube instead.
type app interface {
	// open hands the application a link and answers once it is playing it,
	// or with the reason it is not.
	open(ctx context.Context, uri string) (Status, error)
	status(ctx context.Context) Status
	// control calls one of the player's verbs: Pause, Play, Next.
	control(ctx context.Context, verb string) error
	setVolume(ctx context.Context, level int) error
	// duck lowers the application while somebody talks and restores it after.
	duck(ctx context.Context, on bool) error
	// playing is the last state the application reported, cheap enough for
	// the microphone to ask on every frame.
	playing() bool
	close()
}

// spotifyKinds are the links the app can start playing from. A search is not
// one: the app opens the results and plays nothing.
var spotifyKinds = map[string]bool{
	"track": true, "album": true, "playlist": true, "artist": true, "episode": true, "show": true,
}

// spotifyURI turns a Spotify link — spotify:track:ID, or an open.spotify.com
// address with or without a locale segment and a share token — into the URI
// the app opens. ok is false for anything that is not Spotify's.
func spotifyURI(source string) (uri string, ok bool, err error) {
	source = strings.TrimSpace(source)
	var kind, id string
	switch {
	case strings.HasPrefix(source, "spotify:"):
		parts := strings.Split(source, ":")
		if len(parts) != 3 {
			return "", true, errSpotifyLink
		}
		kind, id = parts[1], parts[2]
	case strings.HasPrefix(source, "https://open.spotify.com/"):
		u, perr := url.Parse(source)
		if perr != nil {
			return "", true, errSpotifyLink
		}
		segs := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(segs) > 0 && strings.HasPrefix(segs[0], "intl-") {
			segs = segs[1:]
		}
		if len(segs) != 2 {
			return "", true, errSpotifyLink
		}
		kind, id = segs[0], segs[1]
	default:
		return "", false, nil
	}
	if kind == "search" {
		return "", true, errors.New("a Spotify search does not start playback: find the track, album or playlist " +
			"link first, for instance on open.spotify.com/search with the browser tools, and play that")
	}
	if !spotifyKinds[kind] || id == "" {
		return "", true, errSpotifyLink
	}
	return "spotify:" + kind + ":" + id, true, nil
}

var errSpotifyLink = errors.New("not a Spotify link this tool can play: give a track, album, playlist, " +
	"artist, episode or show, as spotify:track:ID or an open.spotify.com address")

// PlaySpotify hands a Spotify link to the Spotify app and answers once it is
// playing. Whatever mpv was playing stops first: one music source at a time
// is what the microphone and the user can both follow.
func (p *Player) PlaySpotify(ctx context.Context, uri string, origin Origin) (Status, error) {
	if p.spotify == nil {
		return Status{State: StateOff}, errNoSpotify
	}
	p.mu.Lock()
	mpv := p.conn != nil && p.loaded
	p.mu.Unlock()
	if mpv {
		if err := p.stopMPV(ctx); err != nil {
			return p.Status(ctx), err
		}
	}
	st, err := p.spotify.open(ctx, uri)
	if err != nil {
		return st, err
	}
	p.mu.Lock()
	p.onApp, p.origin = true, origin
	st.Ducked = p.duckers > 0
	p.mu.Unlock()
	return st, nil
}

// activeApp is the application playback is on, or nil while it is mpv's.
func (p *Player) activeApp() app {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.onApp {
		return p.spotify
	}
	return nil
}

// leaveApp pauses the application before mpv takes over the speakers.
func (p *Player) leaveApp(ctx context.Context) {
	a := p.activeApp()
	if a == nil {
		return
	}
	_ = a.control(ctx, "Pause")
	p.mu.Lock()
	p.onApp = false
	p.mu.Unlock()
}
