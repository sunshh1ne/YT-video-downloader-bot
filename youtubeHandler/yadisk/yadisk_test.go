package yadisk

import (
	"bytes"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type roundTrip func(*http.Request) *http.Response

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req), nil
}

func response(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}
}

func testClient(t *testing.T) *Client {
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	c, err := New("app", "secret", key, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestUserAuthorization(t *testing.T) {
	c := testClient(t)
	synctest.Test(t, func(t *testing.T) {
		var polls int
		var prompted, revoked bool
		c.http.Transport = roundTrip(func(req *http.Request) *http.Response {
			if req.URL.Host != "oauth.yandex.ru" || req.Method != "POST" {
				t.Fatal("wrong OAuth endpoint")
			}
			if err := req.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if req.URL.Path == "/device/code" {
				if req.Form.Get("scope") != "cloud_api:disk.app_folder" || req.Form.Get("device_id") == "" || req.Form.Get("client_id") != "app" {
					t.Fatal("expected app-folder scope and device ID")
				}
				return response(200, `{"user_code":"123456","device_code":"server-only","expires_in":300,"interval":5}`)
			}
			if id, secret, ok := req.BasicAuth(); !ok || id != "app" || secret != "secret" {
				t.Fatal("wrong credentials")
			}
			if req.URL.Path == "/revoke_token" {
				revoked = req.Form.Get("access_token") == "renewed"
				return response(200, `{"status":"ok"}`)
			}
			if req.URL.Path != "/token" {
				t.Fatal(req.URL.Path)
			}
			switch req.Form.Get("grant_type") {
			case "device_code":
				if req.Form.Get("code") != "server-only" {
					t.Fatal("wrong device code")
				}
				polls++
				if polls == 1 {
					return response(400, `{"error":"authorization_pending"}`)
				}
				return response(200, `{"access_token":"sensitive-access","refresh_token":"sensitive-refresh","expires_in":172800}`)
			case "refresh_token":
				if req.Form.Get("refresh_token") != "sensitive-refresh" {
					t.Fatal("wrong refresh token")
				}
				return response(200, `{"access_token":"renewed","refresh_token":"new","expires_in":172800}`)
			}
			t.Fatal("wrong grant")
			return nil
		})
		show := func(code string, ttl time.Duration) error {
			if prompted || code != "123456" || ttl != 5*time.Minute {
				t.Fatal("wrong code prompt")
			}
			prompted = true
			return nil
		}
		start := time.Now()
		if err := c.Connect(t.Context(), 42, show); err != nil {
			t.Fatal(err)
		}
		if !prompted || polls != 2 || time.Since(start) != 10*time.Second {
			t.Fatal("incorrect OAuth polling")
		}
		raw, err := os.ReadFile(c.tokens.path(42))
		if err != nil || bytes.Contains(raw, []byte("sensitive")) {
			t.Fatalf("unprotected tokens: %v", err)
		}
		if err := os.WriteFile(c.tokens.path(43), raw, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := c.tokens.load(43); err == nil {
			t.Fatal("accepted another user's tokens")
		}
		if err := c.Connect(t.Context(), 42, show); err != nil {
			t.Fatal(err)
		}
		time.Sleep(25 * time.Hour)
		if err := c.Connect(t.Context(), 42, show); err != nil {
			t.Fatal(err)
		}
		if err := c.Disconnect(t.Context(), 42); err != nil {
			t.Fatal(err)
		}
		if _, err := c.tokens.load(42); !errors.Is(err, os.ErrNotExist) || !revoked {
			t.Fatal("access token still available")
		}
	})
}

func TestUploadAndPublish(t *testing.T) {
	c := testClient(t)
	if err := c.tokens.save(7, token{Access: "user-7"}); err != nil {
		t.Fatal(err)
	}
	if err := c.tokens.save(8, token{Access: "user-8"}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "video.mp4")
	if err := os.WriteFile(file, []byte("video"), 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var uploaded, published bool
		reads := 0
		c.http.Transport = roundTrip(func(req *http.Request) *http.Response {
			if req.URL.Host == "uploader.example" {
				defer req.Body.Close()
				data, err := io.ReadAll(req.Body)
				if err != nil || string(data) != "video" || req.Header.Get("Authorization") != "" || req.ContentLength != 5 || req.Method != "PUT" {
					t.Fatal("incorrect upload body or OAuth token leaked to upload URL")
				}
				uploaded = true
				return response(202, "")
			}
			if req.URL.Host != "cloud-api.yandex.net" || req.Header.Get("Authorization") != "OAuth user-7" || req.URL.Query().Get("path") != "app:/video & звук.mp4" {
				t.Fatal("wrong user, host or path")
			}
			switch req.URL.Path {
			case "/v1/disk/resources/upload":
				if req.Method != "GET" || req.URL.Query().Get("overwrite") != "false" {
					t.Fatal("unsafe upload")
				}
				return response(200, `{"href":"https://uploader.example/target?signature=secret","method":"PUT"}`)
			case "/v1/disk/resources/publish":
				if !uploaded || reads < 3 || req.Method != "PUT" {
					t.Fatal("published incomplete file")
				}
				data, _ := io.ReadAll(req.Body)
				if !bytes.Contains(data, []byte(`"macros":["all"],"rights":["read"]`)) || bytes.Contains(data, []byte("available_until")) {
					t.Fatal("wrong link policy")
				}
				published = true
				return response(200, `{"href":"https://cloud-api.yandex.net/authenticated"}`)
			case "/v1/disk/resources":
				if !uploaded || req.Method != "GET" {
					t.Fatal("invalid metadata request")
				}
				reads++
				if reads == 1 {
					return response(404, "")
				}
				if reads == 2 {
					return response(200, `{"size":3}`)
				}
				if !published {
					return response(200, `{"size":5}`)
				}
				return response(200, `{"size":5,"public_url":"https://disk.yandex.ru/i/file"}`)
			}
			t.Fatal("unexpected API call")
			return nil
		})
		link, err := c.Upload(t.Context(), 7, file, "video & звук.mp4")
		if err != nil || link != "https://disk.yandex.ru/i/file" || !published {
			t.Fatalf("result %q: %v", link, err)
		}
	})
}

func TestNoPublicationAfterUploadFailure(t *testing.T) {
	c := testClient(t)
	if err := c.tokens.save(1, token{Access: "test"}); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "test.mp4")
	if err := os.WriteFile(file, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	c.http.Transport = roundTrip(func(req *http.Request) *http.Response {
		switch req.URL.Path {
		case "/v1/disk/resources/upload":
			return response(200, `{"href":"https://uploader.example/target"}`)
		case "/target":
			req.Body.Close()
			return response(413, "")
		}
		t.Fatal("unexpected publish request")
		return nil
	})
	link, err := c.Upload(t.Context(), 1, file, "test.mp4")
	if !errors.Is(err, ErrLimit) || link != "" {
		t.Fatalf("result %q: %v", link, err)
	}
}
