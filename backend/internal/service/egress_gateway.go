package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egresstunnel"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
)

var (
	ErrEgressDisabled        = infraerrors.New(http.StatusNotFound, "EGRESS_DISABLED", "self-service gateways are not enabled")
	ErrEgressGatewayNotFound = infraerrors.NotFound("EGRESS_GATEWAY_NOT_FOUND", "gateway not found")
	ErrEgressTokenInvalid    = infraerrors.BadRequest("EGRESS_TOKEN_INVALID", "the token is invalid, used or expired")
	ErrEgressKeyInvalid      = infraerrors.BadRequest("EGRESS_KEY_INVALID", "invalid public key, or it is already registered")
	ErrEgressNameInvalid     = infraerrors.BadRequest("EGRESS_NAME_INVALID", "the name must have 1-64 printable characters")
	ErrEgressTooMany         = infraerrors.Conflict("EGRESS_TOO_MANY_GATEWAYS", "you have reached the maximum number of gateways")
	ErrEgressNoPort          = infraerrors.Conflict("EGRESS_NO_PORT", "no port is available for another gateway")
	ErrEgressOffline         = infraerrors.Conflict("EGRESS_GATEWAY_OFFLINE", "the gateway is offline")
	ErrEgressBusy            = infraerrors.Conflict("EGRESS_GATEWAY_BUSY", "the gateway is in use; try again when it is idle")
	ErrEgressMeasureTooSoon  = infraerrors.TooManyRequests("EGRESS_MEASURE_TOO_SOON", "the gateway was measured moments ago")
	ErrEgressMeasureFailed   = infraerrors.New(http.StatusBadGateway, "EGRESS_MEASURE_FAILED", "the upload test failed")
	ErrEgressLimitInvalid    = infraerrors.BadRequest("EGRESS_LIMIT_INVALID", "the limit must be between 1 and 512")

	// Raised by database triggers (migration 253).
	ErrEgressProxyManaged     = infraerrors.Conflict("EGRESS_PROXY_MANAGED", "this proxy belongs to a user's egress gateway; its route cannot be changed")
	ErrPrivateAccount         = infraerrors.Conflict("PRIVATE_ACCOUNT", "private accounts and groups can be used by their owner only")
	ErrEgressCapacityExceeded = infraerrors.Conflict("EGRESS_CAPACITY_EXCEEDED", "the gateway's capacity would be exceeded")
)

const (
	egressTokenTTL          = 10 * time.Minute
	egressPortCount         = 10000
	egressDefaultCapacity   = 10 // until measured
	egressMaxCapacity       = 256
	egressReconcileInterval = 30 * time.Second
	egressMeasureCooldown   = time.Minute
	egressExitIPInterval    = 5 * time.Minute

	// Uplink one stream needs: a 200 KB prompt per 20 s plus its events. Measured
	// in openspec/changes/add-user-egress-gateways/design.md.
	egressMbpsPerStream = 0.12
	egressUsableShare   = 0.8
)

// EgressProxyUsername is the proxy user name of every gateway.
const EgressProxyUsername = egresstunnel.Username

// EgressGateway is a gateway run by a console user.
type EgressGateway struct {
	ID            int64
	OwnerUserID   int64
	Name          string
	DeviceID      string
	PublicKey     string
	Port          int
	ProxyID       int64
	ProxyPassword string // for the hub; never returned to users
	Capacity      int
	CapacityLimit *int
	MeasuredMbps  *float64
	MeasuredAt    *time.Time
	ExitIP        string
	Version       string
	CreatedAt     time.Time
	LastSeenAt    *time.Time

	// Use by accounts; filled by lists of one owner.
	Accounts        int
	UsedConcurrency int
	// Live state from the hub.
	Connected bool
	Streams   int
}

// EffectiveCapacity is the concurrency the gateway's accounts may add up to.
func (g *EgressGateway) EffectiveCapacity() int {
	if g.CapacityLimit != nil {
		return min(g.Capacity, *g.CapacityLimit)
	}
	return g.Capacity
}

