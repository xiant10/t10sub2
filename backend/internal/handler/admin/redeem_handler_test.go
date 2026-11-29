package admin

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/xiant10/t10sub2/internal/service"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// newCreateAndRedeemHandler creates a RedeemHandler with a non-nil (but minimal)
// RedeemService so that CreateAndRedeem's nil guard passes and we can test the
// parameter-validation layer that runs before any service call.
func newCreateAndRedeemHandler() *RedeemHandler {
	return &RedeemHandler{
		adminService:  newStubAdminService(),
		redeemService: &service.RedeemService{}, // non-nil to pass nil guard
	}
}

// postCreateAndRedeemValidation calls CreateAndRedeem and returns the response
// status code. For cases that pass validation and proceed into the service layer,
// a panic may occur (because RedeemService internals are nil); this is expected
// and treated as "validation passed" (returns 0 to indicate panic).
func postCreateAndRedeemValidation(t *testing.T, handler *RedeemHandler, body any) (code int) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	jsonBytes, err := json.Marshal(body)
	require.NoError(t, err)
	c.Request, _ = http.NewRequest(http.MethodPost, "/api/v1/admin/redeem-codes/create-and-redeem", bytes.NewReader(jsonBytes))
	c.Request.Header.Set("Content-Type", "application/json")

	defer func() {
		if r := recover(); r != nil {
			// Panic means we passed validation and entered service layer (expected for minimal stub).
			code = 0
		}
	}()
	handler.CreateAndRedeem(c)
	return w.Code
}

func TestCreateAndRedeem_TypeDefaultsToBalance(t *testing.T) {
	// 不传 type 字段时应默认 balance，不触发 subscription 校验。
	// 验证通过后进入 service 层会 panic（返回 0），说明默认值生效。
	h := newCreateAndRedeemHandler()
	code := postCreateAndRedeemValidation(t, h, map[string]any{
		"code":    "test-balance-default",
		"value":   10.0,
		"user_id": 1,
	})

	assert.NotEqual(t, http.StatusBadRequest, code,
		"omitting type should default to balance and pass validation")
}

func TestCreateAndRedeem_SubscriptionRequiresGroupID(t *testing.T) {
	h := newCreateAndRedeemHandler()
	code := postCreateAndRedeemValidation(t, h, map[string]any{
		"code":          "test-sub-no-group",
		"type":          "subscription",
		"value":         29.9,
		"user_id":       1,
		"validity_days": 30,
		// group_id 缺失
	})

	assert.Equal(t, http.StatusBadRequest, code)
}

func TestCreateAndRedeem_SubscriptionRequiresNonZeroValidityDays(t *testing.T) {
	groupID := int64(5)
	h := newCreateAndRedeemHandler()

	// zero should be rejected
	t.Run("zero", func(t *testing.T) {
		code := postCreateAndRedeemValidation(t, h, map[string]any{
			"code":          "test-sub-bad-days-zero",
			"type":          "subscription",
			"value":         29.9,
			"user_id":       1,
			"group_id":      groupID,
			"validity_days": 0,
		})

		assert.Equal(t, http.StatusBadRequest, code)
	})

	// negative should pass validation (used for refund/reduction)
	t.Run("negative_passes_validation", func(t *testing.T) {
		code := postCreateAndRedeemValidation(t, h, map[string]any{
			"code":          "test-sub-negative-days",
			"type":          "subscription",
			"value":         29.9,
			"user_id":       1,
			"group_id":      groupID,
			"validity_days": -7,
		})

		assert.NotEqual(t, http.StatusBadRequest, code,
			"negative validity_days should pass validation for refund")
	})
}

func TestCreateAndRedeem_SubscriptionValidParamsPassValidation(t *testing.T) {
	groupID := int64(5)
	h := newCreateAndRedeemHandler()
	code := postCreateAndRedeemValidation(t, h, map[string]any{
		"code":          "test-sub-valid",
		"type":          "subscription",
		"value":         29.9,
		"user_id":       1,
		"group_id":      groupID,
		"validity_days": 31,
	})

	assert.NotEqual(t, http.StatusBadRequest, code,
		"valid subscription params should pass validation")
}

func TestCreateAndRedeem_BalanceIgnoresSubscriptionFields(t *testing.T) {
	h := newCreateAndRedeemHandler()
	// balance 类型不传 group_id 和 validity_days，不应报 400
	code := postCreateAndRedeemValidation(t, h, map[string]any{
		"code":    "test-balance-no-extras",
		"type":    "balance",
		"value":   50.0,
		"user_id": 1,
	})

	assert.NotEqual(t, http.StatusBadRequest, code,
		"balance type should not require group_id or validity_days")
}

func TestResolveRedeemCodeExpiresAt_FromDays(t *testing.T) {
	days := 3
	expiresAt, err := resolveRedeemCodeExpiresAt(nil, &days)
	require.NoError(t, err)
	require.NotNil(t, expiresAt)
	require.WithinDuration(t, time.Now().UTC().AddDate(0, 0, days), *expiresAt, 2*time.Second)
}

func TestResolveRedeemCodeExpiresAt_RejectsPastAbsoluteTime(t *testing.T) {
	past := time.Now().UTC().Add(-time.Minute)
	expiresAt, err := resolveRedeemCodeExpiresAt(&past, nil)
	require.Error(t, err)
	require.Nil(t, expiresAt)
}

