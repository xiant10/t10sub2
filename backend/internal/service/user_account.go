package service

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	dbent "github.com/Wei-Shaw/sub2api/ent"
	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/accountowner"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

var (
	ErrUserAccountsDisabled  = infraerrors.New(http.StatusNotFound, "USER_ACCOUNTS_DISABLED", "adding accounts is not enabled")
	ErrUserAccountNotFound   = infraerrors.NotFound("USER_ACCOUNT_NOT_FOUND", "account not found")
	ErrUserAccountSession    = infraerrors.BadRequest("USER_ACCOUNT_SESSION", "the sign-in has expired; start again")
	ErrUserAccountDisclosure = infraerrors.BadRequest("USER_ACCOUNT_DISCLOSURE", "accept the current notice about stored credentials first")
	ErrUserAccountInput      = infraerrors.BadRequest("USER_ACCOUNT_INPUT", "invalid name, code or concurrency")
	ErrUserAccountSignIn     = infraerrors.New(http.StatusBadGateway, "USER_ACCOUNT_SIGN_IN", "the provider did not accept the sign-in")
)

// UserAccountDisclosureVersion names the notice users accept: the operator stores
// their provider credentials. Change it when the text changes.
const UserAccountDisclosureVersion = "2026-11-25"

const (
	userAccountSessionTTL  = 30 * time.Minute
	userAccountMaxSessions = 5
	userAccountMaxPerUser  = 50
	userAccountMaxSlots    = 100
	userAccountInterval    = 30 * time.Second
)

// UserAccount is an account owned by a console user. It carries no credentials.
type UserAccount struct {
	ID           int64
	UserID       int64
	GatewayID    int64
	GatewayName  string
	Name         string
	Platform     string
	Type         string
	Status       string
	Schedulable  bool
	ErrorMessage string
	Concurrency  int
	CreatedAt    time.Time
	LastUsedAt   *time.Time
	Requests24h  int64
}

// UserAccountRepository stores account ownership. SetPrivateGroup, AddOwner and
// SetGateway join a transaction in the context.
type UserAccountRepository interface {
	PrivateGroup(ctx context.Context, userID int64, platform string) (int64, error)
	SetPrivateGroup(ctx context.Context, userID int64, platform string, groupID int64) error
	AddOwner(ctx context.Context, accountID, userID, gatewayID int64, disclosure string) error
	SetGateway(ctx context.Context, accountID, gatewayID int64) error
	ListByOwner(ctx context.Context, userID int64) ([]UserAccount, error)
	GetByOwner(ctx context.Context, userID, accountID int64) (*UserAccount, error)
	Owners(ctx context.Context) (map[int64]int64, error)
	OfDeletedUsers(ctx context.Context) (map[int64]int64, error)
	WipeDeleted(ctx context.Context) (int64, error)
}

// UserAccountService lets console users add accounts of their own, pinned to a
// gateway they run and private to them.
type UserAccountService struct {
	repo        UserAccountRepository
	admin       AdminService
	accounts    AccountRepository
	users       UserRepository
	oauth       *OAuthService
	gateways    *EgressGatewayService
	invalidator APIKeyAuthCacheInvalidator
	ent         *dbent.Client
	enabled     bool
	rate        float64

	cancel context.CancelFunc
	wg     sync.WaitGroup
	// mu serializes changes of ownership with reloads of the owner map, so that a
	// reload never drops an account that is just being added.
	mu sync.Mutex

	sessionMu sync.Mutex
	sessions  map[string]userAccountSession
}

type userAccountSession struct {
	userID, gatewayID int64
	setupToken        bool
	expires           time.Time
}

