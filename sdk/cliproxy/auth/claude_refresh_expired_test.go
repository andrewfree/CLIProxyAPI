package auth

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

// anthropicRefreshTokenExpired is the error the Claude executor returned on
// Will on 2026-12-01 after Anthropic rejected an expired refresh grant.
const anthropicRefreshTokenExpired = `token refresh failed after 3 attempts: token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Refresh token expired"}`

func TestClaudeRefreshFailureClassification(t *testing.T) {
	claude := &Auth{ID: "claude-a.json", Provider: "claude"}
	cases := []struct {
		name      string
		err       error
		terminal  bool
		code      string
		retryable bool
	}{
		{"anthropic expired grant", errors.New(anthropicRefreshTokenExpired), true, "refresh_token_expired", false},
		{"expired grant in canonical form", errors.New(`{"error":"refresh_token_expired"}`), true, "refresh_token_expired", false},
		{"other invalid grant stays retryable", errors.New(`token refresh failed with status 400: {"error": "invalid_grant", "error_description": "Invalid refresh token"}`), false, "invalid_grant", true},
		{"rate limited refresh", errors.New(`token refresh failed with status 429: {"error": "rate_limited", "error_description": "Too many requests"}`), false, "refresh_failed", true},
		{"server error", errors.New("token refresh failed with status 503: service unavailable"), false, "refresh_failed", true},
		{"transport error", errors.New("Post \"https://console.anthropic.com/v1/oauth/token\": dial tcp: i/o timeout"), false, "refresh_failed", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isTerminalRefreshError(claude, tc.err); got != tc.terminal {
				t.Fatalf("isTerminalRefreshError = %v, want %v", got, tc.terminal)
			}
			sanitized := sanitizeRenewalError(claude, tc.err)
			if sanitized.Code != tc.code || sanitized.Retryable != tc.retryable {
				t.Fatalf("sanitizeRenewalError = code %q retryable %v, want %q %v", sanitized.Code, sanitized.Retryable, tc.code, tc.retryable)
			}
		})
	}
}

