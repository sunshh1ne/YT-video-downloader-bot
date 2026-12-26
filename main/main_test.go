package main

import (
	"testing"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestTelegramEndpoint(t *testing.T) {
	endpoint, size, err := telegramEndpoint("")
	if err != nil || endpoint != tgbotapi.APIEndpoint || size != 50_000_000 {
		t.Fatalf("cloud endpoint %s, limit %d: %v", endpoint, size, err)
	}
	endpoint, size, err = telegramEndpoint("http://127.0.0.1:8081/")
	if err != nil || endpoint != "http://127.0.0.1:8081/bot%s/%s" || size != 2_000_000_000 {
		t.Fatalf("local endpoint %s, limit %d: %v", endpoint, size, err)
	}
	for _, invalid := range []string{"localhost:8081", "http://", "https://example.com/bot%s", "https://user:pass@example.org", "file:///tmp/bot"} {
		if _, _, err := telegramEndpoint(invalid); err == nil {
			t.Errorf("accepted %q", invalid)
		}
	}
}
