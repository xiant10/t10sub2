// Command egress-gateway is the remote half of sub2api's egress gateway: an
// authenticated HTTP CONNECT tunnel limited to an allowlist of provider hosts.
// TLS stays end to end between sub2api and the provider; this process only
// copies encrypted bytes.
//
// With EGRESS_HUB_URL it dials out to sub2api and needs no inbound port.
// Otherwise it listens on EGRESS_LISTEN.
//
//	egress-gateway          run
//	egress-gateway keygen   create the device key if missing and print its public key
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egresstunnel"
)

// Version is set at build time.
var Version = "dev"

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if len(os.Args) > 1 {
		if os.Args[1] != "keygen" {
			fmt.Fprintln(os.Stderr, "usage: egress-gateway [keygen]")
			os.Exit(2)
		}
		dir := os.Getenv("EGRESS_STATE_DIR")
		if dir == "" {
			dir = defaultStateDir
		}
		key, err := loadOrCreateKey(dir)
		if err != nil {
			log.Error("keygen failed", "error", err)
			os.Exit(1)
		}
		fmt.Println(publicKeyText(key))
		return
	}

	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		log.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	gw := newGateway(cfg, log)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	if cfg.hubURL != "" {
		err = runDialOut(ctx, cfg, gw, log)
	} else {
		err = runListener(ctx, cfg, gw, log)
	}
	if err != nil {
		log.Error("gateway stopped", "error", err)
		os.Exit(1)
	}
}

func runDialOut(ctx context.Context, cfg config, gw *gateway, log *slog.Logger) error {
	key, err := loadOrCreateKey(cfg.stateDir)
	if err != nil {
		return err
	}
	if cfg.device == "" {
		if cfg.device, err = enrolled(ctx, cfg, key, log); err != nil {
			return err
		}
	}
	log.Info("egress gateway dialing out", "hub", cfg.hubURL, "device", cfg.device, "public_key", publicKeyText(key), "allowed_hosts", len(cfg.allowedHosts))
	agent := &egresstunnel.Agent{
		HubURL: cfg.hubURL, Device: cfg.device, Key: key, Version: Version, Log: log,
		Welcome: gw.setCredentials, Serve: gw.serveConn,
	}
	err = agent.Run(ctx)
	// Let running streams finish before exiting.
	gw.drain(cfg.drainTimeout)
	return err
}

func runListener(ctx context.Context, cfg config, gw *gateway, log *slog.Logger) error {
	srv := newServer(cfg.listen, gw)
	ln, err := net.Listen("tcp", cfg.listen)
	if err != nil {
		return err
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx) // stops accepting; does not touch tunnels
	}()

	log.Info("egress gateway listening", "addr", ln.Addr().String(), "tls", cfg.tlsCert != "", "allowed_hosts", len(cfg.allowedHosts))
	if cfg.tlsCert != "" {
		err = srv.ServeTLS(ln, cfg.tlsCert, cfg.tlsKey)
	} else {
		err = srv.Serve(ln)
	}
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// Let running streams finish before exiting.
	gw.drain(cfg.drainTimeout)
	return nil
}
