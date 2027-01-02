// Package cli is how the agents on a computer use the connections it has to other
// people's Factors, or to its user's own elsewhere: the commands `factor connect`,
// `factor ask` and `factor connections`, and the same as an MCP server. No Factor
// runs for it here.
package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cyqlelabs/factor/internal/config"
	"github.com/cyqlelabs/factor/internal/connections/guest"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
	"github.com/rogpeppe/go-internal/robustio"
)

// Connection is one Factor an agent on this computer was let into, or is waiting to
// be. Each has a key of its own, in the same folder.
type Connection struct {
	guest.Factor
	// As is the name the agent entered its code under. Label is what the connection goes
	// by here: that name and the Factor's.
	As    string    `json:"as"`
	Label string    `json:"label"`
	Since time.Time `json:"since"`
	// Number is what the user has to type into the Factor, until the agent is in.
	Number string `json:"number,omitempty"`

	dir string
}

// Dir is where the connections are kept.
func Dir() string { return filepath.Join(config.Home(), "connected") }

// Connections are the ones of this computer.
type Connections struct {
	dir string

	mu   sync.Mutex
	open map[string]*guest.Client // by folder
}

// Open reads the connections kept in dir.
func Open(dir string) *Connections {
	return &Connections{dir: dir, open: map[string]*guest.Client{}}
}

// Close hangs up on every Factor.
func (b *Connections) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for dir, c := range b.open {
		c.Close()
		delete(b.open, dir)
	}
}

const stateFile = "connection.json"

func (b *Connections) list() ([]*Connection, error) {
	files, err := filepath.Glob(filepath.Join(b.dir, "*", stateFile))
	if err != nil {
		return nil, err
	}
	var out []*Connection
	for _, file := range files {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		c := &Connection{dir: filepath.Dir(file)}
		if err := json.Unmarshal(data, c); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		out = append(out, c)
	}
	slices.SortFunc(out, func(a, b *Connection) int { return cmp.Compare(a.Label, b.Label) })
	return out, nil
}

func (c *Connection) save() error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	file := filepath.Join(c.dir, stateFile)
	if err := os.WriteFile(file+".tmp", data, 0o600); err != nil {
		return err
	}
	return robustio.Rename(file+".tmp", file)
}

// fresh reports whether the user's Factor may still be waiting for the number. Until it
// is not, nothing that the Factor at the other end chose is shown: it may be somebody
// else's, and what it says could be taken for another number to type.
func (c *Connection) fresh() bool { return c.Number != "" || time.Since(c.Since) < peer.CodeTTL }

// name is what the connection goes by here.
func (c *Connection) name() string {
	if c.fresh() {
		return c.As
	}
	return c.Label
}

// letIn is all that is said of a connection just made.
const letIn = "connected. The user's Factor says so in the chat where they typed the number. " +
	"If it does not, the code came from somebody else's Factor: disconnect"

// standing leaves out every connection never seen let in whose agent has since entered
// another code for the same Factor.
func standing(all []*Connection) []*Connection {
	return slices.DeleteFunc(slices.Clone(all), func(c *Connection) bool {
		return c.Number != "" && slices.ContainsFunc(all, func(other *Connection) bool {
			return other.Key == c.Key && other.As == c.As && other.Since.After(c.Since)
		})
	})
}

// pick is the connection that goes by to, or whose name holds it, or the only one.
func pick(all []*Connection, to string) (*Connection, error) {
	if len(all) == 0 {
		return nil, errors.New("this computer is connected to no Factor: ask your user for a code from theirs, and connect with it")
	}
	to = strings.ToLower(strings.TrimSpace(to))
	var hits []*Connection
	var labels []string
	for _, c := range all {
		label := strings.ToLower(c.Label)
		if label == to {
			return c, nil
		}
		if strings.Contains(label, to) {
			hits = append(hits, c)
		}
		if c.Number != "" {
			labels = append(labels, c.As+" (not let in yet)")
		} else {
			labels = append(labels, c.Label)
		}
	}
	if len(hits) != 1 {
		return nil, fmt.Errorf("say which connection: %s", strings.Join(labels, ", "))
	}
	return hits[0], nil
}

