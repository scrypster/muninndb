package auth

import (
	"context"
	"errors"
)

// ErrVaultNoLongerPublic is returned by StreamStillAuthorized for a stream that
// was opened without a key on a public vault that is not public any more.
var ErrVaultNoLongerPublic = errors.New("vault requires an API key")

// StreamStillAuthorized reports whether what authorised a long-lived stream
// when it opened would authorise it now. A stream that pushes memory content
// for as long as it stays open asks before each thing it sends and on its
// keepalive tick: a stream that asked once, at open, would keep delivering to
// a key that has since been revoked or has expired, or to a caller with no key
// after the vault stopped being public (SEC-23).
//
// ctx is the context the transport's auth step produced for the request that
// opened the stream; vault is the vault the stream was opened on.
//
//   - Opened with an API key: the key must still validate (APIKeyStillValid).
//   - Opened with no key: vault must still be public.
//   - Opened under a verified admin session: validates the session token's
//     signature, 24-hour expiry, and revocation status whenever the middleware
//     attached the session token to ctx.
//
// The answer is read from the store every time, for the reason given at
// APIKeyStillValid: it is the only thing every path that changes a key or a
// vault's access goes through, a cluster follower's replicated batches
// included. BenchmarkStreamStillAuthorized measures the read.
func (s *Store) StreamStillAuthorized(ctx context.Context, vault string) error {
	if AdminSessionFromContext(ctx) {
		if sa, ok := ctx.Value(contextAdminSessionAuth).(adminSessionAuth); ok && sa.token != "" {
			return s.ValidateAdminSession(sa.token, sa.secret)
		}
		return nil
	}
	if key, ok := ctx.Value(ContextAPIKey).(*APIKey); ok && key != nil {
		return s.APIKeyStillValid(key)
	}
	cfg, err := s.GetVaultConfig(vault)
	if err != nil || !cfg.Public {
		return ErrVaultNoLongerPublic
	}
	return nil
}

func (s *Store) OpenStream(ctx context.Context, vault string, subscribe func() (string, error)) (string, func() error, error) {
	if s == nil {
		id, err := subscribe()
		return id, func() error { return nil }, err
	}
	workspace, release, err := s.vaults.Begin(vault)
	if err != nil {
		return "", nil, err
	}
	defer release()

	id, err := subscribe()
	if err != nil {
		return "", nil, err
	}
	check := func() error {
		if err := s.StreamStillAuthorized(ctx, vault); err != nil || AdminSessionFromContext(ctx) {
			return err
		}
		current, err := s.vaults.resolve(vault)
		if err != nil || current != workspace {
			if key, _ := ctx.Value(ContextAPIKey).(*APIKey); key != nil {
				return ErrKeyNoLongerValid
			}
			return ErrVaultNoLongerPublic
		}
		return nil
	}
	return id, check, nil
}
