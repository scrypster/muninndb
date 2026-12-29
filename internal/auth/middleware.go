package auth

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

type VaultRoute uint8

const (
	VaultRequest VaultRoute = iota
	AdminSelectsVault
	VaultStream
)

// VaultAuthMiddleware enforces vault-level API key auth.
//
// Authenticated path (Bearer token present):
//   - Token is validated BEFORE any body parsing to prevent unauthenticated DoS
//     amplification via large body reads.
//   - Vault is determined entirely from the validated key; no body parsing occurs.
//   - If a ?vault= query param is supplied, it is checked against the key vault
//     (query-only, no body read).
//
// Unauthenticated path (no Bearer token):
//   - Vault is resolved from ?vault= query param, then JSON body, then "default".
//   - Request is allowed only if the resolved vault is configured as public.
func (s *Store) VaultAuthMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return s.vaultAuthMiddleware(VaultRequest, next)
}

func (s *Store) vaultAuthMiddleware(route VaultRoute, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")

		if authHeader != "" {
			// Authenticated path: validate token BEFORE any body parsing.
			token := strings.TrimPrefix(authHeader, "Bearer ")
			key, err := s.ValidateAPIKey(token)
			if err != nil {
				http.Error(w, `{"error":"invalid api key"}`, http.StatusUnauthorized)
				return
			}
			// Check query-param vault against the key's vault (no body parse needed).
			if queryVault := strings.TrimSpace(r.URL.Query().Get("vault")); queryVault != "" && queryVault != key.Vault {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				errMsg, _ := json.Marshal(map[string]string{
					"error": fmt.Sprintf("api key is not authorized for vault %q", queryVault),
					"code":  "VAULT_KEY_MISMATCH",
				})
				w.Write(errMsg)
				return
			}
			if route != VaultStream {
				release, err := s.BeginVaultUse(key.Vault)
				if err != nil {
					http.Error(w, `{"error":"vault unavailable"}`, http.StatusUnauthorized)
					return
				}
				defer release()
			}
			ctx := context.WithValue(r.Context(), ContextVault, key.Vault)
			ctx = context.WithValue(ctx, ContextMode, key.Mode)
			ctx = context.WithValue(ctx, ContextAPIKey, &key)
			next(w, r.WithContext(ctx))
			return
		}

		// Unauthenticated path: resolve vault (query + body) then check if public.
		vault, resolveErr := resolveRequestVault(r, "default")
		if resolveErr != nil {
			writeVaultRequestError(w, http.StatusBadRequest, resolveErr)
			return
		}
		// A name no vault can have is refused as that, before it is looked up:
		// the caller has shown no credential and chose the name, and the answer
		// below repeats it (SEC-27). The status and code are the ones such a
		// request has always been given, 401 VAULT_LOCKED; only the message
		// differs. Every path that makes a vault public has checked its name
		// against the same rule, so no reachable vault is refused here.
		if !IsValidVaultName(vault) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"code":"VAULT_LOCKED","error":"invalid vault name"}`))
			return
		}
		if route != VaultStream {
			release, err := s.vaults.admit(vault, vaultShared)
			if err != nil {
				http.Error(w, `{"error":"vault unavailable"}`, http.StatusUnauthorized)
				return
			}
			defer release()
		}
		cfg, err := s.GetVaultConfig(vault)
		if err != nil || !cfg.Public {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			errMsg, _ := json.Marshal(map[string]string{
				"error": fmt.Sprintf("vault %q requires an API key", vault),
				"code":  "VAULT_LOCKED",
			})
			w.Write(errMsg)
			return
		}

		ctx := context.WithValue(r.Context(), ContextVault, vault)
		ctx = context.WithValue(ctx, ContextMode, ModeFull)
		next(w, r.WithContext(ctx))
	}
}

// AdminSessionMiddleware checks for a valid admin session cookie.
// Redirects to /login on failure — suitable for browser-facing UI routes.
func AdminSessionMiddleware(secret []byte, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("muninn_session")
		if err != nil || !validateSessionToken(cookie.Value, secret) {
			http.Redirect(w, r, "/login", http.StatusFound)
			return
		}
		next(w, r)
	}
}

// AdminAPIMiddleware checks for a valid admin session cookie.
// Returns JSON 401 on failure — suitable for REST API admin routes.
func (s *Store) AdminAPIMiddleware(secret []byte, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		cookie, err := r.Cookie("muninn_session")
		if err != nil || s.ValidateAdminSession(cookie.Value, secret) != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			w.Write([]byte(`{"error":{"code":"AUTH_FAILED","message":"admin session required"}}`))
			return
		}
		vault := r.URL.Query().Get("vault")
		if vault == "" {
			vault = "default"
		}
		ctx := context.WithValue(r.Context(), ContextVault, vault)
		ctx = context.WithValue(ctx, ContextAdminSession, true)
		ctx = context.WithValue(ctx, contextAdminSessionAuth, adminSessionAuth{token: cookie.Value, secret: secret})
		next(w, r.WithContext(ctx))
	}
}

// VaultAuthWithAdminBypass combines vault-level API key auth with an admin
// session bypass. A valid admin session cookie (muninn_session) grants full
// write-mode access to any vault — the Web UI admin console uses this path.
// External API clients continue to authenticate with Bearer tokens as before.
func (s *Store) VaultAuthWithAdminBypass(secret []byte, route VaultRoute, next http.HandlerFunc) http.HandlerFunc {
	vaultAuth := s.vaultAuthMiddleware(route, next)
	return func(w http.ResponseWriter, r *http.Request) {
		// Admin session bypass — authenticated Web UI gets full access to any vault.
		cookie, err := r.Cookie("muninn_session")
		if err == nil && s.ValidateAdminSession(cookie.Value, secret) == nil {
			vault := r.URL.Query().Get("vault")
			if vault == "" {
				vault = "default"
			}
			if route == VaultRequest {
				release, err := s.BeginVaultUse(vault)
				if err != nil {
					http.Error(w, `{"error":"vault unavailable"}`, http.StatusConflict)
					return
				}
				defer release()
			}
			ctx := context.WithValue(r.Context(), ContextVault, vault)
			ctx = context.WithValue(ctx, ContextMode, ModeFull)
			ctx = context.WithValue(ctx, ContextAdminSession, true)
			ctx = context.WithValue(ctx, contextAdminSessionAuth, adminSessionAuth{token: cookie.Value, secret: secret})
			next(w, r.WithContext(ctx))
			return
		}
		// Fall through to standard vault auth (Bearer token or public vault).
		vaultAuth(w, r)
	}
}

func PrincipalKeyFromContext(ctx context.Context) string {
	if sa, ok := ctx.Value(contextAdminSessionAuth).(adminSessionAuth); ok && sa.token != "" {
		return AdminSessionPrincipal(sa.token)
	}
	if key, ok := ctx.Value(ContextAPIKey).(*APIKey); ok && key != nil {
		return APIKeyPrincipal(key.StorageHash)
	}
	return ""
}

// AdminSessionFromContext reports whether the request was authenticated by a
// verified admin session cookie — the console operator, who may see every
// vault — as opposed to a vault API key or an open vault, which entitle the
// caller to one vault. Only AdminAPIMiddleware and VaultAuthWithAdminBypass set
// it, and only after the cookie has verified; a request that falls through to
// vault auth never carries it. Handlers use it to decide whether a server-wide
// answer may be given (SEC-24).
func AdminSessionFromContext(ctx context.Context) bool {
	admin, _ := ctx.Value(ContextAdminSession).(bool)
	return admin
}

// VaultsVisibleTo narrows the list of every vault on the server to the vaults
// the request's caller may be told exist: all of them for a verified admin
// session, and otherwise the ONE vault the request was authorised for — the
// key's vault, or the public vault a caller with no key named. A caller
// entitled to one vault is not told the names of the others (SEC-25).
//
// The caller's own vault is listed whether or not it has anything in it yet.
// A context that carries no vault at all gets nothing.
func VaultsVisibleTo(ctx context.Context, all []string) []string {
	if AdminSessionFromContext(ctx) {
		return all
	}
	vault, _ := ctx.Value(ContextVault).(string)
	if vault == "" {
		return []string{}
	}
	return []string{vault}
}

// Mode enforcement uses two layers — documented here for future reference:
//
//   "observe" mode — engine-layer enforcement: reads are allowed but cognitive
//   mutations (Hebbian associations, predictive activation) are suppressed via
//   ObserveFromContext. ReadOnlyGuard additionally blocks semantically mutating
//   REST routes so observe keys stay read-only at the API surface too.
//
//   "write" mode (ingest-only) — middleware-layer enforcement: read endpoints
//   return 403 before the engine is called at all. WriteOnlyGuard is applied at
//   route registration in transport/rest/server.go.

// ObserveFromContext returns true if the request is in observe (read-only) mode.
// Engine activation handlers use this to skip cognitive state mutations.
func ObserveFromContext(ctx context.Context) bool {
	mode, _ := ctx.Value(ContextMode).(string)
	return mode == ModeObserve
}

// WriteOnlyFromContext returns true if the request is in write-only (ingest) mode.
// Write-only keys may call mutation endpoints but not read endpoints.
func WriteOnlyFromContext(ctx context.Context) bool {
	mode, _ := ctx.Value(ContextMode).(string)
	return mode == ModeWrite
}

// AppendFromContext returns true if the request credential is append-mode
// (read + create-new only). Engine-layer destructive operations (Evolve,
// Forget, …) use this to refuse the request transport-agnostically, so an
// append credential structurally cannot modify or delete existing engrams no
// matter which surface it comes in on — mirroring how SEC-14 gates verified
// trust and how ObserveFromContext gates cognitive mutation.
func AppendFromContext(ctx context.Context) bool {
	mode, _ := ctx.Value(ContextMode).(string)
	return mode == ModeAppend
}

// WriteOnlyGuard is HTTP middleware that returns 403 for write-only mode requests.
// Apply it at route registration for every read endpoint:
//
//	mux.HandleFunc("GET /api/engrams/{id}", s.withMiddleware(auth.WriteOnlyGuard(s.handleGetEngram)))
//
// Scope: this guard applies to the REST API only. MCP enforces the same modes
// through its own path — see the ModeObserve/ModeWrite/ModeFull switch in
// internal/mcp/server.go, which gates tools by isMutatingTool/isReadOnlyTool.
// A write-mode key does authenticate to MCP; it is restricted there, not
// rejected. (This comment previously claimed such keys "cannot authenticate to
// MCP at all", which was never true and is exactly the kind of stale
// security-boundary note that misleads a reviewer.)
func WriteOnlyGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if WriteOnlyFromContext(r.Context()) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":{"code":"FORBIDDEN","message":"write-only key cannot read"}}`))
			return
		}
		next(w, r)
	}
}

