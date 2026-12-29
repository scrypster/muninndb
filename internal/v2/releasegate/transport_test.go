package releasegate

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/mcp"
	"github.com/scrypster/muninndb/internal/stream"
	"github.com/stretchr/testify/require"
)

func serveMCP(t testing.TB, s *mcp.MCPServer) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- s.ServeListener(ln) }()
	return ln.Addr().String(), func() {
		s.Close()
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	}
}

func rpc(t testing.TB, ctx context.Context, url, body string) *http.Response {
	t.Helper()
	method := http.MethodPost
	if body == "" {
		method = http.MethodGet
	}
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer sample")
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	return res
}

func readEvent(t testing.TB, scanner *bufio.Scanner, event string) string {
	t.Helper()
	for scanner.Scan() {
		if scanner.Text() == "" {
			continue
		}
		require.Equal(t, "event: "+event, scanner.Text())
		require.True(t, scanner.Scan())
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		require.True(t, ok)
		require.True(t, scanner.Scan())
		require.Empty(t, scanner.Text())
		return data
	}
	t.Fatalf("missing SSE event %q: %v", event, scanner.Err())
	return ""
}

func readShutdown(t testing.TB, scanner *bufio.Scanner) {
	t.Helper()
	require.JSONEq(t, `{"reason":"shutdown","reconnect":true}`, readEvent(t, scanner, "shutdown"))
	require.False(t, scanner.Scan())
	require.NoError(t, scanner.Err())
}

