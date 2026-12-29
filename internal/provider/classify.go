package provider

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type ErrorClass uint8

const (
	ErrorClassNone ErrorClass = iota
	ErrorClassTransient
	ErrorClassRateLimited
	ErrorClassPermanentContent
	ErrorClassOperatorAction
)

func (c ErrorClass) String() string {
	switch c {
	case ErrorClassTransient:
		return "transient"
	case ErrorClassRateLimited:
		return "rate_limited"
	case ErrorClassPermanentContent:
		return "permanent_content"
	case ErrorClassOperatorAction:
		return "operator_action"
	default:
		return "none"
	}
}

type Classification struct {
	Class         ErrorClass
	StatusCode    int
	RetryAfter    time.Duration
	HasRetryAfter bool
	Reason        string
}

type ClassifiedError interface {
	error
	ProviderStatusCode() int
	ProviderRetryAfter() (time.Duration, bool)
	ProviderName() string
}

type ProviderEnvelopeError struct {
	Provider string
	Err      error
}

func (e *ProviderEnvelopeError) Error() string {
	name := e.Provider
	if name == "" {
		name = "provider"
	}
	if e.Err != nil {
		return fmt.Sprintf("%s invalid response envelope: %v", name, e.Err)
	}
	return fmt.Sprintf("%s invalid response envelope", name)
}

func (e *ProviderEnvelopeError) Unwrap() error { return e.Err }

type ObservedError struct {
	Manager *Manager
	Outcome ItemOutcome
	Err     error
}

func (e *ObservedError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "observed provider error"
}

func (e *ObservedError) Unwrap() error { return e.Err }

func MarkObserved(mgr *Manager, outcome ItemOutcome, err error) error {
	if err == nil || mgr == nil {
		return err
	}
	return &ObservedError{Manager: mgr, Outcome: outcome, Err: err}
}

func ObservedBy(err error, mgr *Manager) (ItemOutcome, bool) {
	if err == nil || mgr == nil {
		return ItemOutcome{}, false
	}
	var walk func(error) (ItemOutcome, bool)
	walk = func(cur error) (ItemOutcome, bool) {
		if cur == nil {
			return ItemOutcome{}, false
		}
		if oe, ok := cur.(*ObservedError); ok && oe.Manager == mgr {
			return oe.Outcome, true
		}
		if multi, ok := cur.(interface{ Unwrap() []error }); ok {
			for _, sub := range multi.Unwrap() {
				if out, ok := walk(sub); ok {
					return out, true
				}
			}
			return ItemOutcome{}, false
		}
		if single, ok := cur.(interface{ Unwrap() error }); ok {
			return walk(single.Unwrap())
		}
		return ItemOutcome{}, false
	}
	return walk(err)
}

var (
	ErrConfigInvalid = errors.New("provider configuration invalid")
	ErrZeroVector    = errors.New("embedding must have finite nonzero norm")
)

func RedactEndpoint(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		if idx := strings.IndexAny(raw, "?#"); idx >= 0 {
			return raw[:idx]
		}
		return raw
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

const maxDrainErrorBodyBytes = 64 << 10

func DrainAndClassifyHTTPResponse(providerName string, resp *http.Response, now time.Time) Classification {
	if resp == nil {
		return Classification{Class: ErrorClassTransient, Reason: "empty HTTP response"}
	}
	if resp.Body != nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxDrainErrorBodyBytes))
	}
	retryAfter, hasRetryAfter := ParseRetryAfter(resp.Header.Get("Retry-After"), now)
	c := ClassifyHTTPStatus(resp.StatusCode, retryAfter, hasRetryAfter)
	if providerName != "" && c.StatusCode != 0 {
		c.Reason = fmt.Sprintf("%s HTTP %d", providerName, c.StatusCode)
	}
	return c
}