// EgressEnrollInput is what the repository needs to register a gateway.
type EgressEnrollInput struct {
	TokenHash  string
	DeviceID   string
	PublicKey  string
	Version    string
	Password   string
	Capacity   int
	PortBase   int
	PortCount  int
	MaxPerUser int
	// Reserve opens the port. It is called in the transaction and may be called
	// again with another port.
	Reserve func(g *EgressGateway) error
}

// EgressGatewayRepository stores gateways and enrolment tokens.
type EgressGatewayRepository interface {
	CreateEnrollment(ctx context.Context, tokenHash string, ownerID int64, name string, expiresAt time.Time, maxPerUser int) error
	Enroll(ctx context.Context, in EgressEnrollInput) (*EgressGateway, error)
	// ListServable returns the gateways of active users.
	ListServable(ctx context.Context) ([]EgressGateway, error)
	ListByOwner(ctx context.Context, ownerID int64) ([]EgressGateway, error)
	GetByOwner(ctx context.Context, ownerID, id int64) (*EgressGateway, error)
	UpdateSettings(ctx context.Context, ownerID, id int64, name string, limit *int) error
	SaveMeasurement(ctx context.Context, id int64, mbps float64, capacity int) error
	Touch(ctx context.Context, deviceIDs []string) error
	SaveVersion(ctx context.Context, deviceID, version string) error
	SaveExitIP(ctx context.Context, deviceID, ip string) error
	Revoke(ctx context.Context, ownerID, id int64) (deviceID string, err error)
}

// EgressGatewayService lets console users run their own gateways.
type EgressGatewayService struct {
	repo   EgressGatewayRepository
	prober ProxyExitInfoProber
	cfg    config.GatewayEgressHubConfig

	hub    *egresstunnel.Hub
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// mu serializes changes of the device set, so that a reconcile never removes a
	// gateway that is just being enrolled.
	mu    sync.Mutex
	known map[string]EgressGateway // by device id

	measureMu sync.Mutex
	measured  map[int64]time.Time
	probed    map[string]time.Time
}

// NewEgressGatewayService returns a stopped service.
func NewEgressGatewayService(repo EgressGatewayRepository, prober ProxyExitInfoProber, cfg *config.Config) *EgressGatewayService {
	s := &EgressGatewayService{repo: repo, prober: prober, known: map[string]EgressGateway{}, measured: map[int64]time.Time{}, probed: map[string]time.Time{}}
	if cfg != nil {
		s.cfg = cfg.Gateway.Egress.Hub
	}
	return s
}

// Enabled reports whether users may run gateways.
func (s *EgressGatewayService) Enabled() bool { return s != nil && s.cfg.Enabled && s.hub != nil }

// Image is the container image shown to users.
func (s *EgressGatewayService) Image() string { return s.cfg.Image }

// MaxPerUser is the number of gateways one user may have.
func (s *EgressGatewayService) MaxPerUser() int { return s.cfg.MaxPerUser }

// Start registers the stored gateways with the hub.
func (s *EgressGatewayService) Start(ctx context.Context, hub *egresstunnel.Hub) error {
	if !s.cfg.Enabled || hub == nil {
		return nil
	}
	s.hub = hub
	if err := s.reconcile(ctx); err != nil {
		return err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	hub.Notify(func(e egresstunnel.Event) { s.onEvent(runCtx, e) })
	s.wg.Go(func() {
		t := time.NewTicker(egressReconcileInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if err := s.reconcile(runCtx); err != nil && runCtx.Err() == nil {
					slog.Warn("egress gateways: reconcile failed", "error", err)
				}
			case <-runCtx.Done():
				return
			}
		}
	})
	return nil
}

// Stop ends the background work. The hub is closed by its owner.
func (s *EgressGatewayService) Stop() {
	if s == nil || s.cancel == nil {
		return
	}
	s.hub.Notify(nil)
	s.cancel()
	s.wg.Wait()
}

