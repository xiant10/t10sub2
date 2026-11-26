//go:debug x509usefallbackroots=1
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	appconfig "github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/egress"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/Wei-Shaw/sub2api/internal/repository"
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"
)

// seen is everything a provider can observe above TCP for one call.
type seen struct {
	hello string // ClientHello without its per-connection random values
	wire  string // decrypted bytes (HTTP/1.1) or client frames (HTTP/2)
}

type tee struct {
	net.Conn
	mu  sync.Mutex
	buf bytes.Buffer
}

func (c *tee) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	_, _ = c.buf.Write(p[:n])
	c.mu.Unlock()
	return n, err
}

func (c *tee) bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return bytes.Clone(c.buf.Bytes())
}

// teeTLS keeps ConnectionState visible to http2.Server.
type teeTLS struct {
	*tee
	state tls.ConnectionState
}

func (c teeTLS) ConnectionState() tls.ConnectionState { return c.state }

// startRecordingProvider serves one call per connection and reports what it saw.
func startRecordingProvider(t *testing.T, cert tls.Certificate) (string, <-chan seen) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	out := make(chan seen, 8)
	handle := func(raw net.Conn) {
		defer func() { _ = raw.Close() }()
		_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
		outer := &tee{Conn: raw}
		conn := tls.Server(outer, &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{"h2", "http/1.1"}})
		if conn.Handshake() != nil {
			return
		}
		hello := outer.bytes()
		inner := &tee{Conn: conn}
		if conn.ConnectionState().NegotiatedProtocol == "h2" {
			(&http2.Server{}).ServeConn(teeTLS{inner, conn.ConnectionState()}, &http2.ServeConnOpts{
				Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					_, _ = io.Copy(io.Discard, r.Body)
					out <- seen{describeHello(t, hello), describeH2(inner.bytes())}
				}),
			})
			return
		}
		req, err := http.ReadRequest(bufio.NewReader(inner))
		if err != nil {
			return
		}
		_, _ = io.Copy(io.Discard, req.Body)
		out <- seen{describeHello(t, hello), string(inner.bytes())}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go handle(c)
		}
	}()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, err)
	return port, out
}

// describeHello lists every ClientHello field in order. Only the values that are
// random on every connection (random, session ID, key share keys, the GREASE ECH
// placeholder) are dropped.
func describeHello(t *testing.T, record []byte) string {
	var b strings.Builder
	require.Greater(t, len(record), 9)
	p := record[9:] // record header (5) + handshake header (4)
	next := func(n int) []byte { v := p[:n]; p = p[n:]; return v }
	u16 := func() int { return int(binary.BigEndian.Uint16(next(2))) }
	fmt.Fprintf(&b, "record %x\nversion %x\n", record[:3], next(2))
	next(32)
	sid := int(next(1)[0])
	next(sid)
	fmt.Fprintf(&b, "session id len %d\nciphers %x\n", sid, next(u16()))
	fmt.Fprintf(&b, "compression %x\n", next(int(next(1)[0])))
	p = p[:u16()]
	for len(p) > 0 {
		id := u16()
		body := next(u16())
		switch id {
		case 0xfe0d:
			b.WriteString("ext fe0d\n")
			continue
		case 0x0033:
			fmt.Fprintf(&b, "ext 0033")
			for ks := body[2:]; len(ks) > 0; {
				n := int(binary.BigEndian.Uint16(ks[2:]))
				fmt.Fprintf(&b, " %x:%d", ks[:2], n)
				ks = ks[4+n:]
			}
			b.WriteString("\n")
			continue
		}
		fmt.Fprintf(&b, "ext %04x %x\n", id, body)
	}
	return b.String()
}

// describeH2 decodes the client's frames. Go randomises regular header order on
// every request, so those are sorted; pseudo-header order is kept.
func describeH2(raw []byte) string {
	var b strings.Builder
	raw, ok := bytes.CutPrefix(raw, []byte(http2.ClientPreface))
	fmt.Fprintf(&b, "preface %v\n", ok)
	fr := http2.NewFramer(io.Discard, bytes.NewReader(raw))
	fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	var data []byte
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			break
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if f.IsAck() {
				continue // timing only
			}
			b.WriteString("settings")
			_ = f.ForeachSetting(func(s http2.Setting) error { fmt.Fprintf(&b, " %v", s); return nil })
			b.WriteString("\n")
		case *http2.WindowUpdateFrame:
			fmt.Fprintf(&b, "window %d %d\n", f.StreamID, f.Increment)
		case *http2.MetaHeadersFrame:
			var pseudo, regular []string
			for _, h := range f.Fields {
				if h.IsPseudo() {
					pseudo = append(pseudo, h.String())
				} else {
					regular = append(regular, h.String())
				}
			}
			slices.Sort(regular)
			fmt.Fprintf(&b, "headers %d prio=%v %v %v\n", f.StreamID, f.HasPriority(), pseudo, regular)
		case *http2.DataFrame:
			data = append(data, f.Data()...)
		default:
			fmt.Fprintf(&b, "%v\n", f.Header().Type)
		}
	}
	fmt.Fprintf(&b, "data %q\n", data)
	return b.String()
}