func ClassifyHTTPStatus(status int, retryAfter time.Duration, hasRetryAfter bool) Classification {
	c := Classification{
		StatusCode:    status,
		RetryAfter:    retryAfter,
		HasRetryAfter: hasRetryAfter,
	}
	switch {
	case status == http.StatusTooManyRequests:
		c.Class = ErrorClassRateLimited
		c.Reason = "HTTP 429 rate limited"
	case status == http.StatusUnauthorized ||
		status == http.StatusPaymentRequired ||
		status == http.StatusForbidden ||
		status == http.StatusNotFound:
		c.Class = ErrorClassOperatorAction
		c.Reason = fmt.Sprintf("HTTP %d operator action required", status)
	case status == http.StatusBadRequest ||
		status == http.StatusRequestEntityTooLarge ||
		status == http.StatusUnprocessableEntity:
		c.Class = ErrorClassPermanentContent
		c.Reason = fmt.Sprintf("HTTP %d rejected request content", status)
	case status == http.StatusRequestTimeout || (status >= 500 && status <= 599):
		c.Class = ErrorClassTransient
		c.Reason = fmt.Sprintf("HTTP %d transient upstream error", status)
	case status >= 400 && status <= 499:
		c.Class = ErrorClassOperatorAction
		c.Reason = fmt.Sprintf("HTTP %d client error", status)
	case status == 0:
		c.Class = ErrorClassTransient
		c.Reason = "transport error"
	default:
		c.Class = ErrorClassTransient
		c.Reason = fmt.Sprintf("HTTP %d unexpected status", status)
	}
	return c
}

func errorClassPriority(c ErrorClass) int {
	switch c {
	case ErrorClassOperatorAction:
		return 4
	case ErrorClassRateLimited:
		return 3
	case ErrorClassTransient:
		return 2
	case ErrorClassPermanentContent:
		return 1
	default:
		return 0
	}
}

func unwrapMultiErrors(err error) ([]error, bool) {
	for cur := err; cur != nil; {
		if m, ok := cur.(interface{ Unwrap() []error }); ok {
			return m.Unwrap(), true
		}
		if u, ok := cur.(interface{ Unwrap() error }); ok {
			cur = u.Unwrap()
			continue
		}
		break
	}
	return nil, false
}

func collectErrorLeaves(err error, out *[]error) {
	if err == nil {
		return
	}
	if subs, ok := unwrapMultiErrors(err); ok {
		for _, sub := range subs {
			collectErrorLeaves(sub, out)
		}
		return
	}
	*out = append(*out, err)
}

