package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"rsc.io/qr"
)

const defaultKeyDays = 30

// BotManager manages the lifecycle of the Telegram bot polling worker.
// It talks directly to the Telegram Bot HTTP API and uses Store + CoreClient.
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
	states map[int64]adminState
}

type adminState struct {
	action   string // "create_key", "extend_custom"
	targetID string
	msgID    int64
}

func NewBotManager(store *Store, core *CoreClient, linkFn func(UserRecord) string) *BotManager {
	return &BotManager{
		store:      store,
		core:       core,
		apiBaseURL: "https://api.telegram.org",
		httpClient: &http.Client{Timeout: 35 * time.Second},
		linkFn:     linkFn,
		note:       "stopped",
		states:     make(map[int64]adminState),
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

func (m *BotManager) getLang(userID int64) string {
	cfg := m.store.GetBotConfig()
	if l, ok := cfg.Languages[userID]; ok && (l == "en" || l == "ru" || l == "zh") {
		return l
	}
	return "ru"
}

func (m *BotManager) setState(userID int64, st adminState) {
	m.mu.Lock()
	m.states[userID] = st
	m.mu.Unlock()
}

func (m *BotManager) getState(userID int64) (adminState, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[userID]
	return st, ok
}

func (m *BotManager) clearState(userID int64) {
	m.mu.Lock()
	delete(m.states, userID)
	m.mu.Unlock()
}

// Telegram API models

type tgUpdate struct {
	UpdateID      int64            `json:"update_id"`
	Message       *tgMessage       `json:"message"`
	CallbackQuery *tgCallbackQuery `json:"callback_query"`
}

type tgMessage struct {
	MessageID int64   `json:"message_id"`
	From      *tgUser `json:"from"`
	Chat      tgChat  `json:"chat"`
	Text      string  `json:"text"`
}

type tgCallbackQuery struct {
	ID      string     `json:"id"`
	From    *tgUser    `json:"from"`
	Message *tgMessage `json:"message"`
	Data    string     `json:"data"`
}

type tgUser struct {
	ID int64 `json:"id"`
}

type tgChat struct {
	ID int64 `json:"id"`
}

type tgInlineKeyboardButton struct {
	Text         string `json:"text"`
	CallbackData string `json:"callback_data,omitempty"`
}

type tgInlineKeyboardMarkup struct {
	InlineKeyboard [][]tgInlineKeyboardButton `json:"inline_keyboard"`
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
			if u.CallbackQuery != nil {
				m.handleCallback(ctx, token, u.CallbackQuery)
				continue
			}
			if u.Message != nil && u.Message.From != nil && strings.TrimSpace(u.Message.Text) != "" {
				m.handleMessage(ctx, token, u.Message)
			}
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

func (m *BotManager) apiCall(ctx context.Context, token, method string, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	endpoint := fmt.Sprintf("%s/bot%s/%s", m.apiBaseURL, token, method)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		log.Printf("telegram bot %s error: %v", method, err)
		return
	}
	_ = resp.Body.Close()
}

func (m *BotManager) sendMessage(ctx context.Context, token string, chatID int64, text string, kb *tgInlineKeyboardMarkup) {
	payload := map[string]any{
		"chat_id":    chatID,
		"text":       text,
		"parse_mode": "HTML",
	}
	if kb != nil {
		payload["reply_markup"] = kb
	}
	m.apiCall(ctx, token, "sendMessage", payload)
}

func (m *BotManager) editMessage(ctx context.Context, token string, chatID, msgID int64, text string, kb *tgInlineKeyboardMarkup) {
	payload := map[string]any{
		"chat_id":    chatID,
		"message_id": msgID,
		"text":       text,
		"parse_mode": "HTML",
	}
	if kb != nil {
		payload["reply_markup"] = kb
	}
	m.apiCall(ctx, token, "editMessageText", payload)
}

func (m *BotManager) deleteMessage(ctx context.Context, token string, chatID, msgID int64) {
	m.apiCall(ctx, token, "deleteMessage", map[string]any{
		"chat_id":    chatID,
		"message_id": msgID,
	})
}

func (m *BotManager) answerCallback(ctx context.Context, token, callbackID, text string, showAlert bool) {
	m.apiCall(ctx, token, "answerCallbackQuery", map[string]any{
		"callback_query_id": callbackID,
		"text":              text,
		"show_alert":        showAlert,
	})
}

func (m *BotManager) sendPhoto(ctx context.Context, token string, chatID int64, photo []byte, caption string, kb *tgInlineKeyboardMarkup) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	_ = w.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	if caption != "" {
		_ = w.WriteField("caption", caption)
		_ = w.WriteField("parse_mode", "HTML")
	}
	if kb != nil {
		if b, err := json.Marshal(kb); err == nil {
			_ = w.WriteField("reply_markup", string(b))
		}
	}
	part, err := w.CreateFormFile("photo", "qrcode.png")
	if err != nil {
		return
	}
	_, _ = part.Write(photo)
	_ = w.Close()

	endpoint := fmt.Sprintf("%s/bot%s/sendPhoto", m.apiBaseURL, token)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &buf)
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", w.FormDataContentType())
	resp, err := m.httpClient.Do(req)
	if err != nil {
		log.Printf("telegram bot sendPhoto error: %v", err)
		return
	}
	_ = resp.Body.Close()
}

