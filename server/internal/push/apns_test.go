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
	"reflect"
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
	issuePrefix    string
	unreadByWS     []db.CountUnreadInboxByWorkspaceRow
	taskOrigin     map[string]db.GetTaskChannelOriginRow
	sessionBinding map[string]db.ChannelChatSessionBinding
	chatSessions   map[string]db.ChatSession
	agents         map[string]db.Agent
	issues         map[string]db.Issue
	projects       map[string]db.Project
	workflows      map[string]db.IssueWorkflow
	comments       map[string][]db.Comment
	subscribers    map[string][]db.IssueSubscriber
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
	return db.Workspace{Slug: f.workspaceSlug, IssuePrefix: f.issuePrefix}, nil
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

func (f *fakePushStore) GetIssue(_ context.Context, id pgtype.UUID) (db.Issue, error) {
	if issue, ok := f.issues[util.UUIDToString(id)]; ok {
		return issue, nil
	}
	return db.Issue{}, pgx.ErrNoRows
}

func (f *fakePushStore) GetProjectInWorkspace(_ context.Context, arg db.GetProjectInWorkspaceParams) (db.Project, error) {
	if p, ok := f.projects[util.UUIDToString(arg.ID)]; ok && p.WorkspaceID == arg.WorkspaceID {
		return p, nil
	}
	return db.Project{}, pgx.ErrNoRows
}

func (f *fakePushStore) GetIssueWorkflow(_ context.Context, arg db.GetIssueWorkflowParams) (db.IssueWorkflow, error) {
	if wf, ok := f.workflows[util.UUIDToString(arg.ID)]; ok && wf.WorkspaceID == arg.WorkspaceID {
		return wf, nil
	}
	return db.IssueWorkflow{}, pgx.ErrNoRows
}

func (f *fakePushStore) ListCommentsForIssue(_ context.Context, arg db.ListCommentsForIssueParams) ([]db.Comment, error) {
	list := f.comments[util.UUIDToString(arg.IssueID)]
	if arg.Limit > 0 && len(list) > int(arg.Limit) {
		list = list[len(list)-int(arg.Limit):]
	}
	return append([]db.Comment(nil), list...), nil
}

