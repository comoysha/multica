package push

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const (
	defaultQueueSize   = 512
	defaultWorkerCount = 4
	defaultSendTimeout = 10 * time.Second
)

// Store is the database slice required by Dispatcher. *db.Queries satisfies it.
type Store interface {
	ListUserPushTokensByUserID(ctx context.Context, userID pgtype.UUID) ([]db.UserPushToken, error)
	DeleteUserPushTokenByToken(ctx context.Context, token string) (int64, error)
	TouchUserPushTokenLastUsed(ctx context.Context, id pgtype.UUID) error
	GetNotificationPreference(ctx context.Context, arg db.GetNotificationPreferenceParams) (db.NotificationPreference, error)
	GetWorkspace(ctx context.Context, id pgtype.UUID) (db.Workspace, error)
	CountUnreadInboxByWorkspace(ctx context.Context, recipientID pgtype.UUID) ([]db.CountUnreadInboxByWorkspaceRow, error)
	GetTaskChannelOrigin(ctx context.Context, id pgtype.UUID) (db.GetTaskChannelOriginRow, error)
	GetChannelChatSessionBindingBySessionAny(ctx context.Context, chatSessionID pgtype.UUID) (db.ChannelChatSessionBinding, error)
	GetChatSession(ctx context.Context, id pgtype.UUID) (db.ChatSession, error)
	GetAgent(ctx context.Context, id pgtype.UUID) (db.Agent, error)
	GetIssue(ctx context.Context, id pgtype.UUID) (db.Issue, error)
	GetProjectInWorkspace(ctx context.Context, arg db.GetProjectInWorkspaceParams) (db.Project, error)
	GetIssueWorkflow(ctx context.Context, arg db.GetIssueWorkflowParams) (db.IssueWorkflow, error)
	ListCommentsForIssue(ctx context.Context, arg db.ListCommentsForIssueParams) ([]db.Comment, error)
	ListIssueSubscribers(ctx context.Context, issueID pgtype.UUID) ([]db.IssueSubscriber, error)
}

// JobKind identifies which domain event triggered a push job.
type JobKind string

const (
	JobKindInboxNew      JobKind = "inbox:new"
	JobKindLabelQuestion JobKind = "issue_label:question"
)

// Job carries the lightweight data extracted synchronously on the event bus so
// all DB lookups and APNs HTTP/2 calls run asynchronously in worker goroutines.
type Job struct {
	Kind               JobKind
	UserID             string
	WorkspaceID        string
	InboxItemID        string
	IssueID            string
	ChatSessionID      string
	TaskID             string
	Title              string
	Body               string
	NotifType          string
	ActorType          string
	StatusTo           string
	CommentID          string
	PushActionRequired bool
}

// Dispatcher asynchronously resolves notification preferences, device tokens,
// workspace slugs, and channel provenance before sending APNs alerts.
type Dispatcher struct {
	store       Store
	sender      Sender
	logger      *slog.Logger
	sendTimeout time.Duration
	workers     int

	mu      sync.Mutex
	queue   chan Job
	started bool
	stopped bool
	wg      sync.WaitGroup
}

