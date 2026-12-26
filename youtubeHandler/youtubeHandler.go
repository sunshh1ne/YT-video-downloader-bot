package youtubeHandler

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"youtubeHandler/yadisk"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
)

type Disk interface {
	Connect(context.Context, int64, func(string, time.Duration) error) error
	Disconnect(context.Context, int64) error
	Upload(context.Context, int64, string, string) (string, error)
}

type Handler struct {
	bot         *tgbotapi.BotAPI
	disk        Disk
	uploadLimit int64
	slots       chan struct{}
	lookups     chan struct{}
	active      sync.Map // Telegram user ID -> context.CancelFunc
}

func New(bot *tgbotapi.BotAPI, disk Disk, uploadLimit int64) *Handler {
	return &Handler{bot: bot, disk: disk, uploadLimit: uploadLimit, slots: make(chan struct{}, 2), lookups: make(chan struct{}, 4)}
}

var validID = regexp.MustCompile(`^[a-zA-Z0-9_-]{11}$`)

func videoID(text string) string {
	for _, word := range strings.Fields(text) {
		if !strings.Contains(word, "youtu") {
			continue
		}
		if !strings.Contains(word, "://") {
			word = "https://" + word
		}
		u, err := url.Parse(word)
		if err != nil {
			continue
		}
		var id string
		path := strings.Trim(u.Path, "/")
		switch strings.ToLower(u.Hostname()) {
		case "youtu.be", "www.youtu.be":
			id = path
		case "youtube.com", "www.youtube.com", "m.youtube.com", "music.youtube.com":
			kind, tail, _ := strings.Cut(path, "/")
			switch kind {
			case "watch":
				id = u.Query().Get("v")
			case "shorts", "embed", "live", "v":
				id = tail
			}
		}
		if validID.MatchString(id) {
			return id
		}
	}
	return ""
}

func (h *Handler) reply(chat int64, text string) error {
	msg := tgbotapi.NewMessage(chat, text)
	msg.DisableWebPagePreview = true
	_, err := h.bot.Send(msg)
	if err != nil {
		log.Printf("Telegram sendMessage failed (%T)", err)
	}
	return err
}

func (h *Handler) canUseDisk(chat *tgbotapi.Chat, userID int64) bool {
	return h.disk != nil && chat.IsPrivate() && chat.ID == userID
}

func (h *Handler) HandleMessage(msg *tgbotapi.Message) {
	if msg.Chat == nil || msg.From == nil {
		return
	}
	chat, user := msg.Chat.ID, msg.From.ID
	switch msg.Command() {
	case "start", "help":
		text := "Пришлите ссылку на YouTube и выберите качество. Бот собирает MP4 со звуком."
		if h.disk != nil {
			text += "\nВ личном чате /disk подключает ваш Яндекс Диск, /unlink отключает его. Видео на Диске доступны всем по ссылке до её отключения владельцем."
		}
		h.reply(chat, text)
		return
	case "cancel":
		if cancel, ok := h.active.Load(user); ok {
			cancel.(context.CancelFunc)()
			h.reply(chat, "Останавливаю текущую операцию.")
		} else {
			h.reply(chat, "Нет активной загрузки.")
		}
		return
	case "disk", "unlink":
		if h.disk == nil {
			h.reply(chat, "Владелец бота пока не настроил Яндекс Диск.")
			return
		}
		if !h.canUseDisk(msg.Chat, user) {
			h.reply(chat, "Подключить или отключить Диск можно только в личном чате с ботом.")
			return
		}
		h.run(user, chat, func(ctx context.Context) {
			if msg.Command() == "unlink" {
				err := h.disk.Disconnect(ctx, user)
				switch {
				case errors.Is(err, yadisk.ErrRevocation):
					h.reply(chat, "Привязка удалена. Проверьте и отзовите доступ в Яндекс ID. Файлы и ссылки сохранены.")
				case err != nil:
					h.reply(chat, "Не удалось отключить Диск. Попробуйте ещё раз.")
				default:
					h.reply(chat, "Диск отключён. Файлы и публичные ссылки сохранены.")
				}
			} else if h.connect(ctx, user) == nil {
				h.reply(chat, "Яндекс Диск подключён. Пришлите ссылку на видео.")
			}
		})
		return
	}

	id := videoID(msg.Text)
	if id == "" {
		if strings.Contains(msg.Text, "youtube.com") || strings.Contains(msg.Text, "youtu.be") {
			h.reply(chat, "Пришлите ссылку на один ролик YouTube.")
		}
		return
	}
	h.run(user, chat, func(ctx context.Context) {
		select {
		case h.lookups <- struct{}{}:
			defer func() { <-h.lookups }()
		default:
			h.reply(chat, "Бот занят. Пришлите ссылку через минуту.")
			return
		}
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		video, err := lookup(ctx, id)
		if err != nil {
			h.fail(ctx, chat, "Не удалось получить форматы видео. Проверьте, что ролик доступен без входа.", err)
			return
		}
		if video.LiveStatus == "is_live" || video.LiveStatus == "is_upcoming" {
			h.reply(chat, "Дождитесь окончания трансляции и появления записи.")
			return
		}
		h.showQualities(msg.Chat, user, id, video)
	})
}

