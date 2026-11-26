package handler

import (
	"net/http"
	"strconv"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egresstunnel"
	"github.com/Wei-Shaw/sub2api/internal/pkg/response"
	middleware2 "github.com/Wei-Shaw/sub2api/internal/server/middleware"
	"github.com/Wei-Shaw/sub2api/internal/service"

	"github.com/gin-gonic/gin"
)

// EgressGatewayHandler serves the gateways of console users.
type EgressGatewayHandler struct {
	gateways *service.EgressGatewayService
}

// NewEgressGatewayHandler creates the handler.
func NewEgressGatewayHandler(gateways *service.EgressGatewayService) *EgressGatewayHandler {
	return &EgressGatewayHandler{gateways: gateways}
}

// egressGatewayDTO lists its fields explicitly: the proxy's port and password must
// not reach users.
type egressGatewayDTO struct {
	ID              int64      `json:"id"`
	Name            string     `json:"name"`
	DeviceID        string     `json:"device_id"`
	Connected       bool       `json:"connected"`
	Streams         int        `json:"streams"`
	ExitIP          string     `json:"exit_ip"`
	Version         string     `json:"version"`
	Capacity        int        `json:"capacity"`
	CapacityLimit   *int       `json:"capacity_limit"`
	Effective       int        `json:"effective_capacity"`
	MeasuredMbps    *float64   `json:"measured_mbps"`
	MeasuredAt      *time.Time `json:"measured_at"`
	Accounts        int        `json:"accounts"`
	UsedConcurrency int        `json:"used_concurrency"`
	CreatedAt       time.Time  `json:"created_at"`
	LastSeenAt      *time.Time `json:"last_seen_at"`
}

func egressGatewayToDTO(g *service.EgressGateway) egressGatewayDTO {
	return egressGatewayDTO{
		ID: g.ID, Name: g.Name, DeviceID: g.DeviceID, Connected: g.Connected, Streams: g.Streams, ExitIP: g.ExitIP,
		Version: g.Version, Capacity: g.Capacity, CapacityLimit: g.CapacityLimit, Effective: g.EffectiveCapacity(),
		MeasuredMbps: g.MeasuredMbps, MeasuredAt: g.MeasuredAt, Accounts: g.Accounts, UsedConcurrency: g.UsedConcurrency,
		CreatedAt: g.CreatedAt, LastSeenAt: g.LastSeenAt,
	}
}

func (h *EgressGatewayHandler) user(c *gin.Context) (int64, bool) {
	subject, ok := middleware2.GetAuthSubjectFromContext(c)
	if !ok {
		response.Unauthorized(c, "User not authenticated")
		return 0, false
	}
	return subject.UserID, true
}

func (h *EgressGatewayHandler) userAndID(c *gin.Context) (userID, id int64, ok bool) {
	if userID, ok = h.user(c); !ok {
		return 0, 0, false
	}
	id, err := strconv.ParseInt(c.Param("id"), 10, 64)
	if err != nil || id < 1 {
		response.ErrorFrom(c, service.ErrEgressGatewayNotFound)
		return 0, 0, false
	}
	return userID, id, true
}

// List returns the user's gateways.
// GET /api/v1/user/egress-gateways
func (h *EgressGatewayHandler) List(c *gin.Context) {
	userID, ok := h.user(c)
	if !ok {
		return
	}
	rows, err := h.gateways.List(c.Request.Context(), userID)
	if response.ErrorFrom(c, err) {
		return
	}
	items := make([]egressGatewayDTO, 0, len(rows))
	for i := range rows {
		items = append(items, egressGatewayToDTO(&rows[i]))
	}
	response.Success(c, gin.H{"items": items, "max": h.gateways.MaxPerUser(), "image": h.gateways.Image()})
}

// CreateEnrollment returns a single-use token.
// POST /api/v1/user/egress-gateways/enrollments
func (h *EgressGatewayHandler) CreateEnrollment(c *gin.Context) {
	userID, ok := h.user(c)
	if !ok {
		return
	}
	var req struct {
		Name string `json:"name" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.ErrorFrom(c, service.ErrEgressNameInvalid)
		return
	}
	token, expiresAt, err := h.gateways.CreateEnrollment(c.Request.Context(), userID, req.Name)
	if response.ErrorFrom(c, err) {
		return
	}
	c.Header("Cache-Control", "no-store")
	response.Success(c, gin.H{"token": token, "expires_at": expiresAt})
}

// Update renames a gateway and sets or removes the owner's limit.
// PUT /api/v1/user/egress-gateways/:id
func (h *EgressGatewayHandler) Update(c *gin.Context) {
	userID, id, ok := h.userAndID(c)
	if !ok {
		return
	}
	var req struct {
		Name          string `json:"name" binding:"required"`
		CapacityLimit *int   `json:"capacity_limit"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		response.BadRequest(c, "Invalid request")
		return
	}
	g, err := h.gateways.Update(c.Request.Context(), userID, id, req.Name, req.CapacityLimit)
	if response.ErrorFrom(c, err) {
		return
	}
	response.Success(c, egressGatewayToDTO(g))
}

// Measure runs an upload test.
// POST /api/v1/user/egress-gateways/:id/measure
func (h *EgressGatewayHandler) Measure(c *gin.Context) {
	userID, id, ok := h.userAndID(c)
	if !ok {
		return
	}
	g, err := h.gateways.Measure(c.Request.Context(), userID, id)
	if response.ErrorFrom(c, err) {
		return
	}
	response.Success(c, egressGatewayToDTO(g))
}

// Revoke cuts a gateway off.
// DELETE /api/v1/user/egress-gateways/:id
func (h *EgressGatewayHandler) Revoke(c *gin.Context) {
	userID, id, ok := h.userAndID(c)
	if !ok {
		return
	}
	if response.ErrorFrom(c, h.gateways.Revoke(c.Request.Context(), userID, id)) {
		return
	}
	response.Success(c, gin.H{"revoked": true})
}

// Enroll registers a gateway program. The token is the only credential.
// POST /api/v1/egress/enroll
func (h *EgressGatewayHandler) Enroll(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 4<<10)
	var req egresstunnel.EnrollRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		response.ErrorFrom(c, service.ErrEgressTokenInvalid)
		return
	}
	device, err := h.gateways.Enroll(c.Request.Context(), req.Token, req.PublicKey, req.Version)
	if response.ErrorFrom(c, err) {
		return
	}
	c.Header("Cache-Control", "no-store")
	response.Success(c, egresstunnel.EnrollResponse{Device: device})
}