func (f *fakePushStore) ListIssueSubscribers(_ context.Context, issueID pgtype.UUID) ([]db.IssueSubscriber, error) {
	return append([]db.IssueSubscriber(nil), f.subscribers[util.UUIDToString(issueID)]...), nil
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

func TestBuildAPNSPayload_IncludesExpoBodyCopyWithoutRecursion(t *testing.T) {
	badge := 5
	raw, err := buildAPNSPayload(Message{
		Title: "MU-788 界面文字支持动态字体",
		Body:  "等你验收（In Review），请查看改动并决定是否通过",
		Badge: &badge,
		Data: map[string]any{
			"type":           "inbox",
			"workspace_slug": "local",
			"issue_id":       "issue-788",
			"inbox_item_id":  "item-788",
			"comment_id":     "comment-788",
			"aps":            map[string]any{"evil": true},
			"body":           map[string]any{"nested": true},
			"":               "ignored",
		},
	})
	if err != nil {
		t.Fatalf("buildAPNSPayload: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal payload: %v", err)
	}

	wantData := map[string]any{
		"type":           "inbox",
		"workspace_slug": "local",
		"issue_id":       "issue-788",
		"inbox_item_id":  "item-788",
		"comment_id":     "comment-788",
	}
	for k, want := range wantData {
		if decoded[k] != want {
			t.Fatalf("top-level %s = %v, want %v", k, decoded[k], want)
		}
	}
	gotBody, ok := decoded["body"].(map[string]any)
	if !ok {
		t.Fatalf("decoded[body] = %T, want map[string]any", decoded["body"])
	}
	if !reflect.DeepEqual(gotBody, wantData) {
		t.Fatalf("decoded[body] = %+v, want %+v", gotBody, wantData)
	}
	aps, ok := decoded["aps"].(map[string]any)
	if !ok {
		t.Fatalf("decoded[aps] = %T, want map[string]any", decoded["aps"])
	}
	if _, evil := aps["evil"]; evil {
		t.Fatalf("msg.Data overwrote aps: %+v", aps)
	}
	if aps["badge"] != float64(5) {
		t.Fatalf("aps.badge = %v, want 5", aps["badge"])
	}

	emptyRaw, err := buildAPNSPayload(Message{Title: "Hi"})
	if err != nil {
		t.Fatalf("buildAPNSPayload empty data: %v", err)
	}
	var emptyDecoded map[string]any
	if err := json.Unmarshal(emptyRaw, &emptyDecoded); err != nil {
		t.Fatalf("unmarshal empty payload: %v", err)
	}
	if _, hasBody := emptyDecoded["body"]; hasBody {
		t.Fatalf("expected no top-level body when msg.Data is empty, got %+v", emptyDecoded)
	}
}

func TestCleanMarkdownText(t *testing.T) {
	input := "<!-- hidden\ncomment -->\n## **请确认**\n\n查看 [@主人](mention://member/u1) 和 [PR #12](https://example.com/pr/12) 中 `snake_case_name` 的改动"
	got := CleanMarkdownText(input)
	want := "请确认 查看 @主人 和 PR #12 中 `snake_case_name` 的改动"
	if got != want {
		t.Fatalf("CleanMarkdownText = %q, want %q", got, want)
	}
}

func TestDispatcher_DeletesTokenOn410AndRespectsAllowlistAndMute(t *testing.T) {
	userID := "11111111-1111-1111-1111-111111111111"
	wsID := "22222222-2222-2222-2222-222222222222"
	issueID := "33333333-3333-3333-3333-333333333333"
	toDesignIssueID := "33333333-3333-3333-3333-333333333334"
	simpleTodoIssueID := "33333333-3333-3333-3333-333333333335"
	defaultTodoIssueID := "33333333-3333-3333-3333-333333333336"
	simpleProjectID := "44444444-4444-4444-4444-444444444441"
	defaultProjectID := "44444444-4444-4444-4444-444444444442"
	simpleWorkflowID := "55555555-5555-5555-5555-555555555551"
	defaultWorkflowID := "55555555-5555-5555-5555-555555555552"
	commentID := "66666666-6666-6666-6666-666666666661"
	subUserID := "77777777-7777-7777-7777-777777777771"
	agentUserID := "77777777-7777-7777-7777-777777777772"

	wsUUID := util.MustParseUUID(wsID)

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
	tokSub := db.UserPushToken{
		ID:          util.MustParseUUID("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaa3"),
		UserID:      util.MustParseUUID(subUserID),
		Platform:    "ios",
		Token:       "sub-live-token",
		BundleID:    "ai.multica.mobile.staging",
		Environment: "sandbox",
	}

	store := &fakePushStore{
		tokens: map[string][]db.UserPushToken{
			userID:    {tok1, tok2},
			subUserID: {tokSub},
		},
		prefs:         map[string]map[string]string{},
		workspaceSlug: "team-acme",
		issuePrefix:   "MU",
		unreadByWS:    []db.CountUnreadInboxByWorkspaceRow{{Count: 4}},
		issues: map[string]db.Issue{
			issueID: {
				ID:           util.MustParseUUID(issueID),
				WorkspaceID:  wsUUID,
				Number:       788,
				Title:        "界面文字支持动态字体",
				Status:       "blocked",
				CreatorType:  "member",
				CreatorID:    util.MustParseUUID(userID),
				AssigneeType: pgtype.Text{String: "member", Valid: true},
				AssigneeID:   util.MustParseUUID(userID),
			},
			toDesignIssueID: {
				ID:          util.MustParseUUID(toDesignIssueID),
				WorkspaceID: wsUUID,
				Number:      789,
				Title:       "登录页改版方案",
				Status:      "to_design",
			},
			simpleTodoIssueID: {
				ID:          util.MustParseUUID(simpleTodoIssueID),
				WorkspaceID: wsUUID,
				Number:      790,
				Title:       "手机端修复圆角",
				Status:      "todo",
				ProjectID:   util.MustParseUUID(simpleProjectID),
			},
			defaultTodoIssueID: {
				ID:          util.MustParseUUID(defaultTodoIssueID),
				WorkspaceID: wsUUID,
				Number:      791,
				Title:       "常规开发卡",
				Status:      "todo",
				ProjectID:   util.MustParseUUID(defaultProjectID),
			},
		},
		projects: map[string]db.Project{
			simpleProjectID: {
				ID:          util.MustParseUUID(simpleProjectID),
				WorkspaceID: wsUUID,
				WorkflowID:  util.MustParseUUID(simpleWorkflowID),
			},
			defaultProjectID: {
				ID:          util.MustParseUUID(defaultProjectID),
				WorkspaceID: wsUUID,
				WorkflowID:  util.MustParseUUID(defaultWorkflowID),
			},
		},
		workflows: map[string]db.IssueWorkflow{
			simpleWorkflowID: {
				ID:          util.MustParseUUID(simpleWorkflowID),
				WorkspaceID: wsUUID,
				Steps:       []byte(`[{"status_key":"todo"},{"status_key":"started_2"},{"status_key":"done"},{"status_key":"cancelled"}]`),
			},
			defaultWorkflowID: {
				ID:          util.MustParseUUID(defaultWorkflowID),
				WorkspaceID: wsUUID,
				Steps:       []byte(`[{"status_key":"todo"},{"status_key":"in_progress"},{"status_key":"in_review"},{"status_key":"done"}]`),
			},
		},
		comments: map[string][]db.Comment{
			issueID: {
				{
					ID:         util.MustParseUUID(commentID),
					AuthorType: "agent",
					Content:    "<!-- meta -->\n**需要你拍板**：选方案 [A](https://example.com/a) 还是方案 B？",
				},
				{
					ID:         util.MustParseUUID("66666666-6666-6666-6666-666666666662"),
					AuthorType: "system",
					Content:    "system note should be ignored",
				},
				{
					ID:         util.MustParseUUID("66666666-6666-6666-6666-666666666663"),
					AuthorType: "agent",
					Content:    "deleted comment should be ignored",
					DeletedAt:  pgtype.Timestamptz{Time: time.Now(), Valid: true},
				},
			},
		},
		subscribers: map[string][]db.IssueSubscriber{
			issueID: {
				{UserType: "member", UserID: util.MustParseUUID(userID)},      // duplicate
				{UserType: "member", UserID: util.MustParseUUID(subUserID)},   // active subscriber
				{UserType: "agent", UserID: util.MustParseUUID(agentUserID)},  // ignored
				{UserType: "member", UserID: util.MustParseUUID("77777777-7777-7777-7777-777777777773"), UnsubscribedAt: pgtype.Timestamptz{Time: time.Now(), Valid: true}},
			},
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
		IssueID:     issueID,
		NotifType:   "mentioned",
		CommentID:   commentID,
		Title:       "Mentioned you",
		Body:        "Please review **PR**",
	})

	if len(store.deletedTokens) != 1 || store.deletedTokens[0] != "stale-token" {
		t.Fatalf("deletedTokens = %v, want [stale-token]", store.deletedTokens)
	}
	if len(store.touchedIDs) != 1 || store.touchedIDs[0] != tok2.ID {
		t.Fatalf("touchedIDs = %v, want [tok2.ID]", store.touchedIDs)
	}

	// Switch to mockSender to verify every allowlist/noise scenario deterministically.
	mock := &mockSender{}
	d2 := NewDispatcher(store, mock, nil)

	// Allowlisted scenarios.
	d2.Dispatch(context.Background(), Job{
		Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, InboxItemID: "i-rev", IssueID: issueID,
		NotifType: "status_changed", StatusTo: "in_review",
	})
	d2.Dispatch(context.Background(), Job{
		Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, InboxItemID: "i-blk", IssueID: issueID,
		NotifType: "status_changed", StatusTo: "blocked",
	})
	d2.Dispatch(context.Background(), Job{
		Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, InboxItemID: "i-fail", IssueID: issueID,
		NotifType: "task_failed",
	})
	d2.Dispatch(context.Background(), Job{
		Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, InboxItemID: "i-self", IssueID: issueID,
		NotifType: "new_comment", PushActionRequired: true, Body: "## **合并完成**\n请验证线上效果", CommentID: commentID,
	})
	d2.Dispatch(context.Background(), Job{
		Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, InboxItemID: "i-des", IssueID: toDesignIssueID,
		NotifType: "issue_assigned", ActorType: "agent",
	})
	d2.Dispatch(context.Background(), Job{
		Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, InboxItemID: "i-sim", IssueID: simpleTodoIssueID,
		NotifType: "issue_assigned", ActorType: "agent",
	})
	// Label question sends to deduped userID + subUserID (2 sends).
	d2.Dispatch(context.Background(), Job{
		Kind: JobKindLabelQuestion, WorkspaceID: wsID, IssueID: issueID,
	})

	if len(mock.sends) != 8 {
		t.Fatalf("allowlisted sends = %d, want 8: %+v", len(mock.sends), mock.sends)
	}

	checks := []struct {
		idx       int
		title     string
		body      string
		commentID string
		token     string
	}{
		{0, "MU-788 界面文字支持动态字体", "等你验收（In Review），请查看改动并决定是否通过", "", "live-token"},
		{1, "MU-788 界面文字支持动态字体", "任务已阻塞：需要你拍板：选方案 A 还是方案 B？", commentID, "live-token"},
		{2, "MU-788 界面文字支持动态字体", "Agent 执行失败，需要你查看错误并决定重试或处理", "", "live-token"},
		{3, "MU-788 界面文字支持动态字体", "合并完成 请验证线上效果", commentID, "live-token"},
		{4, "MU-789 登录页改版方案", "设计方案已更新，等你审阅拍板", "", "live-token"},
		{5, "MU-790 手机端修复圆角", "已完成交付，等你确认并标记测试通过", "", "live-token"},
		{6, "MU-788 界面文字支持动态字体", "有问题等你回答：需要你拍板：选方案 A 还是方案 B？", commentID, "live-token"},
		{7, "MU-788 界面文字支持动态字体", "有问题等你回答：需要你拍板：选方案 A 还是方案 B？", commentID, "sub-live-token"},
	}
	for _, tc := range checks {
		got := mock.sends[tc.idx]
		if got.target.Token != tc.token {
			t.Fatalf("send[%d] token = %q, want %q", tc.idx, got.target.Token, tc.token)
		}
		if got.msg.Title != tc.title {
			t.Fatalf("send[%d] title = %q, want %q", tc.idx, got.msg.Title, tc.title)
		}
		if got.msg.Body != tc.body {
			t.Fatalf("send[%d] body = %q, want %q", tc.idx, got.msg.Body, tc.body)
		}
		gotCommentID, _ := got.msg.Data["comment_id"].(string)
		if gotCommentID != tc.commentID {
			t.Fatalf("send[%d] comment_id = %q, want %q", tc.idx, gotCommentID, tc.commentID)
		}
	}

	// Noise scenarios must send 0 APNs.
	beforeNoise := len(mock.sends)
	noiseJobs := []Job{
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: issueID, NotifType: "status_changed", StatusTo: "todo"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: issueID, NotifType: "status_changed", StatusTo: "in_progress"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: issueID, NotifType: "status_changed", StatusTo: "agent_review"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: issueID, NotifType: "status_changed", StatusTo: "agent_test"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: issueID, NotifType: "status_changed", StatusTo: "done"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: issueID, NotifType: "status_changed", StatusTo: "cancelled"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: issueID, NotifType: "new_comment", Body: "normal agent comment"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: defaultTodoIssueID, NotifType: "issue_assigned", ActorType: "agent"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: simpleTodoIssueID, NotifType: "issue_assigned", ActorType: "member"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: issueID, NotifType: "assignee_changed"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: issueID, NotifType: "unassigned"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: issueID, NotifType: "priority_changed"},
		{Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: issueID, NotifType: "reaction_added"},
		{Kind: JobKind("chat:done"), UserID: userID, WorkspaceID: wsID, Body: "disabled chat done"},
	}
	for _, j := range noiseJobs {
		d2.Dispatch(context.Background(), j)
	}
	if len(mock.sends) != beforeNoise {
		t.Fatalf("expected 0 sends for noise jobs, got %d extra", len(mock.sends)-beforeNoise)
	}

	// Muted system_notifications must suppress both inbox:new and label question.
	store.prefs[wsID+":"+userID] = map[string]string{"system_notifications": "muted"}
	store.prefs[wsID+":"+subUserID] = map[string]string{"system_notifications": "muted"}
	d2.Dispatch(context.Background(), Job{
		Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, InboxItemID: "muted", IssueID: issueID,
		NotifType: "mentioned", Body: "muted mention",
	})
	d2.Dispatch(context.Background(), Job{
		Kind: JobKindLabelQuestion, WorkspaceID: wsID, IssueID: issueID,
	})
	if len(mock.sends) != beforeNoise {
		t.Fatalf("expected muted events not to send, got %d extra", len(mock.sends)-beforeNoise)
	}
}

