package egresstunnel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// EnrollRequest registers a gateway with a single-use token.
type EnrollRequest struct {
	Token     string `json:"token"`
	PublicKey string `json:"public_key"`
	Version   string `json:"version"`
}

// EnrollResponse names the registered gateway.
type EnrollResponse struct {
	Device string `json:"device"`
}

// Enroll registers the key of this gateway and returns its device id.
func (a *Agent) Enroll(ctx context.Context, token, publicKey string) (string, error) {
	if err := a.parseHub(); err != nil {
		return "", err
	}
	body, err := json.Marshal(EnrollRequest{Token: token, PublicKey: publicKey, Version: a.Version})
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.base.JoinPath(EnrollPath).String(), bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	client := a.HTTPClient
	if client == nil {
		// Never follow a redirect with the token.
		client = &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}
	var out struct {
		Message string         `json:"message"`
		Data    EnrollResponse `json:"data"`
	}
	jsonErr := json.Unmarshal(raw, &out)
	if resp.StatusCode != http.StatusOK {
		if jsonErr == nil && out.Message != "" {
			return "", fmt.Errorf("enrolment refused: %s", out.Message)
		}
		return "", fmt.Errorf("enrolment refused: %s", resp.Status)
	}
	if jsonErr != nil || !deviceID.MatchString(out.Data.Device) {
		return "", errors.New("enrolment: unexpected answer from sub2api")
	}
	return out.Data.Device, nil
}