// NewUserAccountService returns a stopped service.
func NewUserAccountService(repo UserAccountRepository, admin AdminService, accounts AccountRepository, users UserRepository, oauth *OAuthService,
	gateways *EgressGatewayService, invalidator APIKeyAuthCacheInvalidator, ent *dbent.Client, cfg *config.Config,
) *UserAccountService {
	s := &UserAccountService{repo: repo, admin: admin, accounts: accounts, users: users, oauth: oauth, gateways: gateways,
		invalidator: invalidator, ent: ent, sessions: map[string]userAccountSession{}}
	if cfg != nil {
		s.enabled = cfg.Gateway.Egress.Hub.AccountsEnabled
		s.rate = cfg.Gateway.Egress.Hub.PrivateRateMultiplier
	}
	return s
}

// Enabled reports whether users may add accounts.
func (s *UserAccountService) Enabled() bool { return s != nil && s.enabled && s.gateways.Enabled() }

// Start loads the owners and keeps them current. Ownership is enforced even when
// adding accounts is switched off again.
func (s *UserAccountService) Start(ctx context.Context) error {
	if err := s.reload(ctx); err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	s.wg.Go(func() {
		t := time.NewTicker(userAccountInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if err := s.Maintain(runCtx); err != nil && runCtx.Err() == nil {
					slog.Warn("user accounts: maintenance failed", "error", err)
				}
			case <-runCtx.Done():
				return
			}
		}
	})
	return nil
}

// Stop ends the background work.
func (s *UserAccountService) Stop() {
	if s == nil || s.cancel == nil {
		return
	}
	s.cancel()
	s.wg.Wait()
}

func (s *UserAccountService) reload(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	owners, err := s.repo.Owners(ctx)
	if err != nil {
		return err
	}
	accountowner.Replace(owners)
	return nil
}

// Maintain deletes the accounts of deleted users, wipes what is stored about deleted
// accounts, and reloads the owners.
func (s *UserAccountService) Maintain(ctx context.Context) error {
	orphans, err := s.repo.OfDeletedUsers(ctx)
	if err != nil {
		return err
	}
	var errs []error
	for id, userID := range orphans {
		if err := s.admin.DeleteAccount(ctx, id); err != nil {
			errs = append(errs, err)
			continue
		}
		slog.Info("user accounts: deleted an account of a deleted user", "account_id", id, "user_id", userID)
	}
	if n, err := s.repo.WipeDeleted(ctx); err != nil {
		errs = append(errs, err)
	} else if n > 0 {
		slog.Info("user accounts: wiped stored credentials", "accounts", n)
	}
	s.sessionMu.Lock()
	for id, ses := range s.sessions {
		if time.Now().After(ses.expires) {
			delete(s.sessions, id)
		}
	}
	s.sessionMu.Unlock()
	return errors.Join(append(errs, s.reload(ctx))...)
}

// List returns the accounts of one user.
func (s *UserAccountService) List(ctx context.Context, userID int64) ([]UserAccount, error) {
	if !s.Enabled() {
		return nil, ErrUserAccountsDisabled
	}
	return s.repo.ListByOwner(ctx, userID)
}

// StartClaude begins a Claude sign-in through one of the user's gateways.
func (s *UserAccountService) StartClaude(ctx context.Context, userID, gatewayID int64, setupToken bool) (*GenerateAuthURLResult, error) {
	gw, err := s.onlineGateway(ctx, userID, gatewayID)
	if err != nil {
		return nil, err
	}
	generate := s.oauth.GenerateAuthURL
	if setupToken {
		generate = s.oauth.GenerateSetupTokenURL
	}
	res, err := generate(ctx, &gw.ProxyID)
	if err != nil {
		return nil, err
	}
	s.sessionMu.Lock()
	defer s.sessionMu.Unlock()
	oldest, count := "", 0
	for id, ses := range s.sessions {
		if ses.userID != userID {
			continue
		}
		count++
		if oldest == "" || ses.expires.Before(s.sessions[oldest].expires) {
			oldest = id
		}
	}
	if count >= userAccountMaxSessions {
		delete(s.sessions, oldest)
	}
	s.sessions[res.SessionID] = userAccountSession{userID: userID, gatewayID: gatewayID, setupToken: setupToken, expires: time.Now().Add(userAccountSessionTTL)}
	return res, nil
}