// enter enters a code for an agent that goes by as, and keeps the connection it
// will be if the user types the number.
func (b *Connections) enter(ctx context.Context, rendezvous, code, as string) (*Connection, *guest.Knock, error) {
	code, err := peer.NormalizeCode(code)
	if err != nil {
		return nil, nil, err
	}
	all, err := b.list()
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(b.dir, 0o700); err != nil {
		return nil, nil, err
	}
	dir, err := os.MkdirTemp(b.dir, "")
	if err != nil {
		return nil, nil, err
	}
	c, k, err := func() (*Connection, *guest.Knock, error) {
		id, err := peer.LoadIdentity(dir)
		if err != nil {
			return nil, nil, err
		}
		if as == "" {
			host, _ := os.Hostname()
			as = "An agent on " + cmp.Or(host, "a computer")
		}
		k, err := guest.Enter(ctx, rendezvous, code, id, as)
		if err != nil {
			return nil, nil, err
		}
		c := &Connection{Factor: k.Factor, As: as, Label: as + " at " + k.Factor.Name, Since: time.Now(), Number: k.Number, dir: dir}
		base := c.Label
		for n := 2; slices.ContainsFunc(all, func(other *Connection) bool { return strings.EqualFold(other.Label, c.Label) }); n++ {
			c.Label = fmt.Sprintf("%s (%d)", base, n)
		}
		return c, k, c.save()
	}()
	if err != nil {
		_ = os.RemoveAll(dir)
		return nil, nil, err
	}
	return c, k, nil
}

// client is the open line to a connection's Factor.
func (b *Connections) client(c *Connection) (*guest.Client, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if open := b.open[c.dir]; open != nil {
		return open, nil
	}
	id, err := peer.LoadIdentity(c.dir)
	if err != nil {
		return nil, err
	}
	open, err := guest.Open(id, c.Factor)
	if err == nil {
		b.open[c.dir] = open
	}
	return open, err
}

// forget drops a connection that is of no more use: a Factor never lets a key back
// in.
func (b *Connections) forget(c *Connection) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if open := b.open[c.dir]; open != nil {
		open.Close()
		delete(b.open, c.dir)
	}
	_ = os.RemoveAll(c.dir)
}

// pass is what an agent may do at a connection's Factor, which is also how it
// learns that it has been let in.
func (b *Connections) pass(ctx context.Context, c *Connection) (guest.Pass, error) {
	line, err := b.client(c)
	if err != nil {
		return guest.Pass{}, err
	}
	p, err := line.Pass(ctx)
	switch {
	case err == nil && c.Number != "":
		c.Number = ""
		return p, c.save()
	case errors.Is(err, guest.ErrGone):
		b.forget(c)
	case err == nil || c.Number == "" || errors.Is(err, peer.ErrUnreachable):
	case time.Since(c.Since) > peer.CodeTTL:
		// The connection stays: only the Factor knows whether it let this agent in.
		return p, fmt.Errorf("that Factor does not answer. Its computer may be off or asleep, or its user did not type %s "+
			"within ten minutes: then remove this connection, and ask them for a new code", c.Number)
	default:
		return p, fmt.Errorf("the Factor has not let this agent in yet: its user has to type %s into it, in the chat it asked them in", c.Number)
	}
	return p, err
}

// with runs do on the line to the Factor that goes by to.
func (b *Connections) with(ctx context.Context, to string, do func(*guest.Client) error) error {
	all, err := b.list()
	if err != nil {
		return err
	}
	c, err := pick(standing(all), to)
	if err != nil {
		return err
	}
	if c.Number != "" {
		if _, err := b.pass(ctx, c); err != nil {
			return err
		}
	}
	line, err := b.client(c)
	if err != nil {
		return err
	}
	err = do(line)
	if errors.Is(err, guest.ErrGone) {
		b.forget(c)
	}
	return err
}

// leave gives a connection up, at the Factor and here.
func (b *Connections) leave(ctx context.Context, to string) (*Connection, error) {
	all, err := b.list()
	if err != nil {
		return nil, err
	}
	c, err := pick(all, to)
	if err != nil {
		return nil, err
	}
	line, err := b.client(c)
	if err != nil {
		return c, err
	}
	if err := line.Leave(ctx); err != nil && !errors.Is(err, guest.ErrGone) && c.Number == "" {
		return c, fmt.Errorf("%w. It still lets this agent in: try again later, or have its user say \"Disconnect %s\" to it", err, c.As)
	}
	b.forget(c)
	return c, nil
}

// status says how each connection stands.
func (b *Connections) status(ctx context.Context) ([]string, error) {
	all, err := b.list()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out := make([]string, len(all))
	var wg sync.WaitGroup
	for i, c := range all {
		wg.Go(func() {
			p, err := b.pass(ctx, c)
			if err != nil {
				out[i] = fmt.Sprintf("%s: %v", c.name(), err)
				return
			}
			if c.fresh() {
				out[i] = fmt.Sprintf("%s: %s", c.name(), letIn)
				return
			}
			out[i] = fmt.Sprintf("%s: connected, %s, until %s", c.name(), p.Access, p.Until.Format("2006-01-02"))
		})
	}
	wg.Wait()
	return out, nil
}
