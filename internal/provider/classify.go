package provider

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

type Reason string

const (
	ReasonAuth            Reason = "auth"
	ReasonBilling         Reason = "billing"
	ReasonRateLimit       Reason = "rate_limit"
	ReasonNetwork         Reason = "network"
	ReasonTimeout         Reason = "timeout"
	ReasonOverloaded      Reason = "overloaded"
	ReasonContextOverflow Reason = "context_overflow"
	ReasonFormat          Reason = "format"
	ReasonUnknown         Reason = "unknown"
)

// APIError is a classified provider failure.
type APIError struct {
	Provider string
	Status   int
	Body     string
	Reason   Reason
	Err      error
	// RetryAfter is how long the server asked to be left alone, read off a
	// Retry-After header (or its millisecond variant). Zero when it said
	// nothing. The chain's own backoff is a guess about a server it cannot
	// see; this is the server's answer, and a retry inside it is a request
	// spent on a refusal that was announced in advance.
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	msg := e.Body
	if len(msg) > 300 {
		msg = msg[:300]
	}
	if e.Err != nil {
		return fmt.Sprintf("%s: %s: %v", e.Provider, e.Reason, e.Err)
	}
	return fmt.Sprintf("%s: %s (HTTP %d): %s", e.Provider, e.Reason, e.Status, msg)
}

func (e *APIError) Unwrap() error { return e.Err }

// Retriable reports whether another attempt (same or different candidate)
// could plausibly succeed.
func (e *APIError) Retriable() bool {
	switch e.Reason {
	case ReasonRateLimit, ReasonNetwork, ReasonTimeout, ReasonOverloaded, ReasonUnknown:
		return true
	}
	return false
}

var contextOverflowMarkers = []string{
	"context length", "context_length_exceeded", "maximum context",
	"too many tokens", "prompt is too long", "input is too long",
	"context window", "max_tokens_to_sample",
}

// ClassifyTransport classifies a transport-level (pre-HTTP-status) error.
func ClassifyTransport(providerName string, err error) *APIError {
	reason := ReasonNetwork
	var netErr net.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = ReasonTimeout
	case errors.As(err, &netErr) && netErr.Timeout():
		reason = ReasonTimeout
	}
	return &APIError{Provider: providerName, Reason: reason, Err: err}
}

// ClassifyResponse classifies a non-2xx HTTP response and keeps the wait the
// server asked for, which ClassifyStatus has no headers to read.
func ClassifyResponse(providerName string, status int, header http.Header, body string) *APIError {
	e := ClassifyStatus(providerName, status, body)
	e.RetryAfter = retryAfter(header, time.Now())
	return e
}

// maxRetryAfter bounds what a header can make the chain do. A server that
// answers a daily quota with "come back tomorrow" is taken at its word for
// the length of a hard failure and no longer: the setting could be lifted,
// and a candidate benched for a day is one nobody remembers to look at.
const maxRetryAfter = hardFailCooldown

// retryAfter reads how long a refusing server asked to be left alone. The
// standard header carries seconds or an HTTP date; some gateways (Azure's
// OpenAI front among them) send the same thing in milliseconds under a header
// of their own, which is the more precise of the two when both are present.
func retryAfter(h http.Header, now time.Time) time.Duration {
	if h == nil {
		return 0
	}
	var d time.Duration
	if ms := strings.TrimSpace(h.Get("Retry-After-Ms")); ms != "" {
		if n, err := strconv.ParseFloat(ms, 64); err == nil && n > 0 {
			d = time.Duration(n * float64(time.Millisecond))
		}
	}
	if v := strings.TrimSpace(h.Get("Retry-After")); d == 0 && v != "" {
		if n, err := strconv.ParseFloat(v, 64); err == nil {
			if n > 0 {
				d = time.Duration(n * float64(time.Second))
			}
		} else if at, err := http.ParseTime(v); err == nil && at.After(now) {
			d = at.Sub(now)
		}
	}
	return min(d, maxRetryAfter)
}

// ClassifyStatus classifies a non-2xx HTTP response.
func ClassifyStatus(providerName string, status int, body string) *APIError {
	e := &APIError{Provider: providerName, Status: status, Body: body, Reason: ReasonUnknown}
	lower := strings.ToLower(body)
	for _, marker := range contextOverflowMarkers {
		if strings.Contains(lower, marker) {
			e.Reason = ReasonContextOverflow
			return e
		}
	}
	switch {
	case status == 401 || status == 403:
		e.Reason = ReasonAuth
	case status == 402:
		e.Reason = ReasonBilling
	case status == 429:
		e.Reason = ReasonRateLimit
	case status == 408:
		e.Reason = ReasonTimeout
	case status == 400 || status == 404 || status == 422:
		e.Reason = ReasonFormat
	case status == 529 || status == 503 || status == 502:
		e.Reason = ReasonOverloaded
	case status >= 500:
		e.Reason = ReasonUnknown
	}
	return e
}
