// Мониторинг репостов профиля TikTok на go-rod.
// Настройки лежат в config.json в папке запуска.
// Логи в реальном времени (PowerShell): Get-Content -Path "watcher.log" -Wait -Tail 20
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

const (
	configFile = "config.json"
	stateFile  = "seen_reposts.json"
	logFile    = "watcher.log"
	profileDir = "rod_profile"
)

type Config struct {
	TargetUser  string `json:"target_user"` // без @
	TgBotToken  string `json:"tg_bot_token"`
	TgChatID    string `json:"tg_chat_id"`
	CheckMinSec int    `json:"check_min_sec"`
	CheckMaxSec int    `json:"check_max_sec"`
	Headless    bool   `json:"headless"`
	BrowserPath string `json:"browser_path"` // пусто = найти Chrome/Edge самому
	WaitSec     int    `json:"wait_sec"`     // сколько ждать загрузку страницы и ответ
}

func loadConfig() (Config, error) {
	cfg := Config{CheckMinSec: 120, CheckMaxSec: 180, WaitSec: 90}
	raw, err := os.ReadFile(configFile)
	if errors.Is(err, fs.ErrNotExist) {
		tmpl, _ := json.MarshalIndent(cfg, "", "  ")
		if err := os.WriteFile(configFile, tmpl, 0o600); err != nil {
			return cfg, err
		}
		return cfg, fmt.Errorf("создан %s, заполните его и запустите снова", configFile)
	}
	if err != nil {
		return cfg, err
	}
	// Блокнот и PowerShell могут добавить BOM, JSON его не понимает.
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("ошибка в %s: %w", configFile, err)
	}
	cfg.TargetUser = strings.TrimPrefix(strings.TrimSpace(cfg.TargetUser), "@")
	if cfg.TargetUser == "" {
		return cfg, fmt.Errorf("в %s не заполнен target_user", configFile)
	}
	if cfg.CheckMinSec < 1 || cfg.CheckMaxSec < cfg.CheckMinSec {
		return cfg, errors.New("неверный интервал check_min_sec / check_max_sec")
	}
	if cfg.WaitSec < 10 {
		return cfg, errors.New("wait_sec должен быть не меньше 10")
	}
	return cfg, nil
}

type Repost struct {
	ID, Type, Author, URL, Desc string
}

func parseReposts(body []byte) ([]Repost, error) {
	var data struct {
		ItemList []struct {
			ID     string `json:"id"`
			Desc   string `json:"desc"`
			Author struct {
				UniqueID string `json:"uniqueId"`
			} `json:"author"`
			ImagePost json.RawMessage `json:"imagePost"`
		} `json:"itemList"`
	}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, fmt.Errorf("разбор JSON: %w", err)
	}
	var out []Repost
	for _, it := range data.ItemList {
		if it.ID == "" {
			continue
		}
		author := it.Author.UniqueID
		if author == "" {
			author = "unknown"
		}
		kind := "video"
		if len(it.ImagePost) > 0 && string(it.ImagePost) != "null" {
			kind = "photo"
		}
		out = append(out, Repost{
			ID:     it.ID,
			Type:   kind,
			Author: author,
			URL:    fmt.Sprintf("https://www.tiktok.com/@%s/%s/%s", author, kind, it.ID),
			Desc:   strings.TrimSpace(it.Desc),
		})
	}
	return out, nil
}

func loadSeen() (map[string]bool, error) {
	seen := map[string]bool{}
	raw, err := os.ReadFile(stateFile)
	if err != nil {
		return seen, err
	}
	var ids []string
	if err := json.Unmarshal(raw, &ids); err != nil {
		return seen, err
	}
	for _, id := range ids {
		seen[id] = true
	}
	return seen, nil
}

