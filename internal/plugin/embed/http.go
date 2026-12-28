package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/scrypster/muninndb/internal/plugin"
)

const dimensionProbe = "dimension detection probe"

type embeddingClient struct {
	client    *http.Client
	name      string
	baseURL   string
	model     string
	apiKey    string
	dimension int
}

func (p *embeddingClient) configure(name string, cfg ProviderHTTPConfig) error {
	timeout := 10 * time.Second
	if name == "ollama" {
		timeout = 0
		cfg.APIKey = ""
	} else if cfg.APIKey == "" {
		return fmt.Errorf("API authentication failed — check MUNINNDB_EMBED_API_KEY")
	}
	transport := &http.Transport{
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
		if p.apiKey != "" && plugin.IsProviderError(err) {
			return 0, fmt.Errorf("API authentication failed — check MUNINNDB_EMBED_API_KEY (%w)", err)
		}
		return 0, err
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
