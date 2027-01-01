package api_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gcssloop/codex-router/backend/internal/accounts"
	"github.com/gcssloop/codex-router/backend/internal/api"
	"github.com/gcssloop/codex-router/backend/internal/conversations"
	"github.com/gcssloop/codex-router/backend/internal/settings"
	sqlitestore "github.com/gcssloop/codex-router/backend/internal/store/sqlite"
	"github.com/gcssloop/codex-router/backend/internal/usage"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

type failFirstReadCloser struct {
	err error
}

func (f *failFirstReadCloser) Read(_ []byte) (int, error) {
	return 0, f.err
}

func (f *failFirstReadCloser) Close() error {
	return nil
}

func TestResponsesHandlerThinModeNoHealthyCandidateNotResponsesUnsupported(t *testing.T) {
	t.Parallel()

	handler := newResponsesHandlerTestHandler(t, accounts.Account{
		ProviderType:      accounts.ProviderOpenAICompatible,
		AccountName:       "disabled-responses",
		AuthMode:          accounts.AuthModeAPIKey,
		BaseURL:           "https://example.invalid/v1",
		CredentialRef:     "sk-disabled",
		Status:            accounts.StatusDisabled,
		Priority:          100,
		SupportsResponses: true,
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"gpt-5.4","input":"ping"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want %d, body=%s", rec.Code, http.StatusServiceUnavailable, rec.Body.String())
	}

	var payload struct {
		Error struct {
			Code string `json:"code"`
			Type string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal response failed: %v, body=%s", err, rec.Body.String())
	}
	if payload.Error.Code != "no_healthy_responses_account" {
		t.Fatalf("error.code = %q, want %q", payload.Error.Code, "no_healthy_responses_account")
	}
}

func TestResponsesHandlerThinModePreOutputStreamErrorFailsOver(t *testing.T) {
	t.Parallel()

	store, err := sqlitestore.Open(filepath.Join(t.TempDir(), "router.sqlite"))
	if err != nil {
		t.Fatalf("Open returned error: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	accountRepo := accounts.NewSQLiteRepository(store.DB())
	usageRepo := usage.NewSQLiteRepository(store.DB())
	convRepo := conversations.NewSQLiteRepository(store.DB())
	settingsRepo := settings.NewSQLiteRepository(store.DB())

	if err := accountRepo.Create(accounts.Account{
		ProviderType:      accounts.ProviderOpenAICompatible,
		AccountName:       "primary-flaky",
		AuthMode:          accounts.AuthModeAPIKey,
		BaseURL:           "https://primary.invalid/v1",
		CredentialRef:     "sk-primary",
		Status:            accounts.StatusActive,
		Priority:          200,
		SupportsResponses: true,
	}); err != nil {
		t.Fatalf("create primary account: %v", err)
	}
	if err := accountRepo.Create(accounts.Account{
		ProviderType:      accounts.ProviderOpenAICompatible,
		AccountName:       "backup-healthy",
		AuthMode:          accounts.AuthModeAPIKey,
		BaseURL:           "https://backup.invalid/v1",
		CredentialRef:     "sk-backup",
		Status:            accounts.StatusActive,
		Priority:          100,
		SupportsResponses: true,
	}); err != nil {
		t.Fatalf("create backup account: %v", err)
	}

	var primaryHits, backupHits int
	client := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			switch req.URL.Host {
			case "primary.invalid":
				primaryHits++
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       &failFirstReadCloser{err: errors.New("unexpected EOF before first byte")},
				}, nil
			case "backup.invalid":
				backupHits++
				sse := `data: {"type":"response.completed","response":{"id":"resp_ok","status":"completed"}}` + "\n\ndata: [DONE]\n\n"
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
					Body:       io.NopCloser(strings.NewReader(sse)),
				}, nil
			default:
				return nil, errors.New("unexpected host: " + req.URL.Host)
			}
		}),
	}

	handler := api.NewResponsesHandler(
		accountRepo,
		usageRepo,
		convRepo,
		api.WithResponsesSettings(settingsRepo),
		api.WithResponsesHTTPClient(client),
	)

	req := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewBufferString(`{"model":"gpt-5.4","input":"ping","stream":true}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d, body=%s", rec.Code, http.StatusOK, rec.Body.String())
	}
	if primaryHits == 0 || backupHits == 0 {
		t.Fatalf("expected failover from primary to backup, got primaryHits=%d backupHits=%d", primaryHits, backupHits)
	}
	if !strings.Contains(rec.Body.String(), "resp_ok") {
		t.Fatalf("expected backup SSE payload, got body=%s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "thin_gateway_upstream_error") {
		t.Fatalf("unexpected error frame in response body=%s", rec.Body.String())
	}
}