func (h *Handler) showQualities(target *tgbotapi.Chat, user int64, id string, video videoInfo) {
	chat := target.ID
	qualities := video.qualities()
	if len(qualities) == 0 {
		h.reply(chat, "Не нашёл форматов видео со звуком.")
		return
	}
	var rows [][]tgbotapi.InlineKeyboardButton
	useDisk := h.canUseDisk(target, user)
	for _, height := range qualities {
		label := strconv.Itoa(height) + "p"
		suffix := fmt.Sprintf("|%s|%d", id, height)
		action := "sq"
		if useDisk {
			action = "auto"
		}
		row := tgbotapi.NewInlineKeyboardRow(tgbotapi.NewInlineKeyboardButtonData(label, action+suffix))
		if useDisk {
			row = append(row, tgbotapi.NewInlineKeyboardButtonData(label+" · На Диск", "yd"+suffix))
		}
		rows = append(rows, row)
	}
	text := fmt.Sprintf("Выберите качество. В Telegram отправлю MP4 до %d МБ.", h.uploadLimit/1_000_000)
	if useDisk {
		text += "\nБольшие видео автоматически отправлю на ваш Яндекс Диск. Кнопка «На Диск» сохранит там и короткое видео. Файл останется до ручного удаления, скачать его сможет любой по ссылке."
	} else {
		text += " Видео большего размера отправлю частями со звуком."
	}
	message := tgbotapi.NewMessage(chat, text)
	message.ReplyMarkup = tgbotapi.NewInlineKeyboardMarkup(rows...)
	if _, err := h.bot.Send(message); err != nil {
		log.Printf("Telegram keyboard failed (%T)", err)
	}
}

// Serialize each user's operations, including token updates and disconnection.
func (h *Handler) run(user, chat int64, fn func(context.Context)) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Hour)
	defer cancel()
	if _, busy := h.active.LoadOrStore(user, cancel); busy {
		h.reply(chat, "Операция уже идёт. Дождитесь окончания или отправьте /cancel.")
		return
	}
	defer h.active.Delete(user)
	fn(ctx)
}

