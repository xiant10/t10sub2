// Command egress-loadtest measures a dial-out egress gateway without using any
// provider or account. It runs the tunnel hub and a mock model on one port, waits
// for the gateway, and streams through it. See deploy/egress-gateway/README.md.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egress"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egresstunnel"
)

const mockPath = "/egress-loadtest"

func main() {
	listen := flag.String("listen", "127.0.0.1:8080", "hub and mock model; put HTTPS in front")
	device := flag.String("device", "", "id:port:public-key:password")
	target := flag.String("target", "", "public https URL of this server, e.g. https://sub2.example.com")
	counts := flag.String("n", "50,150,300", "concurrent streams, one run each")
	prompt := flag.Int("prompt", 200<<10, "prompt bytes")
	events := flag.Int("events", 200, "events per stream")
	gap := flag.Duration("gap", 40*time.Millisecond, "time between events")
	wait := flag.Duration("wait", 5*time.Minute, "wait for the gateway")
	flag.Parse()

	dev, err := egresstunnel.ParseDevice(*device)
	if err != nil {
		log.Fatal(err)
	}
	u, err := url.Parse(*target)
	if err != nil || u.Scheme != "https" {
		log.Fatal("-target must be an https URL")
	}
	hub := egresstunnel.NewHub(egresstunnel.Settings{}, nil)
	if err := hub.Add(dev); err != nil {
		log.Fatal(err)
	}
	egress.SetManaged(hub.Lookup)
	ln, err := net.Listen("tcp", *listen)
	if err != nil {
		log.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc(mockPath, func(w http.ResponseWriter, r *http.Request) { mock(w, r, *events, *gap) })
	srv := &http.Server{Handler: hub.Wrap(mux), ReadHeaderTimeout: 10 * time.Second}
	go func() { log.Fatal(srv.Serve(ln)) }()

	log.Printf("waiting for gateway %s", dev.ID)
	for deadline := time.Now().Add(*wait); hub.Status(dev.ID).Idle == 0; time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			log.Fatal("the gateway did not connect")
		}
	}
	failed := false
	for _, f := range strings.Split(*counts, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(f))
		if err != nil || n < 1 {
			log.Fatalf("invalid -n %q", f)
		}
		failed = run(dev, u.JoinPath(mockPath).String(), n, *prompt, *gap) || failed
	}
	if failed {
		os.Exit(1)
	}
}

func mock(w http.ResponseWriter, r *http.Request, events int, gap time.Duration) {
	if _, err := io.Copy(io.Discard, r.Body); err != nil {
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	rc := http.NewResponseController(w)
	t := time.NewTicker(gap)
	defer t.Stop()
	for i := range events {
		if _, err := fmt.Fprintf(w, "data: {\"i\":%d,\"t\":%d,\"pad\":%q}\n\n", i, time.Now().UnixNano(), strings.Repeat("x", 150)); err != nil {
			return
		}
		_ = rc.Flush()
		select {
		case <-t.C:
		case <-r.Context().Done():
			return
		}
	}
	_, _ = io.WriteString(w, "data: [DONE]\n\n")
}

type sample struct {
	first, worstGap time.Duration
	err             error
}

func run(dev egresstunnel.Device, target string, n, prompt int, gap time.Duration) (failed bool) {
	proxy := &url.URL{Scheme: "http", Host: dev.Addr(), User: url.UserPassword(dev.Username, dev.Password)}
	// HTTP/1.1: one connection per stream, the hardest case for the tunnel.
	tr := &http.Transport{
		Proxy:       http.ProxyURL(proxy),
		DialContext: egress.DialContext(proxy, (&net.Dialer{Timeout: 10 * time.Second}).DialContext),
	}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr}
	out := make([]sample, n)
	var wg sync.WaitGroup
	start := time.Now()
	for i := range n {
		wg.Go(func() { out[i] = stream(client, target, prompt) })
	}
	wg.Wait()
	var firsts, gaps []time.Duration
	errs := map[string]int{}
	for _, s := range out {
		if s.err != nil {
			errs[s.err.Error()]++
			continue
		}
		firsts, gaps = append(firsts, s.first), append(gaps, s.worstGap-gap)
	}
	fmt.Printf("n=%-4d ok=%-4d failed=%-3d total=%-6s first event p50=%s p99=%s  longest stall p50=%s p99=%s\n",
		n, len(firsts), n-len(firsts), time.Since(start).Round(100*time.Millisecond), q(firsts, 0.5), q(firsts, 0.99), q(gaps, 0.5), q(gaps, 0.99))
	for e, c := range errs {
		fmt.Printf("  %d x %s\n", c, e)
	}
	return len(firsts) != n
}

func stream(client *http.Client, target string, prompt int) (s sample) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target, strings.NewReader(strings.Repeat("p", prompt)))
	if err != nil {
		return sample{err: err}
	}
	start := time.Now()
	resp, err := client.Do(req)
	if err != nil {
		return sample{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return sample{err: errors.New(resp.Status)}
	}
	sc := bufio.NewScanner(resp.Body)
	var last time.Time
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		now := time.Now()
		if last.IsZero() {
			s.first = now.Sub(start)
		} else {
			s.worstGap = max(s.worstGap, now.Sub(last))
		}
		last = now
		if line == "data: [DONE]" {
			return s
		}
	}
	s.err = errors.Join(errors.New("stream cut"), sc.Err())
	return s
}

func q(d []time.Duration, p float64) time.Duration {
	if len(d) == 0 {
		return 0
	}
	slices.Sort(d)
	return d[int(p*float64(len(d)-1))].Round(time.Millisecond)
}
