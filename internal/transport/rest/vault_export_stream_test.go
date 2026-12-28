package rest

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/scrypster/muninndb/internal/storage"
)

type slowExportEngine struct {
	MockEngine
	delay time.Duration
}

func (e *slowExportEngine) ExportVault(_ context.Context, _, _ string, _ int, _ bool, w io.Writer) (*storage.ExportResult, error) {
	gz, err := gzip.NewWriterLevel(w, gzip.NoCompression)
	if err != nil {
		return nil, err
	}
	if _, err := gz.Write(bytes.Repeat([]byte("x"), 128<<10)); err != nil {
		return nil, err
	}
	time.Sleep(e.delay)
	return &storage.ExportResult{}, gz.Close()
}

func (e *slowExportEngine) ListEngrams(ctx context.Context, req *ListEngramsRequest) (*ListEngramsResponse, error) {
	time.Sleep(e.delay)
	return e.MockEngine.ListEngrams(ctx, req)
}

func TestVaultExportOutlivesWriteTimeout(t *testing.T) {
	const timeout = 100 * time.Millisecond
	s := newVaultTestServer(&slowExportEngine{delay: 2 * timeout})
	ts := httptest.NewUnstartedServer(s.server.Handler)
	ts.Config.WriteTimeout = timeout
	ts.Start()
	defer ts.Close()
	client := ts.Client()
	client.Timeout = 5 * time.Second

	for _, format := range []string{"export", "export-markdown"} {
		t.Run(format, func(t *testing.T) {
			resp, err := client.Get(ts.URL + "/api/admin/vaults/test/" + format)
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			gz, err := gzip.NewReader(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			defer gz.Close()
			if n, err := io.Copy(io.Discard, gz); err != nil || n == 0 {
				t.Fatalf("read %d decompressed bytes: %v", n, err)
			}
		})
	}
	resp, err := client.Get(ts.URL + "/api/engrams?vault=test")
	if err == nil {
		resp.Body.Close()
		t.Fatal("ordinary list request outlived the server write timeout")
	}
}

type failedNoteExportEngine struct{ MockEngine }

func (*failedNoteExportEngine) Read(context.Context, *ReadRequest) (*ReadResponse, error) {
	return nil, errors.New("read failed")
}

func TestVaultMarkdownExportReadFailure(t *testing.T) {
	s := newVaultTestServer(&failedNoteExportEngine{})
	w := serveVault(s, "GET", "/api/admin/vaults/test/export-markdown", nil, nil)
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("note read failed before streaming, got HTTP %d", w.Code)
	}
}
