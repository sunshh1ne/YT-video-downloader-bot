package youtubeHandler

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

func TestVideoID(t *testing.T) {
	const id = "Ab12_-3Cdef"
	for _, text := range []string{
		"https://www.youtube.com/watch?list=a-long-playlist&v=" + id + "&t=300&si=some-really-long-query",
		"https://youtube.com/shorts/" + id + "?si=abc",
		"видео https://youtu.be/" + id + "?t=25",
		"m.youtube.com/watch?v=" + id,
	} {
		if got := videoID(text); got != id {
			t.Errorf("videoID(%q) = %q", text, got)
		}
	}
	for _, text := range []string{"https://notyoutube.com/watch?v=" + id, "https://youtube.com/playlist?list=" + id, "https://youtu.be/../../file", "https://youtu.be/1234"} {
		if got := videoID(text); got != "" {
			t.Errorf("unexpected id %q", got)
		}
	}
}

func TestQualitiesRequireSound(t *testing.T) {
	v := videoInfo{Formats: []format{
		{Height: 360, VCodec: "avc1", ACodec: "mp4a"},
		{Height: 720, VCodec: "avc1", ACodec: "none"},
		{Height: 720, VCodec: "vp9", ACodec: "none"},
		{Height: 1080, VCodec: "avc1", ACodec: "none"},
		{Height: 2160, VCodec: "avc1", ACodec: "none"},
		{Height: 144, VCodec: "none", ACodec: "none"},
	}}
	if got := v.qualities(); !slices.Equal(got, []int{360}) {
		t.Fatal(got)
	}
	v.Formats = append(v.Formats, format{VCodec: "none", ACodec: "aac"})
	if got := v.qualities(); !slices.Equal(got, []int{1080, 720, 360}) {
		t.Fatal(got)
	}
}

type telegramStub struct {
	rateLimit bool
	texts     []string
	videos    []string
	keyboard  string
	callbacks int
}

func (s *telegramStub) Do(req *http.Request) (*http.Response, error) {
	defer req.Body.Close()
	switch filepath.Base(req.URL.Path) {
	case "sendMessage":
		s.texts = append(s.texts, req.FormValue("text"))
		s.keyboard = req.FormValue("reply_markup")
	case "answerCallbackQuery":
		s.callbacks++
	case "sendVideo":
		if err := req.ParseMultipartForm(1 << 20); err != nil {
			return nil, err
		}
		defer req.MultipartForm.RemoveAll()
		file, _, err := req.FormFile("video")
		if err != nil {
			return nil, err
		}
		defer file.Close()
		body, err := io.ReadAll(file)
		if err != nil {
			return nil, err
		}
		s.videos = append(s.videos, string(body))
		if s.rateLimit && len(s.videos) == 1 {
			body := `{"ok":false,"error_code":429,"description":"too many requests","parameters":{"retry_after":5}}`
			return &http.Response{StatusCode: 429, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
	}
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"result":{}}`))}, nil
}

type diskStub struct {
	connected, uploaded int64
	file                string
}

func (d *diskStub) Connect(_ context.Context, id int64, _ func(string, time.Duration) error) error {
	d.connected = id
	return nil
}
func (d *diskStub) Disconnect(context.Context, int64) error { return nil }
func (d *diskStub) Upload(_ context.Context, id int64, path, name string) (string, error) {
	d.uploaded = id
	d.file = path
	return "https://disk.yandex.ru/i/example", nil
}

func TestDelivery(t *testing.T) {
	const id = "Ab12_-3Cdef"
	tg := new(telegramStub)
	bot, err := tgbotapi.NewBotAPIWithClient("fake", tgbotapi.APIEndpoint, tg)
	if err != nil {
		t.Fatal(err)
	}
	disk := new(diskStub)
	h := New(bot, disk, 5)
	private := &tgbotapi.Chat{ID: 27, Type: "private"}
	group := &tgbotapi.Chat{ID: -4, Type: "group"}
	info := videoInfo{Formats: []format{{Height: 720, VCodec: "avc1", ACodec: "mp4a"}}}
	h.showQualities(private, 27, id, info)
	var keyboard tgbotapi.InlineKeyboardMarkup
	if err := json.Unmarshal([]byte(tg.keyboard), &keyboard); err != nil {
		t.Fatal(err)
	}
	if rows := keyboard.InlineKeyboard; len(rows) != 1 || len(rows[0]) != 2 || *rows[0][0].CallbackData != "auto|"+id+"|720" || *rows[0][1].CallbackData != "yd|"+id+"|720" {
		t.Fatal(tg.keyboard)
	}
	h.showQualities(group, 27, id, info)
	if strings.Contains(tg.keyboard, "yd|") || !strings.Contains(tg.keyboard, "sq|") {
		t.Fatal(tg.keyboard)
	}
	for _, chat := range []*tgbotapi.Chat{group, private} {
		h.HandleCallback(&tgbotapi.CallbackQuery{Data: "yd|" + id + "|720", From: &tgbotapi.User{ID: 99}, Message: &tgbotapi.Message{Chat: chat}})
	}
	if tg.callbacks != 2 || disk.connected != 0 || disk.uploaded != 0 {
		t.Fatal("cross-account or group access")
	}

	m := media{path: filepath.Join(t.TempDir(), "video.mp4"), size: 5}
	if err := os.WriteFile(m.path, []byte("video"), 0600); err != nil {
		t.Fatal(err)
	}
	h.deliver(t.Context(), 27, id, 720, "auto", "Video", m)
	if !slices.Equal(tg.videos, []string{"video"}) || disk.uploaded != 0 {
		t.Fatal("small video not delivered to Telegram")
	}
	h.uploadLimit = 4
	h.deliver(t.Context(), 27, id, 720, "auto", "Video", m)
	if len(tg.videos) != 1 || disk.connected != 27 || disk.uploaded != 27 || disk.file != m.path || !strings.Contains(tg.texts[len(tg.texts)-1], "https://disk.yandex.ru/i/example") {
		t.Fatal("expected a single upload and a public link")
	}
	h.uploadLimit = 10
	h.deliver(t.Context(), 32, id, 720, "yd", "Video", m)
	if disk.uploaded != 32 || len(tg.videos) != 1 {
		t.Fatal("explicit Disk button ignored")
	}
}

func TestTelegramRateLimit(t *testing.T) {
	file := filepath.Join(t.TempDir(), "part.mp4")
	if err := os.WriteFile(file, []byte("packet"), 0600); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		tg := &telegramStub{rateLimit: true}
		bot, err := tgbotapi.NewBotAPIWithClient("fake", tgbotapi.APIEndpoint, tg)
		if err != nil {
			t.Fatal(err)
		}
		h := New(bot, nil, 50_000_000)
		start := time.Now()
		if err := h.sendPart(t.Context(), 42, file, "part 2"); err != nil {
			t.Fatal(err)
		}
		if time.Since(start) != 5*time.Second || !slices.Equal(tg.videos, []string{"packet", "packet"}) {
			t.Fatalf("unexpected retry %v after %v", tg.videos, time.Since(start))
		}
	})
}