// Localization

var botI18n = map[string]map[string]string{
	"en": {
		"btn_create":         "➕ Create Key",
		"btn_list":           "📋 Keys List",
		"btn_stats":          "📊 Node Status",
		"btn_privacy_on":     "🛡 Privacy: ON",
		"btn_privacy_off":    "👁 Privacy: OFF",
		"btn_lang":           "🌐 Language (EN)",
		"btn_back_menu":      "◀️ Main Menu",
		"btn_back_list":      "◀️ Keys List",
		"btn_cancel":         "❌ Cancel",
		"btn_extend":         "📅 Extend",
		"btn_pause":          "⏸ Pause",
		"btn_resume":         "▶️ Resume",
		"btn_qr":             "📷 QR Code",
		"btn_link":           "🔗 Text Link",
		"btn_delete":         "🗑 Delete",
		"btn_delete_confirm": "⚠️ Yes, delete",
		"btn_custom_days":    "✏️ Custom days",
		"menu_title":         "👑 <b>Aetheria Control Panel</b>",
		"menu_summary":       "📊 <b>Summary:</b>\n• Total keys: <b>%d</b>\n• 🟢 Active: <b>%d</b>\n• 🔴 Expired: <b>%d</b>\n• ⏸ Paused: <b>%d</b>\n\n⚙️ <b>Core:</b> <code>%s</code> (%s)\n🛡 <b>Privacy mode:</b> <code>%s</code>\n\nChoose an action:",
		"create_prompt":      "➕ <b>Create New Key</b>\n\nSend a key name (e.g. <code>Alice</code>, <code>Phone</code>):",
		"created_title":      "✅ <b>Key Created</b> (30 days)",
		"list_title":         "📋 <b>Keys (%d)</b>\nSelect a key to manage:",
		"list_empty":         "📋 <b>No keys yet.</b>\nTap Create Key to add one.",
		"extend_prompt":      "📅 <b>Extend</b> <code>%s</code>\nChoose duration:",
		"custom_days_prompt": "✏️ Send number of days to extend <code>%s</code> (e.g. <code>45</code>):",
		"invalid_days":       "⚠️ Enter a positive integer number of days.",
		"invalid_name":       "⚠️ Invalid name (avoid '/'). Try again:",
		"delete_confirm":     "⚠️ Delete key <code>%s</code> permanently?",
		"key_not_found":      "Key not found.",
		"status_active":      "🟢 Active",
		"status_expired":     "🔴 Expired",
		"status_paused":      "⏸ Paused",
		"expires_never":      "Never",
		"lang_prompt":        "🌐 Select language:",
		"stats_tpl":          "📊 <b>Node Status</b>\n\n• Core: <b>%s</b>\n• Version: <code>%s</code>\n• Obfs: <code>%s</code> (strict=%v)\n• Uptime: <code>%ds</code>\n• Synced users: <b>%d</b>\n• Privacy mode: <code>%v</code>",
	},
	"ru": {
		"btn_create":         "➕ Создать ключ",
		"btn_list":           "📋 Список ключей",
		"btn_stats":          "📊 Статус ноды",
		"btn_privacy_on":     "🛡 Приватность: ВКЛ",
		"btn_privacy_off":    "👁 Приватность: ВЫКЛ",
		"btn_lang":           "🌐 Язык (RU)",
		"btn_back_menu":      "◀️ Главное меню",
		"btn_back_list":      "◀️ К списку",
		"btn_cancel":         "❌ Отмена",
		"btn_extend":         "📅 Продлить",
		"btn_pause":          "⏸ Пауза",
		"btn_resume":         "▶️ Включить",
		"btn_qr":             "📷 QR-код",
		"btn_link":           "🔗 Ссылка",
		"btn_delete":         "🗑 Удалить",
		"btn_delete_confirm": "⚠️ Да, удалить",
		"btn_custom_days":    "✏️ Своё число дней",
		"menu_title":         "👑 <b>Панель управления Aetheria</b>",
		"menu_summary":       "📊 <b>Сводка:</b>\n• Всего ключей: <b>%d</b>\n• 🟢 Активных: <b>%d</b>\n• 🔴 Истёкших: <b>%d</b>\n• ⏸ На паузе: <b>%d</b>\n\n⚙️ <b>Ядро:</b> <code>%s</code> (%s)\n🛡 <b>Приватность:</b> <code>%s</code>\n\nВыберите действие:",
		"create_prompt":      "➕ <b>Создание нового ключа</b>\n\nОтправьте имя ключа (например: <code>Alice</code>, <code>Phone</code>):",
		"created_title":      "✅ <b>Ключ создан</b> (30 дней)",
		"list_title":         "📋 <b>Ключи (%d)</b>\nВыберите ключ для управления:",
		"list_empty":         "📋 <b>Ключей пока нет.</b>\nНажмите «Создать ключ».",
		"extend_prompt":      "📅 <b>Продлить</b> <code>%s</code>\nВыберите срок:",
		"custom_days_prompt": "✏️ Введите количество дней для продления <code>%s</code> (например: <code>45</code>):",
		"invalid_days":       "⚠️ Введите положительное число дней.",
		"invalid_name":       "⚠️ Недопустимое имя (без '/'). Попробуйте ещё раз:",
		"delete_confirm":     "⚠️ Точно удалить ключ <code>%s</code> навсегда?",
		"key_not_found":      "Ключ не найден.",
		"status_active":      "🟢 Активен",
		"status_expired":     "🔴 Истёк",
		"status_paused":      "⏸ На паузе",
		"expires_never":      "Бессрочно",
		"lang_prompt":        "🌐 Выберите язык:",
		"stats_tpl":          "📊 <b>Статус ноды</b>\n\n• Ядро: <b>%s</b>\n• Версия: <code>%s</code>\n• Obfs: <code>%s</code> (strict=%v)\n• Аптайм: <code>%ds</code>\n• Синхронизировано юзеров: <b>%d</b>\n• Приватность: <code>%v</code>",
	},
	"zh": {
		"btn_create":         "➕ 创建密钥",
		"btn_list":           "📋 密钥列表",
		"btn_stats":          "📊 节点状态",
		"btn_privacy_on":     "🛡 隐私模式: 开",
		"btn_privacy_off":    "👁 隐私模式: 关",
		"btn_lang":           "🌐 语言 (ZH)",
		"btn_back_menu":      "◀️ 主菜单",
		"btn_back_list":      "◀️ 返回列表",
		"btn_cancel":         "❌ 取消",
		"btn_extend":         "📅 续期",
		"btn_pause":          "⏸ 暂停",
		"btn_resume":         "▶️ 启用",
		"btn_qr":             "📷 二维码",
		"btn_link":           "🔗 链接",
		"btn_delete":         "🗑 删除",
		"btn_delete_confirm": "⚠️ 确认删除",
		"btn_custom_days":    "✏️ 自定义天数",
		"menu_title":         "👑 <b>Aetheria 控制面板</b>",
		"menu_summary":       "📊 <b>概览：</b>\n• 总密钥数: <b>%d</b>\n• 🟢 活跃: <b>%d</b>\n• 🔴 已过期: <b>%d</b>\n• ⏸ 已暂停: <b>%d</b>\n\n⚙️ <b>核心:</b> <code>%s</code> (%s)\n🛡 <b>隐私模式:</b> <code>%s</code>\n\n请选择操作：",
		"create_prompt":      "➕ <b>创建新密钥</b>\n\n请发送密钥名称（例如：<code>Alice</code>、<code>Phone</code>）：",
		"created_title":      "✅ <b>密钥已创建</b>（30天）",
		"list_title":         "📋 <b>密钥列表 (%d)</b>\n请选择要管理的密钥：",
		"list_empty":         "📋 <b>暂无密钥。</b>\n点击“创建密钥”添加。",
		"extend_prompt":      "📅 <b>续期</b> <code>%s</code>\n请选择时长：",
		"custom_days_prompt": "✏️ 请输入 <code>%s</code> 的续期天数（例如：<code>45</code>）：",
		"invalid_days":       "⚠️ 请输入正整数天数。",
		"invalid_name":       "⚠️ 名称无效（不能包含 '/'）。请重试：",
		"delete_confirm":     "⚠️ 确定永久删除密钥 <code>%s</code>？",
		"key_not_found":      "未找到密钥。",
		"status_active":      "🟢 活跃",
		"status_expired":     "🔴 已过期",
		"status_paused":      "⏸ 已暂停",
		"expires_never":      "永久",
		"lang_prompt":        "🌐 选择语言：",
		"stats_tpl":          "📊 <b>节点状态</b>\n\n• 核心: <b>%s</b>\n• 版本: <code>%s</code>\n• 混淆: <code>%s</code> (strict=%v)\n• 运行时间: <code>%ds</code>\n• 已同步用户: <b>%d</b>\n• 隐私模式: <code>%v</code>",
	},
}

