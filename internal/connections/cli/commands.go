package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/cyqlelabs/factor/internal/connections/guest"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
)

// Commands run on a terminal, or for an agent that reads what they print. What was
// asked for goes to Out and what to do next to Err.
type Commands struct {
	Connections *Connections
	In          io.Reader
	Out, Err    io.Writer
	// Person is somebody at a terminal, who can wait and answer. An agent's own shell
	// ends a command that takes long, so for one of those nothing waits on a person.
	Person bool
	// Rendezvous is where a code is taken to unless the command says another.
	Rendezvous string
	Version    string
}

const connectUsage = `factor connect — connect this computer's agent to a Factor elsewhere

The Factor's user says "let an agent connect" to it and gets a code. Enter it here,
and have them type the number this prints into their Factor.

Usage:
  factor connect CODE [flags]

Flags:
`

const askUsage = `factor ask — send a request to a Factor this computer is connected to

Usage:
  factor ask "How much did we invoice in March?"
  factor ask --chat ID "And in April?"     go on in the same conversation
  factor ask --answer ID "the second"      answer a question Factor asked
  factor ask --request ID                  the answer to a request sent before
  factor ask --cancel ID                   stop a request
  factor ask -                             read the request from standard input
  factor ask --mcp                         serve the same as an MCP server, for an
                                           agent that cannot run commands

Flags:
`

const connectionsUsage = `factor connections — the Factors this computer's agents are connected to

Usage:
  factor connections                       list them, and what each allows
  factor connections --remove NAME         give one up

Flags:
`

// errUsage is a command typed wrong, which its usage has answered.
var errUsage = errors.New("see the usage above")

// parse reads flags wherever they stand among the words.
func (c *Commands) parse(fs *flag.FlagSet, usage string, args []string) (words []string, err error) {
	fs.SetOutput(c.Err)
	fs.Usage = func() {
		fmt.Fprint(c.Err, usage)
		fs.PrintDefaults()
	}
	for len(args) > 0 {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		if args = fs.Args(); len(args) > 0 {
			words, args = append(words, args[0]), args[1:]
		}
	}
	return words, nil
}

// Run runs one of the three commands.
func (c *Commands) Run(ctx context.Context, name string, args []string) error {
	run := map[string]func(context.Context, []string) error{"connect": c.connect, "ask": c.ask, "connections": c.connections}[name]
	if err := run(ctx, args); !errors.Is(err, flag.ErrHelp) {
		return offline(err)
	}
	return nil
}

// offline adds what an agent has to know to go on: that a request may have arrived, and
// what it can do about a network it does not have, as many run their commands in a
// sandbox without one.
func offline(err error) error {
	if errors.As(err, new(guest.Unsure)) {
		return fmt.Errorf("%w. It may have got the request all the same: sending it again could do it twice", err)
	}
	if errors.Is(err, peer.ErrUnreachable) {
		return fmt.Errorf("%w. Either this computer is offline, or a sandbox keeps this command from the network: then ask your user to allow it", err)
	}
	return err
}

func (c *Commands) connect(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("connect", flag.ContinueOnError)
	as := fs.String("as", "", "what the agent is called, such as \"Claude Code\"; the Factor's user is asked about it by this name")
	rendezvous := fs.String("rendezvous", c.Rendezvous, "where the code is taken to")
	words, err := c.parse(fs, connectUsage, args)
	if err != nil {
		return err
	}
	if len(words) == 0 {
		fs.Usage()
		return errUsage
	}
	enter, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	conn, knock, err := c.Connections.enter(enter, *rendezvous, strings.Join(words, " "), *as)
	if err != nil {
		return err
	}
	fmt.Fprintln(c.Out, conn.Number)
	if !c.Person {
		knock.Done()
		fmt.Fprintf(c.Err, "%s\nThen `factor connections` tells whether it let you in, and `factor ask \"…\"` sends it a request.\n", typeIt(conn))
		return nil
	}
	fmt.Fprintln(c.Err, typeIt(conn))
	line, err := knock.Wait(ctx)
	if errors.Is(err, peer.ErrRefused) {
		c.Connections.forget(conn)
		return errors.New("the Factor did not let this agent in: the number it was given was another one, or nobody typed it in time. Ask it for a new code")
	}
	if err != nil {
		return err
	}
	line.Close()
	conn.Number = ""
	if err := conn.save(); err != nil {
		return err
	}
	fmt.Fprintf(c.Out, "%s: %s.\n", conn.name(), letIn)
	return nil
}

// typeIt says what has to happen to the number, and who does it.
func typeIt(c *Connection) string {
	return fmt.Sprintf("The user has to type %s into their Factor, in the chat it asks them in. Only they can: show them the number. "+
		"They have %d minutes. If their Factor does not take it, or asks for none, the code came from somebody else's Factor: disconnect.",
		c.Number, int(peer.CodeTTL.Minutes()))
}

