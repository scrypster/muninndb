package plugin

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/scrypster/muninndb/internal/provider"
)

type ProviderError struct {
	Provider      string
	StatusCode    int
	Retryable     bool
	RetryAfter    time.Duration
	HasRetryAfter bool
	Err           error
}

func (e *ProviderError) Error() string {
	name := e.Provider
	if name == "" {
		name = "provider"
	}
	if e.StatusCode != 0 {
		return fmt.Sprintf("%s provider returned HTTP %d", name, e.StatusCode)
	}
	if e.Err != nil {
		return fmt.Sprintf("%s provider transport failed: %v", name, e.Err)
	}
	return fmt.Sprintf("%s provider failed", name)
}

func (e *ProviderError) Unwrap() error { return e.Err }

func (e *ProviderError) ProviderStatusCode() int { return e.StatusCode }

func (e *ProviderError) ProviderRetryAfter() (time.Duration, bool) {
	return e.RetryAfter, e.HasRetryAfter
}

func (e *ProviderError) ProviderName() string { return e.Provider }

func (e *ProviderError) Class() provider.ErrorClass {
	if e == nil {
		return provider.ErrorClassNone
	}
	if e.StatusCode != 0 {
		return provider.ClassifyHTTPStatus(e.StatusCode, e.RetryAfter, e.HasRetryAfter).Class
	}
	if e.Retryable {
		return provider.ErrorClassTransient
	}
	return provider.ClassifyError(e.Err).Class
}

func IsRetryableProviderError(err error) bool {
	var providerErr *ProviderError
	return errors.As(err, &providerErr) && providerErr.Retryable
}

func IsProviderError(err error) bool {
	var providerErr *ProviderError
	return errors.As(err, &providerErr)
}

func (e *ProviderError) IsPermanentContent() bool {
	return !e.Retryable && e.Class() == provider.ErrorClassPermanentContent
}

func (e *ProviderError) IsOperatorAction() bool {
	return e.Class() == provider.ErrorClassOperatorAction
}

func ProviderHTTPError(providerName string, resp *http.Response) *ProviderError {
	return ProviderHTTPErrorAt(providerName, resp, time.Now())
}

func ProviderHTTPErrorAt(providerName string, resp *http.Response, now time.Time) *ProviderError {
	cls := provider.DrainAndClassifyHTTPResponse(providerName, resp, now)
	return &ProviderError{
		Provider:      providerName,
		StatusCode:    cls.StatusCode,
		Retryable:     cls.Class == provider.ErrorClassTransient || cls.Class == provider.ErrorClassRateLimited,
		RetryAfter:    cls.RetryAfter,
		HasRetryAfter: cls.HasRetryAfter,
	}
}