// reconcile makes the hub match the database: gateways of disabled or deleted
// users are cut off, and last_seen_at is kept current.
func (s *EgressGatewayService) reconcile(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows, err := s.repo.ListServable(ctx)
	if err != nil {
		return err
	}
	current := make(map[string]EgressGateway, len(rows))
	var connected []string
	for _, g := range rows {
		current[g.DeviceID] = g
		if !s.hub.Has(g.DeviceID) {
			if err := s.addToHub(&g); err != nil {
				slog.Error("egress gateways: cannot serve gateway", "device", g.DeviceID, "error", err)
			}
		} else {
			s.hub.SetMaxConns(g.DeviceID, egressMaxConns(g.EffectiveCapacity()))
		}
		if st := s.hub.Status(g.DeviceID); st.Connected {
			connected = append(connected, g.DeviceID)
			if g.MeasuredAt == nil && st.Active == 0 { // the first test failed
				s.wg.Go(func() { s.firstMeasure(ctx, g) })
			}
		}
	}
	for id := range s.known {
		if _, ok := current[id]; !ok {
			s.hub.Revoke(id)
		}
	}
	s.known = current
	if len(connected) == 0 {
		return nil
	}
	return s.repo.Touch(ctx, connected)
}

// egressMaxConns leaves room for idle provider connections, which hold their
// tunnel connection. Account concurrency is the real limit.
func egressMaxConns(capacity int) int { return 2*capacity + 32 }

func (s *EgressGatewayService) addToHub(g *EgressGateway) error {
	key, err := egresstunnel.DecodeKey(g.PublicKey)
	if err != nil {
		return err
	}
	return s.hub.Add(egresstunnel.Device{
		ID: g.DeviceID, PublicKey: key, Port: g.Port, Username: egresstunnel.Username,
		Password: g.ProxyPassword, MaxConns: egressMaxConns(g.EffectiveCapacity()),
	})
}

func egressRandomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b) // never fails
	return hex.EncodeToString(b)
}

func hashEgressToken(token string) string {
	sum := sha256.Sum256([]byte("egress-enroll:" + token))
	return hex.EncodeToString(sum[:])
}

func cleanEgressName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > 64 || strings.ContainsFunc(name, func(r rune) bool { return !unicode.IsPrint(r) }) {
		return "", ErrEgressNameInvalid
	}
	return name, nil
}

// CreateEnrollment returns a single-use token for one gateway.
func (s *EgressGatewayService) CreateEnrollment(ctx context.Context, ownerID int64, name string) (token string, expiresAt time.Time, err error) {
	if !s.Enabled() {
		return "", time.Time{}, ErrEgressDisabled
	}
	if name, err = cleanEgressName(name); err != nil {
		return "", time.Time{}, err
	}
	token, expiresAt = "egt_"+egressRandomHex(32), time.Now().Add(egressTokenTTL)
	if err := s.repo.CreateEnrollment(ctx, hashEgressToken(token), ownerID, name, expiresAt, s.cfg.MaxPerUser); err != nil {
		return "", time.Time{}, err
	}
	return token, expiresAt, nil
}