func (m *BotManager) tr(lang, key string, args ...any) string {
	table := botI18n[lang]
	if table == nil {
		table = botI18n["ru"]
	}
	tpl := table[key]
	if tpl == "" {
		tpl = botI18n["en"][key]
	}
	if len(args) > 0 {
		return fmt.Sprintf(tpl, args...)
	}
	return tpl
}

// Handlers

func (m *BotManager) handleMessage(ctx context.Context, token string, msg *tgMessage) {
	// Fail-closed: only configured admin_ids may interact with the bot.
	if !m.isAdmin(msg.From.ID) {
		return
	}
	text := strings.TrimSpace(msg.Text)
	chatID := msg.Chat.ID
	userID := msg.From.ID
	lang := m.getLang(userID)

	if strings.HasPrefix(text, "/") {
		m.clearState(userID)
		cmd := strings.ToLower(strings.Fields(text)[0])
		if idx := strings.IndexByte(cmd, '@'); idx >= 0 {
			cmd = cmd[:idx]
		}
		switch cmd {
		case "/start", "/menu":
			m.sendMainMenu(ctx, token, chatID, 0, lang)
			return
		case "/list", "/users":
			m.sendUsersList(ctx, token, chatID, 0, lang)
			return
		case "/stats", "/status":
			m.sendStats(ctx, token, chatID, 0, lang)
			return
		default:
			reply := m.processCommand(ctx, text)
			if reply != "" {
				m.sendMessage(ctx, token, chatID, reply, nil)
			}
			return
		}
	}

	st, ok := m.getState(userID)
	if !ok {
		m.sendMainMenu(ctx, token, chatID, 0, lang)
		return
	}

	switch st.action {
	case "create_key":
		name := strings.TrimSpace(text)
		if name == "" || strings.Contains(name, "/") {
			m.sendMessage(ctx, token, chatID, m.tr(lang, "invalid_name"), m.cancelKB(lang))
			return
		}
		m.clearState(userID)
		pw := generateRandomToken(12)
		rec, err := m.store.UpsertUser(name, pw)
		if err != nil {
			m.sendMessage(ctx, token, chatID, "Error: "+html.EscapeString(err.Error()), m.backMenuKB(lang))
			return
		}
		exp := time.Now().Unix() + defaultKeyDays*86400
		if updated, found, err := m.store.SetUserExpiresAt(rec.ID, exp); err == nil && found {
			rec = updated
		}
		_ = m.core.UpsertUser(ctx, rec.ID, rec.Password)
		m.sendKeyCardWithQR(ctx, token, chatID, rec, m.tr(lang, "created_title"), lang)

	case "extend_custom":
		days, err := strconv.Atoi(strings.TrimSpace(text))
		if err != nil || days <= 0 || days > 3650 {
			m.sendMessage(ctx, token, chatID, m.tr(lang, "invalid_days"), m.cancelKB(lang))
			return
		}
		target := st.targetID
		m.clearState(userID)
		rec, found, err := m.store.ExtendUser(target, days)
		if err != nil || !found {
			m.sendMessage(ctx, token, chatID, m.tr(lang, "key_not_found"), m.backListKB(lang))
			return
		}
		if IsUserActive(rec, time.Now().Unix()) {
			_ = m.core.UpsertUser(ctx, rec.ID, rec.Password)
		}
		m.sendKeyCard(ctx, token, chatID, 0, rec, lang)
	}
}