func TestGate_Issue07_StreamPreAdmissionAndParallelShutdown(t *testing.T) {
	registry := stream.NewRegistry(stream.Config{GlobalMaxBytes: 16384, ReserveWait: time.Millisecond, RetryAfter: 2 * time.Second})
	server := mcp.New("", nil, "sample", nil, nil, nil)
	server.SetStreamRegistry(registry)
	var dispatched atomic.Int32
	server.SetWriteGate(func() error { dispatched.Add(1); return errors.New("dispatch reached") })
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	addr, closeServer := serveMCP(t, server)
	defer closeServer()
	base := "http://" + addr
	sse := rpc(t, ctx, base+"/mcp", "")
	defer sse.Body.Close()
	require.Equal(t, http.StatusOK, sse.StatusCode)
	scanner := bufio.NewScanner(sse.Body)
	endpoint := base + readEvent(t, scanner, "endpoint")
	held, err := registry.Register(ctx, stream.StreamMeta{Kind: stream.KindMCPSSE})
	require.NoError(t, err)
	defer held.Close()
	_, err = held.Reserve(ctx, 16384)
	require.NoError(t, err)
	const body = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"muninn_remember","arguments":{"content":"quartzite"}}}`
	refused := rpc(t, ctx, endpoint, body)
	defer refused.Body.Close()
	require.Equal(t, http.StatusTooManyRequests, refused.StatusCode)
	require.Equal(t, "2", refused.Header.Get("Retry-After"))
	require.Zero(t, dispatched.Load())
	held.Close()
	accepted := rpc(t, ctx, endpoint, body)
	defer accepted.Body.Close()
	require.Equal(t, http.StatusOK, accepted.StatusCode)
	require.Equal(t, int32(1), dispatched.Load())
	reply, err := io.ReadAll(accepted.Body)
	require.NoError(t, err)
	require.JSONEq(t, `{"jsonrpc":"2.0","id":1,"error":{"code":-32002,"message":"dispatch reached"}}`, string(reply))
	require.JSONEq(t, string(reply), readEvent(t, scanner, "message"))
	require.NoError(t, server.Shutdown(ctx))
	readShutdown(t, scanner)
	require.Zero(t, registry.ActiveCount())
	require.Zero(t, registry.GlobalReservedBytes())

	shutdownStreams(t)
}

func shutdownStreams(t testing.TB) time.Duration {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	reg := stream.NewRegistry(stream.DefaultConfig())
	server := mcp.New("", nil, "sample", nil, nil, nil)
	server.SetStreamRegistry(reg)
	addr, closeServer := serveMCP(t, server)
	defer closeServer()
	const n = 200
	var streams [n]*bufio.Scanner
	for i := range streams {
		res := rpc(t, ctx, "http://"+addr+"/mcp", "")
		defer res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode)
		require.Equal(t, "text/event-stream", res.Header.Get("Content-Type"))
		streams[i] = bufio.NewScanner(res.Body)
		require.NotEmpty(t, readEvent(t, streams[i], "endpoint"))
	}
	require.Equal(t, n, reg.ActiveCount())
	start := time.Now()
	count := reg.SealAndCancel("shutdown")
	err := server.Shutdown(ctx)
	elapsed := time.Since(start)
	require.NoError(t, err)
	rebound, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	require.NoError(t, rebound.Close())
	require.Equal(t, n, count)
	require.Zero(t, reg.ActiveCount())
	require.Zero(t, reg.GlobalReservedBytes())
	for _, scanner := range streams {
		readShutdown(t, scanner)
	}
	require.NoError(t, ctx.Err())
	_, err = reg.Register(ctx, stream.StreamMeta{})
	require.ErrorIs(t, err, stream.ErrRegistrySealed)
	return elapsed
}

type sessionSource struct{ mcp.EngineInterface }

func (*sessionSource) Session(_ context.Context, _ string, req mcp.SessionRequest) (*mcp.SessionSummary, error) {
	result := &mcp.SessionSummary{Since: req.Since, Total: 2}
	for _, id := range []string{"01ARZ3NDEKTSV4RRFFQ69G5FAW", "01ARZ3NDEKTSV4RRFFQ69G5FAV"} {
		if req.Before == "" || id < req.Before {
			result.Writes = append(result.Writes, mcp.SessionEntry{ID: id, Concept: "雪\"\\<>&" + strings.Repeat("q", 20000), CreatedAt: req.Since.Add(time.Hour)})
		}
	}
	return result, nil
}

func TestGate_Issue13_PageEncoderBudgetSignedCursorsAndImmutableHNSW(t *testing.T) {
	t.Parallel()
	t.Run("MCP wire", func(t *testing.T) {
		s := mcp.New("", &sessionSource{}, "sample", nil, nil, nil)
		addr, closeServer := serveMCP(t, s)
		defer closeServer()
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		url := "http://" + addr + "/mcp"
		fetch := func(cursor string, valid bool) mcp.SessionSummary {
			t.Helper()
			req := fmt.Sprintf(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"muninn_session","arguments":{"since":"2026-01-01T00:00:00Z","max_bytes":99999,"cursor":%q}}}`, cursor)
			resp := rpc(t, ctx, url, req)
			defer resp.Body.Close()
			require.Equal(t, http.StatusOK, resp.StatusCode)
			wire, err := io.ReadAll(resp.Body)
			require.NoError(t, err)
			var reply struct {
				Result struct{ Content []struct{ Text string } }
				Error  *mcp.JSONRPCError
			}
			require.NoError(t, json.Unmarshal(wire, &reply))
			if !valid {
				require.NotNil(t, reply.Error)
				require.Equal(t, -32602, reply.Error.Code)
				return mcp.SessionSummary{}
			}
			require.Nil(t, reply.Error)
			require.Len(t, wire, 16<<10)
			require.Len(t, reply.Result.Content, 1)
			var summary mcp.SessionSummary
			require.NoError(t, json.Unmarshal([]byte(reply.Result.Content[0].Text), &summary))
			require.Len(t, summary.Writes, 1)
			require.Contains(t, summary.Writes[0].TruncatedFields, "concept")
			require.True(t, strings.HasPrefix(summary.Writes[0].Concept, "雪\"\\<>&"))
			return summary
		}
		first := fetch("", true)
		require.NotEmpty(t, first.NextCursor)
		require.Equal(t, first.Writes[0].ID, first.NextBefore)
		payload, sig, ok := strings.Cut(first.NextCursor, ".")
		require.True(t, ok)
		fetch(payload+"."+strings.Repeat("A", len(sig)), false)
		second := fetch(first.NextCursor, true)
		require.Less(t, second.Writes[0].ID, first.Writes[0].ID)
		require.Empty(t, second.NextCursor)
	})
	t.Run("packed graph and delta", graphGeneration)
}
