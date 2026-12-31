// Package media plays music and other audio on the machine's speakers through
// one managed mpv, driven over its JSON IPC socket.
//
// It exists because the alternative was measured: asked to play a radio
// station, the agent launched ffplay, then vlc, then paplay, read "the
// process is alive" as "music is playing", counted its own voice's paplay
// stream as the music, and told the user the sound card was broken — for
// eleven minutes, with the speakers working the whole time. A player the
// agent owns answers the questions that were being guessed at: whether the
// source opened, whether playback is advancing, what is playing, what is left
// in the queue, and when it all ran out. And a player Factor owns is one the
// microphone can be told about, so a song is not read as a stranger in the
// room.
package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/channel"
	"github.com/cyqlelabs/factor/internal/desktop"
	"github.com/cyqlelabs/factor/internal/proxy"
	"github.com/cyqlelabs/factor/internal/tools"
)

const (
	// startTimeout is how long a source has to open before play gives up on
	// it: a radio stream behind a slow resolver takes several seconds, a
	// YouTube page resolved through yt-dlp takes ten.
	startTimeout = 30 * time.Second
	// advanceProbe is how long play watches the position move before it calls
	// the source playing. An opened file whose position never moves is a
	// player with no audio output, which is the failure that used to be
	// reported as success.
	advanceProbe = 400 * time.Millisecond
	advanceTries = 5
	// duckFactor is what the music drops to while somebody is talking or
	// Factor is speaking: audible under the voice, not competing with it.
	duckFactor    = 0.25
	defaultVolume = 70
	// spawnWait is how long mpv has to open its socket.
	spawnWait = 8 * time.Second
	// stderrKeep bounds what is remembered of mpv's stderr, for the cause of
	// a failure that end-file did not name.
	stderrKeep = 4096
	// stderrSettle is how long a failed open waits for mpv's stderr to catch
	// up with its event, which arrives on another pipe.
	stderrSettle = 200 * time.Millisecond
)

// Origin is the conversation a piece of music was asked for in, so the notice
// that the queue ran out lands there and under the same audience.
type Origin struct {
	Channel  string
	ChatID   string
	Audience string
}

// Notifier is told, once, when playback the user asked for has ended on its
// own: the queue drained, or the player failed mid-stream. A deliberate stop
// is not news.
type Notifier func(origin Origin, text string)

// State is where playback stands.
type State string

const (
	StateOff       State = "off"       // no player running
	StateStopped   State = "stopped"   // player up, nothing loaded
	StatePlaying   State = "playing"   // loaded and advancing
	StatePaused    State = "paused"    // loaded, paused by request
	StateBuffering State = "buffering" // loaded, waiting on the network
)

// Status is what the player can say about itself right now.
type Status struct {
	State    State
	Title    string
	Source   string
	Position time.Duration
	Duration time.Duration // zero for a live stream
	Queued   int           // entries after the current one
	Volume   int
	Output   string // the audio output mpv is using
	Ducked   bool
	Error    string // why the last source failed, if it did
	App      string // the application playing it, when it is not mpv
}

// String renders the status for the model: one line, every fact it needs to
// answer "what is playing" without guessing.
func (s Status) String() string {
	switch s.State {
	case StateOff, StateStopped:
		line := "Nothing is playing."
		if s.Error != "" {
			line += " The last source failed: " + s.Error + "."
		}
		return line
	}
	var b strings.Builder
	switch s.State {
	case StatePlaying:
		b.WriteString("Playing")
	case StatePaused:
		b.WriteString("Paused")
	case StateBuffering:
		b.WriteString("Buffering")
	}
	if s.Title != "" {
		fmt.Fprintf(&b, " %q", s.Title)
	}
	if s.Source != "" && s.Source != s.Title {
		fmt.Fprintf(&b, " from %s", s.Source)
	}
	if s.Duration > 0 {
		fmt.Fprintf(&b, " at %s of %s", clock(s.Position), clock(s.Duration))
	} else if s.Position > 0 {
		fmt.Fprintf(&b, " at %s (live stream)", clock(s.Position))
	}
	fmt.Fprintf(&b, "; volume %d%%", s.Volume)
	if s.Ducked {
		b.WriteString(" (ducked while somebody is talking)")
	}
	if s.Output != "" {
		fmt.Fprintf(&b, "; output %s", s.Output)
	}
	if s.App != "" {
		fmt.Fprintf(&b, "; in the %s app, which keeps its own queue", s.App)
		return b.String()
	}
	if s.Queued > 0 {
		fmt.Fprintf(&b, "; %d more queued", s.Queued)
	} else {
		b.WriteString("; nothing queued after it")
	}
	b.WriteString(".")
	return b.String()
}

