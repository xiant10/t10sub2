package handler

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/http"

	"github.com/xiant10/t10sub2/internal/pkg/operatoraccess"
	"github.com/xiant10/t10sub2/internal/pkg/operatorscope"
	"github.com/xiant10/t10sub2/internal/pkg/response"
	"github.com/xiant10/t10sub2/internal/service"

	"github.com/gin-gonic/gin"
)

// operatorBodyLimit bounds the bodies operators send; account and proxy edits are small.
const operatorBodyLimit = 2 << 20

// OperatorHandler keeps operators to their own accounts and proxies. The admin
// auth middleware has already limited them to operatoraccess routes.
type OperatorHandler struct {
	resources service.OperatorResourceRepository
	resolve   func(string) ([]net.IP, error)
}

// NewOperatorHandler creates the handler.
func NewOperatorHandler(resources service.OperatorResourceRepository) *OperatorHandler {
	return &OperatorHandler{resources: resources, resolve: net.LookupIP}
}

// Guard checks that an operator owns every account and proxy a request names,
// before any admin handler runs. Requests from admins pass untouched.
func (h *OperatorHandler) Guard(c *gin.Context) {
	userID, ok := operatorscope.From(c.Request.Context())
	if !ok {
		c.Next()
		return
	}
	if h == nil || h.resources == nil {
		response.Error(c, http.StatusServiceUnavailable, "Operator access unavailable")
		c.Abort()
		return
	}
	var body []byte
	if c.Request.Body != nil {
		var err error
		body, err = io.ReadAll(io.LimitReader(c.Request.Body, operatorBodyLimit+1))
		_ = c.Request.Body.Close()
		if err != nil {
			response.Error(c, http.StatusBadRequest, "Failed to read request body")
			c.Abort()
			return
		}
		if len(body) > operatorBodyLimit {
			response.Error(c, http.StatusRequestEntityTooLarge, "Request body too large")
			c.Abort()
			return
		}
		c.Request.Body = io.NopCloser(bytes.NewReader(body))
	}
	refs, err := operatoraccess.Inspect(c.FullPath(), c.Param("id"), body, h.resolve)
	if err != nil {
		response.Error(c, http.StatusForbidden, err.Error())
		c.Abort()
		return
	}
	ctx := c.Request.Context()
	if len(refs.Accounts) > 0 {
		owned, err := h.resources.OwnsAccounts(ctx, userID, refs.Accounts)
		if !h.allow(c, owned, err, "Account not found") {
			return
		}
	}
	if len(refs.Proxies) > 0 {
		owned, err := h.resources.OwnsProxies(ctx, userID, refs.Proxies)
		if !h.allow(c, owned, err, "Proxy not found") {
			return
		}
	}
	c.Next()
}

// allow answers 404 for what the operator does not own, so it learns nothing
// about other people's resources.
func (h *OperatorHandler) allow(c *gin.Context, owned bool, err error, missing string) bool {
	switch {
	case err != nil && !errors.Is(err, operatoraccess.ErrRefused):
		response.Error(c, http.StatusInternalServerError, "Internal server error")
	case !owned:
		response.Error(c, http.StatusNotFound, missing)
	default:
		return true
	}
	c.Abort()
	return false
}