// Trust roots can only be replaced once per process (-count=N).
var trustTestRoot sync.Once

var testCert tls.Certificate

func localhostCert(t *testing.T) tls.Certificate {
	t.Helper()
	trustTestRoot.Do(func() { testCert = newTrustedCert(t) })
	return testCert
}

func newTrustedCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "localhost"}, DNSNames: []string{"localhost"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	require.NoError(t, err)
	leaf, err := x509.ParseCertificate(der)
	require.NoError(t, err)
	// uTLS profiles take no custom roots, so trust it for this test binary.
	pool := x509.NewCertPool()
	pool.AddCert(leaf)
	x509.SetFallbackRoots(pool)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// TestProviderSeesTheSameCall sends each kind of call with sub2api's real client,
// directly and through the real gateway, and compares what the provider received.
func TestProviderSeesTheSameCall(t *testing.T) {
	port, calls := startRecordingProvider(t, localhostCert(t))
	gwCfg, err := loadConfig(testEnv(map[string]string{"EGRESS_ALLOWED_HOSTS": "localhost"}))
	require.NoError(t, err)
	gwCfg.allowedPorts[port] = true
	gwCfg.allowPrivate = true
	gw := newGateway(gwCfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	gwSrv := httptest.NewUnstartedServer(nil)
	var tunnels atomic.Int64
	gwSrv.Config = newServer("", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tunnels.Add(1)
		gw.ServeHTTP(w, r)
	}))
	gwSrv.Start()
	t.Cleanup(gwSrv.Close)
	proxy, err := url.Parse(gwSrv.URL)
	require.NoError(t, err)
	proxy.User = url.UserPassword("sub2api", testPassword)
	hubProxy := startDialOut(t, gwCfg, nil).proxy
	require.NoError(t, egress.Configure(egress.Options{RequireProxy: true}))
	t.Cleanup(func() { _ = egress.Configure(egress.Options{}) })

	for name, tc := range map[string]struct {
		profile *tlsfingerprint.Profile
		kind    service.HTTPUpstreamProfile
		h2      bool
	}{
		"default":     {kind: service.HTTPUpstreamProfileDefault},
		"openai h1":   {kind: service.HTTPUpstreamProfileOpenAI},
		"openai h2":   {kind: service.HTTPUpstreamProfileOpenAI, h2: true},
		"long stream": {kind: service.HTTPUpstreamProfileLongStream, h2: true},
		"grok":        {kind: service.HTTPUpstreamProfileGrok},
		"fingerprint": {profile: &tlsfingerprint.Profile{Name: "test"}},
	} {
		t.Run(name, func(t *testing.T) {
			send := func(proxyURL string) seen {
				cfg := &appconfig.Config{}
				cfg.Gateway.OpenAIHTTP2.Enabled = tc.h2
				cfg.Gateway.OpenAIHTTP2.AllowProxyFallbackToHTTP1 = true
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				ctx = service.WithHTTPUpstreamProfile(ctx, tc.kind)
				req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://localhost:"+port+"/v1/responses?beta=true", strings.NewReader(`{"model":"m","stream":true}`))
				require.NoError(t, err)
				req.Header.Set("Authorization", "Bearer secret")
				req.Header.Set("User-Agent", "client/1.0")
				req.Header["x-lower-case"] = []string{"a", "b"}
				resp, err := repository.NewHTTPUpstream(cfg).DoWithTLS(req, proxyURL, 1, 1, tc.profile)
				require.NoError(t, err)
				_ = resp.Body.Close()
				require.Equal(t, http.StatusOK, resp.StatusCode)
				return <-calls
			}
			before := tunnels.Load()
			direct := send("")
			require.Equal(t, before, tunnels.Load())
			tunnelled := send(proxy.String())
			require.Equal(t, before+1, tunnels.Load())
			require.Equal(t, tc.h2, strings.HasPrefix(direct.wire, "preface true"), direct.wire)
			require.Contains(t, direct.wire, "x-lower-case")
			require.Equal(t, direct.hello, tunnelled.hello)
			require.Equal(t, direct.wire, tunnelled.wire)

			viaHub := send(hubProxy.String())
			require.Equal(t, before+1, tunnels.Load())
			require.Equal(t, direct.hello, viaHub.hello)
			require.Equal(t, direct.wire, viaHub.wire)
		})
	}
}