func (m *BotManager) handleCallback(ctx context.Context, token string, cb *tgCallbackQuery) {
	if cb.From == nil || cb.Message == nil {
		return
	}
	// Fail-closed: only configured admin_ids may click buttons.
	if !m.isAdmin(cb.From.ID) {
		m.answerCallback(ctx, token, cb.ID, "Access denied", true)
		return
	}
	m.answerCallback(ctx, token, cb.ID, "", false)

	userID := cb.From.ID
	chatID := cb.Message.Chat.ID
	msgID := cb.Message.MessageID
	lang := m.getLang(userID)
	data := cb.Data

	switch {
	case data == "menu":
		m.clearState(userID)
		m.sendMainMenu(ctx, token, chatID, msgID, lang)

	case data == "create":
		m.setState(userID, adminState{action: "create_key", msgID: msgID})
		m.editMessage(ctx, token, chatID, msgID, m.tr(lang, "create_prompt"), m.cancelKB(lang))

	case data == "list":
		m.clearState(userID)
		m.sendUsersList(ctx, token, chatID, msgID, lang)

	case data == "stats":
		m.clearState(userID)
		m.sendStats(ctx, token, chatID, msgID, lang)

	case data == "privacy_toggle":
		cur := m.store.GetSettings().PrivacyMode
		next := !cur
		_, _ = m.store.UpdateSettings(&next)
		m.sendMainMenu(ctx, token, chatID, msgID, lang)

	case data == "lang":
		kb := &tgInlineKeyboardMarkup{
			InlineKeyboard: [][]tgInlineKeyboardButton{
				{
					{Text: "🇷🇺 Русский", CallbackData: "setlang:ru"},
					{Text: "🇬🇧 English", CallbackData: "setlang:en"},
					{Text: "🇨🇳 中文", CallbackData: "setlang:zh"},
				},
				{{Text: m.tr(lang, "btn_back_menu"), CallbackData: "menu"}},
			},
		}
		m.editMessage(ctx, token, chatID, msgID, m.tr(lang, "lang_prompt"), kb)

	case strings.HasPrefix(data, "setlang:"):
		newLang := strings.TrimPrefix(data, "setlang:")
		if newLang == "en" || newLang == "ru" || newLang == "zh" {
			_ = m.store.SetAdminLanguage(userID, newLang)
			lang = newLang
		}
		m.sendMainMenu(ctx, token, chatID, msgID, lang)

	case strings.HasPrefix(data, "key:"):
		id := strings.TrimPrefix(data, "key:")
		u, ok := m.store.GetUser(id)
		if !ok {
			m.sendUsersList(ctx, token, chatID, msgID, lang)
			return
		}
		m.sendKeyCard(ctx, token, chatID, msgID, u, lang)

	case strings.HasPrefix(data, "toggle:"):
		id := strings.TrimPrefix(data, "toggle:")
		u, ok := m.store.GetUser(id)
		if !ok {
			m.sendUsersList(ctx, token, chatID, msgID, lang)
			return
		}
		updated, found, err := m.store.SetUserEnabled(id, !u.Enabled)
		if err != nil || !found {
			return
		}
		if IsUserActive(updated, time.Now().Unix()) {
			_ = m.core.UpsertUser(ctx, updated.ID, updated.Password)
		} else {
			_ = m.core.DeleteUser(ctx, updated.ID)
		}
		m.sendKeyCard(ctx, token, chatID, msgID, updated, lang)

	case strings.HasPrefix(data, "extmenu:"):
		id := strings.TrimPrefix(data, "extmenu:")
		kb := &tgInlineKeyboardMarkup{
			InlineKeyboard: [][]tgInlineKeyboardButton{
				{
					{Text: "+7d", CallbackData: "ext:7:" + id},
					{Text: "+30d", CallbackData: "ext:30:" + id},
					{Text: "+90d", CallbackData: "ext:90:" + id},
					{Text: "+365d", CallbackData: "ext:365:" + id},
				},
				{{Text: m.tr(lang, "btn_custom_days"), CallbackData: "extcustom:" + id}},
				{{Text: m.tr(lang, "btn_back_list"), CallbackData: "key:" + id}},
			},
		}
		m.editMessage(ctx, token, chatID, msgID, m.tr(lang, "extend_prompt", html.EscapeString(id)), kb)

	case strings.HasPrefix(data, "extcustom:"):
		id := strings.TrimPrefix(data, "extcustom:")
		m.setState(userID, adminState{action: "extend_custom", targetID: id, msgID: msgID})
		m.editMessage(ctx, token, chatID, msgID, m.tr(lang, "custom_days_prompt", html.EscapeString(id)), m.cancelKB(lang))

	case strings.HasPrefix(data, "ext:"):
		rest := strings.TrimPrefix(data, "ext:")
		daysStr, id, ok := strings.Cut(rest, ":")
		if !ok {
			return
		}
		days, err := strconv.Atoi(daysStr)
		if err != nil || days <= 0 {
			return
		}
		updated, found, err := m.store.ExtendUser(id, days)
		if err != nil || !found {
			m.sendUsersList(ctx, token, chatID, msgID, lang)
			return
		}
		if IsUserActive(updated, time.Now().Unix()) {
			_ = m.core.UpsertUser(ctx, updated.ID, updated.Password)
		}
		m.sendKeyCard(ctx, token, chatID, msgID, updated, lang)

	case strings.HasPrefix(data, "qr:"):
		id := strings.TrimPrefix(data, "qr:")
		u, ok := m.store.GetUser(id)
		if !ok {
			return
		}
		link := ""
		if m.linkFn != nil {
			link = m.linkFn(u)
		}
		if link == "" {
			return
		}
		if code, err := qr.Encode(link, qr.M); err == nil {
			m.sendPhoto(ctx, token, chatID, code.PNG(), fmt.Sprintf("<code>%s</code>", html.EscapeString(u.ID)), nil)
		}

	case strings.HasPrefix(data, "link:"):
		id := strings.TrimPrefix(data, "link:")
		u, ok := m.store.GetUser(id)
		if !ok {
			return
		}
		if m.linkFn != nil {
			if link := m.linkFn(u); link != "" {
				m.sendMessage(ctx, token, chatID, "<code>"+html.EscapeString(link)+"</code>", nil)
			}
		}

	case strings.HasPrefix(data, "delask:"):
		id := strings.TrimPrefix(data, "delask:")
		kb := &tgInlineKeyboardMarkup{
			InlineKeyboard: [][]tgInlineKeyboardButton{
				{
					{Text: m.tr(lang, "btn_delete_confirm"), CallbackData: "delok:" + id},
					{Text: m.tr(lang, "btn_cancel"), CallbackData: "key:" + id},
				},
			},
		}
		m.editMessage(ctx, token, chatID, msgID, m.tr(lang, "delete_confirm", html.EscapeString(id)), kb)

	case strings.HasPrefix(data, "delok:"):
		id := strings.TrimPrefix(data, "delok:")
		_, _ = m.store.DeleteUser(id)
		_ = m.core.DeleteUser(ctx, id)
		m.sendUsersList(ctx, token, chatID, msgID, lang)
	}
}

