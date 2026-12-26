package yadisk

import (
	"context"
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

const resourcesURL = "https://cloud-api.yandex.net/v1/disk/resources"

var (
	ErrLimit   = errors.New("Yandex Disk quota, size or traffic limit")
	ErrPublish = errors.New("could not publish uploaded file")
	errPending = errors.New("file is not yet available")
)

type resource struct {
	Href      string `json:"href"`
	Size      int64  `json:"size"`
	PublicURL string `json:"public_url"`
}

func (c *Client) resource(ctx context.Context, access, method, endpoint, path string) (resource, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	query := url.Values{"path": {path}}
	var body io.Reader
	switch endpoint {
	case "/upload":
		query.Set("overwrite", "false")
	case "/publish":
		query.Set("allow_address_access", "true")
		body = strings.NewReader(`{"public_settings":{"accesses":[{"macros":["all"],"rights":["read"]}]}}`)
	default:
		query.Set("fields", "size,public_url")
	}
	req, err := http.NewRequestWithContext(ctx, method, resourcesURL+endpoint+"?"+query.Encode(), body)
	if err != nil {
		return resource{}, err
	}
	req.Header.Set("Authorization", "OAuth "+access)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return resource{}, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		var r resource
		err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&r)
		return r, err
	case http.StatusUnauthorized:
		return resource{}, ErrReconnect
	case http.StatusNotFound, http.StatusAccepted:
		return resource{}, errPending
	case http.StatusInsufficientStorage, http.StatusRequestEntityTooLarge, http.StatusLocked:
		return resource{}, ErrLimit
	default:
		return resource{}, fmt.Errorf("Disk %s HTTP %d", endpoint, resp.StatusCode)
	}
}

// The upload URL is pre-authorized. Never forward the user's OAuth token to it.
func (c *Client) put(ctx context.Context, target string, f *os.File, size int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, target, f)
	if err != nil || req.URL.Scheme != "https" || req.URL.Host == "" || req.URL.User != nil {
		return errors.New("invalid Disk upload URL")
	}
	req.ContentLength = size
	req.Header.Set("Content-Type", "video/mp4")
	resp, err := c.http.Do(req)
	if err != nil {
		// Network errors can include the signed URL.
		return errors.New("Disk upload interrupted")
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusCreated, http.StatusAccepted:
		return nil
	case http.StatusInsufficientStorage, http.StatusRequestEntityTooLarge, http.StatusLocked:
		return ErrLimit
	default:
		return fmt.Errorf("Disk upload HTTP %d", resp.StatusCode)
	}
}

// A 202 upload can take time to appear. Only publish a complete file and
// return the public URL from metadata, not the authenticated API href.
func (c *Client) waitForFile(ctx context.Context, access, path string, size int64, published bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for {
		r, err := c.resource(ctx, access, http.MethodGet, "", path)
		if err != nil && !errors.Is(err, errPending) {
			return "", err
		}
		if err == nil && r.Size == size && (!published || r.PublicURL != "") {
			if published {
				u, err := url.Parse(r.PublicURL)
				if err != nil || u.Scheme != "https" || u.Host == "" {
					return "", errors.New("invalid public URL")
				}
			}
			return r.PublicURL, nil
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

// Upload streams a new file to the user's app folder. It never replaces or
// deletes a file, even when publishing its link fails.
func (c *Client) Upload(ctx context.Context, userID int64, source, name string) (string, error) {
	saved, err := c.tokens.load(userID)
	if err != nil {
		return "", err
	}
	if name == "" || strings.ContainsAny(name, "/\\") {
		return "", errors.New("invalid Disk file name")
	}
	f, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return "", err
	}
	path := "app:/" + name
	target, err := c.resource(ctx, saved.Access, http.MethodGet, "/upload", path)
	if err != nil {
		return "", err
	}
	if err := c.put(ctx, target.Href, f, stat.Size()); err != nil {
		return "", err
	}
	if _, err := c.waitForFile(ctx, saved.Access, path, stat.Size(), false); err != nil {
		return "", err
	}
	if _, err := c.resource(ctx, saved.Access, http.MethodPut, "/publish", path); err != nil {
		return "", fmt.Errorf("%w: %w", ErrPublish, err)
	}
	link, err := c.waitForFile(ctx, saved.Access, path, stat.Size(), true)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrPublish, err)
	}
	return link, nil
}