func clock(d time.Duration) string {
	d = d.Round(time.Second)
	h, m, s := int(d.Hours()), int(d.Minutes())%60, int(d.Seconds())%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, s)
	}
	return fmt.Sprintf("%d:%02d", m, s)
}

// Player is the one mpv this process owns. It is spawned on the first play
// and lives until Close; a player that dies is respawned by the next play.
type Player struct {
	home   string
	argv   []string // the mpv command; tests point it at a fake
	notify Notifier
	// manager names the machine's package manager and install runs it;
	// both are seams so the tests provision without touching the machine.
	manager func() string
	install func(ctx context.Context, manager string, packages []string) error
	getenv  func(string) string
	ytdl    *extractor
	spotify app
	// background is the provisioning the daemon started, and stopBackground
	// ends it.
	background     sync.WaitGroup
	stopBackground context.CancelFunc
	// prov serializes provisioning — an install or a download — and the
	// spawn that follows it, outside mu, which the microphone's loop takes
	// on every frame through Sounding.
	prov sync.Mutex

	mu       sync.Mutex
	cmd      *exec.Cmd
	conn     *ipcConn
	exited   chan struct{} // closed once the watcher has reaped cmd
	stderr   *ring
	mark     int64 // where stderr stood when the current entry was asked for
	loaded   bool  // a file is loaded: file-loaded seen, no end-file since
	paused   bool
	played   bool // something has played since the last idle notice
	stopping bool // a stop the user asked for: its idle is not news
	onApp    bool // playback is on the app, not mpv
	volume   int  // the volume asked for; mpv holds this or its ducked share
	duckers  int  // how many things want the music low right now
	origin   Origin
	lastErr  string
	title    string
	// pending is who is waiting to hear whether the source just loaded
	// opened or failed.
	pending chan error
}

// NewPlayer prepares a player that will run mpv under home when first asked
// to play. notify may be nil.
func NewPlayer(home string, notify Notifier) *Player {
	return &Player{home: home, argv: []string{"mpv"}, notify: notify, volume: defaultVolume,
		manager: tools.DetectSystemManager, install: installPackages, getenv: os.Getenv,
		ytdl: newExtractor(home), spotify: newSpotify()}
}

// installPackages runs the same installer the wizard and pkg_install use.
func installPackages(ctx context.Context, manager string, packages []string) error {
	list := make([]any, len(packages))
	for i, p := range packages {
		list[i] = p
	}
	res := tools.NewPkgInstallTool().Execute(ctx, map[string]any{"packages": list, "manager": manager})
	if res.IsError {
		return errors.New(firstLine(res.ForLLM, errors.New("install failed")))
	}
	return nil
}

// wingetPackage is mpv's own release build, unpacked per user. The package
// that used to be the obvious one, shinchiro.mpv, became an installer that
// demands an administrator, so a gateway installing it unattended put a UAC
// prompt in front of nobody and gave up two minutes later.
const wingetPackage = "mpv-player.mpv-CI.MSVC"

// helper describes the one program this needs, in the shape the wizard and
// pkg_install provision from.
var helper = desktop.Helper{Bin: "mpv", Purpose: "playing music and audio streams",
	Packages: map[string]string{"winget": wingetPackage}}

// MissingHelpers is the programs the player needs that the machine lacks.
func MissingHelpers(has func(string) bool) []desktop.Helper {
	if has(helper.Bin) {
		return nil
	}
	return []desktop.Helper{helper}
}

// locate finds the player binary: on PATH, or where a package manager puts
// it that this process's PATH may not carry — a gateway started by launchd
// or systemd has the login shell's PATH from before Homebrew or winget added
// theirs. Found, the path is kept so every later spawn uses it.
func (p *Player) locate() bool {
	if path, err := exec.LookPath(p.argv[0]); err == nil {
		p.argv[0] = path
		return true
	}
	if filepath.IsAbs(p.argv[0]) {
		return false
	}
	name := p.argv[0]
	if runtime.GOOS == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		name += ".exe"
	}
	for _, dir := range installDirs(runtime.GOOS, p.getenv) {
		candidates := []string{filepath.Join(dir, name)}
		if strings.Contains(dir, "*") {
			candidates, _ = filepath.Glob(filepath.Join(dir, name))
		}
		for _, c := range candidates {
			if info, err := os.Stat(c); err == nil && !info.IsDir() {
				p.argv[0] = c
				return true
			}
		}
	}
	return false
}

