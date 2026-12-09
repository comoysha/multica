package push

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func generateTestP8Key(t *testing.T) (*ecdsa.PrivateKey, []byte) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate ECDSA P-256 key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal PKCS8 key: %v", err)
	}
	pemBytes := pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: der,
	})
	return priv, pemBytes
}

func TestNewAPNSClientFromEnv_DegradesToNoopWhenUnconfigured(t *testing.T) {
	t.Setenv("MULTICA_APNS_KEY_ID", "")
	t.Setenv("MULTICA_APNS_TEAM_ID", "")
	t.Setenv("MULTICA_APNS_KEY_PATH", "")

	sender, err := NewAPNSClientFromEnv()
	if err != nil {
		t.Fatalf("expected nil error when unconfigured, got %v", err)
	}
	if sender.Enabled() {
		t.Fatal("expected Noop sender when unconfigured")
	}
	if err := sender.Send(context.Background(), Target{Token: "abc", BundleID: "com.test", Environment: "sandbox"}, Message{Title: "Hi"}); err != nil {
		t.Fatalf("Noop send returned error: %v", err)
	}
}

func TestNewAPNSClientFromEnv_PartialConfigReturnsNoopWithError(t *testing.T) {
	t.Setenv("MULTICA_APNS_KEY_ID", "KEY123")
	t.Setenv("MULTICA_APNS_TEAM_ID", "")
	t.Setenv("MULTICA_APNS_KEY_PATH", "")

	sender, err := NewAPNSClientFromEnv()
	if err == nil {
		t.Fatal("expected error for partial config")
	}
	if sender.Enabled() {
		t.Fatal("expected disabled sender on partial config")
	}
}

