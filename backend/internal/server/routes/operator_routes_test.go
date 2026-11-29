package routes

import (
	"testing"

	"github.com/xiant10/t10sub2/internal/handler"
	"github.com/xiant10/t10sub2/internal/pkg/operatoraccess"
	"github.com/xiant10/t10sub2/internal/server/middleware"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// Every route opened to operators must exist, so a renamed route cannot leave a
// stale entry that later matches something else.
func TestOperatorRoutesExist(t *testing.T) {
	gin.SetMode(gin.TestMode)
	r := gin.New()
	pass := func(c *gin.Context) { c.Next() }
	RegisterAdminRoutes(r.Group("/api/v1"), &handler.Handlers{Admin: &handler.AdminHandlers{}}, middleware.AdminAuthMiddleware(pass), middleware.AuditLogMiddleware(pass), middleware.StepUpAuthMiddleware(pass), nil, nil)
	registered := map[string]bool{}
	for _, route := range r.Routes() {
		registered[route.Method+" "+route.Path] = true
	}
	for _, route := range operatoraccess.AllowedRoutes() {
		require.True(t, registered[route], "operator route %s is not registered", route)
	}
}