func TestDispatcher_FallbackCopyAndTitleAndCorruptWorkflow(t *testing.T) {
	userID := "11111111-1111-1111-1111-111111111111"
	wsID := "22222222-2222-2222-2222-222222222222"
	noCommentIssueID := "33333333-3333-3333-3333-333333333340"
	noPrefixIssueID := "33333333-3333-3333-3333-333333333341"
	corruptProjectID := "44444444-4444-4444-4444-444444444449"
	corruptWorkflowID := "55555555-5555-5555-5555-555555555559"
	wsUUID := util.MustParseUUID(wsID)

	store := &fakePushStore{
		tokens: map[string][]db.UserPushToken{
			userID: {{
				ID: util.MustParseUUID("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaa9"),
				UserID: util.MustParseUUID(userID), Platform: "ios",
				Token: "tok", BundleID: "ai.multica.mobile.staging", Environment: "sandbox",
			}},
		},
		workspaceSlug: "local",
		issuePrefix:   "",
		issues: map[string]db.Issue{
			noCommentIssueID: {
				ID: util.MustParseUUID(noCommentIssueID), WorkspaceID: wsUUID,
				Number: 0, Title: "无评论卡片", Status: "todo",
				CreatorType: "member", CreatorID: util.MustParseUUID(userID),
				ProjectID: util.MustParseUUID(corruptProjectID),
			},
			noPrefixIssueID: {
				ID: util.MustParseUUID(noPrefixIssueID), WorkspaceID: wsUUID,
				Number: 42, Title: "无前缀卡片", Status: "blocked",
			},
		},
		projects: map[string]db.Project{
			corruptProjectID: {
				ID: util.MustParseUUID(corruptProjectID), WorkspaceID: wsUUID,
				WorkflowID: util.MustParseUUID(corruptWorkflowID),
			},
		},
		workflows: map[string]db.IssueWorkflow{
			corruptWorkflowID: {
				ID: util.MustParseUUID(corruptWorkflowID), WorkspaceID: wsUUID,
				Steps: []byte(`not-json`),
			},
		},
	}

	mock := &mockSender{}
	d := NewDispatcher(store, mock, nil)

	// Corrupt workflow JSON must fail closed for issue_assigned.
	d.Dispatch(context.Background(), Job{
		Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: noCommentIssueID,
		NotifType: "issue_assigned", ActorType: "agent",
	})
	if len(mock.sends) != 0 {
		t.Fatalf("expected corrupt workflow to fail closed, got %d sends", len(mock.sends))
	}

	d.Dispatch(context.Background(), Job{
		Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: noPrefixIssueID,
		NotifType: "status_changed", StatusTo: "blocked",
	})
	d.Dispatch(context.Background(), Job{
		Kind: JobKindLabelQuestion, WorkspaceID: wsID, IssueID: noCommentIssueID,
	})
	d.Dispatch(context.Background(), Job{
		Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: "", Title: "Fallback Title",
		NotifType: "mentioned", Body: "",
	})
	d.Dispatch(context.Background(), Job{
		Kind: JobKindInboxNew, UserID: userID, WorkspaceID: wsID, IssueID: "", Title: "",
		NotifType: "new_comment", PushActionRequired: true, Body: "<!-- only comment -->",
	})

	want := []struct {
		title string
		body  string
	}{
		{"无前缀卡片", "任务已阻塞，需要你查看原因并介入处理"},
		{"无评论卡片", "AI 有问题等你回答，请进卡片查看并回复"},
		{"Fallback Title", "在卡片中提到了你，请查看并回复"},
		{"Multica", "有需要你处理的任务提醒，请进卡片查看"},
	}
	if len(mock.sends) != len(want) {
		t.Fatalf("sends = %d, want %d", len(mock.sends), len(want))
	}
	for i, tc := range want {
		if mock.sends[i].msg.Title != tc.title || mock.sends[i].msg.Body != tc.body {
			t.Fatalf("send[%d] = (%q, %q), want (%q, %q)", i, mock.sends[i].msg.Title, mock.sends[i].msg.Body, tc.title, tc.body)
		}
	}
}
