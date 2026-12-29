package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"time"

	"github.com/scrypster/muninndb/internal/plugin"
	"github.com/scrypster/muninndb/internal/provider"
)

const (
	dimensionProbe      = "dimension detection probe"
	defaultHTTPTimeout  = 10 * time.Second
	ollamaClientTimeout = 2 * time.Minute
	dialTimeout         = 5 * time.Second
)

type embeddingClient struct {
	client    *http.Client
	name      string
	baseURL   string
	model     string
	apiKey    string
	dimension int
}

func (p *embeddingClient) configure(name string, cfg ProviderHTTPConfig) error {
	timeout := defaultHTTPTimeout
	if name == "ollama" {
		timeout = ollamaClientTimeout
		cfg.APIKey = ""
	} else if cfg.APIKey == "" {
		return fmt.Errorf("%w: API authentication failed — check MUNINNDB_EMBED_API_KEY", provider.ErrConfigInvalid)
	}
	transport := &http.Transport{
		DialContext:         (&net.Dialer{Timeout: dialTimeout}).DialContext,
		MaxIdleConns:        10,
		MaxIdleConnsPerHost: 10,
		IdleConnTimeout:     90 * time.Second,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	*p = embeddingClient{
		client:  &http.Client{Timeout: timeout, Transport: plugin.WrapTransport(transport)},
		name:    name,
		baseURL: cfg.BaseURL,
		model:   cfg.Model,
		apiKey:  cfg.APIKey,
	}
	return nil
}

func (p *embeddingClient) post(ctx context.Context, path string, request, response any) error {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		timeout := defaultHTTPTimeout
		if p.client != nil && p.client.Timeout > 0 {
			timeout = p.client.Timeout
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	body, err := json.Marshal(request)
	if err != nil {
		return fmt.Errorf("%s embed: %w", p.name, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+path, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s embed: %w", p.name, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if p.name == "google" {
		query := req.URL.Query()
		query.Set("key", p.apiKey)
		req.URL.RawQuery = query.Encode()
	} else if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		if requestErr, ok := err.(*url.Error); ok && req.URL.RawQuery != "" {
			err = &url.Error{Op: requestErr.Op, URL: req.URL.Path, Err: requestErr.Err}
		}
		return fmt.Errorf("%s embed: %w", p.name, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return plugin.ProviderHTTPError(p.name, resp)
	}
	return decodeEmbeddings(p.name, resp.Body, response)
}

func (p *embeddingClient) finishProbe(rows embeddingRows, err error) (int, error) {
	if err != nil {
		cls := provider.ClassifyProbeError(err)
		switch cls.Class {
		case provider.ErrorClassOperatorAction:
			switch cls.StatusCode {
			case http.StatusUnauthorized, http.StatusForbidden:
				return 0, fmt.Errorf("API authentication failed — check MUNINNDB_EMBED_API_KEY (%w)", err)
			case http.StatusPaymentRequired:
				return 0, fmt.Errorf("provider billing or quota action required (%w)", err)
			case http.StatusNotFound:
				return 0, fmt.Errorf("provider model or endpoint not found (%w)", err)
			default:
				return 0, fmt.Errorf("provider rejected probe (%w)", err)
			}
		case provider.ErrorClassRateLimited:
			return 0, fmt.Errorf("provider rate limited during probe (%w)", err)
		default:
			return 0, err
		}
	}
	dim, err := rows.probeDimension(p.name)
	if err != nil {
		return 0, err
	}
	p.dimension = dim
	slog.Info("dimension probe successful", "provider", p.name, "dimension", dim)
	return dim, nil
}

func (p *embeddingClient) Close() error {
	if p.client != nil {
		p.client.CloseIdleConnections()
	}
	return nil
}