func TestAPNSClient_JWTCachingAndRefreshOverHTTP2(t *testing.T) {
	priv, pemBytes := generateTestP8Key(t)

	var (
		mu          sync.Mutex
		authHeaders []string
		topics      []string
		protos      []int
		paths       []string
	)
	prodSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		authHeaders = append(authHeaders, r.Header.Get("authorization"))
		topics = append(topics, r.Header.Get("apns-topic"))
		protos = append(protos, r.ProtoMajor)
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	prodSrv.EnableHTTP2 = true
	prodSrv.StartTLS()
	defer prodSrv.Close()

	var sandboxHits int
	sandboxSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sandboxHits++
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	sandboxSrv.EnableHTTP2 = true
	sandboxSrv.StartTLS()
	defer sandboxSrv.Close()

	now := time.Date(2026, 12, 10, 1, 0, 0, 0, time.UTC)
	client, err := NewAPNSClient(APNSConfig{
		KeyID:          "KEYID12345",
		TeamID:         "TEAMID6789",
		KeyPEM:         pemBytes,
		HTTPClient:     prodSrv.Client(),
		ProdBaseURL:    prodSrv.URL,
		SandboxBaseURL: sandboxSrv.URL,
		TokenTTL:       50 * time.Minute,
		Now:            func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("NewAPNSClient: %v", err)
	}

	badge := 3
	msg := Message{
		Title: "Issue assigned",
		Body:  "MU-590 assigned to you",
		Badge: &badge,
		Data: map[string]any{
			"type":           "inbox",
			"workspace_slug": "acme",
			"issue_id":       "issue-1",
			"inbox_item_id":  "item-1",
		},
	}

	if err := client.Send(context.Background(), Target{
		Token:       "deadbeef01",
		BundleID:    "ai.multica.mobile",
		Environment: "production",
	}, msg); err != nil {
		t.Fatalf("first Send: %v", err)
	}

	// Within 50m: cached JWT must be reused.
	now = now.Add(49 * time.Minute)
	if err := client.Send(context.Background(), Target{
		Token:       "deadbeef02",
		BundleID:    "ai.multica.mobile",
		Environment: "production",
	}, msg); err != nil {
		t.Fatalf("second Send: %v", err)
	}

	// Past 50m: JWT must rotate.
	now = now.Add(2 * time.Minute)
	if err := client.Send(context.Background(), Target{
		Token:       "deadbeef03",
		BundleID:    "ai.multica.mobile",
		Environment: "production",
	}, msg); err != nil {
		t.Fatalf("third Send: %v", err)
	}

	// Sandbox environment must route to sandbox endpoint.
	client.httpClient = sandboxSrv.Client()
	if err := client.Send(context.Background(), Target{
		Token:       "sandboxtok",
		BundleID:    "ai.multica.mobile.staging",
		Environment: "sandbox",
	}, msg); err != nil {
		t.Fatalf("sandbox Send: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(authHeaders) != 3 {
		t.Fatalf("prod requests = %d, want 3", len(authHeaders))
	}
	if sandboxHits != 1 {
		t.Fatalf("sandbox hits = %d, want 1", sandboxHits)
	}
	for i, proto := range protos {
		if proto != 2 {
			t.Fatalf("request %d used HTTP/%d, want HTTP/2", i, proto)
		}
	}
	if topics[0] != "ai.multica.mobile" || paths[0] != "/3/device/deadbeef01" {
		t.Fatalf("unexpected headers/path: topic=%q path=%q", topics[0], paths[0])
	}
	if authHeaders[0] != authHeaders[1] {
		t.Fatal("expected cached JWT to be reused within 50m")
	}
	if authHeaders[2] == authHeaders[0] {
		t.Fatal("expected JWT to refresh after 50m")
	}

	// Verify ES256 signature and claims on the signed JWT.
	rawJWT := authHeaders[0][len("bearer "):]
	parsed, err := jwt.Parse(rawJWT, func(token *jwt.Token) (any, error) {
		if token.Method != jwt.SigningMethodES256 {
			t.Fatalf("alg = %v, want ES256", token.Header["alg"])
		}
		if token.Header["kid"] != "KEYID12345" {
			t.Fatalf("kid = %v, want KEYID12345", token.Header["kid"])
		}
		return &priv.PublicKey, nil
	})
	if err != nil || !parsed.Valid {
		t.Fatalf("JWT verification failed: err=%v valid=%v", err, parsed != nil && parsed.Valid)
	}
	claims := parsed.Claims.(jwt.MapClaims)
	if claims["iss"] != "TEAMID6789" {
		t.Fatalf("iss = %v, want TEAMID6789", claims["iss"])
	}
}

func TestAPNSClient_InvalidTokenErrors(t *testing.T) {
	_, pemBytes := generateTestP8Key(t)

	cases := []struct {
		name        string
		status      int
		body        string
		wantInvalid bool
	}{
		{name: "410 Unregistered", status: http.StatusGone, body: `{"reason":"Unregistered"}`, wantInvalid: true},
		{name: "400 BadDeviceToken", status: http.StatusBadRequest, body: `{"reason":"BadDeviceToken"}`, wantInvalid: true},
		{name: "400 PayloadTooLarge", status: http.StatusBadRequest, body: `{"reason":"PayloadTooLarge"}`, wantInvalid: false},
		{name: "500 InternalServerError", status: http.StatusInternalServerError, body: `{"reason":"InternalServerError"}`, wantInvalid: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotBody []byte
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotBody, _ = io.ReadAll(r.Body)
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			srv.EnableHTTP2 = true
			srv.StartTLS()
			defer srv.Close()

			client, err := NewAPNSClient(APNSConfig{
				KeyID:          "KEY123",
				TeamID:         "TEAM123",
				KeyPEM:         pemBytes,
				HTTPClient:     srv.Client(),
				SandboxBaseURL: srv.URL,
			})
			if err != nil {
				t.Fatalf("NewAPNSClient: %v", err)
			}

			err = client.Send(context.Background(), Target{
				Token:       "tok-1",
				BundleID:    "ai.multica.mobile",
				Environment: "sandbox",
			}, Message{Title: "Hello", Body: "World"})
			if err == nil {
				t.Fatal("expected non-nil error")
			}
			if errors.Is(err, ErrInvalidToken) != tc.wantInvalid {
				t.Fatalf("errors.Is(ErrInvalidToken) = %v, want %v (err=%v)", errors.Is(err, ErrInvalidToken), tc.wantInvalid, err)
			}
			var decoded map[string]any
			if unmarshalErr := json.Unmarshal(gotBody, &decoded); unmarshalErr != nil {
				t.Fatalf("invalid sent JSON: %v", unmarshalErr)
			}
		})
	}
}

type fakePushStore struct {
	mu             sync.Mutex
	tokens         map[string][]db.UserPushToken
	deletedTokens  []string
	touchedIDs     []pgtype.UUID
	prefs          map[string]map[string]string
	workspaceSlug  string
	unreadByWS     []db.CountUnreadInboxByWorkspaceRow
	taskOrigin     map[string]db.GetTaskChannelOriginRow
	sessionBinding map[string]db.ChannelChatSessionBinding
	chatSessions   map[string]db.ChatSession
	agents         map[string]db.Agent
}

func (f *fakePushStore) ListUserPushTokensByUserID(_ context.Context, userID pgtype.UUID) ([]db.UserPushToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]db.UserPushToken(nil), f.tokens[util.UUIDToString(userID)]...), nil
}

