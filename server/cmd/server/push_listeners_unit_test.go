package main

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/push"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type stubPushStore struct {
	tokens      map[string][]db.UserPushToken
	prefs       map[string]map[string]string
	ws          db.Workspace
	issues      map[string]db.Issue
	projects    map[string]db.Project
	workflows   map[string]db.IssueWorkflow
	comments    map[string][]db.Comment
	subscribers map[string][]db.IssueSubscriber
}

func (s *stubPushStore) ListUserPushTokensByUserID(_ context.Context, uid pgtype.UUID) ([]db.UserPushToken, error) {
	return s.tokens[util.UUIDToString(uid)], nil
}
func (s *stubPushStore) DeleteUserPushTokenByToken(_ context.Context, _ string) (int64, error) {
	return 0, nil
}
func (s *stubPushStore) TouchUserPushTokenLastUsed(_ context.Context, _ pgtype.UUID) error {
	return nil
}
func (s *stubPushStore) GetNotificationPreference(_ context.Context, arg db.GetNotificationPreferenceParams) (db.NotificationPreference, error) {
	p, ok := s.prefs[util.UUIDToString(arg.WorkspaceID)+":"+util.UUIDToString(arg.UserID)]
	if !ok {
		return db.NotificationPreference{}, pgx.ErrNoRows
	}
	raw, _ := json.Marshal(p)
	return db.NotificationPreference{Preferences: raw}, nil
}
func (s *stubPushStore) GetWorkspace(_ context.Context, _ pgtype.UUID) (db.Workspace, error) {
	return s.ws, nil
}
func (s *stubPushStore) CountUnreadInboxByWorkspace(_ context.Context, _ pgtype.UUID) ([]db.CountUnreadInboxByWorkspaceRow, error) {
	return []db.CountUnreadInboxByWorkspaceRow{{Count: 1}}, nil
}
func (s *stubPushStore) GetTaskChannelOrigin(_ context.Context, _ pgtype.UUID) (db.GetTaskChannelOriginRow, error) {
	return db.GetTaskChannelOriginRow{}, pgx.ErrNoRows
}
func (s *stubPushStore) GetChannelChatSessionBindingBySessionAny(_ context.Context, _ pgtype.UUID) (db.ChannelChatSessionBinding, error) {
	return db.ChannelChatSessionBinding{}, pgx.ErrNoRows
}
func (s *stubPushStore) GetChatSession(_ context.Context, _ pgtype.UUID) (db.ChatSession, error) {
	return db.ChatSession{}, pgx.ErrNoRows
}
func (s *stubPushStore) GetAgent(_ context.Context, _ pgtype.UUID) (db.Agent, error) {
	return db.Agent{}, pgx.ErrNoRows
}
func (s *stubPushStore) GetIssue(_ context.Context, id pgtype.UUID) (db.Issue, error) {
	issue, ok := s.issues[util.UUIDToString(id)]
	if !ok {
		return db.Issue{}, pgx.ErrNoRows
	}
	return issue, nil
}
func (s *stubPushStore) GetProjectInWorkspace(_ context.Context, arg db.GetProjectInWorkspaceParams) (db.Project, error) {
	p, ok := s.projects[util.UUIDToString(arg.ID)]
	if !ok {
		return db.Project{}, pgx.ErrNoRows
	}
	return p, nil
}
func (s *stubPushStore) GetIssueWorkflow(_ context.Context, arg db.GetIssueWorkflowParams) (db.IssueWorkflow, error) {
	wf, ok := s.workflows[util.UUIDToString(arg.ID)]
	if !ok {
		return db.IssueWorkflow{}, pgx.ErrNoRows
	}
	return wf, nil
}
func (s *stubPushStore) ListCommentsForIssue(_ context.Context, arg db.ListCommentsForIssueParams) ([]db.Comment, error) {
	return s.comments[util.UUIDToString(arg.IssueID)], nil
}
func (s *stubPushStore) ListIssueSubscribers(_ context.Context, issueID pgtype.UUID) ([]db.IssueSubscriber, error) {
	return s.subscribers[util.UUIDToString(issueID)], nil
}

type recordingSender struct {
	mu   sync.Mutex
	msgs []push.Message
}

func (r *recordingSender) Enabled() bool { return true }
func (r *recordingSender) Send(_ context.Context, _ push.Target, msg push.Message) error {
	r.mu.Lock()
	r.msgs = append(r.msgs, msg)
	r.mu.Unlock()
	return nil
}

func pushStrPtr(s string) *string { return &s }

