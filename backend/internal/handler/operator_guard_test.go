package handler

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/xiant10/t10sub2/internal/pkg/operatorscope"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type fakeOperatorResources struct {
	accounts, proxies map[int64]int64 // id -> owner
}

func ownsAll(owners map[int64]int64, userID int64, ids []int64) bool {
	for _, id := range ids {
		if owners[id] != userID {
			return false
		}
	}
	return true
}

func (f fakeOperatorResources) OwnsAccounts(_ context.Context, userID int64, ids []int64) (bool, error) {
	return ownsAll(f.accounts, userID, ids), nil
}

func (f fakeOperatorResources) OwnsProxies(_ context.Context, userID int64, ids []int64) (bool, error) {
	return ownsAll(f.proxies, userID, ids), nil
}

func TestOperatorGuard(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewOperatorHandler(fakeOperatorResources{
		accounts: map[int64]int64{1: 5, 2: 6},
		proxies:  map[int64]int64{10: 5, 11: 6},
	})
	h.resolve = func(string) ([]net.IP, error) { return []net.IP{net.ParseIP("203.0.113.1")}, nil }

	var reached []string
	r := gin.New()
	r.Use(func(c *gin.Context) {
		if c.GetHeader("X-Operator") != "" {
			c.Request = c.Request.WithContext(operatorscope.With(c.Request.Context(), 5))
		}
	})
	r.Use(h.Guard)
	echo := func(c *gin.Context) {
		body, _ := io.ReadAll(c.Request.Body)
		reached = append(reached, c.Request.Method+" "+c.Request.URL.Path)
		c.String(http.StatusOK, string(body))
	}
	r.PUT("/api/v1/admin/accounts/:id", echo)
	r.POST("/api/v1/admin/accounts/bulk-update", echo)
	r.DELETE("/api/v1/admin/proxies/:id", echo)
	r.POST("/api/v1/admin/accounts", echo)

	for _, tc := range []struct {
		method, path, body string
		operator           bool
		want               int
	}{
		{"PUT", "/api/v1/admin/accounts/1", `{"proxy_id":10}`, true, 200},
		{"PUT", "/api/v1/admin/accounts/2", `{"name":"x"}`, true, 404},
		{"PUT", "/api/v1/admin/accounts/1", `{"proxy_id":11}`, true, 404},
		{"POST", "/api/v1/admin/accounts/bulk-update", `{"account_ids":[1,2]}`, true, 404},
		{"POST", "/api/v1/admin/accounts/bulk-update", `{"filters":{}}`, true, 403},
		{"DELETE", "/api/v1/admin/proxies/11", "", true, 404},
		{"DELETE", "/api/v1/admin/proxies/10", "", true, 200},
		{"POST", "/api/v1/admin/accounts", `{"name":"n","proxy_id":10}`, true, 200},
		{"POST", "/api/v1/admin/accounts", `{"credentials":{"base_url":"http://10.1.2.3"}}`, true, 403},
		// Admins are not checked.
		{"PUT", "/api/v1/admin/accounts/2", `{"proxy_id":11}`, false, 200},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.operator {
			req.Header.Set("X-Operator", "1")
		}
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, tc.want, w.Code, "%s %s %s: %s", tc.method, tc.path, tc.body, w.Body.String())
		if tc.want == 200 {
			// The handler still gets the whole body.
			require.Equal(t, tc.body, w.Body.String())
		}
	}
	require.True(t, slices.Contains(reached, "DELETE /api/v1/admin/proxies/10"))
	require.False(t, slices.Contains(reached, "DELETE /api/v1/admin/proxies/11"))
}