func (f *fakePushStore) DeleteUserPushTokenByToken(_ context.Context, token string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.deletedTokens = append(f.deletedTokens, token)
	var count int64
	for uid, list := range f.tokens {
		kept := list[:0]
		for _, item := range list {
			if item.Token == token {
				count++
				continue
			}
			kept = append(kept, item)
		}
		f.tokens[uid] = kept
	}
	return count, nil
}

func (f *fakePushStore) TouchUserPushTokenLastUsed(_ context.Context, id pgtype.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.touchedIDs = append(f.touchedIDs, id)
	return nil
}

func (f *fakePushStore) GetNotificationPreference(_ context.Context, arg db.GetNotificationPreferenceParams) (db.NotificationPreference, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := util.UUIDToString(arg.WorkspaceID) + ":" + util.UUIDToString(arg.UserID)
	p, ok := f.prefs[key]
	if !ok {
		return db.NotificationPreference{}, pgx.ErrNoRows
	}
	raw, _ := json.Marshal(p)
	return db.NotificationPreference{Preferences: raw}, nil
}

func (f *fakePushStore) GetWorkspace(_ context.Context, _ pgtype.UUID) (db.Workspace, error) {
	return db.Workspace{Slug: f.workspaceSlug}, nil
}

func (f *fakePushStore) CountUnreadInboxByWorkspace(_ context.Context, _ pgtype.UUID) ([]db.CountUnreadInboxByWorkspaceRow, error) {
	return f.unreadByWS, nil
}

func (f *fakePushStore) GetTaskChannelOrigin(_ context.Context, id pgtype.UUID) (db.GetTaskChannelOriginRow, error) {
	if row, ok := f.taskOrigin[util.UUIDToString(id)]; ok {
		return row, nil
	}
	return db.GetTaskChannelOriginRow{}, pgx.ErrNoRows
}

func (f *fakePushStore) GetChannelChatSessionBindingBySessionAny(_ context.Context, chatSessionID pgtype.UUID) (db.ChannelChatSessionBinding, error) {
	if b, ok := f.sessionBinding[util.UUIDToString(chatSessionID)]; ok {
		return b, nil
	}
	return db.ChannelChatSessionBinding{}, pgx.ErrNoRows
}

func (f *fakePushStore) GetChatSession(_ context.Context, id pgtype.UUID) (db.ChatSession, error) {
	if cs, ok := f.chatSessions[util.UUIDToString(id)]; ok {
		return cs, nil
	}
	return db.ChatSession{}, pgx.ErrNoRows
}

func (f *fakePushStore) GetAgent(_ context.Context, id pgtype.UUID) (db.Agent, error) {
	if a, ok := f.agents[util.UUIDToString(id)]; ok {
		return a, nil
	}
	return db.Agent{}, pgx.ErrNoRows
}

type recordedSend struct {
	target Target
	msg    Message
}

type mockSender struct {
	mu      sync.Mutex
	sends   []recordedSend
	errFunc func(target Target) error
}

func (m *mockSender) Enabled() bool { return true }

func (m *mockSender) Send(_ context.Context, target Target, msg Message) error {
	m.mu.Lock()
	m.sends = append(m.sends, recordedSend{target: target, msg: msg})
	m.mu.Unlock()
	if m.errFunc != nil {
		return m.errFunc(target)
	}
	return nil
}

