package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/Wei-Shaw/sub2api/internal/pkg/egresstunnel"
)

const (
	defaultStateDir = "/var/lib/egress-gateway"
	keyFile         = "device.key"
	deviceFile      = "device.json"
)

// loadOrCreateKey returns the device key. It never leaves this machine.
func loadOrCreateKey(dir string) (ed25519.PrivateKey, error) {
	path := filepath.Join(dir, keyFile)
	seed, err := os.ReadFile(path)
	if err == nil {
		if len(seed) != ed25519.SeedSize {
			return nil, fmt.Errorf("%s is not a device key", path)
		}
		return ed25519.NewKeyFromSeed(seed), nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	// A partial file would be refused above, and O_EXCL never replaces a key.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(key.Seed()); err != nil {
		_ = f.Close()
		return nil, err
	}
	return key, f.Close()
}

func publicKeyText(key ed25519.PrivateKey) string {
	pub, _ := key.Public().(ed25519.PublicKey)
	return egresstunnel.EncodeKey(pub)
}

// enrolled returns the device id of this gateway, registering it first if needed.
func enrolled(ctx context.Context, cfg config, key ed25519.PrivateKey, log *slog.Logger) (string, error) {
	path := filepath.Join(cfg.stateDir, deviceFile)
	raw, err := os.ReadFile(path)
	if err == nil {
		var state enrolment
		if err := json.Unmarshal(raw, &state); err != nil || state.Device == "" {
			return "", fmt.Errorf("%s is damaged; remove it and join again", path)
		}
		if state.Hub != cfg.hubURL {
			return "", fmt.Errorf("this gateway is enrolled with %s, not %s; use another state directory", state.Hub, cfg.hubURL)
		}
		return state.Device, nil
	}
	if !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}
	if cfg.joinToken == "" {
		return "", errors.New("not enrolled: set EGRESS_JOIN_TOKEN once, or EGRESS_DEVICE")
	}
	agent := &egresstunnel.Agent{HubURL: cfg.hubURL, Version: Version, Log: log}
	device, err := agent.Enroll(ctx, cfg.joinToken, publicKeyText(key))
	if err != nil {
		return "", err
	}
	raw, err = json.Marshal(enrolment{Hub: cfg.hubURL, Device: device})
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		return "", fmt.Errorf("enrolled as %s, but cannot save it (set EGRESS_DEVICE=%s): %w", device, device, err)
	}
	log.Info("enrolled", "device", device)
	return device, nil
}

type enrolment struct {
	Hub    string `json:"hub"`
	Device string `json:"device"`
}