// Enroll registers the gateway that holds publicKey and returns its device id.
func (s *EgressGatewayService) Enroll(ctx context.Context, token, publicKey, version string) (string, error) {
	if !s.Enabled() {
		return "", ErrEgressDisabled
	}
	if !strings.HasPrefix(token, "egt_") || len(token) > 128 {
		return "", ErrEgressTokenInvalid
	}
	if !egresstunnel.ValidKey(publicKey) {
		return "", ErrEgressKeyInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	reserved := ""
	g, err := s.repo.Enroll(ctx, EgressEnrollInput{
		TokenHash: hashEgressToken(token), DeviceID: "gw-" + egressRandomHex(6), PublicKey: publicKey,
		Version: cleanEgressVersion(version), Password: egressRandomHex(24), Capacity: egressDefaultCapacity,
		PortBase: s.cfg.PortBase, PortCount: egressPortCount, MaxPerUser: s.cfg.MaxPerUser,
		Reserve: func(g *EgressGateway) error {
			if err := s.addToHub(g); err != nil {
				return err
			}
			reserved = g.DeviceID
			return nil
		},
	})
	if err != nil {
		if reserved != "" {
			s.hub.Revoke(reserved)
		}
		return "", err
	}
	s.known[g.DeviceID] = *g
	slog.Info("egress gateways: enrolled", "device", g.DeviceID, "owner_user_id", g.OwnerUserID, "port", g.Port)
	return g.DeviceID, nil
}

func cleanEgressVersion(v string) string {
	v = strings.Map(func(r rune) rune {
		if r > ' ' && r < 0x7f {
			return r
		}
		return -1
	}, v)
	return v[:min(len(v), 32)]
}

func (s *EgressGatewayService) withLive(g *EgressGateway) {
	st := s.hub.Status(g.DeviceID)
	g.Connected, g.Streams = st.Connected, st.Active
}

// List returns the gateways of one user.
func (s *EgressGatewayService) List(ctx context.Context, ownerID int64) ([]EgressGateway, error) {
	if !s.Enabled() {
		return nil, ErrEgressDisabled
	}
	rows, err := s.repo.ListByOwner(ctx, ownerID)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		s.withLive(&rows[i])
	}
	return rows, nil
}

func (s *EgressGatewayService) get(ctx context.Context, ownerID, id int64) (*EgressGateway, error) {
	if !s.Enabled() {
		return nil, ErrEgressDisabled
	}
	g, err := s.repo.GetByOwner(ctx, ownerID, id)
	if err != nil {
		return nil, err
	}
	s.withLive(g)
	return g, nil
}

// Update renames a gateway or changes the owner's limit; a nil limit removes it.
func (s *EgressGatewayService) Update(ctx context.Context, ownerID, id int64, name string, limit *int) (*EgressGateway, error) {
	if !s.Enabled() {
		return nil, ErrEgressDisabled
	}
	name, err := cleanEgressName(name)
	if err != nil {
		return nil, err
	}
	if limit != nil && (*limit < 1 || *limit > 512) {
		return nil, ErrEgressLimitInvalid
	}
	if err := s.repo.UpdateSettings(ctx, ownerID, id, name, limit); err != nil {
		return nil, err
	}
	g, err := s.get(ctx, ownerID, id)
	if err == nil {
		s.hub.SetMaxConns(g.DeviceID, egressMaxConns(g.EffectiveCapacity()))
	}
	return g, err
}