func TestDispatcher_DeletesTokenOn410AndRespectsMuteAndChannelOrigin(t *testing.T) {
	userID := "11111111-1111-1111-1111-111111111111"
	wsID := "22222222-2222-2222-2222-222222222222"
	sessionID := "33333333-3333-3333-3333-333333333333"
	directTaskID := "44444444-4444-4444-4444-444444444444"
	channelTaskID := "55555555-5555-5555-5555-555555555555"
	agentID := "66666666-6666-6666-6666-666666666666"

	tok1 := db.UserPushToken{
		ID:          util.MustParseUUID("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaa1"),
		UserID:      util.MustParseUUID(userID),
		Platform:    "ios",
		Token:       "stale-token",
		BundleID:    "ai.multica.mobile",
		Environment: "production",
	}
	tok2 := db.UserPushToken{
		ID:          util.MustParseUUID("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaa2"),
		UserID:      util.MustParseUUID(userID),
		Platform:    "ios",
		Token:       "live-token",
		BundleID:    "ai.multica.mobile.staging",
		Environment: "sandbox",
	}

	store := &fakePushStore{
		tokens: map[string][]db.UserPushToken{
			userID: {tok1, tok2},
		},
		prefs:         map[string]map[string]string{},
		workspaceSlug: "team-acme",
		unreadByWS:    []db.CountUnreadInboxByWorkspaceRow{{Count: 4}},
		taskOrigin: map[string]db.GetTaskChannelOriginRow{
			directTaskID:  {ChannelIngested: false},
			channelTaskID: {ChannelIngested: true},
		},
		chatSessions: map[string]db.ChatSession{
			sessionID: {
				ID:      util.MustParseUUID(sessionID),
				AgentID: util.MustParseUUID(agentID),
				Title:   "Debug session",
			},
		},
		agents: map[string]db.Agent{
			agentID: {ID: util.MustParseUUID(agentID), Name: "Code Reviewer"},
		},
	}

	_, pemBytes := generateTestP8Key(t)
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/3/device/stale-token" {
			w.WriteHeader(http.StatusGone)
			_, _ = w.Write([]byte(`{"reason":"Unregistered"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()

	apnsClient, err := NewAPNSClient(APNSConfig{
		KeyID:          "KEY1",
		TeamID:         "TEAM1",
		KeyPEM:         pemBytes,
		HTTPClient:     srv.Client(),
		ProdBaseURL:    srv.URL,
		SandboxBaseURL: srv.URL,
	})
	if err != nil {
		t.Fatalf("NewAPNSClient: %v", err)
	}

	dispatcher := NewDispatcher(store, apnsClient, nil)
	dispatcher.Dispatch(context.Background(), Job{
		Kind:        JobKindInboxNew,
		UserID:      userID,
		WorkspaceID: wsID,
		InboxItemID: "inbox-1",
		IssueID:     "issue-1",
		Title:       "Mentioned you",
		Body:        "Please review PR",
	})

	if len(store.deletedTokens) != 1 || store.deletedTokens[0] != "stale-token" {
		t.Fatalf("deletedTokens = %v, want [stale-token]", store.deletedTokens)
	}
	if len(store.touchedIDs) != 1 || store.touchedIDs[0] != tok2.ID {
		t.Fatalf("touchedIDs = %v, want [tok2.ID]", store.touchedIDs)
	}

	// Switch to mockSender to inspect payloads and filtering directly.
	mock := &mockSender{}
	d2 := NewDispatcher(store, mock, nil)

	// External channel chat:done must be skipped.
	d2.Dispatch(context.Background(), Job{
		Kind:          JobKindChatDone,
		UserID:        userID,
		WorkspaceID:   wsID,
		ChatSessionID: sessionID,
		TaskID:        channelTaskID,
		Body:          "External channel reply",
	})
	if len(mock.sends) != 0 {
		t.Fatalf("expected 0 sends for external channel chat, got %d", len(mock.sends))
	}

	// Direct human chat:done must send to remaining live token.
	d2.Dispatch(context.Background(), Job{
		Kind:          JobKindChatDone,
		UserID:        userID,
		WorkspaceID:   wsID,
		ChatSessionID: sessionID,
		TaskID:        directTaskID,
		Body:          "Direct reply ready",
	})
	if len(mock.sends) != 1 {
		t.Fatalf("expected 1 send for direct chat, got %d", len(mock.sends))
	}
	sent := mock.sends[0]
	if sent.msg.Title != "Code Reviewer" || sent.msg.Body != "Direct reply ready" {
		t.Fatalf("unexpected alert: %+v", sent.msg)
	}
	if sent.msg.Data["type"] != "chat_done" || sent.msg.Data["workspace_slug"] != "team-acme" ||
		sent.msg.Data["chat_session_id"] != sessionID || sent.msg.Data["task_id"] != directTaskID {
		t.Fatalf("unexpected data payload: %+v", sent.msg.Data)
	}

	// Muted system_notifications must suppress both inbox:new and chat:done.
	store.prefs[wsID+":"+userID] = map[string]string{"system_notifications": "muted"}
	d2.Dispatch(context.Background(), Job{
		Kind:        JobKindInboxNew,
		UserID:      userID,
		WorkspaceID: wsID,
		InboxItemID: "inbox-2",
		Title:       "Muted",
	})
	d2.Dispatch(context.Background(), Job{
		Kind:          JobKindChatDone,
		UserID:        userID,
		WorkspaceID:   wsID,
		ChatSessionID: sessionID,
		TaskID:        directTaskID,
		Body:          "Muted reply",
	})
	if len(mock.sends) != 1 {
		t.Fatalf("expected muted events not to send, got %d total sends", len(mock.sends))
	}
}