func TestResolveRedeemCodeExpiresAt_RejectsNonPositiveDays(t *testing.T) {
	days := 0
	expiresAt, err := resolveRedeemCodeExpiresAt(nil, &days)
	require.Error(t, err)
	require.Nil(t, expiresAt)
}

func TestResolveRedeemCodeExpiresAt_RejectsConflictingInputs(t *testing.T) {
	future := time.Now().UTC().Add(time.Hour)
	days := 3
	expiresAt, err := resolveRedeemCodeExpiresAt(&future, &days)
	require.Error(t, err)
	require.Nil(t, expiresAt)
}

type stubInviteAdminService struct {
	service.AdminService
	code *service.RedeemCode
	err  error
}

func (s *stubInviteAdminService) GetRedeemCode(_ context.Context, _ int64) (*service.RedeemCode, error) {
	return s.code, s.err
}

type stubInviteEmailSender struct {
	called    bool
	to        string
	siteName  string
	code      string
	inviteURL string
	err       error
}

func (s *stubInviteEmailSender) SendInvitationEmail(_ context.Context, to, siteName, inviteCode, inviteURL string, _ *time.Time) error {
	s.called = true
	s.to = to
	s.siteName = siteName
	s.code = inviteCode
	s.inviteURL = inviteURL
	return s.err
}

type stubInviteSettingReader struct {
	frontendURL string
	siteName    string
}

func (s *stubInviteSettingReader) GetFrontendURL(_ context.Context) string { return s.frontendURL }
func (s *stubInviteSettingReader) GetSiteName(_ context.Context) string    { return s.siteName }

func TestRedeemHandler_SendInvite(t *testing.T) {
	gin.SetMode(gin.TestMode)

	postSendInvite := func(h *RedeemHandler, id string, body map[string]any) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "id", Value: id}}
		payload, err := json.Marshal(body)
		require.NoError(t, err)
		c.Request = httptest.NewRequest(http.MethodPost, "/api/v1/admin/redeem-codes/"+id+"/send-invite", bytes.NewReader(payload))
		c.Request.Header.Set("Content-Type", "application/json")
		h.SendInvite(c)
		return w
	}

	t.Run("sends invitation email using configured frontend URL", func(t *testing.T) {
		sender := &stubInviteEmailSender{}
		h := &RedeemHandler{
			adminService: &stubInviteAdminService{
				code: &service.RedeemCode{ID: 42, Code: "INV-ABC-123", Type: service.RedeemTypeInvitation, Status: service.StatusUnused},
			},
			emailSender:   sender,
			settingReader: &stubInviteSettingReader{frontendURL: "https://app.example.com/", siteName: "MySite"},
		}

		w := postSendInvite(h, "42", map[string]any{"email": "invitee@example.com"})
		require.Equal(t, http.StatusOK, w.Code)
		require.True(t, sender.called)
		require.Equal(t, "invitee@example.com", sender.to)
		require.Equal(t, "MySite", sender.siteName)
		require.Equal(t, "INV-ABC-123", sender.code)
		require.Equal(t, "https://app.example.com/register?invite=INV-ABC-123", sender.inviteURL)
	})

	t.Run("falls back to invite_base_url when frontend URL is not configured", func(t *testing.T) {
		sender := &stubInviteEmailSender{}
		h := &RedeemHandler{
			adminService: &stubInviteAdminService{
				code: &service.RedeemCode{ID: 43, Code: "INV-FALLBACK", Type: service.RedeemTypeInvitation, Status: service.StatusUnused},
			},
			emailSender:   sender,
			settingReader: &stubInviteSettingReader{frontendURL: "", siteName: ""},
		}

		w := postSendInvite(h, "43", map[string]any{
			"email":           "invitee@example.com",
			"invite_base_url": "https://portal.example.com",
		})
		require.Equal(t, http.StatusOK, w.Code)
		require.True(t, sender.called)
		require.Equal(t, "https://portal.example.com/register?invite=INV-FALLBACK", sender.inviteURL)
	})

	t.Run("rejects non-invitation redeem code", func(t *testing.T) {
		sender := &stubInviteEmailSender{}
		h := &RedeemHandler{
			adminService: &stubInviteAdminService{
				code: &service.RedeemCode{ID: 44, Code: "BAL-123", Type: service.RedeemTypeBalance, Status: service.StatusUnused},
			},
			emailSender:   sender,
			settingReader: &stubInviteSettingReader{frontendURL: "https://app.example.com"},
		}

		w := postSendInvite(h, "44", map[string]any{"email": "invitee@example.com"})
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.False(t, sender.called)
	})

	t.Run("rejects used invitation code", func(t *testing.T) {
		sender := &stubInviteEmailSender{}
		h := &RedeemHandler{
			adminService: &stubInviteAdminService{
				code: &service.RedeemCode{ID: 45, Code: "INV-USED", Type: service.RedeemTypeInvitation, Status: service.StatusUsed},
			},
			emailSender:   sender,
			settingReader: &stubInviteSettingReader{frontendURL: "https://app.example.com"},
		}

		w := postSendInvite(h, "45", map[string]any{"email": "invitee@example.com"})
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.False(t, sender.called)
	})
}