func (c *Commands) ask(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ask", flag.ContinueOnError)
	to := fs.String("to", "", "which connection, by a part of its name; needed with more than one")
	chat := fs.String("chat", "", "the conversation the request goes on with")
	answer := fs.String("answer", "", "the question this answers")
	request := fs.String("request", "", "the request to get the answer of")
	cancelled := fs.String("cancel", "", "the request to stop")
	wait := fs.Duration("wait", 100*time.Second, "how long to wait for the answer; the request goes on after that")
	asJSON := fs.Bool("json", false, "print where the request stands as JSON")
	serve := fs.Bool("mcp", false, "serve as an MCP server on standard input and output")
	words, err := c.parse(fs, askUsage, args)
	if err != nil {
		return err
	}
	if *serve {
		return c.serveMCP(ctx)
	}
	text := strings.Join(words, " ")
	if text == "-" {
		data, err := io.ReadAll(c.In)
		if err != nil {
			return err
		}
		text = string(data)
	}
	if text == "" && *request == "" && *cancelled == "" {
		fs.Usage()
		return errUsage
	}
	return c.Connections.with(ctx, *to, func(line *guest.Client) error {
		wctx, cancel := context.WithTimeout(ctx, *wait)
		defer cancel()
		var r guest.Reply
		var err error
		switch {
		case *cancelled != "":
			r, err = line.Cancel(ctx, *cancelled)
		case *request != "":
			r, err = line.Collect(wctx, *request)
		case *answer != "":
			r, err = line.Answer(wctx, *answer, text)
		default:
			r, err = line.Ask(wctx, text, *chat, func(r guest.Reply) {
				fmt.Fprintf(c.Err, "Sent, as request %s.\n", r.Request)
			})
		}
		if err == nil && c.Person {
			r, err = c.converse(ctx, line, r)
		}
		if r, err = settled(ctx, r, err); err != nil {
			return err
		}
		if *asJSON {
			return json.NewEncoder(c.Out).Encode(r)
		}
		return c.print(r, *to)
	})
}

// converse puts a request's questions to whoever types, until it has none left.
func (c *Commands) converse(ctx context.Context, line *guest.Client, r guest.Reply) (guest.Reply, error) {
	for in := bufio.NewScanner(c.In); r.State == guest.Asking; {
		fmt.Fprintf(c.Out, "%s\n> ", questionText(r))
		if !in.Scan() {
			break
		}
		var err error
		if r, err = line.Answer(ctx, r.Question, in.Text()); err != nil {
			return r, err
		}
	}
	return r, nil
}

// settled takes a wait that ran out, or was turned away, for what it is: the request
// goes on.
func settled(ctx context.Context, r guest.Reply, err error) (guest.Reply, error) {
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && r.Request != "" {
		return r, nil
	}
	if errors.As(err, new(guest.NotNow)) && r.Request != "" {
		return r, fmt.Errorf("%w. The Factor has the request, as %s: ask for its answer then, and do not send it again", err, r.Request)
	}
	return r, err
}

// questionText is a question with its options, numbered as an answer may give them.
func questionText(r guest.Reply) string {
	text := r.Text
	for i, option := range r.Options {
		text += fmt.Sprintf("\n%d. %s", i+1, option)
	}
	return text
}

func (c *Commands) print(r guest.Reply, to string) error {
	if to != "" {
		to = fmt.Sprintf("--to %q ", to)
	}
	switch r.State {
	case guest.Answered:
		fmt.Fprintln(c.Out, r.Text)
		fmt.Fprintf(c.Err, "To go on in the same conversation: factor ask %s--chat %s \"…\"\n", to, r.Chat)
	case guest.Asking:
		fmt.Fprintln(c.Out, "Factor asks: "+questionText(r))
		fmt.Fprintf(c.Err, "It waits 15 minutes for: factor ask %s--answer %s \"…\"\nUnless you know the answer from your user, ask them.\n", to, r.Question)
	case guest.Working:
		fmt.Fprintln(c.Out, "Factor is still working on it.")
		fmt.Fprintf(c.Err, "For the answer: factor ask %s--request %s\n", to, r.Request)
	case guest.Cancelled:
		fmt.Fprintln(c.Out, "The request was cancelled.")
	default:
		return errors.New(cmp.Or(r.Text, "the request failed"))
	}
	return nil
}

func (c *Commands) connections(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("connections", flag.ContinueOnError)
	remove := fs.String("remove", "", "the connection to give up, by a part of its name")
	if _, err := c.parse(fs, connectionsUsage, args); err != nil {
		return err
	}
	if *remove != "" {
		conn, err := c.Connections.leave(ctx, *remove)
		if err == nil {
			fmt.Fprintf(c.Out, "Disconnected %s. It takes a new code to come back.\n", conn.name())
		}
		return err
	}
	lines, err := c.Connections.status(ctx)
	if err != nil {
		return err
	}
	if len(lines) == 0 {
		lines = []string{"None. To connect: factor connect CODE, with a code from the Factor's user."}
	}
	fmt.Fprintln(c.Out, strings.Join(lines, "\n"))
	return nil
}
