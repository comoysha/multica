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

	// Seed one unread inbox item so badge count > 0.
	inboxItem, err := queries.CreateInboxItem(ctx, db.CreateInboxItemParams{
		WorkspaceID:   wsUUID,
		RecipientType: "member",
		RecipientID:   recipientUUID,
		Type:          "mentioned",
		Severity:      "info",
		Title:         "Alice mentioned you",
		Body:          pgtype.Text{String: "Please check this issue", Valid: true},
		Details:       []byte("{}"),
	})
	if err != nil {
		t.Fatalf("CreateInboxItem: %v", err)
	}

	// 1. Publish inbox:new when unmuted -> hits both tokens, deletes staleToken (410), delivers to liveToken.
	bus.Publish(events.Event{
		Type:        protocol.EventInboxNew,
		WorkspaceID: testWorkspaceID,
		Payload: map[string]any{
			"item": map[string]any{
				"id":             util.UUIDToString(inboxItem.ID),
				"workspace_id":   testWorkspaceID,
				"recipient_type": "member",
				"recipient_id":   recipientID,
				"issue_id":       util.UUIDToPtr(pgtype.UUID{}),
				"title":          "Alice mentioned you",
				"body":           util.TextToPtr(pgtype.Text{String: "Please check this issue", Valid: true}),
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
		inboxReq.payload["inbox_item_id"] != util.UUIDToString(inboxItem.ID) {
		t.Fatalf("unexpected inbox APNs payload: %+v", inboxReq.payload)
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

	// 2. Create real chat session + direct task vs channel-ingested task.
	var agentID, runtimeID string
	err = testPool.QueryRow(ctx, `
		INSERT INTO agent_runtime (workspace_id, owner_id, name, runtime_mode, provider, device_info, status)
		VALUES ($1, $2, 'PushTestRuntime', 'local', 'claude', 'test-mac', 'online')
		RETURNING id
	`, testWorkspaceID, recipientID).Scan(&runtimeID)
	if err != nil {
		t.Fatalf("insert runtime: %v", err)
	}
	err = testPool.QueryRow(ctx, `
		INSERT INTO agent (workspace_id, owner_id, name, runtime_mode, runtime_id, visibility)
		VALUES ($1, $2, 'PushTestAgent', 'local', $3, 'workspace')
		RETURNING id
	`, testWorkspaceID, recipientID, runtimeID).Scan(&agentID)
	if err != nil {
		t.Fatalf("insert agent: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM chat_message WHERE chat_session_id IN (SELECT id FROM chat_session WHERE workspace_id = $1 AND creator_id = $2)`, testWorkspaceID, recipientID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent_task_queue WHERE agent_id = $1`, agentID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM chat_session WHERE workspace_id = $1 AND creator_id = $2`, testWorkspaceID, recipientID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent WHERE id = $1`, agentID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM agent_runtime WHERE id = $1`, runtimeID)
	})

	session, err := queries.CreateChatSession(ctx, db.CreateChatSessionParams{
		WorkspaceID: wsUUID,
		AgentID:     util.MustParseUUID(agentID),
		CreatorID:   recipientUUID,
		Title:       "Direct Chat",
	})
	if err != nil {
		t.Fatalf("CreateChatSession: %v", err)
	}
	sessionID := util.UUIDToString(session.ID)

	directTaskID := dbid.NewV7()
	if _, err := testPool.Exec(ctx, `
		INSERT INTO agent_task_queue (id, agent_id, runtime_id, chat_session_id, chat_input_task_id, status)
		VALUES ($1, $2, $3, $4, $1, 'completed')
	`, directTaskID, agentID, runtimeID, session.ID); err != nil {
		t.Fatalf("insert direct task: %v", err)
	}
	if _, err := testPool.Exec(ctx, `
		INSERT INTO chat_message (id, chat_session_id, role, content, task_id, channel_ingested)
		VALUES ($1, $2, 'user', 'hi', $3, false)
	`, dbid.NewV7(), session.ID, directTaskID); err != nil {
		t.Fatalf("insert direct user message: %v", err)
	}

	channelTaskID := dbid.NewV7()
	if _, err := testPool.Exec(ctx, `
		INSERT INTO agent_task_queue (id, agent_id, runtime_id, chat_session_id, chat_input_task_id, status)
		VALUES ($1, $2, $3, $4, $1, 'completed')
	`, channelTaskID, agentID, runtimeID, session.ID); err != nil {
		t.Fatalf("insert channel task: %v", err)
	}
	if _, err := testPool.Exec(ctx, `
		INSERT INTO chat_message (id, chat_session_id, role, content, task_id, channel_ingested)
		VALUES ($1, $2, 'user', 'from slack', $3, true)
	`, dbid.NewV7(), session.ID, channelTaskID); err != nil {
		t.Fatalf("insert channel user message: %v", err)
	}

	// Channel-ingested chat:done must NOT trigger APNs.
	bus.Publish(events.Event{
		Type:               protocol.EventChatDone,
		WorkspaceID:        testWorkspaceID,
		ChatSessionID:      sessionID,
		ChatSessionOwnerID: recipientID,
		TaskID:             util.UUIDToString(channelTaskID),
		Payload: protocol.ChatDonePayload{
			ChatSessionID: sessionID,
			TaskID:        util.UUIDToString(channelTaskID),
			Content:       "Slack reply",
		},
	})

	// Direct human chat:done MUST trigger APNs.
	bus.Publish(events.Event{
		Type:               protocol.EventChatDone,
		WorkspaceID:        testWorkspaceID,
		ChatSessionID:      sessionID,
		ChatSessionOwnerID: recipientID,
		TaskID:             util.UUIDToString(directTaskID),
		Payload: protocol.ChatDonePayload{
			ChatSessionID: sessionID,
			TaskID:        util.UUIDToString(directTaskID),
			Content:       "Your direct answer is ready.",
		},
	})

	select {
	case <-notifyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for chat:done APNs delivery")
	}

	mu.Lock()
	if len(captured) != 2 {
		mu.Unlock()
		t.Fatalf("captured = %d, want 2 (expected channel turn skipped)", len(captured))
	}
	chatReq := captured[1]
	mu.Unlock()

	if chatReq.payload["type"] != "chat_done" || chatReq.payload["workspace_slug"] != integrationTestWorkspaceSlug ||
		chatReq.payload["chat_session_id"] != sessionID || chatReq.payload["task_id"] != util.UUIDToString(directTaskID) {
		t.Fatalf("unexpected chat:done APNs payload: %+v", chatReq.payload)
	}

	// 3. Mute system_notifications -> neither inbox:new nor chat:done sends APNs.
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
				"title":          "Should be muted",
			},
		},
	})
	bus.Publish(events.Event{
		Type:               protocol.EventChatDone,
		WorkspaceID:        testWorkspaceID,
		ChatSessionID:      sessionID,
		ChatSessionOwnerID: recipientID,
		TaskID:             util.UUIDToString(directTaskID),
		Payload: protocol.ChatDonePayload{
			ChatSessionID: sessionID,
			TaskID:        util.UUIDToString(directTaskID),
			Content:       "Muted chat reply",
		},
	})

	select {
	case <-notifyCh:
		t.Fatal("received unexpected APNs notification while system_notifications=muted")
	case <-time.After(250 * time.Millisecond):
	}
}