// Views

func (m *BotManager) sendMainMenu(ctx context.Context, token string, chatID, editMsgID int64, lang string) {
	users := m.store.ListUserRecords()
	now := time.Now().Unix()
	var active, expired, paused int
	for _, u := range users {
		if !u.Enabled {
			paused++
		} else if u.ExpiresAt > 0 && u.ExpiresAt <= now {
			expired++
		} else {
			active++
		}
	}
	connected, h, _ := m.core.Status()
	coreState := "offline"
	if connected {
		coreState = "online"
	}
	ver := h.Version
	if ver == "" {
		ver = "-"
	}
	priv := m.store.GetSettings().PrivacyMode
	privLabel := "OFF"
	privBtn := m.tr(lang, "btn_privacy_off")
	if priv {
		privLabel = "ON"
		privBtn = m.tr(lang, "btn_privacy_on")
	}

	text := m.tr(lang, "menu_title") + "\n\n" + m.tr(lang, "menu_summary", len(users), active, expired, paused, ver, coreState, privLabel)
	kb := &tgInlineKeyboardMarkup{
		InlineKeyboard: [][]tgInlineKeyboardButton{
			{
				{Text: m.tr(lang, "btn_create"), CallbackData: "create"},
				{Text: m.tr(lang, "btn_list"), CallbackData: "list"},
			},
			{
				{Text: m.tr(lang, "btn_stats"), CallbackData: "stats"},
				{Text: privBtn, CallbackData: "privacy_toggle"},
			},
			{
				{Text: m.tr(lang, "btn_lang"), CallbackData: "lang"},
			},
		},
	}
	if editMsgID > 0 {
		m.editMessage(ctx, token, chatID, editMsgID, text, kb)
	} else {
		m.sendMessage(ctx, token, chatID, text, kb)
	}
}