// ReadOnlyFromContext returns true for request modes that must not call
// semantically mutating operations. Transport wiring decides which endpoints
// or RPCs are mutating; do not infer this from HTTP verb alone.
func ReadOnlyFromContext(ctx context.Context) bool {
	return ObserveFromContext(ctx)
}

// ReadOnlyGuard is HTTP middleware that returns 403 for read-only mode
// requests when attached to semantically mutating endpoints.
func ReadOnlyGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ReadOnlyFromContext(r.Context()) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			w.Write([]byte(`{"error":{"code":"FORBIDDEN","message":"read-only key cannot write"}}`))
			return
		}
		next(w, r)
	}
}

func resolveRequestVault(r *http.Request, defaultVault string) (string, error) {
	queryVault := strings.TrimSpace(r.URL.Query().Get("vault"))
	bodyVault, err := extractVaultFromRequestBody(r)
	if err != nil {
		return "", err
	}
	if queryVault != "" {
		if bodyVault != "" && bodyVault != queryVault {
			return "", fmt.Errorf("vault in request body must match query parameter")
		}
		return queryVault, nil
	}
	if bodyVault != "" {
		return bodyVault, nil
	}
	return defaultVault, nil
}

func extractVaultFromRequestBody(r *http.Request) (string, error) {
	if r.Body == nil {
		return "", nil
	}
	switch r.Method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		return "", nil
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read request body for vault routing")
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	trimmedBody := bytes.TrimSpace(body)
	if len(trimmedBody) == 0 {
		return "", nil
	}
	contentType := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	if contentType != "" && !strings.HasPrefix(contentType, "application/json") && !looksLikeJSONObject(trimmedBody) {
		return "", nil
	}

	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(trimmedBody, &envelope); err != nil {
		return "", fmt.Errorf("invalid request body")
	}

	var resolved string
	if raw, ok := envelope["vault"]; ok {
		vault, err := decodeOptionalVault(raw)
		if err != nil {
			return "", err
		}
		resolved = vault
	}

	rawEngrams, ok := envelope["engrams"]
	if !ok {
		return resolved, nil
	}

	var items []struct {
		Vault string `json:"vault"`
	}
	if err := json.Unmarshal(rawEngrams, &items); err != nil {
		return "", fmt.Errorf("invalid request body")
	}

	for _, item := range items {
		vault := strings.TrimSpace(item.Vault)
		if vault == "" {
			continue
		}
		if resolved == "" {
			resolved = vault
			continue
		}
		if resolved != vault {
			return "", fmt.Errorf("request body references multiple vaults")
		}
	}
	return resolved, nil
}

func looksLikeJSONObject(body []byte) bool {
	return len(body) > 0 && body[0] == '{'
}

func decodeOptionalVault(raw json.RawMessage) (string, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return "", nil
	}
	var vault string
	if err := json.Unmarshal(raw, &vault); err != nil {
		return "", fmt.Errorf("invalid request body")
	}
	return strings.TrimSpace(vault), nil
}

func writeVaultRequestError(w http.ResponseWriter, status int, err error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	payload, _ := json.Marshal(map[string]string{
		"error": err.Error(),
		"code":  "INVALID_VAULT_REQUEST",
	})
	w.Write(payload)
}
