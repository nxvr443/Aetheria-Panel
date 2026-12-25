package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// BotManager manages the lifecycle of the Telegram bot polling worker.
// It uses only the Go standard library against the Telegram Bot HTTP API.
type BotManager struct {
	store      *Store
	core       *CoreClient
	apiBaseURL string
	httpClient *http.Client
	linkFn     func(u UserRecord) string

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
	run    bool
	note   string
}

func NewBotManager(store *Store, core *CoreClient, linkFn func(UserRecord) string) *BotManager {
	return &BotManager{
		store:      store,
		core:       core,
		apiBaseURL: "https://api.telegram.org",
		httpClient: &http.Client{Timeout: 35 * time.Second},
		linkFn:     linkFn,
		note:       "stopped",
	}
}

func (m *BotManager) Status() (running bool, note string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.run, m.note
}

func (m *BotManager) Start(cfg BotConfig) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if strings.TrimSpace(cfg.Token) == "" {
		m.note = "missing_token"
		return fmt.Errorf("bot token is required")
	}
	if m.run {
		if m.cancel != nil {
			m.cancel()
		}
		m.run = false
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.cancel = cancel
	m.done = done
	m.run = true
	m.note = "running"

	token := strings.TrimSpace(cfg.Token)
	go m.pollLoop(ctx, done, token)
	return nil
}

func (m *BotManager) Stop() {
	m.mu.Lock()
	cancel := m.cancel
	m.cancel = nil
	m.run = false
	m.note = "stopped"
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
}

func (m *BotManager) isAdmin(userID int64) bool {
	cfg := m.store.GetBotConfig()
	if len(cfg.AdminIDs) == 0 {
		return false
	}
	return slices.Contains(cfg.AdminIDs, userID)
}

type tgUpdate struct {
	UpdateID int64      `json:"update_id"`
	Message  *tgMessage `json:"message"`
}

type tgMessage struct {
	MessageID int64   `json:"message_id"`
	From      *tgUser `json:"from"`
	Chat      tgChat  `json:"chat"`
	Text      string  `json:"text"`
}

type tgUser struct {
	ID int64 `json:"id"`
}

type tgChat struct {
	ID int64 `json:"id"`
}

type tgUpdatesResp struct {
	OK     bool       `json:"ok"`
	Result []tgUpdate `json:"result"`
}

func (m *BotManager) pollLoop(ctx context.Context, done chan struct{}, token string) {
	defer close(done)
	var offset int64

	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		updates, err := m.getUpdates(ctx, token, offset, 25)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			log.Printf("telegram bot getUpdates error: %v", err)
			timer := time.NewTimer(3 * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}

		for _, u := range updates {
			if u.UpdateID >= offset {
				offset = u.UpdateID + 1
			}
			if u.Message == nil || u.Message.From == nil || u.Message.Text == "" {
				continue
			}
			m.handleMessage(ctx, token, u.Message)
		}
	}
}

func (m *BotManager) getUpdates(ctx context.Context, token string, offset int64, timeoutSec int) ([]tgUpdate, error) {
	endpoint := fmt.Sprintf("%s/bot%s/getUpdates?offset=%d&timeout=%d", m.apiBaseURL, token, offset, timeoutSec)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("telegram HTTP %d", resp.StatusCode)
	}
	var payload tgUpdatesResp
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, err
	}
	if !payload.OK {
		return nil, fmt.Errorf("telegram API returned ok=false")
	}
	return payload.Result, nil
}

func (m *BotManager) sendMessage(ctx context.Context, token string, chatID int64, text string) {
	endpoint := fmt.Sprintf("%s/bot%s/sendMessage", m.apiBaseURL, token)
	body, err := json.Marshal(map[string]any{
		"chat_id": chatID,
		"text":    text,
	})
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		log.Printf("telegram bot sendMessage error: %v", err)
		return
	}
	_ = resp.Body.Close()
}

func (m *BotManager) handleMessage(ctx context.Context, token string, msg *tgMessage) {
	// Fail-closed: only configured admin_ids may invoke commands.
	if !m.isAdmin(msg.From.ID) {
		return
	}
	reply := m.processCommand(ctx, msg.Text)
	if reply != "" {
		m.sendMessage(ctx, token, msg.Chat.ID, reply)
	}
}