func (m *BotManager) sendUsersList(ctx context.Context, token string, chatID, editMsgID int64, lang string) {
	users := m.store.ListUserRecords()
	now := time.Now().Unix()

	if len(users) == 0 {
		kb := &tgInlineKeyboardMarkup{
			InlineKeyboard: [][]tgInlineKeyboardButton{
				{{Text: m.tr(lang, "btn_create"), CallbackData: "create"}},
				{{Text: m.tr(lang, "btn_back_menu"), CallbackData: "menu"}},
			},
		}
		if editMsgID > 0 {
			m.editMessage(ctx, token, chatID, editMsgID, m.tr(lang, "list_empty"), kb)
		} else {
			m.sendMessage(ctx, token, chatID, m.tr(lang, "list_empty"), kb)
		}
		return
	}

	var rows [][]tgInlineKeyboardButton
	for _, u := range users {
		icon := "🟢"
		if !u.Enabled {
			icon = "⏸"
		} else if u.ExpiresAt > 0 && u.ExpiresAt <= now {
			icon = "🔴"
		}
		rows = append(rows, []tgInlineKeyboardButton{
			{Text: icon + " " + u.ID, CallbackData: "key:" + u.ID},
		})
	}
	rows = append(rows, []tgInlineKeyboardButton{
		{Text: m.tr(lang, "btn_create"), CallbackData: "create"},
		{Text: m.tr(lang, "btn_back_menu"), CallbackData: "menu"},
	})
	kb := &tgInlineKeyboardMarkup{InlineKeyboard: rows}
	text := m.tr(lang, "list_title", len(users))
	if editMsgID > 0 {
		m.editMessage(ctx, token, chatID, editMsgID, text, kb)
	} else {
		m.sendMessage(ctx, token, chatID, text, kb)
	}
}