// installDirs is where each platform's package manager leaves a binary.
func installDirs(goos string, getenv func(string) string) []string {
	switch goos {
	case "windows":
		local := getenv("LOCALAPPDATA")
		return []string{
			filepath.Join(local, "Microsoft", "WinGet", "Links"),
			filepath.Join(local, "Microsoft", "WinGet", "Packages", wingetPackage+"*"),
			filepath.Join(getenv("ProgramFiles"), "mpv"),
		}
	case "darwin":
		return []string{"/opt/homebrew/bin", "/usr/local/bin"}
	default:
		// path.Join rather than filepath.Join: these are unix paths whatever
		// platform the test that reads them runs on.
		return []string{"/usr/local/bin", "/usr/bin", "/snap/bin", path.Join(getenv("HOME"), ".local", "bin"), "/home/linuxbrew/.linuxbrew/bin"}
	}
}

// Provision makes sure the player is installed, installing it through the
// machine's package manager when it is not. It is the wizard's step done
// again at runtime, because an install upgraded into this feature never ran
// the wizard, and a dependency the user has to install by hand is the one
// failure setup promised not to have.
func (p *Player) Provision(ctx context.Context) error {
	p.prov.Lock()
	defer p.prov.Unlock()
	return p.provision(ctx)
}

func (p *Player) provision(ctx context.Context) error {
	if err := p.provisionPlayer(ctx); err != nil {
		return err
	}
	p.provisionExtractor(ctx)
	return nil
}

func (p *Player) provisionPlayer(ctx context.Context) error {
	if p.locate() {
		return nil
	}
	if p.install == nil {
		return fmt.Errorf("%s is not installed, and tools.allow_install is off, so Factor will not install it", helper.Bin)
	}
	manager := p.manager()
	if manager == "" {
		return fmt.Errorf("%s is not installed and this machine has no package manager Factor knows how to drive, "+
			"so nothing can be played", helper.Bin)
	}
	pkg := helper.Package(manager)
	slog.Info("media: installing the player", "package", pkg, "manager", manager)
	if err := p.install(ctx, manager, []string{pkg}); err != nil {
		return fmt.Errorf("installing %s via %s: %w", pkg, manager, err)
	}
	if !p.locate() {
		return fmt.Errorf("%s was installed via %s but is not on this process's PATH; it will be found after Factor restarts", pkg, manager)
	}
	slog.Info("media: player installed", "path", p.argv[0])
	return nil
}

// provisionExtractor fetches Factor's own yt-dlp before the first spawn that
// would go without it, and refreshes one gone unchecked for a day without
// making the play wait. A failure is a log line: streams and files play
// without it, and mpv falls back to the machine's own yt-dlp.
func (p *Player) provisionExtractor(ctx context.Context) {
	if p.ytdl == nil {
		return
	}
	if p.ytdl.installed() == "" {
		if err := p.ytdl.ensure(ctx, extractorCheckEvery); err != nil {
			slog.Warn("media: yt-dlp could not be installed; pages play through the machine's own, if any", "error", err)
		}
		return
	}
	if p.ytdl.due(extractorCheckEvery) {
		go func() {
			if err := p.ytdl.ensure(context.WithoutCancel(ctx), extractorCheckEvery); err != nil {
				slog.Warn("media: yt-dlp could not be updated", "error", err)
			}
		}()
	}
}

// RefuseInstall keeps the player from installing mpv when it is missing, or
// fetching a yt-dlp of its own, for a machine whose owner turned off the
// installs Factor starts on its own; mpv then uses the machine's yt-dlp.
func (p *Player) RefuseInstall() { p.install, p.ytdl = nil, nil }

// ProvisionInBackground is Provision for the daemon, which lives long
// enough to see an install through and is what an upgraded machine runs
// first; a failure is a log line, and the first play says it again.
func (p *Player) ProvisionInBackground(ctx context.Context) {
	ctx, p.stopBackground = context.WithCancel(ctx)
	p.background.Go(func() {
		if err := p.Provision(ctx); err != nil {
			slog.Warn("media: the player could not be provisioned", "error", err)
		}
		p.ytdl.keepCurrent(ctx)
	})
}