func (m *BotManager) processCommand(ctx context.Context, rawText string) string {
	fields := strings.Fields(strings.TrimSpace(rawText))
	if len(fields) == 0 {
		return ""
	}
	cmd := strings.ToLower(fields[0])
	if idx := strings.IndexByte(cmd, '@'); idx >= 0 {
		cmd = cmd[:idx]
	}

	switch cmd {
	case "/start", "/help":
		return strings.Join([]string{
			"Aetheria-Panel Bot",
			"/status - node health & privacy state",
			"/users - list users",
			"/add <id> [password] - create or update user",
			"/del <id> - revoke user",
			"/privacy <on|off> - toggle stream target redaction",
		}, "\n")

	case "/status":
		connected, h, synced := m.core.Status()
		priv := m.store.GetSettings().PrivacyMode
		state := "offline"
		if connected {
			state = "online"
		}
		return fmt.Sprintf("core: %s\nversion: %s\nobfs: %s (strict=%v)\nsynced users: %d\nprivacy mode: %v",
			state, h.Version, h.Obfs, h.Strict, synced, priv)

	case "/users":
		users := m.store.ListUsers()
		if len(users) == 0 {
			return "no users registered"
		}
		var b strings.Builder
		b.WriteString(fmt.Sprintf("users (%d):\n", len(users)))
		for _, u := range users {
			b.WriteString("- ")
			b.WriteString(u.ID)
			b.WriteByte('\n')
		}
		return strings.TrimRight(b.String(), "\n")

	case "/add":
		if len(fields) < 2 {
			return "usage: /add <id> [password]"
		}
		id := fields[1]
		pw := ""
		if len(fields) >= 3 {
			pw = fields[2]
		} else {
			pw = generateRandomToken(12)
		}
		rec, err := m.store.UpsertUser(id, pw)
		if err != nil {
			return "error: " + err.Error()
		}
		syncNote := "synced"
		if err := m.core.UpsertUser(ctx, rec.ID, rec.Password); err != nil {
			syncNote = "saved (core sync pending: " + err.Error() + ")"
		}
		out := fmt.Sprintf("saved %s (%s)\npassword: %s", rec.ID, syncNote, rec.Password)
		if m.linkFn != nil {
			if link := m.linkFn(rec); link != "" {
				out += "\nlink: " + link
			}
		}
		return out

	case "/del":
		if len(fields) < 2 {
			return "usage: /del <id>"
		}
		id := fields[1]
		deleted, err := m.store.DeleteUser(id)
		if err != nil {
			return "error: " + err.Error()
		}
		if !deleted {
			return "user not found: " + id
		}
		if err := m.core.DeleteUser(ctx, id); err != nil {
			return fmt.Sprintf("deleted %s (core sync pending: %v)", id, err)
		}
		return "deleted " + id

	case "/privacy":
		if len(fields) < 2 {
			return fmt.Sprintf("privacy mode: %v (usage: /privacy on|off)", m.store.GetSettings().PrivacyMode)
		}
		val := strings.ToLower(fields[1])
		var enabled bool
		switch val {
		case "on", "true", "1":
			enabled = true
		case "off", "false", "0":
			enabled = false
		default:
			return "usage: /privacy on|off"
		}
		if _, err := m.store.UpdateSettings(&enabled); err != nil {
			return "error: " + err.Error()
		}
		return fmt.Sprintf("privacy mode: %v", enabled)

	default:
		return "unknown command. send /help"
	}
}

func buildAetheriaLink(u UserRecord, publicHost, publicPort, sni, pinSHA256 string) string {
	host := strings.TrimSpace(publicHost)
	if host == "" {
		return ""
	}
	port := strings.TrimSpace(publicPort)
	if port == "" {
		port = "3478"
	}
	q := url.Values{}
	q.Set("obfs", "webrtc")
	if s := strings.TrimSpace(sni); s != "" {
		q.Set("sni", s)
	}
	if p := strings.TrimSpace(pinSHA256); p != "" {
		q.Set("pinSHA256", p)
		q.Set("insecure", "1")
	}
	auth := url.QueryEscape(u.ID) + ":" + url.QueryEscape(u.Password)
	return fmt.Sprintf("aetheria://%s@%s:%s/?%s#%s", auth, host, port, q.Encode(), url.PathEscape(u.ID))
}
