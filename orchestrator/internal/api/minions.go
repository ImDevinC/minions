// Package api provides HTTP handlers and routing for the orchestrator.
package api

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/imdevinc/minions/orchestrator/internal/db"
	"github.com/imdevinc/minions/orchestrator/internal/k8s"
	"github.com/imdevinc/minions/orchestrator/internal/webhook"
)

// SSEDisconnector handles disconnecting SSE streams from minions.
type SSEDisconnector interface {
	// Disconnect stops streaming events for a minion.
	Disconnect(minionID uuid.UUID)
}

// MinionHandler handles minion-related HTTP endpoints.
type MinionHandler struct {
	users                *db.UserStore
	minions              *db.MinionStore
	events               *db.EventStore
	podTerminator        k8s.PodTerminator
	notifier             webhook.Notifier
	sse                  SSEDisconnector
	defaultModel         string
	workflowDiscordToken string
	logger               *slog.Logger
}

// MinionHandlerConfig holds dependencies for MinionHandler.
type MinionHandlerConfig struct {
	Users                *db.UserStore
	Minions              *db.MinionStore
	Events               *db.EventStore
	PodTerminator        k8s.PodTerminator
	Notifier             webhook.Notifier
	SSE                  SSEDisconnector
	DefaultModel         string
	WorkflowDiscordToken string
	Logger               *slog.Logger
}

// NewMinionHandler creates a new MinionHandler.
func NewMinionHandler(cfg MinionHandlerConfig) *MinionHandler {
	return &MinionHandler{
		users:                cfg.Users,
		minions:              cfg.Minions,
		events:               cfg.Events,
		podTerminator:        cfg.PodTerminator,
		notifier:             cfg.Notifier,
		sse:                  cfg.SSE,
		defaultModel:         cfg.DefaultModel,
		workflowDiscordToken: cfg.WorkflowDiscordToken,
		logger:               cfg.Logger,
	}
}

// CreateMinionRequest is the request body for POST /api/minions.
type CreateMinionRequest struct {
	Repo                       string `json:"repo"`
	Task                       string `json:"task"`
	Model                      string `json:"model"`
	Platform                   string `json:"platform,omitempty"`
	InitialStatus              string `json:"initial_status,omitempty"`
	ClarificationQuestion      string `json:"clarification_question,omitempty"`
	ClarificationMessageID     string `json:"clarification_message_id,omitempty"`
	MatrixClarificationEventID string `json:"matrix_clarification_event_id,omitempty"`
	DiscordMessageID           string `json:"discord_message_id"`
	DiscordChannelID           string `json:"discord_channel_id"`
	DiscordUserID              string `json:"discord_user_id"`
	DiscordUsername            string `json:"discord_username"`
	MatrixEventID              string `json:"matrix_event_id,omitempty"`
	MatrixRoomID               string `json:"matrix_room_id,omitempty"`
	MatrixUserID               string `json:"matrix_user_id,omitempty"`
	// GitHub PR feedback flow fields
	Branch          string `json:"branch,omitempty"`            // Target branch to clone
	SourcePRURL     string `json:"source_pr_url,omitempty"`     // PR URL being addressed
	GitHubCommentID string `json:"github_comment_id,omitempty"` // Comment ID that triggered this
	GitHubUserID    string `json:"github_user_id,omitempty"`    // GitHub user ID
	GitHubUsername  string `json:"github_username,omitempty"`   // GitHub username
}

// CreateMinionResponse is the response body for POST /api/minions.
type CreateMinionResponse struct {
	Question   *string `json:"clarification_question,omitempty"`
	QuestionID *string `json:"clarification_message_id,omitempty"`
	ID         string  `json:"id"`
	Status     string  `json:"status"`
	Repo       string  `json:"repo"`
	Task       string  `json:"task"`
	CreatedAt  string  `json:"created_at"`
	Duplicate  bool    `json:"duplicate,omitempty"` // true if returning existing minion
}

// ErrorResponse is a standard error response.
type ErrorResponse struct {
	Error string `json:"error"`
	Code  string `json:"code,omitempty"`
}

// repoRegex validates repo format: owner/repo with optional subgroups for nested repos
var repoRegex = regexp.MustCompile(`^[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+(/[a-zA-Z0-9_.-]+)*$`)

// MaxRequestBodySize is the maximum allowed request body size (2MB).
// Slightly larger than MaxTaskLength to account for JSON overhead.
const MaxRequestBodySize = 2 << 20 // 2MB

// MaxTaskLength is the maximum allowed task content length (1MB).
const MaxTaskLength = 1 << 20 // 1MB

