package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// UserRecord represents a persistently stored proxy user.
type UserRecord struct {
	ID        string `json:"id"`
	Password  string `json:"password"`
	CreatedAt string `json:"created_at"`
	Enabled   bool   `json:"enabled"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
}

// PublicUser omits raw password material for API responses.
type PublicUser struct {
	ID        string `json:"id"`
	CreatedAt string `json:"created_at"`
	Enabled   bool   `json:"enabled"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
}

// IsUserActive reports whether a user is enabled and has not expired.
func IsUserActive(u UserRecord, now int64) bool {
	if !u.Enabled {
		return false
	}
	return u.ExpiresAt == 0 || u.ExpiresAt > now
}

// BotConfig holds managed Telegram bot settings controlled from the panel.
type BotConfig struct {
	Enabled   bool             `json:"enabled"`
	Token     string           `json:"token,omitempty"`
	AdminIDs  []int64          `json:"admin_ids"`
	Languages map[int64]string `json:"languages,omitempty"`
}

// PublicBotConfig masks the bot token for API responses.
type PublicBotConfig struct {
	Enabled    bool    `json:"enabled"`
	HasToken   bool    `json:"has_token"`
	AdminIDs   []int64 `json:"admin_ids"`
	Running    bool    `json:"running"`
	StatusNote string  `json:"status_note,omitempty"`
}

// Settings holds panel-wide operational preferences.
type Settings struct {
	PrivacyMode bool `json:"privacy_mode"`
}

type persistedState struct {
	Users    []UserRecord `json:"users"`
	Bot      BotConfig    `json:"bot"`
	Settings Settings     `json:"settings"`
}

// Store persists users and panel-managed bot configuration atomically to disk.
type Store struct {
	path  string
	mu    sync.RWMutex
	state persistedState
}

func OpenStore(path string) (*Store, error) {
	s := &Store{
		path: path,
		state: persistedState{
			Users:    []UserRecord{},
			Bot:      BotConfig{AdminIDs: []int64{}},
			Settings: Settings{PrivacyMode: true},
		},
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return s, nil
		}
		return nil, fmt.Errorf("read store: %w", err)
	}
	if len(data) == 0 {
		return s, nil
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		return nil, fmt.Errorf("decode store: %w", err)
	}
	if s.state.Users == nil {
		s.state.Users = []UserRecord{}
	}
	if s.state.Bot.AdminIDs == nil {
		s.state.Bot.AdminIDs = []int64{}
	}
	return s, nil
}

func (s *Store) saveLocked() error {
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return fmt.Errorf("encode store: %w", err)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return fmt.Errorf("write tmp store: %w", err)
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("rename store: %w", err)
	}
	return nil
}

func (s *Store) ListUsers() []PublicUser {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]PublicUser, len(s.state.Users))
	for i, u := range s.state.Users {
		out[i] = PublicUser{
			ID:        u.ID,
			CreatedAt: u.CreatedAt,
			Enabled:   u.Enabled,
			ExpiresAt: u.ExpiresAt,
		}
	}
	return out
}

func (s *Store) ListUserRecords() []UserRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]UserRecord, len(s.state.Users))
	copy(out, s.state.Users)
	return out
}

func (s *Store) GetUser(id string) (UserRecord, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.state.Users {
		if u.ID == id {
			return u, true
		}
	}
	return UserRecord{}, false
}

func (s *Store) EnabledUsers() []UserRecord {
	s.mu.RLock()
	defer s.mu.RUnlock()
	now := time.Now().Unix()
	var out []UserRecord
	for _, u := range s.state.Users {
		if IsUserActive(u, now) {
			out = append(out, u)
		}
	}
	return out
}