func saveSeen(seen map[string]bool) error {
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	raw, err := json.MarshalIndent(ids, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(stateFile+".tmp", raw, 0o644); err != nil {
		return err
	}
	return os.Rename(stateFile+".tmp", stateFile)
}

var httpClient = &http.Client{Timeout: 15 * time.Second}

func sendTelegram(cfg Config, text string) {
	if cfg.TgBotToken == "" {
		log.Printf("[TG-заглушка] %s", text)
		return
	}
	payload, _ := json.Marshal(map[string]string{"chat_id": cfg.TgChatID, "text": text})
	resp, err := httpClient.Post("https://api.telegram.org/bot"+cfg.TgBotToken+"/sendMessage",
		"application/json", bytes.NewReader(payload))
	if err != nil {
		// Текст ошибки содержит URL с токеном, поэтому вырезаем его.
		log.Printf("Сетевая ошибка Telegram: %s", strings.ReplaceAll(err.Error(), cfg.TgBotToken, "***"))
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		log.Printf("Ошибка отправки в Telegram (%d): %s", resp.StatusCode, body)
	}
}

// sleep ждёт d и возвращает false, если нажали Ctrl+C.
func sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func findTab(page *rod.Page) *rod.Element {
	if ok, el, err := page.Has(`[data-e2e="repost-tab"]`); err == nil && ok {
		return el
	}
	if ok, el, err := page.HasR(`div[role="tablist"] div, span, p`, "/reposts/i"); err == nil && ok {
		return el
	}
	return nil
}

// waitTab ждёт появления вкладки репостов не дольше timeout.
func waitTab(ctx context.Context, page *rod.Page, timeout time.Duration) *rod.Element {
	deadline := time.Now().Add(timeout)
	for {
		if tab := findTab(page); tab != nil {
			return tab
		}
		if time.Now().After(deadline) || !sleep(ctx, 2*time.Second) {
			return nil
		}
	}
}

func fetchReposts(parent context.Context, page *rod.Page, cfg Config) ([]Repost, error) {
	wait := time.Duration(cfg.WaitSec) * time.Second
	// Общий лимит на цикл: загрузка, вкладка, ответ и запас.
	ctx, cancel := context.WithTimeout(parent, 3*wait+time.Minute)
	defer cancel()
	p := page.Context(ctx)

	listenCtx, stopListen := context.WithCancel(ctx)
	defer stopListen()
	lp := page.Context(listenCtx)

	// Эти переменные пишет слушатель. Читать их можно только после <-finished.
	var (
		requestID proto.NetworkRequestID
		status    int
		body      []byte
		bodyErr   error
		done      bool
		requested bool
		failure   string
	)
	// Подписываемся ДО загрузки страницы: TikTok может запросить репосты раньше клика.
	listen := lp.EachEvent(
		func(e *proto.NetworkRequestWillBeSent) {
			if strings.Contains(e.Request.URL, "/api/repost/item_list") {
				requested = true
			}
		},
		func(e *proto.NetworkResponseReceived) {
			if strings.Contains(e.Response.URL, "/api/repost/item_list") {
				requestID, status = e.RequestID, e.Response.Status
			}
		},
		func(e *proto.NetworkLoadingFailed) {
			if requestID != "" && e.RequestID == requestID {
				failure = e.ErrorText
			}
		},
		// Тело читаем только после того, как оно загрузилось целиком.
		func(e *proto.NetworkLoadingFinished) bool {
			if requestID == "" || e.RequestID != requestID {
				return false
			}
			done = true
			res, err := proto.NetworkGetResponseBody{RequestID: requestID}.Call(lp)
			switch {
			case err != nil:
				bodyErr = err
			case res.Base64Encoded:
				body, bodyErr = base64.StdEncoding.DecodeString(res.Body)
			default:
				body = []byte(res.Body)
			}
			return true
		},
	)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		listen()
	}()
	got := func() bool {
		select {
		case <-finished:
			return done
		default:
			return false
		}
	}
	result := func() ([]Repost, error) {
		switch {
		case status != http.StatusOK:
			return nil, fmt.Errorf("API репостов вернул статус %d", status)
		case bodyErr != nil:
			return nil, fmt.Errorf("чтение ответа: %w", bodyErr)
		case len(body) == 0:
			return nil, errors.New("TikTok вернул пустой ответ (возможно, распознал автоматизацию)")
		}
		return parseReposts(body)
	}
	// Паузу на капчу отсчитываем от parent, чтобы лимит цикла её не обрезал.
	captcha := func() {
		if !cfg.Headless {
			log.Print("Даю 30 секунд на ручное решение капчи в окне браузера...")
			sleep(parent, 30*time.Second)
		}
	}

	navCtx, stopNav := context.WithTimeout(ctx, wait)
	defer stopNav()
	if err := page.Context(navCtx).Navigate("https://www.tiktok.com/@" + cfg.TargetUser); err != nil {
		if !errors.Is(err, context.DeadlineExceeded) {
			return nil, fmt.Errorf("загрузка страницы: %w", err)
		}
		log.Print("Страница грузится долго, продолжаю ждать вкладку...")
	}

	tab := waitTab(ctx, p, wait)
	// Даём странице дорисоваться: вкладка может пересоздаться.
	if tab != nil && !sleep(ctx, 5*time.Second) {
		return nil, ctx.Err()
	}
	if got() {
		return result()
	}
	if tab = findTab(p); tab == nil {
		captcha()
		return nil, errors.New("вкладка репостов не найдена (медленная загрузка, капча или закрытый профиль)")
	}

	// Имитация активности, ошибки здесь не критичны.
	_ = p.Mouse.MoveTo(proto.NewPoint(float64(100+rand.IntN(400)), float64(100+rand.IntN(400))))
	_, _ = p.Eval(`() => window.scrollBy(0, 300)`)
	if !sleep(ctx, 2*time.Second) {
		return nil, ctx.Err()
	}

	clickCtx, stopClick := context.WithTimeout(ctx, 15*time.Second)
	defer stopClick()
	if err := tab.Context(clickCtx).Click(proto.InputMouseButtonLeft, 1); err != nil {
		// Обычно вкладку перекрывает всплывающее окно, тогда кликаем через JS.
		log.Printf("Обычный клик не прошёл (%v), пробую через JS.", err)
		if _, err := tab.Context(ctx).Eval(`() => this.click()`); err != nil && !got() {
			return nil, fmt.Errorf("клик по вкладке: %w", err)
		}
	}

	select {
	case <-finished:
	case <-time.After(wait):
		stopListen()
		<-finished
	}
	if done {
		return result()
	}

	captcha()
	switch {
	case failure != "":
		return nil, fmt.Errorf("запрос репостов оборвался: %s", failure)
	case requestID != "":
		return nil, errors.New("ответ начал приходить, но не загрузился: увеличьте wait_sec")
	case requested:
		return nil, errors.New("запрос репостов ушёл, но ответа нет: увеличьте wait_sec")
	}
	return nil, errors.New("браузер не отправил запрос /api/repost/item_list")
}