// endBackground stops provisioning and waits for it to be off the disk, but not
// for a package manager running as root, which cannot be stopped from here.
func (p *Player) endBackground() {
	if p.stopBackground == nil {
		return
	}
	p.stopBackground()
	done := make(chan struct{})
	go func() { p.background.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
}

// ensureRunning spawns mpv and connects to its socket if neither is up.
func (p *Player) ensureRunning(ctx context.Context) (*ipcConn, error) {
	p.mu.Lock()
	conn := p.conn
	p.mu.Unlock()
	if conn != nil {
		return conn, nil
	}
	p.prov.Lock()
	defer p.prov.Unlock()
	if err := p.provision(ctx); err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn != nil {
		return p.conn, nil
	}
	address := ipcAddress(p.home)
	removeIPC(address)
	args := append([]string{}, p.argv[1:]...)
	args = append(args,
		"--idle=yes", "--no-video", "--no-input-terminal", "--quiet", "--audio-display=no",
		"--input-ipc-server="+address,
		fmt.Sprintf("--volume=%d", p.volume),
		"--msg-level=all=warn")
	if ytdl := p.ytdl.installed(); ytdl != "" {
		args = append(args, "--script-opts-append=ytdl_hook-ytdl_path="+ytdl)
	}
	cmd := exec.Command(p.argv[0], args...)
	// The player fetches the user's streams: it runs on the shell's own
	// environment, not behind the proxy Factor captures itself through.
	cmd.Env = proxy.Environ()
	stderr := &ring{limit: stderrKeep}
	cmd.Stderr = stderr
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting %s: %w", p.argv[0], err)
	}
	conn, err := waitForSocket(ctx, address, cmd)
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	exited := make(chan struct{})
	p.cmd, p.conn, p.stderr, p.exited, p.mark = cmd, conn, stderr, exited, 0
	p.loaded, p.paused, p.played, p.stopping = false, false, false, false
	// pause and the loaded flag are read off events rather than polled, so
	// Sounding costs nothing on the capture loop's hot path.
	if _, err := conn.command(ctx, "observe_property", 1, "pause"); err != nil {
		slog.Warn("media: could not observe the player", "error", err)
	}
	go p.watch(conn, cmd, exited)
	slog.Info("media player started", "helper", p.argv[0], "pid", cmd.Process.Pid)
	return conn, nil
}