func (s *Store) UpsertUser(id, password string) (UserRecord, error) {
	id = strings.TrimSpace(id)
	if id == "" || password == "" {
		return UserRecord{}, errors.New("id and password are required")
	}
	if strings.Contains(id, "/") {
		return UserRecord{}, errors.New("id must not contain '/'")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	for i := range s.state.Users {
		if s.state.Users[i].ID == id {
			s.state.Users[i].Password = password
			s.state.Users[i].Enabled = true
			if err := s.saveLocked(); err != nil {
				return UserRecord{}, err
			}
			return s.state.Users[i], nil
		}
	}

	rec := UserRecord{
		ID:        id,
		Password:  password,
		CreatedAt: time.Now().UTC().Format(time.RFC3339),
		Enabled:   true,
	}
	s.state.Users = append(s.state.Users, rec)
	slices.SortFunc(s.state.Users, func(a, b UserRecord) int {
		return strings.Compare(a.ID, b.ID)
	})
	if err := s.saveLocked(); err != nil {
		return UserRecord{}, err
	}
	return rec, nil
}

func (s *Store) DeleteUser(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	idx := -1
	for i := range s.state.Users {
		if s.state.Users[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, nil
	}
	s.state.Users = append(s.state.Users[:idx], s.state.Users[idx+1:]...)
	if err := s.saveLocked(); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) SetUserEnabled(id string, enabled bool) (UserRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Users {
		if s.state.Users[i].ID == id {
			s.state.Users[i].Enabled = enabled
			if err := s.saveLocked(); err != nil {
				return UserRecord{}, false, err
			}
			return s.state.Users[i], true, nil
		}
	}
	return UserRecord{}, false, nil
}

func (s *Store) SetUserExpiresAt(id string, expiresAt int64) (UserRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Users {
		if s.state.Users[i].ID == id {
			s.state.Users[i].ExpiresAt = expiresAt
			if err := s.saveLocked(); err != nil {
				return UserRecord{}, false, err
			}
			return s.state.Users[i], true, nil
		}
	}
	return UserRecord{}, false, nil
}

func (s *Store) ExtendUser(id string, days int) (UserRecord, bool, error) {
	if days <= 0 {
		return UserRecord{}, false, errors.New("days must be positive")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().Unix()
	for i := range s.state.Users {
		if s.state.Users[i].ID == id {
			base := s.state.Users[i].ExpiresAt
			if base < now {
				base = now
			}
			s.state.Users[i].ExpiresAt = base + int64(days)*86400
			if err := s.saveLocked(); err != nil {
				return UserRecord{}, false, err
			}
			return s.state.Users[i], true, nil
		}
	}
	return UserRecord{}, false, nil
}

func (s *Store) GetBotConfig() BotConfig {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cp := s.state.Bot
	cp.AdminIDs = append([]int64(nil), s.state.Bot.AdminIDs...)
	if s.state.Bot.Languages != nil {
		cp.Languages = make(map[int64]string, len(s.state.Bot.Languages))
		for k, v := range s.state.Bot.Languages {
			cp.Languages[k] = v
		}
	}
	return cp
}

func (s *Store) SetAdminLanguage(adminID int64, lang string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Bot.Languages == nil {
		s.state.Bot.Languages = make(map[int64]string)
	}
	s.state.Bot.Languages[adminID] = lang
	return s.saveLocked()
}

func (s *Store) UpdateBotConfig(token string, keepToken bool, adminIDs []int64, enabled *bool) (BotConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !keepToken {
		s.state.Bot.Token = strings.TrimSpace(token)
	}
	if adminIDs != nil {
		s.state.Bot.AdminIDs = append([]int64(nil), adminIDs...)
	}
	if enabled != nil {
		s.state.Bot.Enabled = *enabled
	}
	if err := s.saveLocked(); err != nil {
		return BotConfig{}, err
	}
	cp := s.state.Bot
	cp.AdminIDs = append([]int64(nil), s.state.Bot.AdminIDs...)
	return cp, nil
}

func (s *Store) GetSettings() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.Settings
}

func (s *Store) UpdateSettings(privacyMode *bool) (Settings, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if privacyMode != nil {
		s.state.Settings.PrivacyMode = *privacyMode
	}
	if err := s.saveLocked(); err != nil {
		return Settings{}, err
	}
	return s.state.Settings, nil
}

func generateRandomToken(numBytes int) string {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	return hex.EncodeToString(b)
}
