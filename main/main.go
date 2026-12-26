package main

import (
	"config"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"time"
	"youtubeHandler"
	"youtubeHandler/yadisk"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func telegramEndpoint(local string) (string, int64, error) {
	if local == "" || local == "https://api.telegram.org" || local == "https://api.telegram.org/" {
		return tgbotapi.APIEndpoint, 50_000_000, nil
	}
	u, err := url.Parse(local)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", 0, errors.New("local_bot_api_url must be an HTTP(S) server address, e.g. http://127.0.0.1:8081")
	}
	return u.Scheme + "://" + u.Host + "/bot%s/%s", 2_000_000_000, nil
}

func main() {
	cfg := config.LoadConfig("config.json")
	if cfg.TGBotKey == "" {
		log.Fatal("TGBotKey is not set")
	}
	for _, name := range []string{"yt-dlp", "ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(name); err != nil {
			log.Fatal(err)
		}
	}
	endpoint, limit, err := telegramEndpoint(cfg.LocalBotAPIURL)
	if err != nil {
		log.Fatal(err)
	}
	var disk youtubeHandler.Disk
	id, secret, key := os.Getenv("YANDEX_CLIENT_ID"), os.Getenv("YANDEX_CLIENT_SECRET"), os.Getenv("DISK_TOKEN_KEY")
	if id != "" || secret != "" || key != "" {
		disk, err = yadisk.New(id, secret, key, ".disk-tokens")
		if err != nil {
			log.Fatal(err)
		}
	}
	bot, err := tgbotapi.NewBotAPIWithClient(cfg.TGBotKey, endpoint, &http.Client{Timeout: 2 * time.Hour})
	if err != nil {
		log.Fatalf("Telegram authorization failed (%T)", err)
	}
	log.Printf("Authorized as @%s", bot.Self.UserName)
	handler := youtubeHandler.New(bot, disk, limit)
	u := tgbotapi.NewUpdate(0)
	u.Timeout = 60
	for update := range bot.GetUpdatesChan(u) {
		if update.Message != nil {
			go handler.HandleMessage(update.Message)
		} else if update.CallbackQuery != nil {
			go handler.HandleCallback(update.CallbackQuery)
		}
	}
}