func (s *UserAccountService) onlineGateway(ctx context.Context, userID, gatewayID int64) (*EgressGateway, error) {
	if !s.Enabled() {
		return nil, ErrUserAccountsDisabled
	}
	gw, err := s.gateways.get(ctx, userID, gatewayID)
	if err != nil {
		return nil, err
	}
	if !gw.Connected {
		return nil, ErrEgressOffline
	}
	return gw, nil
}

// FinishClaudeInput completes a Claude sign-in.
type FinishClaudeInput struct {
	SessionID   string
	Code        string
	Name        string
	Concurrency int
	Disclosure  string
}

// FinishClaude exchanges the code through the gateway the sign-in was started with
// and stores the account. No token leaves the server.
func (s *UserAccountService) FinishClaude(ctx context.Context, userID int64, in FinishClaudeInput) (*UserAccount, error) {
	if !s.Enabled() {
		return nil, ErrUserAccountsDisabled
	}
	if in.Disclosure != UserAccountDisclosureVersion {
		return nil, ErrUserAccountDisclosure
	}
	name, err := cleanEgressName(in.Name)
	code := strings.TrimSpace(in.Code)
	if err != nil || code == "" || len(code) > 4096 || in.Concurrency < 1 || in.Concurrency > userAccountMaxSlots {
		return nil, ErrUserAccountInput
	}
	s.sessionMu.Lock()
	ses, ok := s.sessions[in.SessionID]
	s.sessionMu.Unlock()
	if !ok || ses.userID != userID || time.Now().After(ses.expires) {
		return nil, ErrUserAccountSession
	}
	existing, err := s.repo.ListByOwner(ctx, userID)
	if err != nil {
		return nil, err
	}
	if len(existing) >= userAccountMaxPerUser {
		return nil, ErrUserAccountInput
	}
	gw, err := s.onlineGateway(ctx, userID, ses.gatewayID)
	if err != nil {
		return nil, err
	}
	token, err := s.oauth.ExchangeCode(ctx, &ExchangeCodeInput{SessionID: in.SessionID, Code: code, ProxyID: &gw.ProxyID})
	if errors.Is(err, ErrProxyUnavailable) {
		return nil, err
	}
	if err != nil {
		return nil, ErrUserAccountSignIn.WithCause(err)
	}
	s.sessionMu.Lock()
	delete(s.sessions, in.SessionID)
	s.sessionMu.Unlock()

	account := &CreateAccountInput{
		Name: name, Platform: PlatformAnthropic, Type: AccountTypeOAuth, Credentials: BuildClaudeAccountCredentials(token),
		Extra: claudeIdentityExtra(token), ProxyID: &gw.ProxyID, Concurrency: in.Concurrency, Priority: 50,
		SkipDefaultGroupBind: true, SkipMixedChannelCheck: true,
	}
	if ses.setupToken {
		account.Type = AccountTypeSetupToken
	}
	id, err := s.create(ctx, userID, gw.ID, account, in.Disclosure)
	if err != nil {
		return nil, err
	}
	slog.Info("user accounts: added", "account_id", id, "user_id", userID, "gateway_id", gw.ID)
	return s.repo.GetByOwner(ctx, userID, id)
}

func claudeIdentityExtra(t *TokenInfo) map[string]any {
	extra := map[string]any{}
	for k, v := range map[string]string{"org_uuid": t.OrgUUID, "account_uuid": t.AccountUUID, "email_address": t.EmailAddress} {
		if v != "" {
			extra[k] = v
		}
	}
	return extra
}