func (m *BotManager) formatKeyCard(u UserRecord, header, lang string) (string, *tgInlineKeyboardMarkup) {
	now := time.Now().Unix()
	status := m.tr(lang, "status_active")
	if !u.Enabled {
		status = m.tr(lang, "status_paused")
	} else if u.ExpiresAt > 0 && u.ExpiresAt <= now {
		status = m.tr(lang, "status_expired")
	}
	expStr := m.tr(lang, "expires_never")
	if u.ExpiresAt > 0 {
		expStr = time.Unix(u.ExpiresAt, 0).UTC().Format("2006-01-02 15:04 UTC")
	}

	var b strings.Builder
	if header != "" {
		b.WriteString(header + "\n\n")
	}
	b.WriteString(fmt.Sprintf("🔑 <b>%s</b>\n", html.EscapeString(u.ID)))
	b.WriteString(fmt.Sprintf("• %s\n", status))
	b.WriteString(fmt.Sprintf("• ⏳ <code>%s</code>\n", expStr))
	if m.linkFn != nil {
		if link := m.linkFn(u); link != "" {
			b.WriteString(fmt.Sprintf("\n<code>%s</code>", html.EscapeString(link)))
		}
	}

	toggleText := m.tr(lang, "btn_pause")
	if !u.Enabled {
		toggleText = m.tr(lang, "btn_resume")
	}
	kb := &tgInlineKeyboardMarkup{
		InlineKeyboard: [][]tgInlineKeyboardButton{
			{
				{Text: m.tr(lang, "btn_extend"), CallbackData: "extmenu:" + u.ID},
				{Text: toggleText, CallbackData: "toggle:" + u.ID},
			},
			{
				{Text: m.tr(lang, "btn_qr"), CallbackData: "qr:" + u.ID},
				{Text: m.tr(lang, "btn_link"), CallbackData: "link:" + u.ID},
			},
			{
				{Text: m.tr(lang, "btn_delete"), CallbackData: "delask:" + u.ID},
				{Text: m.tr(lang, "btn_back_list"), CallbackData: "list"},
			},
		},
	}
	return b.String(), kb
}