// NewDispatcher creates an asynchronous push notification dispatcher.
func NewDispatcher(store Store, sender Sender, logger *slog.Logger) *Dispatcher {
	if sender == nil {
		sender = NoopSender{}
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Dispatcher{
		store:       store,
		sender:      sender,
		logger:      logger,
		sendTimeout: defaultSendTimeout,
		workers:     defaultWorkerCount,
		queue:       make(chan Job, defaultQueueSize),
	}
}

// Enabled reports whether the underlying push sender is configured.
func (d *Dispatcher) Enabled() bool {
	return d != nil && d.sender != nil && d.sender.Enabled()
}

// Start launches background worker goroutines bound to ctx. Calling Start on
// a disabled dispatcher is a no-op.
func (d *Dispatcher) Start(ctx context.Context) {
	if !d.Enabled() {
		return
	}
	d.mu.Lock()
	if d.started || d.stopped {
		d.mu.Unlock()
		return
	}
	d.started = true
	d.mu.Unlock()

	for i := 0; i < d.workers; i++ {
		d.wg.Add(1)
		go d.runWorker(ctx)
	}
}

// WaitWithTimeout closes the enqueue gate and waits up to timeout for in-flight
// and buffered jobs to drain.
func (d *Dispatcher) WaitWithTimeout(timeout time.Duration) bool {
	if d == nil {
		return true
	}
	d.mu.Lock()
	if !d.stopped {
		d.stopped = true
		close(d.queue)
	}
	d.mu.Unlock()

	done := make(chan struct{})
	go func() {
		d.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// Enqueue submits a push job without blocking the caller. It is a no-op when
// push delivery is disabled, stopped, or missing required IDs.
func (d *Dispatcher) Enqueue(job Job) {
	if !d.Enabled() || job.WorkspaceID == "" {
		return
	}
	if job.Kind == JobKindLabelQuestion {
		if job.IssueID == "" {
			return
		}
	} else if job.UserID == "" {
		return
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	if d.stopped {
		return
	}
	select {
	case d.queue <- job:
	default:
		d.logger.Warn("apns: push queue full, dropping notification",
			"kind", job.Kind, "user_id", job.UserID, "workspace_id", job.WorkspaceID)
	}
}

func (d *Dispatcher) runWorker(ctx context.Context) {
	defer d.wg.Done()
	for job := range d.queue {
		jobCtx, cancel := context.WithTimeout(ctx, d.sendTimeout)
		d.Dispatch(jobCtx, job)
		cancel()
	}
}

// Dispatch processes a single push job synchronously within ctx. Exposed for
// direct deterministic unit testing alongside Start/Enqueue.
func (d *Dispatcher) Dispatch(ctx context.Context, job Job) {
	if !d.Enabled() || d.store == nil {
		return
	}
	wsUUID, err := util.ParseUUID(job.WorkspaceID)
	if err != nil || !wsUUID.Valid {
		return
	}

	switch job.Kind {
	case JobKindLabelQuestion:
		d.dispatchLabelQuestion(ctx, wsUUID, job)
	case JobKindInboxNew:
		userUUID, err := util.ParseUUID(job.UserID)
		if err != nil || !userUUID.Valid {
			return
		}
		tokens, err := d.store.ListUserPushTokensByUserID(ctx, userUUID)
		if err != nil {
			d.logger.WarnContext(ctx, "apns: list user push tokens failed",
				"user_id", job.UserID, "error", err)
			return
		}
		if len(tokens) == 0 {
			return
		}
		muted, err := d.isSystemNotificationsMuted(ctx, wsUUID, userUUID)
		if err != nil {
			d.logger.WarnContext(ctx, "apns: read notification preferences failed",
				"user_id", job.UserID, "workspace_id", job.WorkspaceID, "error", err)
			// Continue on transient preference-read errors so notifications are not silently lost.
		} else if muted {
			return
		}
		msg, ok := d.buildInboxMessage(ctx, wsUUID, userUUID, job)
		if !ok {
			return
		}
		d.deliverToTokens(ctx, tokens, msg)
	}
}

func (d *Dispatcher) dispatchLabelQuestion(ctx context.Context, wsUUID pgtype.UUID, job Job) {
	issueUUID, err := util.ParseUUID(job.IssueID)
	if err != nil || !issueUUID.Valid {
		return
	}
	issue, err := d.store.GetIssue(ctx, issueUUID)
	if err != nil || !issue.ID.Valid || util.UUIDToString(issue.WorkspaceID) != util.UUIDToString(wsUUID) {
		return
	}

	// Collect member assignee, member creator, and active member subscribers.
	// Never exclude the event actor: CLI label additions authenticate as the owner.
	seen := map[string]struct{}{}
	var recipients []pgtype.UUID
	addRecipient := func(userType string, uid pgtype.UUID) {
		if userType != "member" || !uid.Valid {
			return
		}
		key := util.UUIDToString(uid)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		recipients = append(recipients, uid)
	}
	if issue.AssigneeType.Valid {
		addRecipient(issue.AssigneeType.String, issue.AssigneeID)
	}
	addRecipient(issue.CreatorType, issue.CreatorID)
	if subs, err := d.store.ListIssueSubscribers(ctx, issue.ID); err == nil {
		for _, sub := range subs {
			if sub.UnsubscribedAt.Valid {
				continue
			}
			addRecipient(sub.UserType, sub.UserID)
		}
	} else {
		d.logger.WarnContext(ctx, "apns: list issue subscribers failed",
			"issue_id", job.IssueID, "error", err)
	}
	if len(recipients) == 0 {
		return
	}

	ws, _ := d.store.GetWorkspace(ctx, wsUUID)
	title := formatIssuePushTitle(ws, &issue, job.Title)
	commentID, cleaned := d.latestNonSystemComment(ctx, wsUUID, issue.ID)
	body := "AI 有问题等你回答，请进卡片查看并回复"
	if cleaned != "" {
		body = "有问题等你回答：" + cleaned
	}

	data := map[string]any{
		"type":           "inbox",
		"workspace_slug": ws.Slug,
		"issue_id":       job.IssueID,
	}
	if commentID != "" {
		data["comment_id"] = commentID
	}

	for _, uid := range recipients {
		uidStr := util.UUIDToString(uid)
		tokens, err := d.store.ListUserPushTokensByUserID(ctx, uid)
		if err != nil {
			d.logger.WarnContext(ctx, "apns: list user push tokens failed",
				"user_id", uidStr, "error", err)
			continue
		}
		if len(tokens) == 0 {
			continue
		}
		muted, err := d.isSystemNotificationsMuted(ctx, wsUUID, uid)
		if err != nil {
			d.logger.WarnContext(ctx, "apns: read notification preferences failed",
				"user_id", uidStr, "workspace_id", job.WorkspaceID, "error", err)
		} else if muted {
			continue
		}
		msg := Message{
			Title: title,
			Body:  body,
			Badge: d.countUnreadBadge(ctx, uid),
			Data:  data,
		}
		d.deliverToTokens(ctx, tokens, msg)
	}
}

func (d *Dispatcher) isSystemNotificationsMuted(ctx context.Context, wsUUID, userUUID pgtype.UUID) (bool, error) {
	pref, err := d.store.GetNotificationPreference(ctx, db.GetNotificationPreferenceParams{
		WorkspaceID: wsUUID,
		UserID:      userUUID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		return false, err
	}
	var prefs map[string]string
	if err := json.Unmarshal(pref.Preferences, &prefs); err != nil {
		return false, nil
	}
	return prefs["system_notifications"] == "muted", nil
}

func (d *Dispatcher) countUnreadBadge(ctx context.Context, userUUID pgtype.UUID) *int {
	counts, err := d.store.CountUnreadInboxByWorkspace(ctx, userUUID)
	if err != nil {
		return nil
	}
	total := 0
	for _, row := range counts {
		total += int(row.Count)
	}
	return &total
}

func formatIssuePushTitle(ws db.Workspace, issue *db.Issue, fallback string) string {
	if issue != nil {
		if ws.IssuePrefix != "" && issue.Number > 0 && issue.Title != "" {
			return fmt.Sprintf("%s-%d %s", ws.IssuePrefix, issue.Number, issue.Title)
		}
		if issue.Title != "" {
			return issue.Title
		}
	}
	if fallback != "" {
		return fallback
	}
	return "Multica"
}

func (d *Dispatcher) latestNonSystemComment(ctx context.Context, wsUUID, issueUUID pgtype.UUID) (string, string) {
	comments, err := d.store.ListCommentsForIssue(ctx, db.ListCommentsForIssueParams{
		IssueID:     issueUUID,
		WorkspaceID: wsUUID,
		Limit:       20,
	})
	if err != nil {
		return "", ""
	}
	// ListCommentsForIssue returns the most recent N comments ordered ASC.
	for i := len(comments) - 1; i >= 0; i-- {
		c := comments[i]
		if c.AuthorType == "system" || c.DeletedAt.Valid {
			continue
		}
		return util.UUIDToString(c.ID), CleanMarkdownText(c.Content)
	}
	return "", ""
}

func (d *Dispatcher) isSimpleWorkflowTodoHandoff(ctx context.Context, wsUUID pgtype.UUID, issue *db.Issue) bool {
	if issue == nil || issue.Status != "todo" || !issue.ProjectID.Valid {
		return false
	}
	project, err := d.store.GetProjectInWorkspace(ctx, db.GetProjectInWorkspaceParams{
		ID:          issue.ProjectID,
		WorkspaceID: wsUUID,
	})
	if err != nil || !project.WorkflowID.Valid {
		return false
	}
	wf, err := d.store.GetIssueWorkflow(ctx, db.GetIssueWorkflowParams{
		ID:          project.WorkflowID,
		WorkspaceID: wsUUID,
	})
	if err != nil {
		return false
	}
	return !workflowHasInReviewStep(wf.Steps)
}

func workflowHasInReviewStep(raw []byte) bool {
	var steps []struct {
		StatusKey string `json:"status_key"`
	}
	if err := json.Unmarshal(raw, &steps); err != nil || len(steps) == 0 {
		// Fail closed when workflow steps cannot be parsed.
		return true
	}
	for _, s := range steps {
		if s.StatusKey == "in_review" {
			return true
		}
	}
	return false
}

func (d *Dispatcher) buildInboxMessage(ctx context.Context, wsUUID, userUUID pgtype.UUID, job Job) (Message, bool) {
	var issue *db.Issue
	if job.IssueID != "" {
		if issueUUID, err := util.ParseUUID(job.IssueID); err == nil && issueUUID.Valid {
			if fetched, err := d.store.GetIssue(ctx, issueUUID); err == nil &&
				util.UUIDToString(fetched.WorkspaceID) == util.UUIDToString(wsUUID) {
				issue = &fetched
			}
		}
	}

	commentID := job.CommentID
	var body string

	switch job.NotifType {
	case "status_changed":
		switch job.StatusTo {
		case "in_review":
			body = "等你验收（In Review），请查看改动并决定是否通过"
		case "blocked":
			body = "任务已阻塞，需要你查看原因并介入处理"
			if issue != nil {
				latestID, cleaned := d.latestNonSystemComment(ctx, wsUUID, issue.ID)
				if cleaned != "" {
					body = "任务已阻塞：" + cleaned
				}
				if commentID == "" && latestID != "" {
					commentID = latestID
				}
			}
		default:
			return Message{}, false
		}
	case "mentioned":
		if cleaned := CleanMarkdownText(job.Body); cleaned != "" {
			body = "提到了你：" + cleaned
		} else {
			body = "在卡片中提到了你，请查看并回复"
		}
	case "task_failed":
		body = "Agent 执行失败，需要你查看错误并决定重试或处理"
	case "new_comment":
		if !job.PushActionRequired {
			return Message{}, false
		}
		if cleaned := CleanMarkdownText(job.Body); cleaned != "" {
			body = cleaned
		} else {
			body = "有需要你处理的任务提醒，请进卡片查看"
		}
	case "issue_assigned":
		if job.ActorType != "agent" || issue == nil {
			return Message{}, false
		}
		if issue.Status == "to_design" {
			body = "设计方案已更新，等你审阅拍板"
		} else if d.isSimpleWorkflowTodoHandoff(ctx, wsUUID, issue) {
			body = "已完成交付，等你确认并标记测试通过"
		} else {
			return Message{}, false
		}
	default:
		return Message{}, false
	}

	ws, _ := d.store.GetWorkspace(ctx, wsUUID)
	title := formatIssuePushTitle(ws, issue, job.Title)

	data := map[string]any{
		"type":           "inbox",
		"workspace_slug": ws.Slug,
	}
	if job.InboxItemID != "" {
		data["inbox_item_id"] = job.InboxItemID
	}
	if job.IssueID != "" {
		data["issue_id"] = job.IssueID
	}
	if commentID != "" {
		data["comment_id"] = commentID
	}

	return Message{
		Title: title,
		Body:  body,
		Badge: d.countUnreadBadge(ctx, userUUID),
		Data:  data,
	}, true
}

func (d *Dispatcher) deliverToTokens(ctx context.Context, tokens []db.UserPushToken, msg Message) {
	for _, tok := range tokens {
		err := d.sender.Send(ctx, Target{
			Token:       tok.Token,
			BundleID:    tok.BundleID,
			Environment: tok.Environment,
		}, msg)
		if err == nil {
			if touchErr := d.store.TouchUserPushTokenLastUsed(ctx, tok.ID); touchErr != nil {
				d.logger.DebugContext(ctx, "apns: touch last_used_at failed", "error", touchErr)
			}
			continue
		}
		if errors.Is(err, ErrInvalidToken) {
			if _, delErr := d.store.DeleteUserPushTokenByToken(ctx, tok.Token); delErr != nil {
				d.logger.WarnContext(ctx, "apns: delete invalid token failed", "error", delErr)
			}
			continue
		}
		d.logger.WarnContext(ctx, "apns: send failed",
			"environment", tok.Environment, "bundle_id", tok.BundleID, "error", err)
	}
}