// create stores the account, its owner and its group in one transaction, so that it
// is never visible without its owner.
func (s *UserAccountService) create(ctx context.Context, userID, gatewayID int64, in *CreateAccountInput, disclosure string) (int64, error) {
	groupID, err := s.privateGroup(ctx, userID, in.Platform)
	if err != nil {
		return 0, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.ent.Tx(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	txCtx := dbent.NewTxContext(ctx, tx)
	account, err := s.admin.CreateAccount(txCtx, in)
	if err != nil {
		return 0, err
	}
	accountowner.Set(account.ID, userID)
	if err := s.repo.AddOwner(txCtx, account.ID, userID, gatewayID, disclosure); err != nil {
		return 0, err
	}
	if err := s.accounts.BindGroups(txCtx, account.ID, []int64{groupID}); err != nil {
		return 0, err
	}
	return account.ID, tx.Commit()
}

// privateGroup returns the user's group for a platform, creating it first if needed.
func (s *UserAccountService) privateGroup(ctx context.Context, userID int64, platform string) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, err := s.repo.PrivateGroup(ctx, userID, platform)
	if err != nil || id != 0 {
		return id, err
	}
	tx, err := s.ent.Tx(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	txCtx := dbent.NewTxContext(ctx, tx)
	group, err := s.admin.CreateGroup(txCtx, &CreateGroupInput{
		Name: fmt.Sprintf("private-%d-%s-%s", userID, platform, egressRandomHex(3)), Description: "Private accounts of one user",
		Platform: platform, RateMultiplier: s.rate, IsExclusive: true, SubscriptionType: SubscriptionTypeStandard,
	})
	if err != nil {
		return 0, err
	}
	if err := s.repo.SetPrivateGroup(txCtx, userID, platform, group.ID); err != nil {
		return 0, err
	}
	if err := s.users.AddGroupToAllowedGroups(txCtx, userID, group.ID); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if s.invalidator != nil {
		s.invalidator.InvalidateAuthCacheByUserID(ctx, userID)
	}
	return group.ID, nil
}

// UpdateUserAccountInput changes an account. Zero values keep what is stored.
type UpdateUserAccountInput struct {
	Name        string
	Concurrency *int
	Paused      *bool
	GatewayID   *int64
}

// Update changes an account of the user.
func (s *UserAccountService) Update(ctx context.Context, userID, id int64, in UpdateUserAccountInput) (*UserAccount, error) {
	if !s.Enabled() {
		return nil, ErrUserAccountsDisabled
	}
	if _, err := s.repo.GetByOwner(ctx, userID, id); err != nil {
		return nil, err
	}
	upd := &UpdateAccountInput{Concurrency: in.Concurrency}
	if in.Name != "" {
		name, err := cleanEgressName(in.Name)
		if err != nil {
			return nil, ErrUserAccountInput
		}
		upd.Name = name
	}
	if in.Concurrency != nil && (*in.Concurrency < 1 || *in.Concurrency > userAccountMaxSlots) {
		return nil, ErrUserAccountInput
	}
	if in.GatewayID != nil {
		gw, err := s.gateways.get(ctx, userID, *in.GatewayID)
		if err != nil {
			return nil, err
		}
		upd.ProxyID = &gw.ProxyID
	}
	if _, err := s.admin.UpdateAccount(ctx, id, upd); err != nil {
		return nil, err
	}
	if in.GatewayID != nil {
		if err := s.repo.SetGateway(ctx, id, *in.GatewayID); err != nil {
			return nil, err
		}
	}
	if in.Paused != nil {
		if _, err := s.admin.SetAccountSchedulable(ctx, id, !*in.Paused); err != nil {
			return nil, err
		}
	}
	return s.repo.GetByOwner(ctx, userID, id)
}

// Delete removes an account and everything stored about it but its usage.
func (s *UserAccountService) Delete(ctx context.Context, userID, id int64) error {
	if !s.Enabled() {
		return ErrUserAccountsDisabled
	}
	if _, err := s.repo.GetByOwner(ctx, userID, id); err != nil {
		return err
	}
	if err := s.admin.DeleteAccount(ctx, id); err != nil {
		return err
	}
	slog.Info("user accounts: deleted", "account_id", id, "user_id", userID)
	_, err := s.repo.WipeDeleted(ctx)
	return err
}
