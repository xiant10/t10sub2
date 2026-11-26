package egresstunnel

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Upload tests use several connections, as real traffic does.
const measureConns = 4

// measureMax bounds what one connection of a test may send. It is a variable for
// tests only.
var measureMax = 128 << 20

// ErrNotConnected is returned for a gateway without a control connection.
var ErrNotConnected = errors.New("gateway is not connected")

type uploadTest struct {
	gw    *gateway
	ctx   context.Context
	mu    sync.Mutex
	left  int // connections still allowed
	start time.Time
	open  int // connections still sending
	total int64
	last  time.Time
	// Bytes are counted after a warm-up, so that TCP slow start does not matter.
	counted     int64
	lastCounted time.Time
}

// result is the speed in Mbps. done is false while the test is running.
func (t *uploadTest) result(length time.Duration) (mbps float64, done bool, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	finished := t.left == 0 && t.open == 0 // sent all it may, or broke off
	if t.start.IsZero() || (time.Since(t.start) < length && !finished) {
		return 0, false, nil
	}
	speed := func(bytes int64, d time.Duration) float64 { return float64(bytes) * 8 / 1e6 / d.Seconds() }
	if d := t.lastCounted.Sub(t.start.Add(length / 3)); t.counted > 0 && d >= length/6 {
		return speed(t.counted, d), true, nil
	}
	// A fast link sends everything during the warm-up.
	if d := t.last.Sub(t.start); t.total >= int64(measureConns*measureMax/2) && d > 0 {
		return speed(t.total, d), true, nil
	}
	return 0, true, errors.New("the upload test received too little data")
}

// Measure asks a gateway to upload for a few seconds and returns its speed in
// Mbps. The bytes are discarded.
func (h *Hub) Measure(ctx context.Context, id string) (float64, error) {
	ctx, cancel := context.WithTimeout(ctx, h.cfg.MeasureTime+10*time.Second)
	defer cancel()
	token := randomToken()
	h.mu.Lock()
	g := h.byID[id]
	if g == nil || g.sess == nil {
		h.mu.Unlock()
		return 0, ErrNotConnected
	}
	s := g.sess
	t := &uploadTest{gw: g, ctx: ctx, left: measureConns}
	h.tests[token] = t
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.tests, token)
		h.mu.Unlock()
	}()
	select {
	case s.tests <- message{Type: typeMeasure, Ticket: token, N: measureConns}:
	case <-s.ctx.Done():
		return 0, ErrNotConnected
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	// Until the first connection arrives the clock does not run.
	for {
		select {
		case <-time.After(50 * time.Millisecond):
		case <-s.ctx.Done():
			return 0, ErrNotConnected
		case <-ctx.Done():
			return 0, errors.New("the gateway did not start the upload test")
		}
		if mbps, done, err := t.result(h.cfg.MeasureTime); done {
			return mbps, err
		}
	}
}

func (h *Hub) serveMeasure(w http.ResponseWriter, r *http.Request) {
	ticket, _ := strings.CutPrefix(r.Header.Get("Authorization"), ticketScheme)
	h.mu.Lock()
	t := h.tests[ticket]
	h.mu.Unlock()
	if t == nil || !t.take() {
		http.Error(w, "invalid ticket", http.StatusUnauthorized)
		return
	}
	ws, err := accept(w, r, dataReadLimit)
	if err != nil {
		t.closed()
		return
	}
	defer func() { _ = ws.CloseNow() }()
	defer t.closed()
	stop := time.AfterFunc(h.cfg.MeasureTime+time.Second, func() { _ = ws.CloseNow() })
	defer stop.Stop()
	for total := 0; total < measureMax; {
		_, raw, err := ws.Read(t.ctx)
		if err != nil {
			return
		}
		total += len(raw)
		t.add(len(raw), h.cfg.MeasureTime)
	}
}

func (t *uploadTest) take() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.left == 0 {
		return false
	}
	t.left--
	t.open++
	return true
}

func (t *uploadTest) closed() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.open--
}

func (t *uploadTest) add(n int, length time.Duration) {
	now := time.Now()
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.start.IsZero() {
		t.start = now
	}
	t.total += int64(n)
	t.last = now
	if since := now.Sub(t.start); since >= length/3 && since <= length {
		t.counted += int64(n)
		t.lastCounted = now
	}
}