func message(cfg Config, r Repost) string {
	label := "Видео"
	if r.Type == "photo" {
		label = "Фото-пост"
	}
	desc := []rune(r.Desc) // режем по символам, а не по байтам
	if len(desc) > 120 {
		desc = append(desc[:120], []rune("...")...)
	}
	return fmt.Sprintf("🔁 Новый репост у @%s (%s)\nАвтор: @%s\n%s\n\n%s",
		cfg.TargetUser, label, r.Author, string(desc), r.URL)
}

func run(ctx context.Context) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}

	seen, err := loadSeen()
	firstRun := errors.Is(err, fs.ErrNotExist)
	if err != nil && !firstRun {
		log.Printf("Ошибка чтения %s: %v", stateFile, err)
	}
	log.Printf("Запуск мониторинга репостов @%s. Уже в базе: %d шт.", cfg.TargetUser, len(seen))

	profile, err := filepath.Abs(profileDir)
	if err != nil {
		return err
	}
	// Leakless выключен: антивирусы часто блокируют его вспомогательный .exe.
	l := launcher.New().
		Leakless(false).
		Headless(cfg.Headless).
		UserDataDir(profile).
		Delete("enable-automation").
		Set("disable-blink-features", "AutomationControlled").
		Set("window-size", "1280,800")
	if cfg.BrowserPath != "" {
		l.Bin(cfg.BrowserPath)
	} else if path, ok := launcher.LookPath(); ok {
		l.Bin(path)
	} else {
		log.Print("Chrome/Edge не найден, go-rod скачает Chromium.")
	}

	url, err := l.Launch()
	if err != nil {
		return fmt.Errorf("запуск браузера (возможно, профиль занят): %w", err)
	}
	// NoDefaultDevice: иначе rod подменяет user-agent и размер окна.
	browser := rod.New().ControlURL(url).NoDefaultDevice()
	if err := browser.Connect(); err != nil {
		l.Kill()
		return fmt.Errorf("подключение к браузеру: %w", err)
	}
	defer func() {
		if err := browser.Close(); err != nil {
			l.Kill()
		}
	}()

	page, err := browser.Page(proto.TargetCreateTarget{})
	if err != nil {
		return err
	}
	if err := (proto.NetworkEnable{}).Call(page); err != nil {
		return err
	}
	// Без этого часть запросов может уйти через service worker и остаться незамеченной.
	if err := (proto.NetworkSetBypassServiceWorker{Bypass: true}).Call(page); err != nil {
		return err
	}

	for ctx.Err() == nil {
		log.Print("Проверяю репосты...")
		items, err := fetchReposts(ctx, page, cfg)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			log.Printf("Не удалось получить список репостов: %v", err)
		} else {
			log.Printf("Получено элементов: %d", len(items))
			var fresh []Repost // от старых к новым
			for i := len(items) - 1; i >= 0; i-- {
				if !seen[items[i].ID] {
					seen[items[i].ID] = true
					fresh = append(fresh, items[i])
				}
			}
			switch {
			case len(fresh) == 0:
				log.Print("Новых репостов нет.")
			case firstRun:
				log.Printf("Первый запуск: сохранено %d репостов без уведомлений.", len(fresh))
			default:
				for _, r := range fresh {
					log.Printf("Новый репост: %s", r.URL)
					sendTelegram(cfg, message(cfg, r))
				}
			}
			if len(fresh) > 0 {
				if err := saveSeen(seen); err != nil {
					log.Printf("Ошибка записи %s: %v", stateFile, err)
				}
			}
			firstRun = false
		}

		d := time.Duration(cfg.CheckMinSec+rand.IntN(cfg.CheckMaxSec-cfg.CheckMinSec+1)) * time.Second
		log.Printf("Следующая проверка через %s.", d)
		sleep(ctx, d)
	}
	log.Print("Остановка мониторинга.")
	return nil
}

func main() {
	if f, err := os.OpenFile(logFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644); err == nil {
		defer f.Close()
		log.SetOutput(io.MultiWriter(os.Stdout, f))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx); err != nil {
		log.Print(err)
	}
}
