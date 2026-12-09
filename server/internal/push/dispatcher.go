package push

import (
	"context"
	"encoding/json"
	"errors"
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
}

// JobKind identifies which domain event triggered a push job.
type JobKind string

const (
	JobKindInboxNew JobKind = "inbox:new"
	JobKindChatDone JobKind = "chat:done"
)

// Job carries the lightweight data extracted synchronously on the event bus so
// all DB lookups and APNs HTTP/2 calls run asynchronously in worker goroutines.
type Job struct {
	Kind          JobKind
	UserID        string
	WorkspaceID   string
	InboxItemID   string
	IssueID       string
	ChatSessionID string
	TaskID        string
	Title         string
	Body          string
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
	if !d.Enabled() || job.UserID == "" || job.WorkspaceID == "" {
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
	userUUID, err := util.ParseUUID(job.UserID)
	if err != nil || !userUUID.Valid {
		return
	}
	wsUUID, err := util.ParseUUID(job.WorkspaceID)
	if err != nil || !wsUUID.Valid {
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

	var msg Message
	switch job.Kind {
	case JobKindInboxNew:
		msg, ok := d.buildInboxMessage(ctx, wsUUID, userUUID, job)
		if !ok {
			return
		}
		d.deliverToTokens(ctx, tokens, msg)
	case JobKindChatDone:
		var ok bool
		msg, ok = d.buildChatDoneMessage(ctx, wsUUID, job)
		if !ok {
			return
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

func (d *Dispatcher) resolveWorkspaceSlug(ctx context.Context, wsUUID pgtype.UUID) string {
	ws, err := d.store.GetWorkspace(ctx, wsUUID)
	if err != nil {
		return ""
	}
	return ws.Slug
}

func (d *Dispatcher) buildInboxMessage(ctx context.Context, wsUUID, userUUID pgtype.UUID, job Job) (Message, bool) {
	title := job.Title
	if title == "" {
		title = "Multica"
	}

	var badge *int
	if counts, err := d.store.CountUnreadInboxByWorkspace(ctx, userUUID); err == nil {
		total := 0
		for _, row := range counts {
			total += int(row.Count)
		}
		badge = &total
	}

	data := map[string]any{
		"type":           "inbox",
		"workspace_slug": d.resolveWorkspaceSlug(ctx, wsUUID),
		"inbox_item_id":  job.InboxItemID,
	}
	if job.IssueID != "" {
		data["issue_id"] = job.IssueID
	}

	return Message{
		Title: title,
		Body:  job.Body,
		Badge: badge,
		Data:  data,
	}, true
}

func (d *Dispatcher) buildChatDoneMessage(ctx context.Context, wsUUID pgtype.UUID, job Job) (Message, bool) {
	if job.Body == "" || job.ChatSessionID == "" {
		return Message{}, false
	}

	sessionUUID, err := util.ParseUUID(job.ChatSessionID)
	if err != nil || !sessionUUID.Valid {
		return Message{}, false
	}

	// Only notify for direct human chat turns, never external IM channels
	// (Slack / Lark / DingTalk / WeCom / Telegram).
	isChannelTurn, err := d.isExternalChannelChatTurn(ctx, sessionUUID, job.TaskID)
	if err != nil {
		d.logger.WarnContext(ctx, "apns: failed to verify chat origin, skipping push",
			"chat_session_id", job.ChatSessionID, "task_id", job.TaskID, "error", err)
		return Message{}, false
	}
	if isChannelTurn {
		return Message{}, false
	}

	title := d.resolveChatPushTitle(ctx, sessionUUID)

	data := map[string]any{
		"type":            "chat_done",
		"workspace_slug":  d.resolveWorkspaceSlug(ctx, wsUUID),
		"chat_session_id": job.ChatSessionID,
	}
	if job.TaskID != "" {
		data["task_id"] = job.TaskID
	}

	return Message{
		Title: title,
		Body:  job.Body,
		Data:  data,
	}, true
}

func (d *Dispatcher) isExternalChannelChatTurn(ctx context.Context, sessionUUID pgtype.UUID, rawTaskID string) (bool, error) {
	if taskUUID, err := util.ParseUUID(rawTaskID); err == nil && taskUUID.Valid {
		origin, err := d.store.GetTaskChannelOrigin(ctx, taskUUID)
		if err == nil {
			return origin.ChannelIngested, nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return true, err
		}
	}

	// Fallback when task row is absent: treat any channel-bound session as external.
	_, err := d.store.GetChannelChatSessionBindingBySessionAny(ctx, sessionUUID)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return true, err
}

func (d *Dispatcher) resolveChatPushTitle(ctx context.Context, sessionUUID pgtype.UUID) string {
	cs, err := d.store.GetChatSession(ctx, sessionUUID)
	if err != nil {
		return "New reply"
	}
	if cs.AgentID.Valid {
		if agent, err := d.store.GetAgent(ctx, cs.AgentID); err == nil && agent.Name != "" {
			return agent.Name
		}
	}
	if cs.Title != "" {
		return cs.Title
	}
	return "New reply"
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
