package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/push"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func generateTestAPNSPEM(t *testing.T) []byte {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal PKCS8 key: %v", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
}

func TestPushTokenRoutes_EndToEnd(t *testing.T) {
	const tok = "router-e2e-push-token-0123456789"
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM user_push_tokens WHERE token = $1`, tok)
	})

	// Unauthenticated request rejected by router auth middleware.
	unauthReq, _ := http.NewRequest(http.MethodPost, testServer.URL+"/api/me/push-tokens", bytes.NewBufferString(`{"platform":"ios","token":"`+tok+`","bundle_id":"ai.multica.mobile","environment":"production"}`))
	unauthResp, err := http.DefaultClient.Do(unauthReq)
	if err != nil {
		t.Fatalf("unauth request failed: %v", err)
	}
	unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauth status = %d, want 401", unauthResp.StatusCode)
	}

	// Authenticated POST registers token.
	resp := authRequest(t, http.MethodPost, "/api/me/push-tokens", map[string]any{
		"platform":    "ios",
		"token":       tok,
		"bundle_id":   "ai.multica.mobile",
		"environment": "production",
	})
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/me/push-tokens status = %d, want 200", resp.StatusCode)
	}

	// Authenticated DELETE removes token.
	delResp := authRequest(t, http.MethodDelete, "/api/me/push-tokens", map[string]any{
		"token":     tok,
		"bundle_id": "ai.multica.mobile",
	})
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /api/me/push-tokens status = %d, want 204", delResp.StatusCode)
	}
}

func TestPushListeners_InboxAndChatDoneWithMuteAndChannelFilter(t *testing.T) {
	ctx := context.Background()
	queries := db.New(testPool)

	recipientID := createNotificationMember(t, fmt.Sprintf("push-listener-user-%d@multica.ai", time.Now().UnixNano()))
	wsUUID := util.MustParseUUID(testWorkspaceID)
	recipientUUID := util.MustParseUUID(recipientID)

	const (
		liveToken  = "listener-live-token-111"
		staleToken = "listener-stale-token-222"
	)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM user_push_tokens WHERE user_id = $1`, recipientID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM notification_preference WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, recipientID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM inbox_item WHERE workspace_id = $1 AND recipient_id = $2`, testWorkspaceID, recipientID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM member WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, recipientID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM "user" WHERE id = $1`, recipientID)
	})

	if _, err := queries.UpsertUserPushToken(ctx, db.UpsertUserPushTokenParams{
		UserID:      recipientUUID,
		Platform:    "ios",
		Token:       liveToken,
		BundleID:    "ai.multica.mobile.staging",
		Environment: "sandbox",
	}); err != nil {
		t.Fatalf("insert live token: %v", err)
	}
	if _, err := queries.UpsertUserPushToken(ctx, db.UpsertUserPushTokenParams{
		UserID:      recipientUUID,
		Platform:    "ios",
		Token:       staleToken,
		BundleID:    "ai.multica.mobile",
		Environment: "production",
	}); err != nil {
		t.Fatalf("insert stale token: %v", err)
	}

	type capturedAPNs struct {
		path    string
		topic   string
		payload map[string]any
	}
	var (
		mu       sync.Mutex
		captured []capturedAPNs
		notifyCh = make(chan struct{}, 10)
	)

	apnsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		_ = json.NewDecoder(r.Body).Decode(&payload)
		if r.URL.Path == "/3/device/"+staleToken {
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(`{"reason":"Unregistered"}`))
			notifyCh <- struct{}{}
			return
		}
		mu.Lock()
		captured = append(captured, capturedAPNs{
			path:    r.URL.Path,
			topic:   r.Header.Get("apns-topic"),
			payload: payload,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		notifyCh <- struct{}{}
	}))
	apnsSrv.EnableHTTP2 = true
	apnsSrv.StartTLS()
	defer apnsSrv.Close()

	apnsClient, err := push.NewAPNSClient(push.APNSConfig{
		KeyID:          "KEY123",
		TeamID:         "TEAM123",
		KeyPEM:         generateTestAPNSPEM(t),
		HTTPClient:     apnsSrv.Client(),
		ProdBaseURL:    apnsSrv.URL,
		SandboxBaseURL: apnsSrv.URL,
	})
	if err != nil {
		t.Fatalf("NewAPNSClient: %v", err)
	}

	dispatcher := push.NewDispatcher(queries, apnsClient, nil)
	workerCtx, workerCancel := context.WithCancel(context.Background())
	dispatcher.Start(workerCtx)
	defer func() {
		workerCancel()
		dispatcher.WaitWithTimeout(3 * time.Second)
	}()

	bus := events.New()
	registerPushListeners(bus, dispatcher)

	// Seed an issue and one unread inbox item so badge count > 0 and title has prefix.
	issueID := createTestIssue(t, testWorkspaceID, recipientID)
	t.Cleanup(func() {
		cleanupInboxForIssue(t, issueID)
		cleanupTestIssue(t, issueID)
	})
	var issueNumber int32
	if err := testPool.QueryRow(ctx, `UPDATE issue SET title = '界面文字支持动态字体' WHERE id = $1 RETURNING number`, issueID).Scan(&issueNumber); err != nil {
		t.Fatalf("update test issue title: %v", err)
	}
	var wsPrefix string
	if err := testPool.QueryRow(ctx, `SELECT issue_prefix FROM workspace WHERE id = $1`, testWorkspaceID).Scan(&wsPrefix); err != nil {
		t.Fatalf("select workspace issue_prefix: %v", err)
	}
	wantTitle := fmt.Sprintf("%s-%d 界面文字支持动态字体", wsPrefix, issueNumber)

	// Seed a non-system comment for label-question & blocked summaries.
	commentUUID := dbid.NewV7()
	if _, err := testPool.Exec(ctx, `
		INSERT INTO comment (id, issue_id, workspace_id, author_type, author_id, content, type)
		VALUES ($1, $2, $3, 'agent', $4, '**请确认方案**：选 A 还是 B？', 'comment')
	`, commentUUID, issueID, testWorkspaceID, recipientID); err != nil {
		t.Fatalf("insert test comment: %v", err)
	}
	commentID := util.UUIDToString(commentUUID)

	inboxItem, err := queries.CreateInboxItem(ctx, db.CreateInboxItemParams{
		WorkspaceID:   wsUUID,
		RecipientType: "member",
		RecipientID:   recipientUUID,
		Type:          "mentioned",
		Severity:      "info",
		IssueID:       util.MustParseUUID(issueID),
		Title:         "Alice mentioned you",
		Body:          pgtype.Text{String: "Please check this issue", Valid: true},
		Details:       []byte(fmt.Sprintf(`{"comment_id":"%s"}`, commentID)),
	})
	if err != nil {
		t.Fatalf("CreateInboxItem: %v", err)
	}

	// 1. Publish allowlisted mentioned inbox:new -> hits both tokens, deletes staleToken (410), delivers to liveToken.
	bus.Publish(events.Event{
		Type:        protocol.EventInboxNew,
		WorkspaceID: testWorkspaceID,
		Payload: map[string]any{
			"item": map[string]any{
				"id":             util.UUIDToString(inboxItem.ID),
				"workspace_id":   testWorkspaceID,
				"recipient_type": "member",
				"recipient_id":   recipientID,
				"type":           "mentioned",
				"issue_id":       issueID,
				"title":          "Alice mentioned you",
				"body":           util.TextToPtr(pgtype.Text{String: "Please check this issue", Valid: true}),
				"details":        json.RawMessage(fmt.Sprintf(`{"comment_id":"%s"}`, commentID)),
			},
		},
	})

	for i := 0; i < 2; i++ {
		select {
		case <-notifyCh:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for APNs delivery %d", i+1)
		}
	}

	mu.Lock()
	if len(captured) != 1 {
		mu.Unlock()
		t.Fatalf("captured = %d, want 1", len(captured))
	}
	inboxReq := captured[0]
	mu.Unlock()

	if inboxReq.path != "/3/device/"+liveToken || inboxReq.topic != "ai.multica.mobile.staging" {
		t.Fatalf("unexpected APNs target: path=%q topic=%q", inboxReq.path, inboxReq.topic)
	}
	if inboxReq.payload["type"] != "inbox" || inboxReq.payload["workspace_slug"] != integrationTestWorkspaceSlug ||
		inboxReq.payload["inbox_item_id"] != util.UUIDToString(inboxItem.ID) ||
		inboxReq.payload["issue_id"] != issueID || inboxReq.payload["comment_id"] != commentID {
		t.Fatalf("unexpected inbox APNs payload: %+v", inboxReq.payload)
	}
	bodyDict, ok := inboxReq.payload["body"].(map[string]any)
	if !ok || bodyDict["type"] != "inbox" || bodyDict["issue_id"] != issueID || bodyDict["comment_id"] != commentID {
		t.Fatalf("missing expo body dict in APNs payload: %+v", inboxReq.payload)
	}
	apsAlert := inboxReq.payload["aps"].(map[string]any)["alert"].(map[string]any)
	if apsAlert["title"] != wantTitle {
		t.Fatalf("alert.title = %q, want %q", apsAlert["title"], wantTitle)
	}
	if apsAlert["body"] != "提到了你：Please check this issue" {
		t.Fatalf("alert.body = %q, want mentioned Chinese summary", apsAlert["body"])
	}

	// Wait briefly for DeleteUserPushTokenByToken to settle after 410.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		toks, err := queries.ListUserPushTokensByUserID(ctx, recipientUUID)
		if err == nil && len(toks) == 1 && toks[0].Token == liveToken {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	toks, err := queries.ListUserPushTokensByUserID(ctx, recipientUUID)
	if err != nil {
		t.Fatalf("ListUserPushTokensByUserID: %v", err)
	}
	if len(toks) != 1 || toks[0].Token != liveToken {
		t.Fatalf("expected stale token deleted leaving only liveToken, got %+v", toks)
	}

	// 2. Noise events (chat:done, routine status_changed, plain new_comment, non-matching label) must NOT trigger APNs.
	bus.Publish(events.Event{
		Type:               protocol.EventChatDone,
		WorkspaceID:        testWorkspaceID,
		ChatSessionID:      "33333333-3333-3333-3333-333333333333",
		ChatSessionOwnerID: recipientID,
		TaskID:             "44444444-4444-4444-4444-444444444444",
		Payload: protocol.ChatDonePayload{
			ChatSessionID: "33333333-3333-3333-3333-333333333333",
			TaskID:        "44444444-4444-4444-4444-444444444444",
			Content:       "Should be suppressed",
		},
	})
	bus.Publish(events.Event{
		Type:        protocol.EventInboxNew,
		WorkspaceID: testWorkspaceID,
		Payload: map[string]any{
			"item": map[string]any{
				"id":             util.UUIDToString(inboxItem.ID),
				"workspace_id":   testWorkspaceID,
				"recipient_type": "member",
				"recipient_id":   recipientID,
				"type":           "status_changed",
				"issue_id":       issueID,
				"details":        json.RawMessage(`{"from":"todo","to":"in_progress"}`),
			},
		},
	})
	bus.Publish(events.Event{
		Type:        protocol.EventInboxNew,
		WorkspaceID: testWorkspaceID,
		Payload: map[string]any{
			"item": map[string]any{
				"id":             util.UUIDToString(inboxItem.ID),
				"workspace_id":   testWorkspaceID,
				"recipient_type": "member",
				"recipient_id":   recipientID,
				"type":           "new_comment",
				"issue_id":       issueID,
				"body":           "normal comment",
			},
		},
	})
	bus.Publish(events.Event{
		Type:        protocol.EventIssueLabelsChanged,
		WorkspaceID: testWorkspaceID,
		ActorType:   "member",
		ActorID:     recipientID,
		Payload: map[string]any{
			"issue_id":         issueID,
			"added_label_name": "bug",
		},
	})

	select {
	case <-notifyCh:
		t.Fatal("received unexpected APNs notification for filtered noise event")
	case <-time.After(200 * time.Millisecond):
	}

	// 3. Adding "等我回答" label (even by the recipient's own account) MUST trigger APNs with latest comment summary + comment_id.
	bus.Publish(events.Event{
		Type:        protocol.EventIssueLabelsChanged,
		WorkspaceID: testWorkspaceID,
		ActorType:   "member",
		ActorID:     recipientID,
		Payload: map[string]any{
			"issue_id":         issueID,
			"added_label_name": "等我回答",
		},
	})

	select {
	case <-notifyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for 等我回答 APNs delivery")
	}

	mu.Lock()
	if len(captured) != 2 {
		mu.Unlock()
		t.Fatalf("captured = %d, want 2", len(captured))
	}
	labelReq := captured[1]
	mu.Unlock()

	if labelReq.payload["type"] != "inbox" || labelReq.payload["issue_id"] != issueID || labelReq.payload["comment_id"] != commentID {
		t.Fatalf("unexpected label question payload: %+v", labelReq.payload)
	}
	labelAlert := labelReq.payload["aps"].(map[string]any)["alert"].(map[string]any)
	if labelAlert["title"] != wantTitle {
		t.Fatalf("label alert.title = %q, want %q", labelAlert["title"], wantTitle)
	}
	if labelAlert["body"] != "有问题等你回答：请确认方案：选 A 还是 B？" {
		t.Fatalf("label alert.body = %q, unexpected", labelAlert["body"])
	}

	// 4. Verify projectOutbound strips internal-only push keys before WS broadcast.
	projectedInbox := projectOutbound(protocol.EventInboxNew, map[string]any{
		"item":                 map[string]any{"id": "1"},
		"push_action_required": true,
	}).(map[string]any)
	if _, exists := projectedInbox["push_action_required"]; exists {
		t.Fatalf("expected push_action_required stripped from outbound inbox:new")
	}
	projectedLabel := projectOutbound(protocol.EventIssueLabelsChanged, map[string]any{
		"issue_id":         issueID,
		"added_label_name": "等我回答",
	}).(map[string]any)
	if _, exists := projectedLabel["added_label_name"]; exists {
		t.Fatalf("expected added_label_name stripped from outbound issue_labels:changed")
	}

	// 5. Mute system_notifications -> allowlisted events (including 等我回答) send 0 APNs.
	if _, err := queries.UpsertNotificationPreference(ctx, db.UpsertNotificationPreferenceParams{
		WorkspaceID: wsUUID,
		UserID:      recipientUUID,
		Preferences: []byte(`{"system_notifications":"muted"}`),
	}); err != nil {
		t.Fatalf("mute system_notifications: %v", err)
	}

	bus.Publish(events.Event{
		Type:        protocol.EventInboxNew,
		WorkspaceID: testWorkspaceID,
		Payload: map[string]any{
			"item": map[string]any{
				"id":             util.UUIDToString(inboxItem.ID),
				"workspace_id":   testWorkspaceID,
				"recipient_type": "member",
				"recipient_id":   recipientID,
				"type":           "mentioned",
				"issue_id":       issueID,
				"title":          "Should be muted",
			},
		},
	})
	bus.Publish(events.Event{
		Type:        protocol.EventIssueLabelsChanged,
		WorkspaceID: testWorkspaceID,
		ActorType:   "member",
		ActorID:     recipientID,
		Payload: map[string]any{
			"issue_id":         issueID,
			"added_label_name": "等我回答",
		},
	})

	select {
	case <-notifyCh:
		t.Fatal("received unexpected APNs notification while system_notifications=muted")
	case <-time.After(250 * time.Millisecond):
	}
}
