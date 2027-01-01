package media

import (
	"context"
	"fmt"
	"net/url"
	"runtime"
	"slices"
	"strings"

	"github.com/cyqlelabs/factor/internal/tools"
)

// Tool is `media`: the one way the agent plays sound on the machine.
type Tool struct {
	player *Player
	guard  *tools.PathGuard
}

// NewTool wraps a player. guard decides which local files may be played.
func NewTool(player *Player, guard *tools.PathGuard) *Tool {
	return &Tool{player: player, guard: guard}
}

func (t *Tool) Name() string { return "media" }

func (t *Tool) Description() string {
	return "Play music and audio on this machine's speakers: internet radio streams, direct audio URLs, " +
		"pages the player can resolve through yt-dlp (YouTube, YouTube Music, Bandcamp, SoundCloud), local files, " +
		"or ytsearch:<query> for the first YouTube result, which is also how YouTube Music is asked for by " +
		"name. Spotify links — spotify:track:ID or an open.spotify.com address for a track, album, playlist or " +
		"artist — play in the Spotify desktop app on Linux, which is started if it is not running; a search " +
		"starts nothing, so find the link first (open.spotify.com/search/<query> with the browser tools). If " +
		"Spotify is not installed, install it with pkg_install (manager snap, package spotify); the user logs " +
		"in to it once. Play from the service the user named; this tool cannot reach Apple Music, Deezer, " +
		"Tidal, or Spotify off Linux, so say so rather than playing something from elsewhere. This is the only " +
		"way to play audio: never start ffplay, vlc, mpv or paplay from exec, and never stop playback by " +
		"killing processes — paplay is your own voice. play replaces what is playing and reports success " +
		"only once the source has opened and playback is advancing, naming the title; a failure names the " +
		"cause, so believe it: another query does not fix a refused stream. queue appends after what is " +
		"playing. status says what is playing, how far in, and what is left in the queue — ask it before " +
		"answering what is on. You are told when the queue runs out, so do not poll for it. volume takes 0-100."
}

func (t *Tool) Parameters() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"action": map[string]any{
				"type":        "string",
				"enum":        []any{"play", "queue", "pause", "resume", "next", "stop", "status", "volume"},
				"description": "What to do",
			},
			"source": map[string]any{
				"type":        "string",
				"description": "For play and queue: a URL, a local file path, or ytsearch:<query>",
			},
			"volume": map[string]any{
				"type":        "integer",
				"description": "For volume: the level, 0 to 100",
			},
		},
		"required": []any{"action"},
	}
}

func (t *Tool) Execute(ctx context.Context, args map[string]any) *tools.Result {
	action := tools.StringArg(args, "action")
	switch action {
	case "play", "queue":
		tc := tools.ToolContextFrom(ctx)
		origin := Origin{Channel: tc.Channel, ChatID: tc.ChatID, Audience: tc.Audience}
		if uri, ok, err := spotifyURI(tools.StringArg(args, "source")); ok {
			return t.playSpotify(ctx, action, uri, err, origin)
		}
		source, err := t.resolve(ctx, tools.StringArg(args, "source"))
		if err != nil {
			return tools.Errorf("%v", err)
		}
		st, err := t.player.Play(ctx, source, action == "queue", origin)
		if err != nil {
			return tools.Errorf("%v", err)
		}
		if action == "queue" && st.Queued > 0 {
			return tools.Textf("Queued %s. %s", source, st)
		}
		return tools.Text(st.String())
	case "pause":
		return t.report(ctx, t.player.Pause(ctx))
	case "resume":
		return t.report(ctx, t.player.Resume(ctx))
	case "next":
		return t.report(ctx, t.player.Next(ctx))
	case "stop":
		return t.report(ctx, t.player.Stop(ctx))
	case "volume":
		return t.report(ctx, t.player.SetVolume(ctx, tools.IntArg(args, "volume", -1)))
	case "status":
		return tools.Text(t.player.Status(ctx).String())
	default:
		return tools.Errorf("unknown action %q; use play, queue, pause, resume, next, stop, status or volume", action)
	}
}

func (t *Tool) playSpotify(ctx context.Context, action, uri string, linkErr error, origin Origin) *tools.Result {
	switch {
	case linkErr != nil:
		return tools.Errorf("%v", linkErr)
	case action == "queue":
		return tools.Errorf("Spotify keeps its own queue: play a Spotify link, which replaces what is on, rather than queueing it")
	}
	st, err := t.player.PlaySpotify(ctx, uri, origin)
	if err != nil {
		return tools.Errorf("could not play %s: %v", uri, err)
	}
	return tools.Text(st.String())
}

func (t *Tool) report(ctx context.Context, err error) *tools.Result {
	if err != nil {
		return tools.Errorf("%v", err)
	}
	return tools.Text(t.player.Status(ctx).String())
}

// resolve turns what the model asked for into something mpv opens: a search
// becomes a ytdl search, a URL passes through, and a local path has to be one
// the workspace rules allow reading.
func (t *Tool) resolve(ctx context.Context, source string) (string, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return "", errSource
	}
	if q, ok := strings.CutPrefix(source, "ytsearch:"); ok {
		return "ytdl://ytsearch1:" + strings.TrimSpace(q), nil
	}
	if scheme, _, ok := strings.Cut(source, "://"); ok {
		switch scheme = strings.ToLower(scheme); {
		case slices.Contains(streamed, scheme):
			return source, nil
		case scheme != "file":
			return "", fmt.Errorf("%s:// addresses are not played; give an http or https one, or a file path", scheme)
		}
		u, err := url.Parse(source)
		if err != nil {
			return "", fmt.Errorf("%s is not an address: %w", source, err)
		}
		// file:///C:/x leaves a slash in front of the drive.
		source = u.Path
		if runtime.GOOS == "windows" && len(source) > 2 && source[2] == ':' {
			source = source[1:]
		}
	}
	if t.guard == nil {
		return source, nil
	}
	path, err := t.guard.CheckRead(ctx, source)
	if err != nil {
		return "", err
	}
	return path, nil
}

// streamed are the kinds of address handed to the player as they are. It takes more,
// and some of those open files on this machine.
var streamed = []string{"http", "https", "rtmp", "rtmps", "rtsp", "rtsps", "mms", "ytdl"}

var errSource = errString("source is required: a URL, a file path, or ytsearch:<query>")

type errString string

func (e errString) Error() string { return string(e) }