// waitForSocket dials until mpv has opened its socket, or the process has
// already given up.
func waitForSocket(ctx context.Context, address string, cmd *exec.Cmd) (*ipcConn, error) {
	deadline := time.Now().Add(spawnWait)
	for {
		dialCtx, cancel := context.WithTimeout(ctx, time.Second)
		conn, err := dialIPC(dialCtx, address)
		cancel()
		if err == nil {
			return newIPCConn(conn), nil
		}
		if cmd.ProcessState != nil || time.Now().After(deadline) {
			return nil, fmt.Errorf("%s did not open its control socket: %w", cmd.Path, err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// watch turns mpv's events into state, and its exit into a clean slate. It
// owns the notices: the queue running out and the player dying are the two
// things the user was not told about when they happened.
func (p *Player) watch(conn *ipcConn, cmd *exec.Cmd, exited chan struct{}) {
	defer close(exited)
	for ev := range conn.events {
		p.handleEvent(ev)
	}
	// The one Wait on this process: Close waits on exited instead.
	err := cmd.Wait()
	p.mu.Lock()
	if p.conn != conn {
		p.mu.Unlock()
		return
	}
	p.conn, p.cmd = nil, nil
	wasPlaying := p.loaded && !p.stopping
	p.loaded, p.paused = false, false
	origin := p.origin
	tail := urlInText.ReplaceAllString(p.stderr.String(), "$1$2/…")
	p.mu.Unlock()
	if !wasPlaying {
		return
	}
	slog.Warn("media player exited while playing", "error", err, "stderr", tail)
	p.tell(origin, "[system] The music player exited while playing: "+firstLine(tail, err)+
		". Nothing is playing now; play again if the user still wants music.")
}

func (p *Player) handleEvent(ev ipcEvent) {
	p.mu.Lock()
	switch ev.Event {
	case "start-file":
		// An entry the queue moved on to. One a caller is waiting on was
		// marked before it was asked for: its stderr can land ahead of
		// this event, which arrives on the other pipe.
		if p.pending == nil {
			p.mark = p.stderr.mark()
		}
	case "file-loaded":
		// stopping is cleared here rather than in Play, so the idle event a
		// stop leaves in flight is not read as the new source running out.
		p.loaded, p.played, p.stopping, p.lastErr = true, true, false, ""
		if p.pending != nil {
			p.pending <- nil
			p.pending = nil
		}
	case "end-file":
		p.loaded = false
		if ev.Reason == "error" {
			p.lastErr = explain(ev.FileError, p.stderr.since(p.mark))
			if p.pending != nil {
				p.pending <- errors.New(p.lastErr)
				p.pending = nil
			}
		}
	case "property-change":
		if ev.Name == "pause" {
			_ = json.Unmarshal(ev.Data, &p.paused)
		}
	case "idle":
		// The playlist is spent. Deliberately, when the user said stop;
		// otherwise it is the moment the room goes quiet with nobody told
		// why — the case that used to be discovered by "no se escucha nada".
		news := p.played && !p.stopping
		p.played, p.stopping = false, false
		if news {
			origin, title, why := p.origin, p.title, p.lastErr
			p.mu.Unlock()
			line := "[system] Music playback ended: the queue is empty"
			if title != "" {
				line += fmt.Sprintf(" (last played %q)", title)
			}
			if why != "" {
				line += "; the last source failed: " + why
			}
			p.tell(origin, line+". Nothing is playing now. Tell the user briefly, and put something else on only if they asked for continuous music.")
			return
		}
	}
	p.mu.Unlock()
}

func (p *Player) tell(origin Origin, text string) {
	if p.notify != nil {
		p.notify(origin, text)
	}
}

// Play replaces whatever is playing with source, or appends it when queue is
// set, and returns only once the source has demonstrably opened and is
// advancing — or with the reason it did not.
func (p *Player) Play(ctx context.Context, source string, queue bool, origin Origin) (Status, error) {
	p.leaveApp(ctx)
	conn, err := p.ensureRunning(ctx)
	if err != nil {
		return p.Status(ctx), err
	}
	p.mu.Lock()
	p.origin = origin
	busy := p.loaded
	mode := "replace"
	var pending chan error
	if queue && busy {
		mode = "append-play"
	} else {
		// One waiter at a time: a play that lands on top of another takes
		// over the slot, and the earlier caller is told so rather than left
		// waiting out the whole start timeout.
		if p.pending != nil {
			p.pending <- errors.New("another source was asked for before this one opened")
		}
		pending = make(chan error, 1)
		p.pending = pending
		p.mark = p.stderr.mark()
	}
	p.mu.Unlock()
	if _, err := conn.command(ctx, "loadfile", source, mode); err != nil {
		p.clearPending(pending)
		return p.Status(ctx), err
	}
	if pending == nil {
		return p.Status(ctx), nil // queued behind what is playing; no opening to wait for
	}
	if err := p.awaitOpen(ctx, conn, source, pending, true); err != nil {
		return p.Status(ctx), err
	}
	return p.Status(ctx), nil
}

// awaitOpen is the wait between asking for a source and being able to say it
// plays: the open, or its failure, then the position moving. With abandon, a
// caller that goes away before the source opens takes the load with it.
func (p *Player) awaitOpen(ctx context.Context, conn *ipcConn, source string, pending chan error, abandon bool) error {
	timer := time.NewTimer(startTimeout)
	defer timer.Stop()
	select {
	case err := <-pending:
		if err != nil {
			return fmt.Errorf("could not play %s: %s", source, p.settled(err.Error()))
		}
	case <-timer.C:
		p.clearPending(pending)
		return fmt.Errorf("%s did not open within %s: the player is still waiting on it", source, startTimeout)
	case <-ctx.Done():
		if p.clearPending(pending) && abandon {
			p.abandonLoad(conn)
		}
		return ctx.Err()
	}
	if err := p.advancing(ctx, conn); err != nil {
		return err
	}
	var title string
	_ = conn.property(ctx, "media-title", &title)
	p.mu.Lock()
	p.title = title
	want, ducked := p.heldVolume(), p.duckers > 0
	p.mu.Unlock()
	if ducked {
		// Started under somebody's voice: come up at the held level, not
		// over the top of them.
		_ = p.apply(ctx, conn, want)
	}
	return nil
}

// clearPending lets go of a wait, and reports whether it was still the
// current one: false once a newer play has taken the slot.
func (p *Player) clearPending(pending chan error) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.pending != pending {
		return false
	}
	p.pending = nil
	return true
}

// abandonLoad stops a source still loading for a turn that was cut short.
// Left alone it opens moments later and plays with nobody told: the turn
// that asked for it reported nothing, and the one after it does not know it
// is on.
func (p *Player) abandonLoad(conn *ipcConn) {
	p.mu.Lock()
	p.stopping = true
	p.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = conn.command(ctx, "stop")
}

// advancing is the check that separates a source that opened from one that
// is producing sound: the playback position has to move. A network stream
// still filling its cache is given the whole probe to start.
func (p *Player) advancing(ctx context.Context, conn *ipcConn) error {
	var first, pos float64
	_ = conn.property(ctx, "time-pos", &first)
	for i := 0; i < advanceTries; i++ {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(advanceProbe):
		}
		if err := conn.property(ctx, "time-pos", &pos); err != nil {
			return fmt.Errorf("the source opened but the player stopped answering: %w", err)
		}
		if pos > first {
			return nil
		}
		p.mu.Lock()
		gone := !p.loaded
		p.mu.Unlock()
		if gone {
			break
		}
	}
	var caching bool
	_ = conn.property(ctx, "paused-for-cache", &caching)
	if caching {
		return errors.New("the source opened but is still buffering and has not produced sound yet; " +
			"check status again in a few seconds before calling it playing")
	}
	return errors.New("the source opened but playback is not advancing, so no sound is coming out: " +
		firstLine(p.stderrTail(), errors.New("the audio output may have failed to open")))
}

// stderrTail is what mpv printed since the current entry started loading,
// with every address cut down to its host.
func (p *Player) stderrTail() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return urlInText.ReplaceAllString(p.stderr.since(p.mark), "$1$2/…")
}

// Status reads where playback stands. Off when no player is running; the
// rest is asked of mpv, which is the only thing that knows.
func (p *Player) Status(ctx context.Context) Status {
	if a := p.activeApp(); a != nil {
		st := a.status(ctx)
		p.mu.Lock()
		st.Ducked = p.duckers > 0
		p.mu.Unlock()
		return st
	}
	p.mu.Lock()
	conn := p.conn
	st := Status{State: StateOff, Volume: p.volume, Ducked: p.duckers > 0, Error: p.lastErr}
	loaded, paused := p.loaded, p.paused
	p.mu.Unlock()
	if conn == nil {
		return st
	}
	if !loaded {
		st.State = StateStopped
		return st
	}
	st.State = StatePlaying
	if paused {
		st.State = StatePaused
	} else {
		var caching bool
		if err := conn.property(ctx, "paused-for-cache", &caching); err == nil && caching {
			st.State = StateBuffering
		}
	}
	_ = conn.property(ctx, "media-title", &st.Title)
	_ = conn.property(ctx, "path", &st.Source)
	var pos, dur float64
	_ = conn.property(ctx, "time-pos", &pos)
	_ = conn.property(ctx, "duration", &dur)
	st.Position = time.Duration(pos * float64(time.Second))
	st.Duration = time.Duration(dur * float64(time.Second))
	var count, index int
	_ = conn.property(ctx, "playlist-count", &count)
	_ = conn.property(ctx, "playlist-pos", &index)
	if count > index+1 {
		st.Queued = count - index - 1
	}
	_ = conn.property(ctx, "current-ao", &st.Output)
	var device string
	if err := conn.property(ctx, "audio-device", &device); err == nil && device != "" && device != "auto" {
		st.Output += " " + device
	}
	return st
}

// Pause and Resume hold and release playback; Next skips to the queued entry.
// Each acts on whichever of mpv and the app is playing.
func (p *Player) Pause(ctx context.Context) error {
	if a := p.activeApp(); a != nil {
		return a.control(ctx, "Pause")
	}
	return p.setPaused(ctx, true)
}

func (p *Player) Resume(ctx context.Context) error {
	if a := p.activeApp(); a != nil {
		return a.control(ctx, "Play")
	}
	return p.setPaused(ctx, false)
}

func (p *Player) setPaused(ctx context.Context, paused bool) error {
	if err := p.set(ctx, "pause", paused); err != nil {
		return err
	}
	// Ahead of the property-change event, for the same reason Stop is.
	p.mu.Lock()
	p.paused = paused
	p.mu.Unlock()
	return nil
}

// Next skips to the queued entry and, like Play, answers once it is open.
func (p *Player) Next(ctx context.Context) error {
	if a := p.activeApp(); a != nil {
		return a.control(ctx, "Next")
	}
	conn, err := p.running()
	if err != nil {
		return err
	}
	p.mu.Lock()
	pending := make(chan error, 1)
	p.pending = pending
	p.mark = p.stderr.mark()
	p.mu.Unlock()
	if _, err := conn.command(ctx, "playlist-next", "force"); err != nil {
		p.clearPending(pending)
		return err
	}
	return p.awaitOpen(ctx, conn, "the next entry", pending, false)
}

// Stop empties the queue and silences the player. It is the one ending that
// is not announced: the user asked for it. The app is paused rather than
// stopped — its queue is the user's — and playback is back on mpv's side.
func (p *Player) Stop(ctx context.Context) error {
	if a := p.activeApp(); a != nil {
		// An app the user has since closed is already as stopped as it gets.
		if err := a.control(ctx, "Pause"); err != nil && a.status(ctx).State != StateOff {
			return err
		}
		p.mu.Lock()
		p.onApp = false
		p.mu.Unlock()
		return nil
	}
	return p.stopMPV(ctx)
}

func (p *Player) stopMPV(ctx context.Context) error {
	p.mu.Lock()
	conn := p.conn
	p.stopping = true
	p.mu.Unlock()
	if conn == nil {
		return nil
	}
	if _, err := conn.command(ctx, "stop"); err != nil {
		return err
	}
	// The end-file that follows arrives on the event stream a beat later;
	// the status read straight after a stop must already say stopped.
	p.mu.Lock()
	p.loaded = false
	p.mu.Unlock()
	return nil
}

// SetVolume sets the level the user hears when nobody is talking over it.
func (p *Player) SetVolume(ctx context.Context, level int) error {
	if level < 0 || level > 100 {
		return errors.New("volume is 0 to 100")
	}
	if a := p.activeApp(); a != nil {
		return a.setVolume(ctx, level)
	}
	p.mu.Lock()
	p.volume = level
	conn, want := p.conn, p.heldVolume()
	p.mu.Unlock()
	if conn == nil {
		return nil
	}
	return p.apply(ctx, conn, want)
}

// Duck lowers the music while something else has to be heard — the user
// talking, Factor answering — and Duck(false) lets it back up once every
// holder has released it. It is what makes a spoken command over music
// transcribable, and it is the courtesy a person changing the record would
// extend.
func (p *Player) Duck(on bool) {
	p.mu.Lock()
	before := p.heldVolume()
	if on {
		p.duckers++
	} else if p.duckers > 0 {
		p.duckers--
	}
	conn, want, loaded := p.conn, p.heldVolume(), p.loaded
	var a app
	if p.onApp {
		a = p.spotify
	}
	ducked := p.duckers > 0
	p.mu.Unlock()
	if want == before {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	var err error
	switch {
	case a != nil:
		err = a.duck(ctx, ducked)
	case conn != nil && loaded:
		err = p.apply(ctx, conn, want)
	}
	if err != nil {
		slog.Debug("media: could not duck", "error", err)
	}
}

// heldVolume is what mpv should be holding right now. Called with p.mu held.
func (p *Player) heldVolume() int {
	if p.duckers > 0 {
		return int(float64(p.volume) * duckFactor)
	}
	return p.volume
}

func (p *Player) apply(ctx context.Context, conn *ipcConn, volume int) error {
	_, err := conn.command(ctx, "set_property", "volume", volume)
	return err
}

// Volume is the level the music is held at right now, ducking included. The
// app's own volume is the user's to set, so it reads as full or ducked.
func (p *Player) Volume() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.onApp {
		if p.duckers > 0 {
			return int(100 * duckFactor)
		}
		return 100
	}
	return p.heldVolume()
}

// Level is the volume the user set, before any ducking.
func (p *Player) Level() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.volume
}