func (m *BotManager) sendKeyCard(ctx context.Context, token string, chatID, editMsgID int64, u UserRecord, lang string) {
	text, kb := m.formatKeyCard(u, "", lang)
	if editMsgID > 0 {
		m.editMessage(ctx, token, chatID, editMsgID, text, kb)
	} else {
		m.sendMessage(ctx, token, chatID, text, kb)
	}
}

func (m *BotManager) sendKeyCardWithQR(ctx context.Context, token string, chatID int64, u UserRecord, header, lang string) {
	text, kb := m.formatKeyCard(u, header, lang)
	link := ""
	if m.linkFn != nil {
		link = m.linkFn(u)
	}
	if link != "" {
		if code, err := qr.Encode(link, qr.M); err == nil {
			m.sendPhoto(ctx, token, chatID, code.PNG(), text, kb)
			return
		}
	}
	m.sendMessage(ctx, token, chatID, text, kb)
}

func (m *BotManager) sendStats(ctx context.Context, token string, chatID, editMsgID int64, lang string) {
	connected, h, synced := m.core.Status()
	state := "offline"
	if connected {
		state = "online"
	}
	priv := m.store.GetSettings().PrivacyMode
	text := m.tr(lang, "stats_tpl", state, h.Version, h.Obfs, h.Strict, h.UptimeSec, synced, priv)
	kb := &tgInlineKeyboardMarkup{
		InlineKeyboard: [][]tgInlineKeyboardButton{
			{{Text: m.tr(lang, "btn_back_menu"), CallbackData: "menu"}},
		},
	}
	if editMsgID > 0 {
		m.editMessage(ctx, token, chatID, editMsgID, text, kb)
	} else {
		m.sendMessage(ctx, token, chatID, text, kb)
	}
}

func (m *BotManager) cancelKB(lang string) *tgInlineKeyboardMarkup {
	return &tgInlineKeyboardMarkup{
		InlineKeyboard: [][]tgInlineKeyboardButton{
			{{Text: m.tr(lang, "btn_cancel"), CallbackData: "menu"}},
		},
	}
}

func (m *BotManager) backMenuKB(lang string) *tgInlineKeyboardMarkup {
	return &tgInlineKeyboardMarkup{
		InlineKeyboard: [][]tgInlineKeyboardButton{
			{{Text: m.tr(lang, "btn_back_menu"), CallbackData: "menu"}},
		},
	}
}

func (m *BotManager) backListKB(lang string) *tgInlineKeyboardMarkup {
	return &tgInlineKeyboardMarkup{
		InlineKeyboard: [][]tgInlineKeyboardButton{
			{{Text: m.tr(lang, "btn_back_list"), CallbackData: "list"}},
		},
	}
}

// Text command fallback (keeps CLI-style commands and unit tests working).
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
			"/start - open interactive panel menu",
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
