package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestPushTokenHandlers_ValidationAndAuth(t *testing.T) {
	// Unauthenticated request must return 401.
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/me/push-tokens", bytes.NewBufferString(`{"platform":"ios","token":"tok","bundle_id":"ai.multica.mobile","environment":"production"}`))
	testHandler.RegisterPushToken(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated POST status = %d, want 401", w.Code)
	}

	w = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodDelete, "/api/me/push-tokens", bytes.NewBufferString(`{"token":"tok"}`))
	testHandler.DeletePushToken(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated DELETE status = %d, want 401", w.Code)
	}

	cases := []struct {
		name string
		body map[string]any
	}{
		{
			name: "invalid platform",
			body: map[string]any{"platform": "android", "token": "tok-1", "bundle_id": "ai.multica.mobile", "environment": "production"},
		},
		{
			name: "empty token",
			body: map[string]any{"platform": "ios", "token": "   ", "bundle_id": "ai.multica.mobile", "environment": "production"},
		},
		{
			name: "empty bundle_id",
			body: map[string]any{"platform": "ios", "token": "tok-1", "bundle_id": "", "environment": "production"},
		},
		{
			name: "invalid environment",
			body: map[string]any{"platform": "ios", "token": "tok-1", "bundle_id": "ai.multica.mobile", "environment": "staging"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			req := newRequest(http.MethodPost, "/api/me/push-tokens", tc.body)
			testHandler.RegisterPushToken(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("%s: status = %d, want 400: %s", tc.name, w.Code, w.Body.String())
			}
		})
	}
}

func TestPushTokenHandlers_UpsertReassignsUserAndDeleteCleansUp(t *testing.T) {
	ctx := context.Background()
	secondUserID := dbfx.User(t, "push-token-second@multica.ai", "Second Push User")
	secondUserUUID := util.MustParseUUID(secondUserID)

	const (
		tokenValue = "test-apns-device-token-abcdef0123456789"
		bundleID   = "ai.multica.mobile.staging"
	)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM user_push_tokens WHERE token = $1`, tokenValue)
	})

	// 1. Register token for primary testUserID in sandbox.
	w := httptest.NewRecorder()
	req := newRequest(http.MethodPost, "/api/me/push-tokens", map[string]any{
		"platform":    "ios",
		"token":       tokenValue,
		"bundle_id":   bundleID,
		"environment": "sandbox",
	})
	testHandler.RegisterPushToken(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("register for user1 status = %d: %s", w.Code, w.Body.String())
	}
	var resp1 pushTokenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp1); err != nil {
		t.Fatalf("decode resp1: %v", err)
	}
	if resp1.UserID != testUserID || resp1.Environment != "sandbox" || resp1.BundleID != bundleID {
		t.Fatalf("unexpected resp1: %+v", resp1)
	}

	// 2. Same physical device logs in as secondUser and upserts -> ownership transfers.
	w = httptest.NewRecorder()
	req = newRequest(http.MethodPost, "/api/me/push-tokens", map[string]any{
		"platform":    "ios",
		"token":       tokenValue,
		"bundle_id":   bundleID,
		"environment": "production",
	})
	req.Header.Set("X-User-ID", secondUserID)
	testHandler.RegisterPushToken(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("upsert for user2 status = %d: %s", w.Code, w.Body.String())
	}
	var resp2 pushTokenResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp2); err != nil {
		t.Fatalf("decode resp2: %v", err)
	}
	if resp2.UserID != secondUserID || resp2.Environment != "production" || resp2.ID != resp1.ID {
		t.Fatalf("expected same row reassigned to user2, got %+v (was %+v)", resp2, resp1)
	}

	user1Tokens, err := testHandler.Queries.ListUserPushTokensByUserID(ctx, util.MustParseUUID(testUserID))
	if err != nil {
		t.Fatalf("ListUserPushTokensByUserID(user1): %v", err)
	}
	for _, tok := range user1Tokens {
		if tok.Token == tokenValue {
			t.Fatal("user1 still owns device token after user2 upsert")
		}
	}

	// 3. user1 cannot delete user2's token.
	w = httptest.NewRecorder()
	req = newRequest(http.MethodDelete, "/api/me/push-tokens", map[string]any{
		"token":     tokenValue,
		"bundle_id": bundleID,
	})
	testHandler.DeletePushToken(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("cross-user delete status = %d, want 204", w.Code)
	}
	user2Tokens, err := testHandler.Queries.ListUserPushTokensByUserID(ctx, secondUserUUID)
	if err != nil {
		t.Fatalf("ListUserPushTokensByUserID(user2): %v", err)
	}
	if len(user2Tokens) != 1 {
		t.Fatalf("user2 token count = %d, want 1", len(user2Tokens))
	}

	// 4. user2 deletes its own token.
	w = httptest.NewRecorder()
	req = newRequest(http.MethodDelete, "/api/me/push-tokens", map[string]any{
		"token":     tokenValue,
		"bundle_id": bundleID,
	})
	req.Header.Set("X-User-ID", secondUserID)
	testHandler.DeletePushToken(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("owner delete status = %d, want 204", w.Code)
	}
	user2Tokens, err = testHandler.Queries.ListUserPushTokensByUserID(ctx, secondUserUUID)
	if err != nil {
		t.Fatalf("ListUserPushTokensByUserID(user2 after delete): %v", err)
	}
	if len(user2Tokens) != 0 {
		t.Fatalf("expected 0 tokens after delete, got %d", len(user2Tokens))
	}

	// Verify DeleteUserPushTokenByUserAndToken supports empty bundle_id fallback as well.
	if _, err := testHandler.Queries.UpsertUserPushToken(ctx, db.UpsertUserPushTokenParams{
		UserID:      secondUserUUID,
		Platform:    "ios",
		Token:       tokenValue,
		BundleID:    bundleID,
		Environment: "sandbox",
	}); err != nil {
		t.Fatalf("re-insert token: %v", err)
	}
	w = httptest.NewRecorder()
	req = newRequest(http.MethodDelete, "/api/me/push-tokens", map[string]any{"token": tokenValue})
	req.Header.Set("X-User-ID", secondUserID)
	testHandler.DeletePushToken(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("delete without bundle_id status = %d, want 204", w.Code)
	}
	user2Tokens, err = testHandler.Queries.ListUserPushTokensByUserID(ctx, secondUserUUID)
	if err != nil {
		t.Fatalf("ListUserPushTokensByUserID(user2 final): %v", err)
	}
	if len(user2Tokens) != 0 {
		t.Fatalf("expected 0 tokens after delete without bundle_id, got %d", len(user2Tokens))
	}
}