func TestManager_ClaudeExpiredRefreshTokenRequiresSignInBeforeAccessExpiry(t *testing.T) {
	ctx := WithSkipPersist(context.Background())
	model := "claude-opus-5-5"
	now := time.Now().UTC()
	accessExpiry := now.Add(4 * time.Hour).Truncate(time.Second)

	expiredGrant := &Auth{
		ID:       "aa-claude-expired.json",
		FileName: "aa-claude-expired.json",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":          "claude",
			"email":         "expired@example.com",
			"access_token":  "valid-access-token",
			"refresh_token": "expired-refresh-token",
			"expired":       accessExpiry.Format(time.RFC3339),
		},
	}
	healthy := &Auth{
		ID:       "bb-claude-healthy.json",
		FileName: "bb-claude-healthy.json",
		Provider: "claude",
		Status:   StatusActive,
		Metadata: map[string]any{
			"type":          "claude",
			"email":         "healthy@example.com",
			"access_token":  "healthy-access-token",
			"refresh_token": "healthy-refresh-token",
			"expired":       now.Add(8 * time.Hour).Format(time.RFC3339),
		},
	}
	executor := &unauthorizedRefreshExecutor{id: "claude", refreshErr: errors.New(anthropicRefreshTokenExpired)}
	m := NewManager(nil, &FillFirstSelector{}, nil)
	m.RegisterExecutor(executor)
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(expiredGrant.ID, "claude", []*registry.ModelInfo{{ID: model}})
	reg.RegisterClient(healthy.ID, "claude", []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() {
		reg.UnregisterClient(expiredGrant.ID)
		reg.UnregisterClient(healthy.ID)
	})
	for _, auth := range []*Auth{expiredGrant, healthy} {
		if _, errRegister := m.Register(ctx, auth); errRegister != nil {
			t.Fatalf("register %s: %v", auth.ID, errRegister)
		}
	}

	// The first rejected renewal flags sign-in while the access token still serves.
	m.refreshAuth(ctx, expiredGrant.ID)
	if got := executor.RefreshCalls(); got != 1 {
		t.Fatalf("RefreshCalls = %d, want 1", got)
	}
	flagged, _ := m.GetByID(expiredGrant.ID)
	if flagged.Unavailable || flagged.Status != StatusActive {
		t.Fatalf("unexpired access token should keep serving, got status=%s unavailable=%v", flagged.Status, flagged.Unavailable)
	}
	if !flagged.RequiresSignIn || flagged.RenewalStateAt(now) != RenewalStateSignInRequired {
		t.Fatalf("RequiresSignIn=%v RenewalState=%q, want true/%q", flagged.RequiresSignIn, flagged.RenewalStateAt(now), RenewalStateSignInRequired)
	}
	if flagged.RefreshError == nil || flagged.RefreshError.Code != "refresh_token_expired" || flagged.RefreshError.HTTPStatus != http.StatusBadRequest {
		t.Fatalf("RefreshError = %+v, want code refresh_token_expired with HTTP 400", flagged.RefreshError)
	}
	if flagged.NextRefreshAfter.Before(accessExpiry.Add(-time.Minute)) {
		t.Fatalf("NextRefreshAfter = %v, want deferred to access expiry %v", flagged.NextRefreshAfter, accessExpiry)
	}

	// The rejected grant is not retried before the access token expires.
	m.refreshAuth(ctx, expiredGrant.ID)
	if got := executor.RefreshCalls(); got != 1 {
		t.Fatalf("unchanged rejected grant refreshed %d times, want 1", got)
	}
	resp, errExecute := m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExecute != nil || string(resp.Payload) != expiredGrant.ID+":valid-access-token" {
		t.Fatalf("Execute = %q, %v; want the flagged credential to keep serving", resp.Payload, errExecute)
	}

	// At access expiry the credential leaves routing without another upstream refresh.
	m.mu.Lock()
	if current := m.auths[expiredGrant.ID]; current != nil {
		current.Metadata["expired"] = now.Add(-time.Minute).Format(time.RFC3339)
		m.scheduler.upsertAuth(current.Clone())
	}
	m.mu.Unlock()
	m.refreshAuth(ctx, expiredGrant.ID)
	if got := executor.RefreshCalls(); got != 1 {
		t.Fatalf("expiry transition refreshed the rejected grant again (%d calls)", got)
	}
	expired, _ := m.GetByID(expiredGrant.ID)
	if !expired.Unavailable || !expired.RequiresSignIn || expired.RenewalStateAt(now) != RenewalStateExpiredSignInRequired {
		t.Fatalf("at expiry got unavailable=%v requires_sign_in=%v state=%q, want unavailable expired_sign_in_required",
			expired.Unavailable, expired.RequiresSignIn, expired.RenewalStateAt(now))
	}
	resp, errExecute = m.Execute(ctx, []string{"claude"}, cliproxyexecutor.Request{Model: model}, cliproxyexecutor.Options{})
	if errExecute != nil || string(resp.Payload) != healthy.ID+":healthy-access-token" {
		t.Fatalf("Execute after expiry = %q, %v; want the healthy credential", resp.Payload, errExecute)
	}

	// A fresh login clears the sign-in state.
	relogged := expired.Clone()
	relogged.Metadata["access_token"] = "relogged-access-token"
	relogged.Metadata["refresh_token"] = "relogged-refresh-token"
	relogged.Metadata["expired"] = now.Add(8 * time.Hour).Format(time.RFC3339)
	if _, errUpdate := m.Update(ctx, relogged); errUpdate != nil {
		t.Fatalf("Update relogged credential: %v", errUpdate)
	}
	afterLogin, _ := m.GetByID(expiredGrant.ID)
	if afterLogin.RequiresSignIn || afterLogin.RefreshError != nil || afterLogin.RenewalStateAt(now) != RenewalStateAwaitingFirstRenewal {
		t.Fatalf("after login RequiresSignIn=%v RefreshError=%+v state=%q, want cleared and awaiting_first_renewal",
			afterLogin.RequiresSignIn, afterLogin.RefreshError, afterLogin.RenewalStateAt(now))
	}
}
