package handler

import (
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// UserAccountHandler serves the accounts of console users.
type UserAccountHandler struct {
	accounts *service.UserAccountService
}

// NewUserAccountHandler creates the handler.
func NewUserAccountHandler(accounts *service.UserAccountService) *UserAccountHandler {
	return &UserAccountHandler{accounts: accounts}
}

// userAccountDTO lists its fields explicitly: credentials never leave the server.
type userAccountDTO struct {
	ID           int64      `json:"id"`
	Name         string     `json:"name"`
	Platform     string     `json:"platform"`
	Type         string     `json:"type"`
	Status       string     `json:"status"`
	Paused       bool       `json:"paused"`
	ErrorMessage string     `json:"error_message"`
	Concurrency  int        `json:"concurrency"`
	GatewayID    int64      `json:"gateway_id"`
	GatewayName  string     `json:"gateway_name"`
	Requests24h  int64      `json:"requests_24h"`
	CreatedAt    time.Time  `json:"created_at"`
	LastUsedAt   *time.Time `json:"last_used_at"`
}

func userAccountToDTO(a *service.UserAccount) userAccountDTO {
	return userAccountDTO{
		ID: a.ID, Name: a.Name, Platform: a.Platform, Type: a.Type, Status: a.Status, Paused: !a.Schedulable, ErrorMessage: a.ErrorMessage,
		Concurrency: a.Concurrency, GatewayID: a.GatewayID, GatewayName: a.GatewayName, Requests24h: a.Requests24h, CreatedAt: a.CreatedAt, LastUsedAt: a.LastUsedAt,
	}
}

func (h *UserAccountHandler) user(c *gin.Context) (int64, bool) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
	}
	return subject.UserID, ok
}

func (h *UserAccountHandler) userAndID(c *gin.Context) (userID, id int64, ok bool) {
	if userID, ok = h.user(c); !ok {
		return 0, 0, false
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id < 1 {
		response.ErrorFrom(c, service.ErrUserAccountNotFound)
		return 0, 0, false
	}
	return userID, id, true
}

// List returns the user's accounts.
// GET /api/v1/user/accounts
func (h *UserAccountHandler) List(c *gin.Context) {
	userID, ok := h.user(c)
	if !ok {
		return
	}
	rows, err := h.accounts.List(c.Request.Context(), userID)
	if response.ErrorFrom(c, err) {
		return
	}
	items := make([]userAccountDTO, 0, len(rows))
	for i := range rows {
		items = append(items, userAccountToDTO(&rows[i]))
	}
	response.Success(c, gin.H{"items": items, "disclosure_version": service.UserAccountDisclosureVersion})
}

// StartClaude begins a sign-in.
// POST /api/v1/user/accounts/claude/start
func (h *UserAccountHandler) StartClaude(c *gin.Context) {
	userID, ok := h.user(c)
	if !ok {
		return
	}
	var req struct {
		GatewayID  int64 `json:"gateway_id" binding:"required"`
		SetupToken bool  `json:"setup_token"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.ErrorFrom(c, service.ErrUserAccountInput)
		return
	}
	res, err := h.accounts.StartClaude(c.Request.Context(), userID, req.GatewayID, req.SetupToken)
	if response.ErrorFrom(c, err) {
		return
	}
	c.Header("Cache-Control", "no-store")
	response.Success(c, res)
}

// FinishClaude completes a sign-in and adds the account.
// POST /api/v1/user/accounts/claude/finish
func (h *UserAccountHandler) FinishClaude(c *gin.Context) {
	userID, ok := h.user(c)
	if !ok {
		return
	}
	var req struct {
		SessionID   string `json:"session_id" binding:"required"`
		Code        string `json:"code" binding:"required"`
		Name        string `json:"name" binding:"required"`
		Concurrency int    `json:"concurrency"`
		Disclosure  string `json:"disclosure_version"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.ErrorFrom(c, service.ErrUserAccountInput)
		return
	}
	a, err := h.accounts.FinishClaude(c.Request.Context(), userID, service.FinishClaudeInput{
		SessionID: req.SessionID, Code: req.Code, Name: req.Name, Concurrency: req.Concurrency, Disclosure: req.Disclosure,
	})
	if response.ErrorFrom(c, err) {
		return
	}
	response.Success(c, userAccountToDTO(a))
}

// Update changes an account.
// PUT /api/v1/user/accounts/:id
func (h *UserAccountHandler) Update(c *gin.Context) {
	userID, id, ok := h.userAndID(c)
	if !ok {
		return
	}
	// Only these fields exist: no base URL, header, proxy address or credential.
	var req struct {
		Name        string `json:"name"`
		Concurrency *int   `json:"concurrency"`
		Paused      *bool  `json:"paused"`
		GatewayID   *int64 `json:"gateway_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.ErrorFrom(c, service.ErrUserAccountInput)
		return
	}
	a, err := h.accounts.Update(c.Request.Context(), userID, id, service.UpdateUserAccountInput{
		Name: req.Name, Concurrency: req.Concurrency, Paused: req.Paused, GatewayID: req.GatewayID,
	})
	if response.ErrorFrom(c, err) {
		return
	}
	response.Success(c, userAccountToDTO(a))
}

// Delete removes an account and its credentials.
// DELETE /api/v1/user/accounts/:id
func (h *UserAccountHandler) Delete(c *gin.Context) {
	userID, id, ok := h.userAndID(c)
	if !ok {
		return
	}
	if response.ErrorFrom(c, h.accounts.Delete(c.Request.Context(), userID, id)) {
		return
	}
	response.Success(c, gin.H{"deleted": true})
}