// Paused reports playback that is held and can be resumed: mpv paused on
// something loaded, or the app holding a track it is not playing.
func (p *Player) Paused() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.onApp {
		return !p.spotify.playing()
	}
	return p.conn != nil && p.loaded && p.paused
}

// Sounding reports whether music is coming out of the speakers right now:
// the microphone's question, asked on every frame it captures.
func (p *Player) Sounding() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.onApp {
		return p.spotify.playing()
	}
	return p.conn != nil && p.loaded && !p.paused
}

func (p *Player) set(ctx context.Context, name string, value any) error {
	conn, err := p.running()
	if err != nil {
		return err
	}
	_, err = conn.command(ctx, "set_property", name, value)
	return err
}

func (p *Player) running() (*ipcConn, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.conn == nil || !p.loaded {
		return nil, errors.New("nothing is playing")
	}
	return p.conn, nil
}

// Close ends the player. Playback is not something to outlive the process
// that can control it.
func (p *Player) Close() {
	p.endBackground()
	if p.spotify != nil {
		p.spotify.close()
	}
	p.mu.Lock()
	conn, cmd, exited := p.conn, p.cmd, p.exited
	p.conn, p.cmd = nil, nil
	p.loaded, p.stopping = false, true
	p.mu.Unlock()
	if conn == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = conn.command(ctx, "quit")
	conn.close()
	select {
	case <-exited:
	case <-time.After(2 * time.Second):
		_ = cmd.Process.Kill()
		<-exited
	}
	removeIPC(ipcAddress(p.home))
}

