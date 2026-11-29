//go:build unit

package service

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/xiant10/t10sub2/internal/pkg/operatorscope"
)

func TestCreateAccount_ProxyPolicyAndAdminOverride(t *testing.T) {
	ctx := context.Background()
	opCtx := operatorscope.With(ctx, 99)

	t.Run("default without proxy starts unschedulable", func(t *testing.T) {
		repo := &accountRepoStubForBulkUpdate{createID: 1}
		svc := &adminServiceImpl{accountRepo: repo}

		acc, err := svc.CreateAccount(ctx, &CreateAccountInput{
			Name:                 "no-proxy",
			Platform:             PlatformAnthropic,
			Type:                 AccountTypeAPIKey,
			Credentials:          map[string]any{"api_key": "sk-1"},
			Concurrency:          1,
			SkipDefaultGroupBind: true,
		})
		require.NoError(t, err)
		require.False(t, acc.Schedulable)
	})

	t.Run("with proxy starts schedulable", func(t *testing.T) {
		repo := &accountRepoStubForBulkUpdate{createID: 2}
		svc := &adminServiceImpl{accountRepo: repo}
		proxyID := int64(10)

		acc, err := svc.CreateAccount(ctx, &CreateAccountInput{
			Name:                 "with-proxy",
			Platform:             PlatformAnthropic,
			Type:                 AccountTypeAPIKey,
			Credentials:          map[string]any{"api_key": "sk-2"},
			ProxyID:              &proxyID,
			Concurrency:          1,
			SkipDefaultGroupBind: true,
		})
		require.NoError(t, err)
		require.True(t, acc.Schedulable)
	})

	t.Run("admin allow_direct_egress starts schedulable without proxy", func(t *testing.T) {
		repo := &accountRepoStubForBulkUpdate{createID: 3}
		svc := &adminServiceImpl{accountRepo: repo}

		acc, err := svc.CreateAccount(ctx, &CreateAccountInput{
			Name:                 "admin-direct",
			Platform:             PlatformAnthropic,
			Type:                 AccountTypeAPIKey,
			Credentials:          map[string]any{"api_key": "sk-3"},
			Extra:                map[string]any{AllowDirectEgressExtraKey: true},
			Concurrency:          1,
			SkipDefaultGroupBind: true,
		})
		require.NoError(t, err)
		require.True(t, acc.Schedulable)
		require.True(t, acc.AllowsDirectEgress())
	})

	t.Run("operator cannot set allow_direct_egress on create", func(t *testing.T) {
		repo := &accountRepoStubForBulkUpdate{createID: 4}
		svc := &adminServiceImpl{accountRepo: repo}

		acc, err := svc.CreateAccount(opCtx, &CreateAccountInput{
			Name:                 "op-direct-attempt",
			Platform:             PlatformAnthropic,
			Type:                 AccountTypeAPIKey,
			Credentials:          map[string]any{"api_key": "sk-4"},
			Extra:                map[string]any{AllowDirectEgressExtraKey: true},
			Concurrency:          1,
			SkipDefaultGroupBind: true,
		})
		require.NoError(t, err)
		require.False(t, acc.Schedulable)
		require.False(t, acc.AllowsDirectEgress())
	})
}

type accountRepoStubForSetSchedulable struct {
	accountRepoStubForBulkUpdate
}

func (s *accountRepoStubForSetSchedulable) SetSchedulable(_ context.Context, id int64, schedulable bool) error {
	if acc, ok := s.getByIDAccounts[id]; ok {
		acc.Schedulable = schedulable
	}
	return nil
}

func TestSetAccountSchedulable_RequiresProxyOrAdminOverride(t *testing.T) {
	ctx := context.Background()
	proxyID := int64(5)

	repo := &accountRepoStubForSetSchedulable{
		accountRepoStubForBulkUpdate: accountRepoStubForBulkUpdate{
			getByIDAccounts: map[int64]*Account{
				1: {ID: 1, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: false},
				2: {ID: 2, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: false, ProxyID: &proxyID},
				3: {ID: 3, Platform: PlatformAnthropic, Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: false, Extra: map[string]any{AllowDirectEgressExtraKey: true}},
			},
		},
	}
	svc := &adminServiceImpl{accountRepo: repo}

	_, err := svc.SetAccountSchedulable(ctx, 1, true)
	require.ErrorIs(t, err, ErrAccountProxyRequired)

	_, err = svc.SetAccountSchedulable(ctx, 2, true)
	require.NoError(t, err)

	_, err = svc.SetAccountSchedulable(ctx, 3, true)
	require.NoError(t, err)
}

func TestUpdateAccount_AutoTogglesSchedulableOnProxyAndAdminOverride(t *testing.T) {
	ctx := context.Background()
	opCtx := operatorscope.With(ctx, 99)

	repo := &updateAccountOveragesRepoStub{
		account: &Account{
			ID:          10,
			Platform:    PlatformAnthropic,
			Type:        AccountTypeAPIKey,
			Status:      StatusActive,
			Schedulable: false,
		},
	}
	svc := &adminServiceImpl{accountRepo: repo}

	// Attaching proxy automatically enables schedulable
	proxyID := int64(42)
	updated, err := svc.UpdateAccount(ctx, 10, &UpdateAccountInput{ProxyID: &proxyID})
	require.NoError(t, err)
	require.True(t, updated.Schedulable)

	// Removing proxy without allow_direct_egress automatically disables schedulable
	zeroProxy := int64(0)
	updated, err = svc.UpdateAccount(ctx, 10, &UpdateAccountInput{ProxyID: &zeroProxy})
	require.NoError(t, err)
	require.False(t, updated.Schedulable)

	// Operator cannot enable allow_direct_egress via UpdateAccount
	updated, err = svc.UpdateAccount(opCtx, 10, &UpdateAccountInput{
		Extra: map[string]any{AllowDirectEgressExtraKey: true},
	})
	require.NoError(t, err)
	require.False(t, updated.AllowsDirectEgress())
	require.False(t, updated.Schedulable)

	// Admin enabling allow_direct_egress automatically enables schedulable
	updated, err = svc.UpdateAccount(ctx, 10, &UpdateAccountInput{
		Extra: map[string]any{AllowDirectEgressExtraKey: true},
	})
	require.NoError(t, err)
	require.True(t, updated.AllowsDirectEgress())
	require.True(t, updated.Schedulable)

	// Admin turning off allow_direct_egress without proxy disables schedulable
	updated, err = svc.UpdateAccount(ctx, 10, &UpdateAccountInput{
		Extra: map[string]any{AllowDirectEgressExtraKey: false},
	})
	require.NoError(t, err)
	require.False(t, updated.AllowsDirectEgress())
	require.False(t, updated.Schedulable)
}
