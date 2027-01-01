package connections

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/swarm"
	"github.com/cyqlelabs/factor/internal/tools"
)

// Agent is an outside agent the user let in.
type Agent struct {
	Key   string    `json:"key"`
	Name  string    `json:"name"`
	Since time.Time `json:"since"`
	Until time.Time `json:"until"`
	// Seen is when it last came, zero until it first has.
	Seen time.Time `json:"seen,omitzero"`
	// Gone marks an agent refused from here on that the rendezvous has yet to be
	// told of. The entry goes once the roster is without it.
	Gone bool `json:"gone,omitempty"`

	// Tools are the ones it may use besides asking, and Folders where it may read.
	Tools   []string `json:"tools,omitempty"`
	Folders []string `json:"folders,omitempty"`
	// DailyUSD is what its requests may spend in a day; zero goes by the setting.
	DailyUSD float64 `json:"daily_usd,omitempty"`
}

// live reports whether the agent may come in.
func (a *Agent) live(now time.Time) bool { return a != nil && !a.Gone && now.Before(a.Until) }

// readers are the tools that come with a folder, and only with one.
var readers = []string{"read_file", "list_dir"}

// allows reports whether the agent's requests may use a tool.
func (a *Agent) allows(tool string) bool {
	switch {
	case slices.Contains(swarm.GuestTools, tool):
		return true
	case slices.Contains(readers, tool):
		return len(a.Folders) > 0
	}
	return slices.Contains(a.Tools, tool) && !slices.Contains(never, tool)
}

// access says what the agent may do, as the user and the agent's own page read it.
func (a *Agent) access() string {
	text := "may ask, search the web and keep a memory of its own"
	if len(a.Folders) > 0 {
		text += "; read " + strings.Join(a.Folders, " and ")
	}
	if len(a.Tools) > 0 {
		text += "; use " + strings.Join(a.Tools, ", ")
	}
	return text
}

// Every tool Factor has is in one of these lists, or in swarm.GuestTools, which an
// agent has from the start; TestEveryToolIsMarked fails on one that is not.
var (
	// never are the tools no outside agent is given: those that change what Factor
	// is or does later, start work that outlives the request, or hand it on; those
	// that say who is in the room; and those that read or write files, which only a
	// named folder lets an agent read.
	never = []string{
		"config_get", "config_set", "upgrade", "pkg_install",
		ToolName, swarm.AdminToolName, swarm.SendToolName,
		"skill_find", "skill_write", "skill_install", "skill_remove",
		"mcp_add", "mcp_remove", "mcp_list", "mcp_approve", "mcp_find", "mcp_call",
		"cron", "job_start", "job_status", "job_list", "job_cancel",
		"read_file", "list_dir", "write_file", "edit_file", "telegram_send_file",
		"room", "voice_speakers", "phone_hang_up", "forget", "reflect",
	}
	// named are granted by name, with nothing more to say about them.
	named = []string{"message_user", "voice_say", "notify", "usage", "memory_status", "desktop_info"}
	// warned reach past what an agent is held to, each in its own way, so the user
	// hears how before agreeing to one.
	warned = map[string]string{
		"exec":      "runs any command on this computer as you, and through it reaches everything you can, your other machines included",
		"web_fetch": anyAddress,
		"media":     "plays on this computer's speakers, and " + anyAddress,

		"browser_run": asYou, "browser_navigate": asYou, "browser_read": asYou, "browser_click": asYou, "browser_fill": asYou,
		"browser_keys": asYou, "browser_eval": asYou, "browser_scroll": asYou, "browser_back": asYou, "browser_tabs": asYou,
		"browser_upload": asYou, "browser_screenshot": asYou,

		"desktop_run": onScreen, "screenshot": onScreen, "screen_view": onScreen, "screen_zoom": onScreen, "mouse": onScreen,
		"type_text": onScreen, "press_key": onScreen, "window_list": onScreen, "window_control": onScreen, "open": onScreen,
		"clipboard": onScreen,

		"phone_call": byPhone, "phone_sms": byPhone,
	}
)

const (
	anyAddress = "opens any address this computer can, services inside your network included"

	asYou    = "uses the web in your browser, as you, on every site you are logged in to"
	onScreen = "sees your screen and uses your mouse and keyboard, as you, in every program you have open"
	byPhone  = "calls and texts anybody, in your name and at your cost"
	// unknown is for a tool that is not Factor's own.
	unknown = "comes from an MCP server, and Factor cannot tell what it reaches"
)

// warning is what the user has to hear before an agent is given a tool, if there
// is anything.
func warning(tool string) string {
	if slices.Contains(named, tool) {
		return ""
	}
	if why, ok := warned[tool]; ok {
		return why
	}
	return unknown
}

// grantTools checks a list of tools an agent is to have from here on.
func (s *Service) grantTools(names []string) ([]string, error) {
	var out []string
	for _, name := range names {
		switch {
		case name == "" || slices.Contains(swarm.GuestTools, name) || slices.Contains(out, name):
			continue
		case slices.Contains(readers, name):
			return nil, errors.New("an outside agent reads files only in folders the user names: give it folders, not " + name)
		case slices.Contains(never, name):
			return nil, fmt.Errorf("%s is never given to an outside agent", name)
		case !s.opts.Registered(name):
			return nil, fmt.Errorf("there is no tool called %q", name)
		}
		out = append(out, name)
	}
	return out, nil
}

// grantFolders checks a list of folders an agent is to read from here on.
func (s *Service) grantFolders(paths []string) ([]string, error) {
	var out []string
	for _, path := range paths {
		folder, err := s.opts.Guard.Folder(path)
		if err != nil {
			return nil, err
		}
		for _, private := range s.opts.Private {
			if tools.Overlap(folder, private) {
				return nil, fmt.Errorf("%s holds Factor's own files or is among them, its notes, conversations and keys: "+
					"name a folder that does not, or copy what the agent needs into one", folder)
			}
		}
		if !slices.Contains(out, folder) {
			out = append(out, folder)
		}
	}
	return out, nil
}
