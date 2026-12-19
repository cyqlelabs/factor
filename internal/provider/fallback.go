package provider

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"
)

// Chain tries candidates in order, applying per-candidate cooldowns so a
// failing provider (bad key, rate limit, outage) is skipped while it cools
// down instead of stalling every turn. Context-overflow aborts immediately so
// the caller can compact and retry.
type Chain struct {
	providers  []Provider
	maxRetries int
	backoff    time.Duration

	mu       sync.Mutex
	cooldown map[string]time.Time
	fails    map[string]int
	// retryAt is when a server said a candidate may be asked again — the
	// part of a cooldown that is a fact rather than the chain's own guess,
	// and so the one a retry has to wait out instead of overriding.
	retryAt map[string]time.Time

	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error

	// onFailover, when set, is told each time a candidate is given up on.
	// The chain already logs it; a caller that keeps a trace needs it as an
	// event it can count rather than a line it would have to parse back.
	onFailover func(ctx context.Context, provider, reason string)
}

// OnFailover installs the failover callback. It is called from the calling
// goroutine, so it must not block.
func (c *Chain) OnFailover(fn func(ctx context.Context, provider, reason string)) *Chain {
	c.onFailover = fn
	return c
}

func NewChain(providers []Provider, maxRetries int, backoff time.Duration) *Chain {
	if maxRetries < 0 {
		maxRetries = 0
	}
	return &Chain{
		providers:  providers,
		maxRetries: maxRetries,
		backoff:    backoff,
		cooldown:   map[string]time.Time{},
		fails:      map[string]int{},
		retryAt:    map[string]time.Time{},
		now:        time.Now,
		sleep:      sleepCtx,
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Warm opens the connection the next call will most likely ride: the first
// candidate that is not cooling down, which is the one tryAll will ask
// first. It is cheap and best-effort, and the caller decides when a call is
// coming — the voice channel does, the moment somebody starts to speak.
func (c *Chain) Warm(ctx context.Context) {
	c.mu.Lock()
	now := c.now()
	var target Provider
	for _, p := range c.providers {
		if until, cooling := c.cooldown[p.Name()]; cooling && now.Before(until) {
			continue
		}
		target = p
		break
	}
	c.mu.Unlock()
	if w, ok := target.(Warmer); ok {
		w.Warm(ctx)
	}
}

// Primary returns the first candidate (used for auxiliary calls like summarization).
func (c *Chain) Primary() Provider {
	if len(c.providers) == 0 {
		return nil
	}
	return c.providers[0]
}

const (
	hardFailCooldown = 10 * time.Minute
	maxSoftCooldown  = 5 * time.Minute
	// maxServerWait is the longest a retry waits for a server that asked
	// for time. A turn somebody is waiting on can afford a few seconds of
	// rate limit, which is what most of them are; past this, every
	// candidate is refusing for longer than the user will sit through, and
	// saying so now beats saying so after the wait.
	maxServerWait = 20 * time.Second
)

func (c *Chain) softCooldown(name string) time.Duration {
	c.fails[name]++
	d := c.backoff * time.Duration(1<<uint(min(c.fails[name]-1, 6)))
	if d > maxSoftCooldown {
		d = maxSoftCooldown
	}
	return d
}

// Chat runs the request through the chain.
func (c *Chain) Chat(ctx context.Context, req *Request) (*Response, error) {
	if len(c.providers) == 0 {
		return nil, errors.New("no providers configured")
	}
	var lastErr error
	calls := 0
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			wait := c.backoff * time.Duration(attempt)
			// Every candidate refusing until a time it named is a wait the
			// chain cannot shorten: asking sooner spends the attempt on an
			// announced refusal, and some limits count it against the
			// caller. One that asked for longer than anybody waits on a turn
			// ends the retries here.
			if server := c.serverWait(); server > maxServerWait {
				break
			} else if server > wait {
				wait = server
			}
			if err := c.sleep(ctx, wait); err != nil {
				return nil, err
			}
		}
		resp, err, aborted := c.tryAll(ctx, req, attempt == c.maxRetries, &calls)
		if errors.Is(err, errAllCoolingDown) && !aborted {
			// Every candidate was skipped; sleeping without trying anything
			// is pure waste, so retry immediately ignoring cooldowns.
			resp, err, aborted = c.tryAll(ctx, req, true, &calls)
		}
		if err == nil {
			return resp, nil
		}
		lastErr = err
		if aborted {
			break
		}
	}
	return nil, lastErr
}

// serverWait is how long until some candidate's server will take a request
// again: zero when any candidate is free of a server-stated wait.
func (c *Chain) serverWait() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	shortest := time.Duration(-1)
	for _, p := range c.providers {
		left := c.retryAt[p.Name()].Sub(now)
		if left <= 0 {
			return 0
		}
		if shortest < 0 || left < shortest {
			shortest = left
		}
	}
	return max(shortest, 0)
}

// tryAll walks every candidate once. On the final attempt, cooldowns are
// ignored so the chain can never deadlock itself. calls counts the provider
// calls this Chat has made, so a streamed reply can tell a fresh start from
// the one it was already reading.
func (c *Chain) tryAll(ctx context.Context, req *Request, ignoreCooldown bool, calls *int) (resp *Response, lastErr error, aborted bool) {
	for _, p := range c.providers {
		if ctx.Err() != nil {
			return nil, ctx.Err(), true
		}
		name := p.Name()
		c.mu.Lock()
		until, cooling := c.cooldown[name]
		c.mu.Unlock()
		if cooling && c.now().Before(until) && !ignoreCooldown {
			continue
		}

		resp, err := p.Chat(ctx, req.attempt(*calls))
		*calls++
		if err == nil {
			c.mu.Lock()
			delete(c.cooldown, name)
			delete(c.fails, name)
			delete(c.retryAt, name)
			c.mu.Unlock()
			return resp, nil, false
		}
		lastErr = err
		if errors.Is(err, context.Canceled) {
			return nil, err, true
		}

		var apiErr *APIError
		if errors.As(err, &apiErr) {
			if apiErr.Reason == ReasonContextOverflow {
				return nil, err, true // caller must compact; retrying is futile
			}
			c.mu.Lock()
			now := c.now()
			if apiErr.Retriable() {
				c.cooldown[name] = now.Add(max(c.softCooldown(name), apiErr.RetryAfter))
			} else {
				c.cooldown[name] = now.Add(hardFailCooldown)
			}
			if apiErr.RetryAfter > 0 {
				c.retryAt[name] = now.Add(apiErr.RetryAfter)
			}
			c.mu.Unlock()
			if apiErr.RetryAfter > 0 {
				slog.Warn("provider failed, trying next candidate", "provider", name, "reason", apiErr.Reason,
					"retry_after", apiErr.RetryAfter.Round(time.Millisecond))
			} else {
				slog.Warn("provider failed, trying next candidate", "provider", name, "reason", apiErr.Reason)
			}
			if c.onFailover != nil {
				c.onFailover(ctx, name, string(apiErr.Reason))
			}
			continue
		}
		return nil, err, true // unclassified programming error: do not mask it
	}
	if lastErr == nil {
		lastErr = errAllCoolingDown
	}
	return nil, lastErr, false
}

var errAllCoolingDown = errors.New("all providers cooling down")

// IsContextOverflow reports whether err is a classified context-overflow failure.
func IsContextOverflow(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.Reason == ReasonContextOverflow
}
