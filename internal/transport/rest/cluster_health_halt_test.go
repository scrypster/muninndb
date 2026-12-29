package rest

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClusterHealthHaltedReplica(t *testing.T) {
	const secret = "test-secret"
	srv := NewServer("localhost:8080", &MockEngine{}, nil, nil, nil, EmbedInfo{}, EnrichInfo{}, nil, "", nil)
	defer srv.Close()
	coord := newTestCoordinatorWithSecret(t, secret)
	srv.SetCoordinator(coord)
	for _, reason := range []string{"", "failed to apply entry 77"} {
		coord.halt = reason
		req := httptest.NewRequest("GET", "/v1/cluster/health", nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		w := httptest.NewRecorder()
		srv.mux.ServeHTTP(w, req)
		var resp clusterHealthResponse
		require.NoError(t, json.NewDecoder(w.Body).Decode(&resp))
		require.Equal(t, reason, resp.Reason)
		if reason == "" {
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, "ok", resp.Status)
		} else {
			require.Equal(t, http.StatusServiceUnavailable, w.Code)
			require.Equal(t, "down", resp.Status)
			require.Equal(t, "replica", resp.Role)
		}
	}
}