func (h *Handler) fail(ctx context.Context, chat int64, message string, err error) {
	if errors.Is(ctx.Err(), context.Canceled) {
		return
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	log.Printf("%s %v", message, err)
	h.reply(chat, message)
}

func (h *Handler) connect(ctx context.Context, user int64) error {
	err := h.disk.Connect(ctx, user, func(code string, ttl time.Duration) error {
		return h.reply(user, fmt.Sprintf("Откройте https://oauth.yandex.ru/device и введите код %s в течение %d с. Разрешите доступ к папке приложения. Входите только со своим кодом. Пароль и токен боту не нужны.\n\nВидео на Диске будут доступны всем по ссылке до ручного удаления. Для отмены отправьте /cancel.", code, int(ttl.Seconds())))
	})
	if err != nil {
		h.fail(ctx, user, "Не удалось подключить Яндекс Диск. Повторите /disk.", err)
	}
	return err
}

func (h *Handler) HandleCallback(q *tgbotapi.CallbackQuery) {
	if q.Message == nil || q.Message.Chat == nil || q.From == nil {
		return
	}
	chat, user := q.Message.Chat.ID, q.From.ID
	parts := strings.Split(q.Data, "|")
	mode := parts[0]
	diskAction := (mode == "auto" || mode == "yd") && h.canUseDisk(q.Message.Chat, user)
	if len(parts) != 3 || !validID.MatchString(parts[1]) || (mode != "sq" && !diskAction) {
		h.bot.Request(tgbotapi.NewCallback(q.ID, "Пришлите ссылку заново."))
		return
	}
	height, err := strconv.Atoi(parts[2])
	if err != nil || height < 1 || height > 1080 {
		h.bot.Request(tgbotapi.NewCallback(q.ID, "Неверное качество видео."))
		return
	}
	h.bot.Request(tgbotapi.NewCallback(q.ID, ""))
	h.run(user, chat, func(ctx context.Context) {
		select {
		case h.slots <- struct{}{}:
			defer func() { <-h.slots }()
		default:
			h.reply(chat, "Бот занят. Нажмите кнопку ещё раз через пару минут.")
			return
		}
		h.bot.Request(tgbotapi.NewDeleteMessage(chat, q.Message.MessageID))
		h.download(ctx, chat, parts[1], height, mode)
	})
}

func (h *Handler) download(ctx context.Context, chat int64, id string, height int, mode string) {
	if mode == "yd" && h.connect(ctx, chat) != nil {
		return
	}
	dir, err := os.MkdirTemp("", "ytbot-*")
	if err != nil {
		h.fail(ctx, chat, "Не удалось подготовить загрузку.", err)
		return
	}
	defer os.RemoveAll(dir)
	h.reply(chat, fmt.Sprintf("Скачиваю видео в %dp и собираю MP4 со звуком. Для отмены отправьте /cancel.", height))
	args := append(downloadArgs(height), "--", videoURL(id))
	info, err := runDownloader(ctx, dir, args...)
	if err != nil {
		h.fail(ctx, chat, "Не удалось скачать ролик полностью. Попробуйте другое качество.", err)
		return
	}
	m, err := prepareVideo(ctx, dir, info.Duration)
	if err != nil {
		h.fail(ctx, chat, "Не удалось собрать полный MP4 с аудиодорожкой.", err)
		return
	}
	h.deliver(ctx, chat, id, height, mode, info.Title, m)
}

func (h *Handler) deliver(ctx context.Context, chat int64, id string, height int, mode, title string, m media) {
	if mode == "yd" || (mode == "auto" && m.size > h.uploadLimit) {
		if mode == "auto" && h.connect(ctx, chat) != nil {
			return
		}
		h.reply(chat, "Загружаю готовый MP4 на ваш Диск. Скачать видео сможет любой по ссылке.")
		name := fmt.Sprintf("YouTube-%s-%dp-%s.mp4", id, height, rand.Text()[:8])
		link, err := h.disk.Upload(ctx, chat, m.path, name)
		switch {
		case errors.Is(err, yadisk.ErrPublish):
			h.fail(ctx, chat, "Файл "+name+" загружен, но получить ссылку не удалось. Проверьте папку приложения на Диске.", err)
		case errors.Is(err, yadisk.ErrReconnect):
			h.fail(ctx, chat, "Доступ к Диску отозван. Выполните /unlink и подключите его заново через /disk.", err)
		case errors.Is(err, yadisk.ErrLimit):
			h.fail(ctx, chat, "Проверьте свободное место и лимиты загрузки на Яндекс Диске.", err)
		case err != nil:
			h.fail(ctx, chat, "Не удалось загрузить видео на Яндекс Диск.", err)
		default:
			h.reply(chat, title+"\n"+link+"\nВидео доступно всем по ссылке. Управлять доступом можно на вашем Диске.")
		}
		return
	}
	h.sendVideo(ctx, chat, m, title)
}

func (h *Handler) sendVideo(ctx context.Context, chat int64, m media, title string) {
	paths := []string{m.path}
	if m.size > h.uploadLimit {
		var err error
		paths, err = splitVideo(ctx, m, h.uploadLimit)
		if err != nil {
			h.fail(ctx, chat, "Не удалось разделить видео для Telegram. Выберите более низкое качество.", err)
			return
		}
	}
	for i, path := range paths {
		if ctx.Err() != nil {
			return
		}
		caption := title
		if len(paths) > 1 {
			caption = fmt.Sprintf("%s · Часть %d из %d", title, i+1, len(paths))
		}
		if err := h.sendPart(ctx, chat, path, caption); err != nil {
			h.fail(ctx, chat, "Не удалось отправить видео в Telegram.", err)
			return
		}
	}
}

// Scope cancellation to one upload without mutating the shared BotAPI client.
type uploadClient struct {
	tgbotapi.HTTPClient
	ctx context.Context
}

func (c uploadClient) Do(req *http.Request) (*http.Response, error) {
	return c.HTTPClient.Do(req.WithContext(c.ctx))
}

func (h *Handler) sendPart(ctx context.Context, chat int64, path, caption string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return err
	}
	bot := *h.bot
	bot.Client = uploadClient{h.bot.Client, ctx}
	for attempt := 0; ; attempt++ {
		data := tgbotapi.FileReader{Name: filepath.Base(path), Reader: io.NewSectionReader(f, 0, stat.Size())}
		msg := tgbotapi.NewVideo(chat, data)
		msg.Caption, msg.SupportsStreaming = caption, true
		_, err := bot.Send(msg)
		var apiErr *tgbotapi.Error
		// Only retry an explicit rate limit. A network timeout could mean
		// that Telegram already delivered this part.
		if !errors.As(err, &apiErr) || apiErr.RetryAfter <= 0 || attempt >= 2 {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Duration(apiErr.RetryAfter) * time.Second):
		}
	}
}
