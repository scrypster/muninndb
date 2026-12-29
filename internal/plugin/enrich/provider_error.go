package enrich

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/provider"
)

func providerHTTPError(providerName string, resp *http.Response) error {
	return plugin.ProviderHTTPError(providerName, resp)
}

func providerTransportError(providerName string, err error) error {
	if errors.Is(err, context.Canceled) {
		return fmt.Errorf("%s provider request: %w", providerName, err)
	}
	return &plugin.ProviderError{Provider: providerName, Retryable: true, Err: err}
}

func providerEnvelopeError(providerName string, err error) error {
	envErr := &provider.ProviderEnvelopeError{Provider: providerName, Err: err}
	return &plugin.ProviderError{Provider: providerName, Retryable: true, Err: envErr}
}

func decodeProviderJSONResponse(providerName string, body io.Reader, dst any) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return providerTransportError(providerName, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return providerTransportError(providerName, io.ErrUnexpectedEOF)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		var synErr *json.SyntaxError
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
			(errors.As(err, &synErr) && strings.Contains(synErr.Error(), "unexpected end of JSON input")) {
			return providerTransportError(providerName, fmt.Errorf("%w: %v", io.ErrUnexpectedEOF, err))
		}
		return providerEnvelopeError(providerName, fmt.Errorf("failed to parse response: %w", err))
	}
	return nil
}

func retryableHTTPStatus(status int) bool {
	cls := provider.ClassifyHTTPStatus(status, 0, false).Class
	return cls == provider.ErrorClassTransient || cls == provider.ErrorClassRateLimited
}

func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	return provider.ParseRetryAfter(value, now)
}
