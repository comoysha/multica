package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/push"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func publishTestCommentCreated(bus *events.Bus, actorType, actorID, issueID, commentID, content string, notifySelf *bool) {
	payload := map[string]any{
		"comment": handler.CommentResponse{
			ID:         commentID,
			IssueID:    issueID,
			AuthorType: actorType,
			AuthorID:   actorID,
			Content:    content,
			Type:       "comment",
		},
		"issue_title":  "notify_self issue title",
		"issue_status": "todo",
	}
	if notifySelf != nil {
		payload["notify_self"] = *notifySelf
	}
	bus.Publish(events.Event{
		Type:        protocol.EventCommentCreated,
		WorkspaceID: testWorkspaceID,
		ActorType:   actorType,
		ActorID:     actorID,
		Payload:     payload,
	})
}

func TestNotification_CommentNotifySelf_DefaultSuppressedAndOptInDeliversInboxAndAPNs(t *testing.T) {
	ctx := context.Background()
	queries := db.New(testPool)

	authorEmail := fmt.Sprintf("notif-self-author-%d@multica.ai", time.Now().UnixNano())
	authorID := createNotificationMember(t, authorEmail)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM user_push_tokens WHERE user_id = $1`, authorID)
		_, _ = testPool.Exec(context.Background(), `DELETE FROM notification_preference WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, authorID)
		cleanupTestUser(t, authorEmail)
	})

	if _, err := queries.UpsertUserPushToken(ctx, db.UpsertUserPushTokenParams{
		UserID:      util.MustParseUUID(authorID),
		Platform:    "ios",
		Token:       "notify-self-device-token",
		BundleID:    "ai.multica.mobile.staging",
		Environment: "sandbox",
	}); err != nil {
		t.Fatalf("UpsertUserPushToken: %v", err)
	}

	var (
		mu       sync.Mutex
		apnsReqs []map[string]any
		apnsCh   = make(chan struct{}, 4)
	)
	apnsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		apnsReqs = append(apnsReqs, body)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		apnsCh <- struct{}{}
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

	bus := newNotificationBus(t, queries)
	registerPushListeners(bus, dispatcher)

	var inboxEvents []events.Event
	bus.Subscribe(protocol.EventInboxNew, func(e events.Event) {
		inboxEvents = append(inboxEvents, e)
	})

	issueID := createTestIssue(t, testWorkspaceID, authorID)
	t.Cleanup(func() {
		cleanupInboxForIssue(t, issueID)
		cleanupTestIssue(t, issueID)
	})
	// Author is already subscribed and mentions themselves; neither should
	// notify when notify_self is omitted/false, nor duplicate when true.
	addTestSubscriber(t, issueID, "member", authorID, "creator")
	selfMentionBody := fmt.Sprintf("PR merged by [@Self](mention://member/%s)", authorID)

	// 1. Omitted notify_self -> still suppressed.
	publishTestCommentCreated(bus, "member", authorID, issueID, uuid.NewString(), selfMentionBody, nil)
	// 2. Explicit notify_self=false -> still suppressed.
	falseVal := false
	publishTestCommentCreated(bus, "member", authorID, issueID, uuid.NewString(), selfMentionBody, &falseVal)

	if items := inboxItemsForRecipient(t, queries, authorID); len(items) != 0 {
		t.Fatalf("expected 0 inbox items when notify_self omitted/false, got %d", len(items))
	}
	if len(inboxEvents) != 0 {
		t.Fatalf("expected 0 inbox:new events when notify_self omitted/false, got %d", len(inboxEvents))
	}
	select {
	case <-apnsCh:
		t.Fatal("unexpected APNs delivery when notify_self omitted/false")
	case <-time.After(150 * time.Millisecond):
	}

	// 3. notify_self=true -> creates exactly one new_comment inbox item, emits
	// one inbox:new event, and triggers APNs delivery with issue_id deep link.
	trueVal := true
	commentID := uuid.NewString()
	publishTestCommentCreated(bus, "member", authorID, issueID, commentID, selfMentionBody, &trueVal)

	items := inboxItemsForRecipient(t, queries, authorID)
	if len(items) != 1 {
		t.Fatalf("expected 1 inbox item for notify_self=true, got %d", len(items))
	}
	if items[0].Type != "new_comment" {
		t.Fatalf("inbox item type = %q, want new_comment", items[0].Type)
	}
	if items[0].Title != "notify_self issue title" {
		t.Fatalf("inbox item title = %q, want %q", items[0].Title, "notify_self issue title")
	}
	if !items[0].Body.Valid || items[0].Body.String != selfMentionBody {
		t.Fatalf("inbox item body = %+v, want %q", items[0].Body, selfMentionBody)
	}
	if util.UUIDToString(items[0].IssueID) != issueID {
		t.Fatalf("inbox item issue_id = %q, want %q", util.UUIDToString(items[0].IssueID), issueID)
	}
	var details map[string]string
	if err := json.Unmarshal(items[0].Details, &details); err != nil {
		t.Fatalf("unmarshal details: %v", err)
	}
	if details["comment_id"] != commentID {
		t.Fatalf("details[comment_id] = %q, want %q", details["comment_id"], commentID)
	}

	if len(inboxEvents) != 1 {
		t.Fatalf("expected 1 inbox:new event, got %d", len(inboxEvents))
	}

	select {
	case <-apnsCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for APNs delivery for notify_self=true")
	}
	mu.Lock()
	if len(apnsReqs) != 1 {
		mu.Unlock()
		t.Fatalf("APNs requests = %d, want 1", len(apnsReqs))
	}
	apnsPayload := apnsReqs[0]
	mu.Unlock()
	if apnsPayload["type"] != "inbox" || apnsPayload["issue_id"] != issueID ||
		apnsPayload["inbox_item_id"] != util.UUIDToString(items[0].ID) {
		t.Fatalf("unexpected APNs payload: %+v", apnsPayload)
	}

	// 4. system_notifications=muted still creates inbox_item + inbox:new,
	// while APNs dispatcher skips push delivery.
	if _, err := queries.UpsertNotificationPreference(ctx, db.UpsertNotificationPreferenceParams{
		WorkspaceID: util.MustParseUUID(testWorkspaceID),
		UserID:      util.MustParseUUID(authorID),
		Preferences: []byte(`{"system_notifications":"muted"}`),
	}); err != nil {
		t.Fatalf("mute system_notifications: %v", err)
	}
	publishTestCommentCreated(bus, "member", authorID, issueID, uuid.NewString(), "inbox ok, apns muted", &trueVal)
	if items := inboxItemsForRecipient(t, queries, authorID); len(items) != 2 {
		t.Fatalf("expected 2 inbox items when only system_notifications muted, got %d", len(items))
	}
	if len(inboxEvents) != 2 {
		t.Fatalf("expected 2 inbox:new events when only system_notifications muted, got %d", len(inboxEvents))
	}
	select {
	case <-apnsCh:
		t.Fatal("unexpected APNs delivery while system_notifications=muted")
	case <-time.After(150 * time.Millisecond):
	}
}