func IsProviderOrTransportError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrConfigInvalid) || IsStateError(err) {
		return true
	}
	var envErr *ProviderEnvelopeError
	if errors.As(err, &envErr) {
		return true
	}
	var ce ClassifiedError
	if errors.As(err, &ce) {
		return true
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

func SelectHighestPriorityProviderError(err error) (error, Classification, bool) {
	if err == nil {
		return nil, Classification{Class: ErrorClassNone}, false
	}
	var leaves []error
	collectErrorLeaves(err, &leaves)
	var bestErr error
	var bestCls Classification
	bestPri := -1
	for _, leaf := range leaves {
		if !IsProviderOrTransportError(leaf) {
			continue
		}
		cls := classifySingleError(leaf)
		pri := errorClassPriority(cls.Class)
		if pri > bestPri || (pri == bestPri && (cls.Class == ErrorClassRateLimited || cls.Class == ErrorClassTransient) && cls.RetryAfter > bestCls.RetryAfter) {
			bestErr = leaf
			bestCls = cls
			bestPri = pri
		}
	}
	if bestErr == nil {
		return nil, Classification{Class: ErrorClassNone}, false
	}
	return bestErr, bestCls, true
}

func ClassifyError(err error) Classification {
	if err == nil {
		return Classification{Class: ErrorClassNone}
	}
	if _, ok := unwrapMultiErrors(err); ok {
		var leaves []error
		collectErrorLeaves(err, &leaves)
		var best Classification
		bestPri := -1
		for _, leaf := range leaves {
			cls := classifySingleError(leaf)
			pri := errorClassPriority(cls.Class)
			if pri > bestPri || (pri == bestPri && (cls.Class == ErrorClassRateLimited || cls.Class == ErrorClassTransient) && cls.RetryAfter > best.RetryAfter) {
				best = cls
				bestPri = pri
			}
		}
		if bestPri >= 0 {
			return best
		}
	}
	return classifySingleError(err)
}

func classifySingleError(err error) Classification {
	if err == nil {
		return Classification{Class: ErrorClassNone}
	}
	if errors.Is(err, ErrConfigInvalid) {
		return Classification{Class: ErrorClassOperatorAction, Reason: "invalid configuration"}
	}
	var stateErr *StateError
	if errors.As(err, &stateErr) {
		switch stateErr.State {
		case StatePausedOperatorAction:
			return Classification{Class: ErrorClassOperatorAction, StatusCode: stateErr.StatusCode, Reason: stateErr.Reason}
		case StateThrottled:
			return Classification{
				Class:         ErrorClassRateLimited,
				StatusCode:    http.StatusTooManyRequests,
				RetryAfter:    stateErr.RetryAfter,
				HasRetryAfter: stateErr.RetryAfter > 0,
				Reason:        stateErr.Reason,
			}
		default:
			return Classification{
				Class:         ErrorClassTransient,
				StatusCode:    stateErr.StatusCode,
				RetryAfter:    stateErr.RetryAfter,
				HasRetryAfter: stateErr.RetryAfter > 0,
				Reason:        stateErr.Reason,
			}
		}
	}
	var envErr *ProviderEnvelopeError
	if errors.As(err, &envErr) {
		return Classification{Class: ErrorClassTransient, Reason: envErr.Error()}
	}
	var ce ClassifiedError
	if errors.As(err, &ce) {
		status := ce.ProviderStatusCode()
		retryAfter, hasRetryAfter := ce.ProviderRetryAfter()
		if status != 0 {
			c := ClassifyHTTPStatus(status, retryAfter, hasRetryAfter)
			if name := ce.ProviderName(); name != "" {
				c.Reason = fmt.Sprintf("%s HTTP %d", name, status)
			}
			return c
		}
		if errors.Is(err, context.Canceled) {
			return Classification{Class: ErrorClassNone, Reason: "canceled"}
		}
		return Classification{Class: ErrorClassTransient, Reason: "transport error"}
	}
	if errors.Is(err, context.Canceled) {
		return Classification{Class: ErrorClassNone, Reason: "canceled"}
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return Classification{Class: ErrorClassTransient, Reason: "timeout"}
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		if netErr.Timeout() {
			return Classification{Class: ErrorClassTransient, Reason: "network timeout"}
		}
		return Classification{Class: ErrorClassTransient, Reason: "network error"}
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return Classification{Class: ErrorClassTransient, Reason: "transport error"}
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return Classification{Class: ErrorClassTransient, Reason: "unexpected EOF"}
	}
	return Classification{Class: ErrorClassTransient, Reason: "provider error"}
}

func ClassifyProbeError(err error) Classification {
	c := ClassifyError(err)
	if c.Class == ErrorClassPermanentContent {
		c.Class = ErrorClassOperatorAction
		if c.StatusCode != 0 {
			c.Reason = fmt.Sprintf("HTTP %d probe rejected", c.StatusCode)
		}
	}
	return c
}

func ParseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		const maxRetryAfterSeconds = int64(^uint64(0)>>1) / int64(time.Second)
		if seconds > maxRetryAfterSeconds {
			return 0, false
		}
		return time.Duration(seconds) * time.Second, true
	}
	when, err := http.ParseTime(value)
	if err != nil {
		return 0, false
	}
	if !when.After(now) {
		return 0, true
	}
	return when.Sub(now), true
}

func CredentialRef(secret string) string {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(secret))
	return "sha256:" + hex.EncodeToString(sum[:8])
}

func IsTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ce ClassifiedError
	if errors.As(err, &ce) && ce.ProviderStatusCode() == http.StatusRequestTimeout {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}