// HandleCreate handles POST /api/minions.
func (h *MinionHandler) HandleCreate(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodySize)

	var req CreateMinionRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid request body", "")
		return
	}

	// Determine platform (default to discord for backward compatibility)
	platform := db.PlatformDiscord
	if req.Platform != "" {
		switch db.Platform(req.Platform) {
		case db.PlatformDiscord:
			platform = db.PlatformDiscord
		case db.PlatformMatrix:
			platform = db.PlatformMatrix
		case db.PlatformGitHub:
			platform = db.PlatformGitHub
		default:
			h.writeError(w, http.StatusBadRequest, "invalid platform: must be discord, matrix, or github", "INVALID_PLATFORM")
			return
		}
	}

	// Validate required fields based on platform
	if req.Repo == "" || req.Task == "" {
		h.writeError(w, http.StatusBadRequest, "missing required fields: repo, task", "")
		return
	}

	// Platform-specific validation
	if platform == db.PlatformDiscord && req.DiscordUserID == "" {
		h.writeError(w, http.StatusBadRequest, "missing required field: discord_user_id", "")
		return
	}
	if platform == db.PlatformMatrix && req.MatrixUserID == "" {
		h.writeError(w, http.StatusBadRequest, "missing required field: matrix_user_id", "")
		return
	}
	if platform == db.PlatformGitHub && req.GitHubUserID == "" {
		h.writeError(w, http.StatusBadRequest, "missing required field: github_user_id", "")
		return
	}

	// Validate task length
	if len(req.Task) > MaxTaskLength {
		h.writeError(w, http.StatusBadRequest, "task exceeds maximum length of 1MB", "TASK_TOO_LONG")
		return
	}

	// Apply default model if not specified
	if req.Model == "" {
		req.Model = h.defaultModel
	}

	// Validate repo format
	if !repoRegex.MatchString(req.Repo) {
		h.writeError(w, http.StatusBadRequest, "invalid repo format: expected owner/repo", "INVALID_REPO")
		return
	}
	staged := !(platform == db.PlatformGitHub && req.Branch != "" && req.SourcePRURL != "" && req.GitHubCommentID != "")
	if staged {
		if strings.Count(req.Repo, "/") != 1 || req.Branch != "" || req.SourcePRURL != "" {
			h.writeError(w, http.StatusBadRequest, "new tasks require a GitHub owner/repository and use its default branch", "INVALID_WORKFLOW_TARGET")
			return
		}
		if platform == db.PlatformDiscord && !h.workflowDiscordAuthorized(r) {
			h.writeError(w, http.StatusForbidden, "workflow requires the authorized Discord adapter", "WORKFLOW_ACCESS_DENIED")
			return
		}
	}

	// Validate and map initial status
	initialStatus := db.StatusPending
	if req.InitialStatus != "" {
		switch db.MinionStatus(req.InitialStatus) {
		case db.StatusPending:
			initialStatus = db.StatusPending
		case db.StatusAwaitingClarification:
			initialStatus = db.StatusAwaitingClarification
		default:
			h.writeError(w, http.StatusBadRequest, "invalid initial_status: must be pending or awaiting_clarification", "INVALID_STATUS")
			return
		}
	}

	if initialStatus == db.StatusAwaitingClarification && req.ClarificationQuestion == "" {
		h.writeError(w, http.StatusBadRequest, "clarification_question is required when initial_status is awaiting_clarification", "MISSING_QUESTION")
		return
	}
	if staged && platform == db.PlatformDiscord && initialStatus == db.StatusAwaitingClarification &&
		(req.DiscordMessageID == "" || req.DiscordChannelID == "" || len(req.ClarificationQuestion) > 1500) {
		h.writeError(w, http.StatusBadRequest, "workflow clarification requires a Discord message, channel, and a short question", "INVALID_CLARIFICATION")
		return
	}

	// Normalize repo (trim whitespace)
	req.Repo = strings.TrimSpace(req.Repo)

	// Get or create user based on platform
	var user *db.User
	var created bool
	var err error
	switch platform {
	case db.PlatformDiscord:
		user, created, err = h.users.GetOrCreate(r.Context(), req.DiscordUserID, req.DiscordUsername)
		if err != nil {
			h.logger.Error("failed to get or create user", "error", err, "discord_id", req.DiscordUserID)
			h.writeError(w, http.StatusInternalServerError, "internal server error", "")
			return
		}
		if created {
			h.logger.Info("created new user", "user_id", user.ID, "discord_id", req.DiscordUserID)
		}
	case db.PlatformMatrix:
		user, created, err = h.users.GetOrCreateByMatrixID(r.Context(), req.MatrixUserID)
		if err != nil {
			h.logger.Error("failed to get or create user", "error", err, "matrix_id", req.MatrixUserID)
			h.writeError(w, http.StatusInternalServerError, "internal server error", "")
			return
		}
		if created {
			h.logger.Info("created new user", "user_id", user.ID, "matrix_id", req.MatrixUserID)
		}
	case db.PlatformGitHub:
		user, created, err = h.users.GetOrCreateByGitHubID(r.Context(), req.GitHubUserID, req.GitHubUsername)
		if err != nil {
			h.logger.Error("failed to get or create user", "error", err, "github_id", req.GitHubUserID)
			h.writeError(w, http.StatusInternalServerError, "internal server error", "")
			return
		}
		if created {
			h.logger.Info("created new user", "user_id", user.ID, "github_id", req.GitHubUserID)
		}
	}

	// Create minion (with duplicate detection)
	result, err := h.minions.CreateOrFindDuplicate(r.Context(), db.CreateMinionParams{
		Pilot:                      staged,
		UserID:                     user.ID,
		Repo:                       req.Repo,
		Task:                       req.Task,
		Model:                      req.Model,
		Status:                     initialStatus,
		Platform:                   platform,
		ClarificationQuestion:      req.ClarificationQuestion,
		ClarificationMessageID:     req.ClarificationMessageID,
		MatrixClarificationEventID: req.MatrixClarificationEventID,
		DiscordMessageID:           req.DiscordMessageID,
		DiscordChannelID:           req.DiscordChannelID,
		MatrixEventID:              req.MatrixEventID,
		MatrixRoomID:               req.MatrixRoomID,
		Branch:                     req.Branch,
		SourcePRURL:                req.SourcePRURL,
		GitHubCommentID:            req.GitHubCommentID,
	})
	if err != nil {
		switch {
		case errors.Is(err, db.ErrRateLimitExceeded):
			h.writeError(w, http.StatusTooManyRequests, "rate limit exceeded: maximum 10 minions per hour", "RATE_LIMIT_EXCEEDED")
			return
		case errors.Is(err, db.ErrConcurrentLimitExceeded):
			h.writeError(w, http.StatusTooManyRequests, "concurrent limit exceeded: maximum 3 pending/running minions", "CONCURRENT_LIMIT_EXCEEDED")
			return
		}
		h.logger.Error("failed to create minion", "error", err, "user_id", user.ID)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	minion := result.Minion

	if result.WasDuplicate {
		h.logger.Info("duplicate minion detected",
			"minion_id", minion.ID,
			"user_id", user.ID,
			"repo", req.Repo,
		)
	} else {
		h.logger.Info("created minion",
			"minion_id", minion.ID,
			"user_id", user.ID,
			"repo", req.Repo,
			"model", req.Model,
		)
	}

	resp := CreateMinionResponse{
		Question:   minion.ClarificationQuestion,
		QuestionID: minion.ClarificationMessageID,
		ID:         minion.ID.String(),
		Status:     string(minion.Status),
		Repo:       minion.Repo,
		Task:       minion.Task,
		CreatedAt:  minion.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		Duplicate:  result.WasDuplicate,
	}

	w.Header().Set("Content-Type", "application/json")
	// Return 200 for duplicate (existing resource), 201 for newly created
	if result.WasDuplicate {
		w.WriteHeader(http.StatusOK)
	} else {
		w.WriteHeader(http.StatusCreated)
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}

func (h *MinionHandler) writeError(w http.ResponseWriter, status int, message, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(ErrorResponse{Error: message, Code: code})
}

// ListMinionResponse is a single minion in the list response.
type ListMinionResponse struct {
	ID        string  `json:"id"`
	Status    string  `json:"status"`
	Repo      string  `json:"repo"`
	Task      string  `json:"task"`
	Model     string  `json:"model"`
	Platform  string  `json:"platform"`
	PRURL     *string `json:"pr_url,omitempty"`
	Error     *string `json:"error,omitempty"`
	CostUSD   float64 `json:"cost_usd"`
	CreatedAt string  `json:"created_at"`
}

// HandleList handles GET /api/minions.
// Query params:
//   - status: filter by status (pending, running, completed, failed, etc.)
//   - statuses: comma-separated status filters (overrides status when present)
//   - limit: max results (default 50, max 200)
//   - offset: pagination offset (default 0)
func (h *MinionHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	params := db.ListMinionsParams{}

	query := r.URL.Query()

	parseStatus := func(raw string) (db.MinionStatus, bool) {
		status := db.MinionStatus(strings.TrimSpace(raw))
		switch status {
		case db.StatusPending, db.StatusAwaitingClarification, db.StatusRunning,
			db.StatusCompleted, db.StatusFailed, db.StatusTerminated:
			return status, true
		default:
			return "", false
		}
	}

	// Parse statuses filter (takes precedence over single status)
	if statusesStr := query.Get("statuses"); statusesStr != "" {
		parts := strings.Split(statusesStr, ",")
		statuses := make([]db.MinionStatus, 0, len(parts))
		for _, part := range parts {
			status, ok := parseStatus(part)
			if !ok {
				h.writeError(w, http.StatusBadRequest, "invalid status value", "INVALID_STATUS")
				return
			}
			statuses = append(statuses, status)
		}
		if len(statuses) == 0 {
			h.writeError(w, http.StatusBadRequest, "invalid status value", "INVALID_STATUS")
			return
		}
		params.Statuses = statuses
	} else if statusStr := query.Get("status"); statusStr != "" {
		status, ok := parseStatus(statusStr)
		if !ok {
			h.writeError(w, http.StatusBadRequest, "invalid status value", "INVALID_STATUS")
			return
		}
		params.Status = &status
	}

	// Parse limit
	if limitStr := query.Get("limit"); limitStr != "" {
		limit, err := strconv.Atoi(limitStr)
		if err != nil || limit < 1 {
			h.writeError(w, http.StatusBadRequest, "limit must be a positive integer", "INVALID_LIMIT")
			return
		}
		params.Limit = limit
	}

	// Parse offset
	if offsetStr := query.Get("offset"); offsetStr != "" {
		offset, err := strconv.Atoi(offsetStr)
		if err != nil || offset < 0 {
			h.writeError(w, http.StatusBadRequest, "offset must be a non-negative integer", "INVALID_OFFSET")
			return
		}
		params.Offset = offset
	}

	minions, err := h.minions.List(r.Context(), params)
	if err != nil {
		h.logger.Error("failed to list minions", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	resp := make([]ListMinionResponse, len(minions))
	for i, m := range minions {
		resp[i] = ListMinionResponse{
			ID:        m.ID.String(),
			Status:    string(m.Status),
			Repo:      m.Repo,
			Task:      m.Task,
			Model:     m.Model,
			Platform:  string(m.Platform),
			PRURL:     m.PRURL,
			Error:     m.Error,
			CostUSD:   m.CostUSD,
			CreatedAt: m.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}

// GetMinionResponse is the response body for GET /api/minions/:id.
type GetMinionResponse struct {
	ID                     string         `json:"id"`
	UserID                 string         `json:"user_id"`
	Repo                   string         `json:"repo"`
	Task                   string         `json:"task"`
	Model                  string         `json:"model"`
	Status                 string         `json:"status"`
	Platform               string         `json:"platform"`
	ClarificationQuestion  *string        `json:"clarification_question,omitempty"`
	ClarificationAnswer    *string        `json:"clarification_answer,omitempty"`
	ClarificationMessageID *string        `json:"clarification_message_id,omitempty"`
	InputTokens            int64          `json:"input_tokens"`
	OutputTokens           int64          `json:"output_tokens"`
	CostUSD                float64        `json:"cost_usd"`
	PRURL                  *string        `json:"pr_url,omitempty"`
	Error                  *string        `json:"error,omitempty"`
	SessionID              *string        `json:"session_id,omitempty"`
	PodName                *string        `json:"pod_name,omitempty"`
	DiscordMessageID       *string        `json:"discord_message_id,omitempty"`
	DiscordChannelID       *string        `json:"discord_channel_id,omitempty"`
	CreatedAt              string         `json:"created_at"`
	StartedAt              *string        `json:"started_at,omitempty"`
	CompletedAt            *string        `json:"completed_at,omitempty"`
	LastActivityAt         string         `json:"last_activity_at"`
	Events                 []EventSummary `json:"events"`
	WorkflowStep           string         `json:"workflow_step,omitempty"`
	Verification           string         `json:"verification,omitempty"`
}

// EventSummary is a single event in the minion detail response.
type EventSummary struct {
	ID        string         `json:"id"`
	Timestamp string         `json:"timestamp"`
	EventType string         `json:"event_type"`
	Content   map[string]any `json:"content"`
}

// HandleGet handles GET /api/minions/{id}.
func (h *MinionHandler) HandleGet(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid minion id", "INVALID_ID")
		return
	}

	minion, err := h.minions.GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			h.writeError(w, http.StatusNotFound, "minion not found", "NOT_FOUND")
			return
		}
		h.logger.Error("failed to get minion", "error", err, "minion_id", id)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	// Fetch all events for terminal minions (no limit), last 100 for active ones
	const recentEventLimit = 100
	eventLimit := recentEventLimit
	if minion.Status == db.StatusCompleted || minion.Status == db.StatusFailed || minion.Status == db.StatusTerminated {
		eventLimit = 100000
	}
	events, err := h.events.GetRecentEvents(r.Context(), id, eventLimit)
	if err != nil {
		h.logger.Error("failed to get events", "error", err, "minion_id", id)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	// Build response
	resp := GetMinionResponse{
		ID:                     minion.ID.String(),
		UserID:                 minion.UserID.String(),
		Repo:                   minion.Repo,
		Task:                   minion.Task,
		Model:                  minion.Model,
		Status:                 string(minion.Status),
		Platform:               string(minion.Platform),
		ClarificationQuestion:  minion.ClarificationQuestion,
		ClarificationAnswer:    minion.ClarificationAnswer,
		ClarificationMessageID: minion.ClarificationMessageID,
		InputTokens:            minion.InputTokens + minion.CacheReadTokens,
		OutputTokens:           minion.OutputTokens + minion.ReasoningTokens + minion.CacheWriteTokens,
		CostUSD:                minion.CostUSD,
		PRURL:                  minion.PRURL,
		Error:                  minion.Error,
		SessionID:              minion.SessionID,
		PodName:                minion.PodName,
		DiscordMessageID:       minion.DiscordMessageID,
		DiscordChannelID:       minion.DiscordChannelID,
		CreatedAt:              minion.CreatedAt.Format("2006-01-02T15:04:05Z07:00"),
		LastActivityAt:         minion.LastActivityAt.Format("2006-01-02T15:04:05Z07:00"),
		Events:                 make([]EventSummary, len(events)),
	}
	resp.WorkflowStep, resp.Verification, err = h.minions.PilotProgress(r.Context(), id)
	if err != nil {
		h.logger.Error("failed to read workflow progress", "error", err, "minion_id", id)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	if minion.StartedAt != nil {
		ts := minion.StartedAt.Format("2006-01-02T15:04:05Z07:00")
		resp.StartedAt = &ts
	}
	if minion.CompletedAt != nil {
		ts := minion.CompletedAt.Format("2006-01-02T15:04:05Z07:00")
		resp.CompletedAt = &ts
	}

	for i, e := range events {
		resp.Events[i] = EventSummary{
			ID:        e.ID.String(),
			Timestamp: e.Timestamp.Format("2006-01-02T15:04:05Z07:00"),
			EventType: e.EventType,
			Content:   e.Content,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}

// DeleteMinionResponse is the response body for DELETE /api/minions/{id}.
type DeleteMinionResponse struct {
	Success bool `json:"success"`
}

// HandleDelete handles DELETE /api/minions/{id}.
// Terminates the pod, updates status to 'terminated', and notifies Discord.
// Returns success=true even if minion was already in a terminal state (idempotent).
func (h *MinionHandler) HandleDelete(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid minion id", "INVALID_ID")
		return
	}

	// Atomically check status and update to terminated
	result, err := h.minions.Terminate(r.Context(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			h.writeError(w, http.StatusNotFound, "minion not found", "NOT_FOUND")
			return
		}
		h.logger.Error("failed to terminate minion", "error", err, "minion_id", id)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	// If minion was actually terminated (not already terminal), clean up resources
	if result.WasTerminated {
		h.logger.Info("minion terminated",
			"minion_id", id,
			"previous_status", result.PreviousStatus,
		)

		// Clean up SSE connection
		h.sse.Disconnect(id)

		// Terminate pod if one was assigned
		if result.PodName != nil {
			if err := h.podTerminator.TerminatePod(r.Context(), *result.PodName); err != nil {
				// Log but don't fail the request; pod cleanup is best-effort
				h.logger.Error("failed to terminate pod", "error", err, "pod_name", *result.PodName)
			}
		}

		// Notify bot based on platform
		notification := webhook.Notification{
			MinionID: id,
			Type:     webhook.NotifyTerminated,
			Platform: webhook.Platform(result.Platform),
		}
		if result.DiscordChannelID != nil {
			notification.DiscordChannelID = *result.DiscordChannelID
		}
		if result.MatrixRoomID != nil {
			notification.MatrixRoomID = *result.MatrixRoomID
		}
		if notification.DiscordChannelID != "" || notification.MatrixRoomID != "" {
			if err := h.notifier.Notify(r.Context(), notification); err != nil {
				// Log but don't fail the request; notification is best-effort
				h.logger.Error("failed to send termination notification", "error", err, "minion_id", id)
			}
		}
	} else {
		h.logger.Info("minion already in terminal state",
			"minion_id", id,
			"status", result.PreviousStatus,
		)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(DeleteMinionResponse{Success: true}); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}

// CallbackRequest is the request body for POST /api/minions/{id}/callback.
type CallbackRequest struct {
	Status    string  `json:"status"`     // "completed" or "failed"
	PRURL     *string `json:"pr_url"`     // optional, for completed minions
	Error     *string `json:"error"`      // optional, for failed minions
	SessionID *string `json:"session_id"` // optional, opencode session ID
}

// CallbackResponse is the response body for POST /api/minions/{id}/callback.
type CallbackResponse struct {
	Success bool `json:"success"`
}

// HandleCallback handles POST /api/minions/{id}/callback.
// Updates minion with completion data and notifies Discord.
func (h *MinionHandler) HandleCallback(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodySize)

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid minion id", "INVALID_ID")
		return
	}

	var req CallbackRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid request body", "")
		return
	}

	// Validate status
	var status db.MinionStatus
	switch req.Status {
	case "completed":
		status = db.StatusCompleted
	case "failed":
		status = db.StatusFailed
	default:
		h.writeError(w, http.StatusBadRequest, "status must be 'completed' or 'failed'", "INVALID_STATUS")
		return
	}

	// If devbox reports completed but no PR was created, check for session errors.
	// This catches cases where OpenCode failed (e.g., model not found) but the
	// session still transitioned to idle, causing devbox to report success.
	if status == db.StatusCompleted && req.PRURL == nil {
		if errMsg, err := h.events.GetLatestSessionError(r.Context(), id); err != nil {
			h.logger.Warn("failed to check for session errors", "error", err, "minion_id", id)
			// Continue with original status - don't fail the request
		} else if errMsg != "" {
			h.logger.Info("overriding completed status due to session errors",
				"minion_id", id,
				"error", errMsg,
			)
			status = db.StatusFailed
			req.Error = &errMsg
		}
	}

	// Complete the minion
	result, err := h.minions.Complete(r.Context(), db.CompleteParams{
		ID:        id,
		Status:    status,
		PRURL:     req.PRURL,
		Error:     req.Error,
		SessionID: req.SessionID,
	})
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			h.writeError(w, http.StatusNotFound, "minion not found", "NOT_FOUND")
			return
		}
		h.logger.Error("failed to complete minion", "error", err, "minion_id", id)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	// Clean up SSE connection
	h.sse.Disconnect(id)

	// If minion was actually updated, notify bot based on platform
	hasNotificationTarget := result.DiscordChannelID != nil || result.MatrixRoomID != nil
	if result.WasUpdated && hasNotificationTarget {
		var notifyType webhook.NotificationType
		var prURL, errMsg, summary string
		if status == db.StatusCompleted {
			notifyType = webhook.NotifyCompleted
			if req.PRURL != nil {
				prURL = *req.PRURL
			}
			// Fetch the last assistant message as the summary
			if summaryText, err := h.events.GetLastAssistantMessage(r.Context(), id); err != nil {
				h.logger.Warn("failed to fetch summary message", "error", err, "minion_id", id)
			} else {
				summary = summaryText
			}
		} else {
			notifyType = webhook.NotifyFailed
			if req.Error != nil {
				errMsg = *req.Error
			}
		}

		notification := webhook.Notification{
			MinionID: id,
			Type:     notifyType,
			Platform: webhook.Platform(result.Platform),
			PRURL:    prURL,
			Error:    errMsg,
			Summary:  summary,
		}
		if result.DiscordChannelID != nil {
			notification.DiscordChannelID = *result.DiscordChannelID
		}
		if result.MatrixRoomID != nil {
			notification.MatrixRoomID = *result.MatrixRoomID
		}
		if err := h.notifier.Notify(r.Context(), notification); err != nil {
			// Log but don't fail the request; notification is best-effort
			h.logger.Error("failed to send completion notification", "error", err, "minion_id", id)
		}

		h.logger.Info("minion callback processed",
			"minion_id", id,
			"status", status,
			"previous_status", result.PreviousStatus,
		)
	} else {
		h.logger.Info("minion already in terminal state",
			"minion_id", id,
			"status", result.PreviousStatus,
		)
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(CallbackResponse{Success: true}); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}

// StatsResponse is the response body for GET /api/stats.
type StatsResponse struct {
	TotalCostUSD      float64              `json:"total_cost_usd"`
	TotalInputTokens  int64                `json:"total_input_tokens"`
	TotalOutputTokens int64                `json:"total_output_tokens"`
	ByModel           []ModelStatsResponse `json:"by_model"`
}

// ModelStatsResponse is per-model statistics in the stats response.
type ModelStatsResponse struct {
	Model        string  `json:"model"`
	CostUSD      float64 `json:"cost_usd"`
	InputTokens  int64   `json:"input_tokens"`
	OutputTokens int64   `json:"output_tokens"`
	Count        int64   `json:"count"`
}

// HandleStats handles GET /api/stats.
// Returns aggregate statistics across all minions.
func (h *MinionHandler) HandleStats(w http.ResponseWriter, r *http.Request) {
	stats, err := h.minions.GetStats(r.Context())
	if err != nil {
		h.logger.Error("failed to get stats", "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	resp := StatsResponse{
		TotalCostUSD:      stats.TotalCostUSD,
		TotalInputTokens:  stats.TotalInputTokens,
		TotalOutputTokens: stats.TotalOutputTokens,
		ByModel:           make([]ModelStatsResponse, len(stats.ByModel)),
	}

	for i, ms := range stats.ByModel {
		resp.ByModel[i] = ModelStatsResponse{
			Model:        ms.Model,
			CostUSD:      ms.CostUSD,
			InputTokens:  ms.InputTokens,
			OutputTokens: ms.OutputTokens,
			Count:        ms.Count,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}

// ClarificationRequest is the request body for PATCH /api/minions/{id}/clarification.
type ClarificationRequest struct {
	Question         string `json:"question"`
	DiscordMessageID string `json:"discord_message_id"`
}

// ClarificationAnswerRequest is the request body for PATCH /api/minions/{id}/clarification-answer.
type ClarificationAnswerRequest struct {
	Answer   string `json:"answer"`
	Author   string `json:"author,omitempty"`
	Channel  string `json:"channel,omitempty"`
	Expected string `json:"expected,omitempty"`
	Question string `json:"question,omitempty"`
	Message  string `json:"message,omitempty"`
	UseSaved bool   `json:"use_saved,omitempty"`
}

// ClarificationResponse is the response body for PATCH /api/minions/{id}/clarification.
type ClarificationResponse struct {
	Success bool `json:"success"`
}

// HandleClarification handles PATCH /api/minions/{id}/clarification.
// Updates minion status to awaiting_clarification with the question.
func (h *MinionHandler) HandleClarification(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid minion id", "INVALID_ID")
		return
	}

	var req ClarificationRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid request body", "")
		return
	}

	// Validate required fields
	if req.Question == "" {
		h.writeError(w, http.StatusBadRequest, "question is required", "MISSING_QUESTION")
		return
	}
	if req.DiscordMessageID == "" {
		h.writeError(w, http.StatusBadRequest, "discord_message_id is required", "MISSING_DISCORD_MESSAGE_ID")
		return
	}

	round, err := h.minions.PilotRound(r.Context(), id)
	if err == nil && round > 0 {
		if !h.workflowDiscordAuthorized(r) {
			h.writeError(w, http.StatusForbidden, "workflow question requires the authorized Discord adapter", "WORKFLOW_ACCESS_DENIED")
			return
		}
		err = h.minions.BindPilotQuestion(r.Context(), id, req.Question, req.DiscordMessageID)
	} else if err == nil {
		err = h.minions.SetClarification(r.Context(), db.SetClarificationParams{
			ID: id, Question: req.Question, ClarificationMessageID: req.DiscordMessageID,
		})
	}
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			h.writeError(w, http.StatusNotFound, "minion not found", "NOT_FOUND")
			return
		}
		if errors.Is(err, db.ErrInvalidStatusTransition) {
			h.writeError(w, http.StatusConflict, "minion is not in pending status", "INVALID_STATUS")
			return
		}
		h.logger.Error("failed to set clarification", "error", err, "minion_id", id)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	h.logger.Info("clarification set",
		"minion_id", id,
		"discord_message_id", req.DiscordMessageID,
	)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(ClarificationResponse{Success: true}); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}

// HandleClarificationAnswer handles PATCH /api/minions/{id}/clarification-answer.
// Sets the user's answer and transitions the minion back to pending status.
func (h *MinionHandler) HandleClarificationAnswer(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBodySize)

	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid minion id", "INVALID_ID")
		return
	}

	var req ClarificationAnswerRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid request body", "")
		return
	}

	// Validate required field
	if req.Answer == "" {
		h.writeError(w, http.StatusBadRequest, "answer is required", "MISSING_ANSWER")
		return
	}

	saveOnly := chi.URLParam(r, "draft") != ""

	// Set clarification answer
	round, err := h.minions.PilotRound(r.Context(), id)
	if err == nil && round > 0 && req.Author != "" {
		if !h.workflowDiscordAuthorized(r) {
			h.writeError(w, http.StatusForbidden, "workflow reply requires the authorized Discord adapter", "WORKFLOW_ACCESS_DENIED")
			return
		}
		if len(req.Answer) > 8000 || len(req.Question) > 1500 || (req.Question == "") != (req.Message == "") ||
			(saveOnly && (req.UseSaved || req.Question != "")) {
			h.writeError(w, http.StatusBadRequest, "invalid workflow clarification", "INVALID_CLARIFICATION")
			return
		}
		err = h.minions.ApplyPilotReply(r.Context(), db.PilotReply{ID: id, Answer: req.Answer, Author: req.Author,
			Channel: req.Channel, Expected: req.Expected, Question: req.Question, Message: req.Message, SaveOnly: saveOnly, UseSaved: req.UseSaved})
	} else if err == nil {
		if saveOnly || req.UseSaved {
			h.writeError(w, http.StatusBadRequest, "invalid workflow clarification", "INVALID_CLARIFICATION")
			return
		}
		err = h.minions.SetClarificationAnswer(r.Context(), db.SetClarificationAnswerParams{ID: id, Answer: req.Answer})
	}
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			h.writeError(w, http.StatusNotFound, "minion not found", "NOT_FOUND")
			return
		}
		if errors.Is(err, db.ErrInvalidStatusTransition) {
			h.writeError(w, http.StatusConflict, "minion is not awaiting clarification", "INVALID_STATUS")
			return
		}
		h.logger.Error("failed to set clarification answer", "error", err, "minion_id", id)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	h.logger.Info("clarification answer set",
		"minion_id", id,
		"saved_for_recheck", saveOnly,
	)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(ClarificationResponse{Success: true}); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}

// workflowDiscordAuthorized checks the additional adapter token when configured.
func (h *MinionHandler) workflowDiscordAuthorized(r *http.Request) bool {
	return h.workflowDiscordToken == "" || subtle.ConstantTimeCompare([]byte(h.workflowDiscordToken), []byte(r.Header.Get("X-Minions-Workflow-Token"))) == 1
}

// GetEventsSinceResponse is the response body for GET /api/minions/{id}/events.
type GetEventsSinceResponse struct {
	Events []EventSummary `json:"events"`
}

// HandleGetEvents handles GET /api/minions/{id}/events.
// Query params:
//   - since: ISO8601 timestamp, returns events with timestamp > since
//   - limit: max events to return (default 1000, max 10000)
//
// Used for WebSocket reconnection to fetch missed events.
func (h *MinionHandler) HandleGetEvents(w http.ResponseWriter, r *http.Request) {
	idStr := chi.URLParam(r, "id")
	id, err := uuid.Parse(idStr)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid minion id", "INVALID_ID")
		return
	}

	// Parse 'since' timestamp
	sinceStr := r.URL.Query().Get("since")
	if sinceStr == "" {
		h.writeError(w, http.StatusBadRequest, "since parameter is required", "MISSING_SINCE")
		return
	}

	since, err := parseTimestamp(sinceStr)
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid since timestamp (use ISO8601 format)", "INVALID_SINCE")
		return
	}

	// Parse optional limit
	limit := 1000
	if limitStr := r.URL.Query().Get("limit"); limitStr != "" {
		limit, err = strconv.Atoi(limitStr)
		if err != nil || limit < 1 {
			h.writeError(w, http.StatusBadRequest, "limit must be a positive integer", "INVALID_LIMIT")
			return
		}
	}

	// Verify minion exists
	_, err = h.minions.GetByID(r.Context(), id)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			h.writeError(w, http.StatusNotFound, "minion not found", "NOT_FOUND")
			return
		}
		h.logger.Error("failed to get minion", "error", err, "minion_id", id)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	// Fetch events since the given timestamp
	events, err := h.events.GetEventsSince(r.Context(), id, since, limit)
	if err != nil {
		h.logger.Error("failed to get events", "error", err, "minion_id", id)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	resp := GetEventsSinceResponse{
		Events: make([]EventSummary, len(events)),
	}
	for i, e := range events {
		resp.Events[i] = EventSummary{
			ID:        e.ID.String(),
			Timestamp: e.Timestamp.Format("2006-01-02T15:04:05Z07:00"),
			EventType: e.EventType,
			Content:   e.Content,
		}
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}

// parseTimestamp parses an ISO8601 timestamp string.
// Supports both RFC3339 (with timezone) and RFC3339Nano (with nanoseconds).
func parseTimestamp(s string) (time.Time, error) {
	// Try RFC3339Nano first (includes sub-second precision)
	t, err := time.Parse(time.RFC3339Nano, s)
	if err == nil {
		return t, nil
	}
	// Fall back to RFC3339
	return time.Parse(time.RFC3339, s)
}

// HandleWorkflowReference returns a bounded run summary to the Discord adapter.
func (h *MinionHandler) HandleWorkflowReference(w http.ResponseWriter, r *http.Request) {
	if !h.workflowDiscordAuthorized(r) {
		h.writeError(w, http.StatusForbidden, "workflow reference requires the authorized Discord adapter", "WORKFLOW_ACCESS_DENIED")
		return
	}
	id, err := uuid.Parse(chi.URLParam(r, "id"))
	if err != nil {
		h.writeError(w, http.StatusBadRequest, "invalid minion id", "INVALID_ID")
		return
	}
	query := r.URL.Query()
	summary, err := h.minions.WorkflowReference(r.Context(), id, query.Get("author"), query.Get("channel"))
	if errors.Is(err, db.ErrNotFound) {
		h.writeError(w, http.StatusNotFound, "minion not found", "NOT_FOUND")
		return
	}
	if err != nil {
		h.logger.Error("failed to get workflow reference", "minion_id", id, "error", err)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(summary); err != nil {
		h.logger.Error("failed to encode workflow reference", "error", err)
	}
}

// HandleGetByClarificationMessageID handles GET /api/minions/by-clarification/{messageId}.
// Looks up a minion by its Discord clarification message ID.
// Includes discord_user_id from the joined users table for reply validation.
func (h *MinionHandler) HandleGetByClarificationMessageID(w http.ResponseWriter, r *http.Request) {
	messageID := chi.URLParam(r, "messageId")
	if messageID == "" {
		h.writeError(w, http.StatusBadRequest, "messageId is required", "MISSING_MESSAGE_ID")
		return
	}

	minion, err := h.minions.GetByClarificationMessageID(r.Context(), messageID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			h.writeError(w, http.StatusNotFound, "minion not found", "NOT_FOUND")
			return
		}
		h.logger.Error("failed to get minion by clarification message ID", "error", err, "message_id", messageID)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	// Return a minimal response with just the fields needed for reply handling
	var discordUserID string
	if minion.OwnerDiscordID != nil {
		discordUserID = *minion.OwnerDiscordID
	}
	var round int
	var pendingAnswer string
	var clarificationAnswer *string
	if h.workflowDiscordAuthorized(r) {
		round, pendingAnswer, err = h.minions.PilotClarification(r.Context(), minion.ID, messageID)
		if err != nil {
			h.writeError(w, http.StatusInternalServerError, "internal server error", "")
			return
		}
		if round > 0 {
			clarificationAnswer = minion.ClarificationAnswer
		}
	}

	resp := struct {
		ID                    string  `json:"id"`
		Repo                  string  `json:"repo"`
		Task                  string  `json:"task"`
		Model                 string  `json:"model"`
		Status                string  `json:"status"`
		ClarificationQuestion *string `json:"clarification_question,omitempty"`
		DiscordChannelID      *string `json:"discord_channel_id,omitempty"`
		DiscordUserID         string  `json:"discord_user_id"`
		WorkflowRound         int     `json:"workflow_round,omitempty"`
		ClarificationAnswer   *string `json:"clarification_answer,omitempty"`
		PendingAnswer         string  `json:"pending_answer,omitempty"`
	}{
		ID:                    minion.ID.String(),
		Repo:                  minion.Repo,
		Task:                  minion.Task,
		Model:                 minion.Model,
		Status:                string(minion.Status),
		ClarificationQuestion: minion.ClarificationQuestion,
		DiscordChannelID:      minion.DiscordChannelID,
		DiscordUserID:         discordUserID,
		WorkflowRound:         round,
		ClarificationAnswer:   clarificationAnswer,
		PendingAnswer:         pendingAnswer,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}

// HandleGetByMatrixClarificationEventID handles GET /api/minions/by-matrix-clarification/{eventId}.
// Looks up a minion by its Matrix clarification event ID.
// Includes matrix_user_id from the joined users table for reply validation.
func (h *MinionHandler) HandleGetByMatrixClarificationEventID(w http.ResponseWriter, r *http.Request) {
	eventID := chi.URLParam(r, "eventId")
	if eventID == "" {
		h.writeError(w, http.StatusBadRequest, "eventId is required", "MISSING_EVENT_ID")
		return
	}

	minion, err := h.minions.GetByMatrixClarificationEventID(r.Context(), eventID)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			h.writeError(w, http.StatusNotFound, "minion not found", "NOT_FOUND")
			return
		}
		h.logger.Error("failed to get minion by matrix clarification event ID", "error", err, "event_id", eventID)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	// Return a minimal response with just the fields needed for reply handling
	var matrixUserID string
	if minion.OwnerMatrixID != nil {
		matrixUserID = *minion.OwnerMatrixID
	}

	resp := struct {
		ID                    string  `json:"id"`
		Repo                  string  `json:"repo"`
		Task                  string  `json:"task"`
		Model                 string  `json:"model"`
		Status                string  `json:"status"`
		ClarificationQuestion *string `json:"clarification_question,omitempty"`
		MatrixRoomID          *string `json:"matrix_room_id,omitempty"`
		MatrixUserID          string  `json:"matrix_user_id"`
	}{
		ID:                    minion.ID.String(),
		Repo:                  minion.Repo,
		Task:                  minion.Task,
		Model:                 minion.Model,
		Status:                string(minion.Status),
		ClarificationQuestion: minion.ClarificationQuestion,
		MatrixRoomID:          minion.MatrixRoomID,
		MatrixUserID:          matrixUserID,
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}

// HandleGetActiveForPR handles GET /api/minions/active-for-pr?pr_url=...
// Returns the active minion (pending/running) for a given PR URL, if any.
// Used by github-webhook to enforce "one minion per PR at a time" rule.
func (h *MinionHandler) HandleGetActiveForPR(w http.ResponseWriter, r *http.Request) {
	prURL := r.URL.Query().Get("pr_url")
	if prURL == "" {
		h.writeError(w, http.StatusBadRequest, "pr_url query parameter is required", "MISSING_PR_URL")
		return
	}

	minion, err := h.minions.GetActiveBySourcePRURL(r.Context(), prURL)
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			h.writeError(w, http.StatusNotFound, "no active minion for this PR", "NOT_FOUND")
			return
		}
		h.logger.Error("failed to get active minion for PR", "error", err, "pr_url", prURL)
		h.writeError(w, http.StatusInternalServerError, "internal server error", "")
		return
	}

	resp := struct {
		ID        string `json:"id"`
		Status    string `json:"status"`
		CreatedAt string `json:"created_at"`
	}{
		ID:        minion.ID.String(),
		Status:    string(minion.Status),
		CreatedAt: minion.CreatedAt.Format(time.RFC3339),
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		h.logger.Error("failed to encode response", "error", err)
	}
}