func TestNotification_CommentNotifySelf_RespectsMuteAndNonMemberGuards(t *testing.T) {
	ctx := context.Background()
	queries := db.New(testPool)

	authorEmail := fmt.Sprintf("notif-self-mute-%d@multica.ai", time.Now().UnixNano())
	authorID := createNotificationMember(t, authorEmail)
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM notification_preference WHERE workspace_id = $1 AND user_id = $2`, testWorkspaceID, authorID)
		cleanupTestUser(t, authorEmail)
	})

	bus := newNotificationBus(t, queries)
	var inboxEvents []events.Event
	bus.Subscribe(protocol.EventInboxNew, func(e events.Event) {
		inboxEvents = append(inboxEvents, e)
	})

	mutedIssueID := createTestIssue(t, testWorkspaceID, authorID)
	t.Cleanup(func() {
		cleanupInboxForIssue(t, mutedIssueID)
		cleanupTestIssue(t, mutedIssueID)
	})

	// 1. Muted "comments" preference suppresses notify_self inbox creation.
	if _, err := queries.UpsertNotificationPreference(ctx, db.UpsertNotificationPreferenceParams{
		WorkspaceID: util.MustParseUUID(testWorkspaceID),
		UserID:      util.MustParseUUID(authorID),
		Preferences: []byte(`{"comments":"muted"}`),
	}); err != nil {
		t.Fatalf("UpsertNotificationPreference: %v", err)
	}

	trueVal := true
	publishTestCommentCreated(bus, "member", authorID, mutedIssueID, uuid.NewString(), "muted comment", &trueVal)

	if items := inboxItemsForRecipient(t, queries, authorID); len(items) != 0 {
		t.Fatalf("expected 0 inbox items when comments muted, got %d", len(items))
	}
	if len(inboxEvents) != 0 {
		t.Fatalf("expected 0 inbox:new events when comments muted, got %d", len(inboxEvents))
	}

	// 2. Non-member actors (agent / system) with notify_self=true must not
	// create inbox rows for the actor, even on an issue with no mute prefs.
	if _, err := queries.UpsertNotificationPreference(ctx, db.UpsertNotificationPreferenceParams{
		WorkspaceID: util.MustParseUUID(testWorkspaceID),
		UserID:      util.MustParseUUID(authorID),
		Preferences: []byte(`{}`),
	}); err != nil {
		t.Fatalf("reset preference: %v", err)
	}

	guardIssueID := createTestIssue(t, testWorkspaceID, authorID)
	t.Cleanup(func() {
		cleanupInboxForIssue(t, guardIssueID)
		cleanupTestIssue(t, guardIssueID)
	})
	addTestSubscriber(t, guardIssueID, "member", authorID, "creator")

	agentID := uuid.NewString()
	// System comment with notify_self=true must skip both subscriber and self notifications.
	publishTestCommentCreated(bus, "system", authorID, guardIssueID, uuid.NewString(), "system comment", &trueVal)
	if items := inboxItemsForRecipient(t, queries, authorID); len(items) != 0 {
		t.Fatalf("expected 0 inbox items for system comment, got %d", len(items))
	}
	if len(inboxEvents) != 0 {
		t.Fatalf("expected 0 inbox:new events for system comment, got %d", len(inboxEvents))
	}

	// Agent comment with notify_self=true must not notify the agent actor
	// (test on an issue without member subscribers).
	agentOnlyIssueID := createTestIssue(t, testWorkspaceID, authorID)
	t.Cleanup(func() {
		cleanupInboxForIssue(t, agentOnlyIssueID)
		cleanupTestIssue(t, agentOnlyIssueID)
	})
	publishTestCommentCreated(bus, "agent", agentID, agentOnlyIssueID, uuid.NewString(), "agent comment", &trueVal)
	if len(inboxEvents) != 0 {
		t.Fatalf("expected 0 inbox:new events for agent comment with no subscribers, got %d", len(inboxEvents))
	}
}
