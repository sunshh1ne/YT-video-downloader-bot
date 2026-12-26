// Package yadisk connects a Telegram user to their own Yandex Disk app folder.
package yadisk

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const oauthURL = "https://oauth.yandex.ru"

var (
	ErrReconnect  = errors.New("Yandex Disk authorization is no longer valid")
	ErrRevocation = errors.New("could not confirm token revocation")
)

type Client struct {
	id, secret string
	http       *http.Client
	tokens     store
}

func New(id, secret, key, dir string) (*Client, error) {
	if id == "" || secret == "" {
		return nil, errors.New("set both YANDEX_CLIENT_ID and YANDEX_CLIENT_SECRET")
	}
	tokens, err := openStore(dir, id, key)
	if err != nil {
		return nil, err
	}
	return &Client{
		id: id, secret: secret, tokens: tokens,
		http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}, nil
}

type oauthResponse struct {
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
	Interval   int    `json:"interval"`
	ExpiresIn  int    `json:"expires_in"`
	Access     string `json:"access_token"`
	Refresh    string `json:"refresh_token"`
	Error      string `json:"error"`
}

func (c *Client) oauth(ctx context.Context, endpoint string, form url.Values) (oauthResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, oauthURL+endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return oauthResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if endpoint != "/device/code" {
		req.SetBasicAuth(c.id, c.secret)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return oauthResponse{}, err
	}
	defer resp.Body.Close()
	var out oauthResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&out); err != nil {
		return out, err
	}
	if resp.StatusCode != http.StatusOK && out.Error == "" {
		return out, fmt.Errorf("Yandex OAuth HTTP %d", resp.StatusCode)
	}
	return out, nil
}

// Connect reuses an existing authorization or asks the user to enter a short
// code at Yandex. The device code and tokens never go to Telegram.
func (c *Client) Connect(ctx context.Context, userID int64, prompt func(string, time.Duration) error) error {
	saved, err := c.tokens.load(userID)
	if err == nil && time.Until(saved.ExpiresAt) > 24*time.Hour {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if saved.Refresh != "" && time.Now().Before(saved.ExpiresAt) {
		result, err := c.oauth(ctx, "/token", url.Values{
			"grant_type": {"refresh_token"}, "refresh_token": {saved.Refresh},
		})
		if err != nil {
			return err
		}
		if result.Error != "invalid_grant" {
			return c.saveToken(userID, result)
		}
	}

	code, err := c.oauth(ctx, "/device/code", url.Values{
		"client_id": {c.id}, "scope": {"cloud_api:disk.app_folder"},
		"device_id": {rand.Text()}, "device_name": {"Telegram video bot"},
	})
	if err != nil {
		return err
	}
	if code.Error != "" || code.DeviceCode == "" || code.UserCode == "" || code.ExpiresIn <= 0 {
		return fmt.Errorf("Yandex device authorization failed: %s", code.Error)
	}
	ttl := time.Duration(code.ExpiresIn) * time.Second
	ctx, cancel := context.WithTimeout(ctx, ttl)
	defer cancel()
	if err := prompt(code.UserCode, ttl); err != nil {
		return err
	}
	interval := time.Duration(max(1, code.Interval)) * time.Second
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
		result, err := c.oauth(ctx, "/token", url.Values{
			"grant_type": {"device_code"}, "code": {code.DeviceCode},
		})
		if err != nil {
			return err
		}
		switch result.Error {
		case "authorization_pending":
			continue
		case "slow_down":
			interval += 5 * time.Second
		default:
			return c.saveToken(userID, result)
		}
	}
}

func (c *Client) saveToken(userID int64, result oauthResponse) error {
	if result.Error != "" || result.Access == "" || result.ExpiresIn <= 0 {
		return fmt.Errorf("Yandex token request failed: %s", result.Error)
	}
	return c.tokens.save(userID, token{
		Access: result.Access, Refresh: result.Refresh,
		ExpiresAt: time.Now().Add(time.Duration(result.ExpiresIn) * time.Second),
	})
}

// Disconnect only forgets the user's grant. Files and links belong to the user.
func (c *Client) Disconnect(ctx context.Context, userID int64) error {
	saved, err := c.tokens.load(userID)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if removeErr := os.Remove(c.tokens.path(userID)); removeErr != nil {
		return removeErr
	}
	if err != nil {
		return ErrRevocation
	}
	result, err := c.oauth(ctx, "/revoke_token", url.Values{"access_token": {saved.Access}})
	if err != nil || (result.Error != "" && result.Error != "invalid_grant") {
		return ErrRevocation
	}
	return nil
}