func TestRegisterPushListeners_AllowlistAndProjectionWithoutDB(t *testing.T) {
	wsID := "22222222-2222-2222-2222-222222222222"
	userID := "11111111-1111-1111-1111-111111111111"
	issueID := "33333333-3333-3333-3333-333333333333"
	designIssueID := "33333333-3333-3333-3333-333333333334"
	simpleIssueID := "33333333-3333-3333-3333-333333333335"
	defaultIssueID := "33333333-3333-3333-3333-333333333336"
	simpleProjID := "44444444-4444-4444-4444-444444444441"
	defaultProjID := "44444444-4444-4444-4444-444444444442"
	simpleWfID := "55555555-5555-5555-5555-555555555551"
	defaultWfID := "55555555-5555-5555-5555-555555555552"
	commentID := "66666666-6666-6666-6666-666666666661"
	wsUUID := util.MustParseUUID(wsID)

	store := &stubPushStore{
		tokens: map[string][]db.UserPushToken{
			userID: {{
				ID: util.MustParseUUID("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaa1"),
				UserID: util.MustParseUUID(userID), Platform: "ios",
				Token: "tok-1", BundleID: "com.xiayue.multica", Environment: "production",
			}},
		},
		prefs: map[string]map[string]string{},
		ws:    db.Workspace{ID: wsUUID, Slug: "local", IssuePrefix: "MU"},
		issues: map[string]db.Issue{
			issueID: {
				ID: util.MustParseUUID(issueID), WorkspaceID: wsUUID, Number: 834,
				Title: "推送白名单改造", Status: "blocked",
				CreatorType: "member", CreatorID: util.MustParseUUID(userID),
			},
			designIssueID: {
				ID: util.MustParseUUID(designIssueID), WorkspaceID: wsUUID, Number: 835,
				Title: "设计评审卡", Status: "to_design",
			},
			simpleIssueID: {
				ID: util.MustParseUUID(simpleIssueID), WorkspaceID: wsUUID, Number: 836,
				Title: "简易项目卡", Status: "todo", ProjectID: util.MustParseUUID(simpleProjID),
			},
			defaultIssueID: {
				ID: util.MustParseUUID(defaultIssueID), WorkspaceID: wsUUID, Number: 837,
				Title: "默认工作流卡", Status: "todo", ProjectID: util.MustParseUUID(defaultProjID),
			},
		},
		projects: map[string]db.Project{
			simpleProjID:  {ID: util.MustParseUUID(simpleProjID), WorkspaceID: wsUUID, WorkflowID: util.MustParseUUID(simpleWfID)},
			defaultProjID: {ID: util.MustParseUUID(defaultProjID), WorkspaceID: wsUUID, WorkflowID: util.MustParseUUID(defaultWfID)},
		},
		workflows: map[string]db.IssueWorkflow{
			simpleWfID:  {ID: util.MustParseUUID(simpleWfID), WorkspaceID: wsUUID, Steps: []byte(`[{"status_key":"todo"},{"status_key":"started_2"},{"status_key":"done"}]`)},
			defaultWfID: {ID: util.MustParseUUID(defaultWfID), WorkspaceID: wsUUID, Steps: []byte(`[{"status_key":"todo"},{"status_key":"in_progress"},{"status_key":"in_review"},{"status_key":"done"}]`)},
		},
		comments: map[string][]db.Comment{
			issueID: {{ID: util.MustParseUUID(commentID), AuthorType: "agent", Content: "**需要拍板**：请选方案"}},
		},
	}

	sender := &recordingSender{}
	dispatcher := push.NewDispatcher(store, sender, nil)
	ctx, cancel := context.WithCancel(context.Background())
	dispatcher.Start(ctx)

	bus := events.New()
	registerPushListeners(bus, dispatcher)

	publishInbox := func(item map[string]any, extra map[string]any) {
		p := map[string]any{"item": item}
		for k, v := range extra {
			p[k] = v
		}
		bus.Publish(events.Event{Type: protocol.EventInboxNew, WorkspaceID: wsID, Payload: p})
	}

	// 1. Allowed events (8 total).
	publishInbox(map[string]any{
		"id": "i1", "workspace_id": wsID, "recipient_type": "member", "recipient_id": userID,
		"type": "status_changed", "issue_id": pushStrPtr(issueID), "details": json.RawMessage(`{"to":"in_review"}`),
	}, nil)
	publishInbox(map[string]any{
		"id": "i2", "workspace_id": wsID, "recipient_type": "member", "recipient_id": userID,
		"type": "status_changed", "issue_id": pushStrPtr(issueID), "details": []byte(`{"to":"blocked"}`),
	}, nil)
	bus.Publish(events.Event{
		Type: protocol.EventIssueLabelsChanged, WorkspaceID: wsID, ActorType: "member", ActorID: userID,
		Payload: map[string]any{"issue_id": issueID, "added_label_name": "等我回答"},
	})
	publishInbox(map[string]any{
		"id": "i4", "workspace_id": wsID, "recipient_type": "member", "recipient_id": userID,
		"type": "mentioned", "issue_id": pushStrPtr(issueID), "body": pushStrPtr("请看下这个"),
		"details": map[string]any{"comment_id": commentID},
	}, nil)
	publishInbox(map[string]any{
		"id": "i5", "workspace_id": wsID, "recipient_type": "member", "recipient_id": userID,
		"type": "task_failed", "issue_id": pushStrPtr(issueID),
	}, nil)
	publishInbox(map[string]any{
		"id": "i6", "workspace_id": wsID, "recipient_type": "member", "recipient_id": userID,
		"type": "new_comment", "issue_id": pushStrPtr(issueID), "body": pushStrPtr("## 自提醒内容"),
		"details": json.RawMessage(`{"comment_id":"` + commentID + `"}`),
	}, map[string]any{"push_action_required": true})
	publishInbox(map[string]any{
		"id": "i7", "workspace_id": wsID, "recipient_type": "member", "recipient_id": userID,
		"type": "issue_assigned", "actor_type": pushStrPtr("agent"), "issue_id": pushStrPtr(designIssueID),
	}, nil)
	publishInbox(map[string]any{
		"id": "i8", "workspace_id": wsID, "recipient_type": "member", "recipient_id": userID,
		"type": "issue_assigned", "actor_type": pushStrPtr("agent"), "issue_id": pushStrPtr(simpleIssueID),
	}, nil)

	// 2. Noise events (0 should send).
	for _, st := range []string{"todo", "in_progress", "agent_review", "agent_test", "done", "cancelled"} {
		publishInbox(map[string]any{
			"id": "n-st", "workspace_id": wsID, "recipient_type": "member", "recipient_id": userID,
			"type": "status_changed", "issue_id": pushStrPtr(issueID), "details": json.RawMessage(`{"to":"` + st + `"}`),
		}, nil)
	}
	publishInbox(map[string]any{
		"id": "n-c", "workspace_id": wsID, "recipient_type": "member", "recipient_id": userID,
		"type": "new_comment", "issue_id": pushStrPtr(issueID), "body": pushStrPtr("ordinary comment"),
	}, nil)
	publishInbox(map[string]any{
		"id": "n-def", "workspace_id": wsID, "recipient_type": "member", "recipient_id": userID,
		"type": "issue_assigned", "actor_type": pushStrPtr("agent"), "issue_id": pushStrPtr(defaultIssueID),
	}, nil)
	for _, typ := range []string{"assignee_changed", "unassigned", "priority_changed", "reaction_added"} {
		publishInbox(map[string]any{
			"id": "n-" + typ, "workspace_id": wsID, "recipient_type": "member", "recipient_id": userID,
			"type": typ, "issue_id": pushStrPtr(issueID),
		}, nil)
	}
	bus.Publish(events.Event{
		Type: protocol.EventChatDone, WorkspaceID: wsID, ChatSessionID: "c1", ChatSessionOwnerID: userID,
		Payload: protocol.ChatDonePayload{ChatSessionID: "c1", Content: "muted chat done"},
	})
	bus.Publish(events.Event{
		Type: protocol.EventIssueLabelsChanged, WorkspaceID: wsID, ActorType: "member", ActorID: userID,
		Payload: map[string]any{"issue_id": issueID, "added_label_name": "bug"},
	})

	if !dispatcher.WaitWithTimeout(3 * time.Second) {
		cancel()
		t.Fatal("dispatcher did not drain in time")
	}
	cancel()

	sender.mu.Lock()
	gotCount := len(sender.msgs)
	sender.mu.Unlock()
	if gotCount != 8 {
		t.Fatalf("sent APNs count = %d, want 8", gotCount)
	}

	// 3. Outbound WS projection strips internal-only push keys without mutating source maps.
	rawInbox := map[string]any{"item": map[string]any{"id": "1"}, "push_action_required": true}
	projInbox := projectOutbound(protocol.EventInboxNew, rawInbox).(map[string]any)
	if _, ok := projInbox["push_action_required"]; ok {
		t.Fatal("push_action_required leaked in projected inbox:new")
	}
	if _, ok := rawInbox["push_action_required"]; !ok {
		t.Fatal("projectOutbound mutated raw inbox:new payload")
	}

	rawLabel := map[string]any{"issue_id": issueID, "added_label_name": "等我回答"}
	projLabel := projectOutbound(protocol.EventIssueLabelsChanged, rawLabel).(map[string]any)
	if _, ok := projLabel["added_label_name"]; ok {
		t.Fatal("added_label_name leaked in projected issue_labels:changed")
	}
	if _, ok := rawLabel["added_label_name"]; !ok {
		t.Fatal("projectOutbound mutated raw issue_labels:changed payload")
	}
}
