//go:build js && wasm

// Command client is the outside agent's half of a connection (package guest) as
// WebAssembly. The page (../web) draws and keeps; this talks to the Factor.
package main

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"errors"
	"io"
	"syscall/js"
	"time"

	"github.com/cyqlelabs/factor/internal/connections/guest"
	"github.com/cyqlelabs/factor/internal/swarm/peer"
)

func main() {
	js.Global().Get("clientReady").Invoke(js.ValueOf(map[string]any{
		"enter": function(enter), "open": function(open),
	}))
	select {}
}

// function is a function of the page's that answers with a promise, because
// everything here waits on the network.
func function(run func(args []js.Value) (any, error)) js.Func {
	return js.FuncOf(func(_ js.Value, args []js.Value) any {
		var settle js.Func
		settle = js.FuncOf(func(_ js.Value, p []js.Value) any {
			go func() {
				defer settle.Release()
				if v, err := run(args); err != nil {
					p[1].Invoke(failure(err))
				} else {
					p[0].Invoke(v)
				}
			}()
			return nil
		})
		return js.Global().Get("Promise").New(settle)
	})
}

// failure is an error as the page reads it: in words, and as the kind it can do
// something about.
func failure(err error) js.Value {
	e := js.Global().Get("Error").New(err.Error())
	for kind, is := range map[string]error{"gone": guest.ErrGone, "away": guest.ErrAway, "offline": peer.ErrUnreachable,
		"refused": peer.ErrRefused, "stopped": context.Canceled} {
		if errors.Is(err, is) {
			e.Set("kind", kind)
		}
	}
	if errors.As(err, new(guest.NotNow)) {
		e.Set("kind", "later")
	}
	e.Set("unsure", errors.As(err, new(guest.Unsure)))
	return e
}

func await(promise js.Value) (js.Value, error) {
	done := make(chan error, 1)
	var v js.Value
	ok := js.FuncOf(func(_ js.Value, args []js.Value) any { v = args[0]; done <- nil; return nil })
	no := js.FuncOf(func(_ js.Value, args []js.Value) any {
		done <- errors.New(args[0].Get("message").String())
		return nil
	})
	defer ok.Release()
	defer no.Release()
	promise.Call("then", ok, no)
	return v, <-done
}

func bytesOf(buffer js.Value) []byte {
	view := js.Global().Get("Uint8Array").New(buffer)
	out := make([]byte, view.Length())
	js.CopyBytesToGo(out, view)
	return out
}

// key signs with a key the browser holds and hands to nobody, this included.
type key struct {
	private js.Value
	public  ed25519.PublicKey
}

func subtle() js.Value { return js.Global().Get("crypto").Get("subtle") }

func identity(pair js.Value) (*peer.Identity, error) {
	raw, err := await(subtle().Call("exportKey", "raw", pair.Get("publicKey")))
	if err != nil {
		return nil, err
	}
	return peer.IdentityOf(key{private: pair.Get("privateKey"), public: bytesOf(raw)})
}

func (k key) Public() crypto.PublicKey { return k.public }

func (k key) Sign(_ io.Reader, message []byte, _ crypto.SignerOpts) ([]byte, error) {
	view := js.Global().Get("Uint8Array").New(len(message))
	js.CopyBytesToJS(view, message)
	sig, err := await(subtle().Call("sign", "Ed25519", k.private, view))
	if err != nil {
		return nil, err
	}
	return bytesOf(sig), nil
}

// enter takes the rendezvous, a code, the agent's name and its key pair, and
// returns the number for the user with the way to wait for it.
func enter(args []js.Value) (any, error) {
	id, err := identity(args[3])
	if err != nil {
		return nil, err
	}
	code, err := peer.NormalizeCode(args[1].String())
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	knock, err := guest.Enter(ctx, args[0].String(), code, id, args[2].String())
	if err != nil {
		return nil, err
	}
	waiting, stop := context.WithCancel(context.Background())
	return map[string]any{
		"number": knock.Number,
		"factor": map[string]any{"key": knock.Factor.Key, "name": knock.Factor.Name,
			"swarm": knock.Factor.Swarm, "rendezvous": knock.Factor.Rendezvous},
		"wait": function(func([]js.Value) (any, error) {
			c, err := knock.Wait(waiting)
			if err != nil {
				return nil, err
			}
			return line(c), nil
		}),
		"close": js.FuncOf(func(js.Value, []js.Value) any { stop(); go knock.Done(); return nil }),
	}, nil
}

// open takes a key pair and the Factor it was let in by.
func open(args []js.Value) (any, error) {
	id, err := identity(args[0])
	if err != nil {
		return nil, err
	}
	f := args[1]
	c, err := guest.Open(id, guest.Factor{Key: f.Get("key").String(), Name: f.Get("name").String(),
		Swarm: f.Get("swarm").String(), Rendezvous: f.Get("rendezvous").String()})
	if err != nil {
		return nil, err
	}
	return line(c), nil
}

// line is an open connection, as the page uses it.
func line(c *guest.Client) js.Value {
	ctx, cancel := context.WithCancel(context.Background())
	reply := func(r guest.Reply, err error) (any, error) {
		if err != nil {
			return nil, err
		}
		return answer(r), nil
	}
	return js.ValueOf(map[string]any{
		"pass": function(func([]js.Value) (any, error) {
			p, err := c.Pass(ctx)
			return map[string]any{"factor": p.Factor, "access": p.Access, "until": p.Until.UnixMilli()}, err
		}),
		"ask": function(func(a []js.Value) (any, error) {
			return reply(c.Ask(ctx, a[0].String(), a[1].String(), func(r guest.Reply) { a[2].Invoke(answer(r)) }))
		}),
		"answer":  function(func(a []js.Value) (any, error) { return reply(c.Answer(ctx, a[0].String(), a[1].String())) }),
		"collect": function(func(a []js.Value) (any, error) { return reply(c.Collect(ctx, a[0].String())) }),
		"cancel":  function(func(a []js.Value) (any, error) { return reply(c.Cancel(ctx, a[0].String())) }),
		"leave":   function(func([]js.Value) (any, error) { return js.Undefined(), c.Leave(ctx) }),
		"close":   js.FuncOf(func(js.Value, []js.Value) any { cancel(); go c.Close(); return nil }),
	})
}

func answer(r guest.Reply) js.Value {
	options := make([]any, len(r.Options))
	for i, o := range r.Options {
		options[i] = o
	}
	return js.ValueOf(map[string]any{"id": r.Request, "chat": r.Chat, "state": string(r.State), "text": r.Text,
		"options": options, "question": r.Question})
}