// Revoke cuts a gateway off at once. Its proxy stays, inactive, while accounts use
// it, so that they fail instead of going direct.
func (s *EgressGatewayService) Revoke(ctx context.Context, ownerID, id int64) error {
	if !s.Enabled() {
		return ErrEgressDisabled
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	device, err := s.repo.Revoke(ctx, ownerID, id)
	if err != nil {
		return err
	}
	s.hub.Revoke(device)
	delete(s.known, device)
	slog.Info("egress gateways: revoked", "device", device, "owner_user_id", ownerID)
	return nil
}

// Measure runs an upload test and stores the capacity it suggests.
func (s *EgressGatewayService) Measure(ctx context.Context, ownerID, id int64) (*EgressGateway, error) {
	g, err := s.get(ctx, ownerID, id)
	if err != nil {
		return nil, err
	}
	if !g.Connected {
		return nil, ErrEgressOffline
	}
	if g.Streams > 0 { // it would disturb them, and measure too little
		return nil, ErrEgressBusy
	}
	if err := s.measure(ctx, g); err != nil {
		return nil, err
	}
	return s.get(ctx, ownerID, id)
}

func (s *EgressGatewayService) measure(ctx context.Context, g *EgressGateway) error {
	s.measureMu.Lock()
	if time.Since(s.measured[g.ID]) < egressMeasureCooldown {
		s.measureMu.Unlock()
		return ErrEgressMeasureTooSoon
	}
	s.measured[g.ID] = time.Now()
	s.measureMu.Unlock()
	mbps, err := s.hub.Measure(ctx, g.DeviceID)
	if errors.Is(err, egresstunnel.ErrNotConnected) {
		return ErrEgressOffline
	}
	if err != nil {
		return ErrEgressMeasureFailed.WithCause(err)
	}
	capacity := egressCapacity(mbps)
	slog.Info("egress gateways: measured", "device", g.DeviceID, "mbps", math.Round(mbps*10)/10, "capacity", capacity)
	if err := s.repo.SaveMeasurement(ctx, g.ID, mbps, capacity); err != nil {
		return err
	}
	g.Capacity = capacity
	s.hub.SetMaxConns(g.DeviceID, egressMaxConns(g.EffectiveCapacity()))
	return nil
}

// egressCapacity turns an upload speed into concurrent streams.
func egressCapacity(mbps float64) int {
	return max(1, min(egressMaxCapacity, int(mbps*egressUsableShare/egressMbpsPerStream)))
}

func (s *EgressGatewayService) onEvent(ctx context.Context, e egresstunnel.Event) {
	s.mu.Lock()
	g, ok := s.known[e.Device]
	s.mu.Unlock()
	if !ok { // listed in the configuration, or just revoked
		return
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s.repo.Touch(ctx, []string{e.Device}); err != nil {
		slog.Warn("egress gateways: cannot record state", "device", e.Device, "error", err)
	}
	if !e.Connected {
		return
	}
	if v := cleanEgressVersion(e.Version); v != g.Version {
		if err := s.repo.SaveVersion(ctx, e.Device, v); err != nil {
			slog.Warn("egress gateways: cannot record version", "device", e.Device, "error", err)
		}
	}
	s.probeExitIP(ctx, &g)
	if g.MeasuredAt == nil {
		s.firstMeasure(ctx, g)
	}
}

func (s *EgressGatewayService) firstMeasure(ctx context.Context, g EgressGateway) {
	if err := s.measure(ctx, &g); err != nil && ctx.Err() == nil && !errors.Is(err, ErrEgressMeasureTooSoon) {
		slog.Warn("egress gateways: first measurement failed", "device", g.DeviceID, "error", err)
	}
}

func (s *EgressGatewayService) probeExitIP(ctx context.Context, g *EgressGateway) {
	if s.prober == nil {
		return
	}
	s.measureMu.Lock()
	recent := time.Since(s.probed[g.DeviceID]) < egressExitIPInterval
	if !recent {
		s.probed[g.DeviceID] = time.Now()
	}
	s.measureMu.Unlock()
	if recent {
		return
	}
	proxy := Proxy{Protocol: "http", Host: "127.0.0.1", Port: g.Port, Username: egresstunnel.Username, Password: g.ProxyPassword}
	info, _, err := s.prober.ProbeProxy(ctx, proxy.URL())
	if err != nil || info == nil {
		slog.Warn("egress gateways: exit IP unknown", "device", g.DeviceID, "error", err)
		return
	}
	if net.ParseIP(info.IP) == nil {
		return
	}
	if err := s.repo.SaveExitIP(ctx, g.DeviceID, info.IP); err != nil {
		slog.Warn("egress gateways: cannot record exit IP", "device", g.DeviceID, "error", err)
	}
}

// EgressCapacityError adds the remaining room to ErrEgressCapacityExceeded.
func EgressCapacityError(remaining string, cause error) error {
	if _, err := strconv.Atoi(remaining); err != nil {
		remaining = "0"
	}
	return ErrEgressCapacityExceeded.WithMetadata(map[string]string{"remaining": remaining}).WithCause(cause)
}
