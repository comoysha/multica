package handler

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/multica-ai/multica/server/internal/logger"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

const maxPushTokenLength = 512
const maxPushBundleIDLength = 255

type registerPushTokenRequest struct {
	Platform    string `json:"platform"`
	Token       string `json:"token"`
	BundleID    string `json:"bundle_id"`
	Environment string `json:"environment"`
}

type deletePushTokenRequest struct {
	Token    string `json:"token"`
	BundleID string `json:"bundle_id"`
}

type pushTokenResponse struct {
	ID          string  `json:"id"`
	UserID      string  `json:"user_id"`
	Platform    string  `json:"platform"`
	Token       string  `json:"token"`
	BundleID    string  `json:"bundle_id"`
	Environment string  `json:"environment"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
	LastUsedAt  *string `json:"last_used_at"`
}

func pushTokenToResponse(row db.UserPushToken) pushTokenResponse {
	return pushTokenResponse{
		ID:          uuidToString(row.ID),
		UserID:      uuidToString(row.UserID),
		Platform:    row.Platform,
		Token:       row.Token,
		BundleID:    row.BundleID,
		Environment: row.Environment,
		CreatedAt:   timestampToString(row.CreatedAt),
		UpdatedAt:   timestampToString(row.UpdatedAt),
		LastUsedAt:  timestampToPtr(row.LastUsedAt),
	}
}

// RegisterPushToken upserts an iOS APNs device token for the authenticated user.
// When the same device (platform, bundle_id, token) logs in under a new account,
// ownership is reassigned to the new user to prevent cross-account push leaks.
func (h *Handler) RegisterPushToken(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	userUUID, ok := parseUUIDOrBadRequest(w, userID, "user id")
	if !ok {
		return
	}

	var req registerPushTokenRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	platform := strings.TrimSpace(req.Platform)
	if platform != "ios" {
		writeError(w, http.StatusBadRequest, "platform must be ios")
		return
	}
	token := strings.TrimSpace(req.Token)
	if token == "" || len(token) > maxPushTokenLength {
		writeError(w, http.StatusBadRequest, "token is required and must be at most 512 characters")
		return
	}
	bundleID := strings.TrimSpace(req.BundleID)
	if bundleID == "" || len(bundleID) > maxPushBundleIDLength {
		writeError(w, http.StatusBadRequest, "bundle_id is required and must be at most 255 characters")
		return
	}
	environment := strings.TrimSpace(req.Environment)
	if environment != "production" && environment != "sandbox" {
		writeError(w, http.StatusBadRequest, "environment must be production or sandbox")
		return
	}

	row, err := h.Queries.UpsertUserPushToken(r.Context(), db.UpsertUserPushTokenParams{
		UserID:      userUUID,
		Platform:    platform,
		Token:       token,
		BundleID:    bundleID,
		Environment: environment,
	})
	if err != nil {
		slog.Warn("RegisterPushToken failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to register push token")
		return
	}

	writeJSON(w, http.StatusOK, pushTokenToResponse(row))
}

// DeletePushToken removes the authenticated user's device token on logout or 401 cleanup.
func (h *Handler) DeletePushToken(w http.ResponseWriter, r *http.Request) {
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}
	userUUID, ok := parseUUIDOrBadRequest(w, userID, "user id")
	if !ok {
		return
	}

	var req deletePushTokenRequest
	if r.Body != nil {
		err := json.NewDecoder(r.Body).Decode(&req)
		if err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
	}
	if strings.TrimSpace(req.Token) == "" {
		req.Token = r.URL.Query().Get("token")
	}
	if strings.TrimSpace(req.BundleID) == "" {
		req.BundleID = r.URL.Query().Get("bundle_id")
	}

	token := strings.TrimSpace(req.Token)
	if token == "" || len(token) > maxPushTokenLength {
		writeError(w, http.StatusBadRequest, "token is required")
		return
	}
	bundleID := strings.TrimSpace(req.BundleID)

	if _, err := h.Queries.DeleteUserPushTokenByUserAndToken(r.Context(), db.DeleteUserPushTokenByUserAndTokenParams{
		UserID:   userUUID,
		Token:    token,
		BundleID: bundleID,
	}); err != nil {
		slog.Warn("DeletePushToken failed", append(logger.RequestAttrs(r), "error", err)...)
		writeError(w, http.StatusInternalServerError, "failed to delete push token")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}