// settled is a failure's explanation once mpv's stderr has caught up with
// the event that reported it: the two arrive on different pipes, and the
// line naming the cause can land a moment after the event.
func (p *Player) settled(said string) string {
	deadline := time.Now().Add(stderrSettle)
	for {
		p.mu.Lock()
		why := explain(said, p.stderr.since(p.mark))
		p.mu.Unlock()
		if why != said || time.Now().After(deadline) {
			return why
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// explain gives a failure the cause mpv printed for it. Its end-file event
// says what happened to the player — "no audio or video data played" — and
// stderr says why: yt-dlp's own error, or the HTTP status a stream was
// refused with. Without the why, the model read a YouTube 403 as a bad
// search, tried another one, and then left YouTube for a site the user never
// named. Addresses are cut down to their host: a stream URL carries the
// user's address and a signed token, and this text is stored with the turn.
func explain(said, stderr string) string {
	if said == "" {
		said = "the source could not be played"
	}
	cause := failureCause(stderr)
	if cause == "" || strings.Contains(said, cause) {
		return said
	}
	return said + " (" + cause + ")"
}

var (
	httpErrorLine = regexp.MustCompile(`HTTP error \d+`)
	moduleTag     = regexp.MustCompile(`^\[[\w.-]+\]\s*`)
	urlInText     = regexp.MustCompile(`\b([a-z][a-z0-9+.-]*://)(?:[^/\s'"@]*@)?([^/\s'"]+)[^\s'"]*`)
)

// failureCause is the most specific line of a failed load's stderr: what
// yt-dlp reported, then an HTTP status, then yt-dlp failing to run at all.
func failureCause(stderr string) string {
	lines := strings.Split(stderr, "\n")
	for _, match := range []func(string) bool{
		func(l string) bool { return strings.Contains(l, "ERROR:") },
		httpErrorLine.MatchString,
		func(l string) bool { return strings.Contains(l, "youtube-dl failed") },
	} {
		for i := len(lines) - 1; i >= 0; i-- {
			if line := strings.TrimSpace(lines[i]); match(line) {
				line = moduleTag.ReplaceAllString(line, "")
				// ffmpeg prefixes the status with its protocol: "https: HTTP error 403".
				if at := httpErrorLine.FindStringIndex(line); at != nil && !strings.Contains(line, "ERROR:") {
					line = line[at[0]:]
				}
				line = urlInText.ReplaceAllString(line, "$1$2/…")
				if len(line) > 300 {
					line = line[:300] + "…"
				}
				return line
			}
		}
	}
	return ""
}

// firstLine is the first non-empty line of text, or the fallback error.
func firstLine(text string, fallback error) string {
	for _, line := range strings.Split(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return fallback.Error()
}

// ring keeps the tail of what is written to it.
type ring struct {
	mu    sync.Mutex
	limit int
	buf   []byte
	total int64 // every byte ever written, kept or not
}

func (r *ring) Write(b []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.total += int64(len(b))
	r.buf = append(r.buf, b...)
	if len(r.buf) > r.limit {
		r.buf = r.buf[len(r.buf)-r.limit:]
	}
	return len(b), nil
}

// mark is a position to read from later with since.
func (r *ring) mark() int64 {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.total
}

// since is what was written after mark, as much of it as is still kept.
func (r *ring) since(mark int64) string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.total - mark
	if n <= 0 {
		return ""
	}
	if n >= int64(len(r.buf)) {
		return string(r.buf)
	}
	return string(r.buf[int64(len(r.buf))-n:])
}

func (r *ring) String() string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return string(r.buf)
}

var _ channel.SoundControl = (*Player)(nil)
