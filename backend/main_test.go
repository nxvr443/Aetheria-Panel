package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

func TestStorePersistenceAndBotConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "panel.json")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}

	if _, err := store.UpsertUser("alice", "secret-pw"); err != nil {
		t.Fatalf("UpsertUser failed: %v", err)
	}
	enabled := true
	if _, err := store.UpdateBotConfig("123:abc", false, []int64{1001, 1002}, &enabled); err != nil {
		t.Fatalf("UpdateBotConfig failed: %v", err)
	}

	reopened, err := OpenStore(path)
	if err != nil {
		t.Fatalf("reopen store failed: %v", err)
	}
	users := reopened.ListUsers()
	if len(users) != 1 || users[0].ID != "alice" {
		t.Fatalf("unexpected users after reopen: %+v", users)
	}
	bot := reopened.GetBotConfig()
	if !bot.Enabled || bot.Token != "123:abc" || len(bot.AdminIDs) != 2 {
		t.Fatalf("unexpected bot config after reopen: %+v", bot)
	}
}

func TestPanelAPIUsersAndCoreSync(t *testing.T) {
	var coreUsers = map[string]string{}
	fakeCore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/health":
			_ = json.NewEncoder(w).Encode(CoreHealth{Status: "ok", Version: "v2.1", Obfs: "webrtc", Strict: true, UptimeSec: 42})
		case r.Method == http.MethodPost && r.URL.Path == "/users":
			var req struct {
				ID       string `json:"id"`
				Password string `json:"password"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			coreUsers[req.ID] = req.Password
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodDelete && r.URL.Path == "/users/alice":
			delete(coreUsers, "alice")
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fakeCore.Close()

	store, err := OpenStore(filepath.Join(t.TempDir(), "panel.json"))
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	core := NewCoreClient(fakeCore.URL, "core-secret")
	srv := &Server{
		store:      store,
		core:       core,
		panelToken: "panel-secret",
		webDir:     filepath.Join("..", "web"),
	}
	handler := srv.routes()

	// Unauthorized request blocked
	req := httptest.NewRequest(http.MethodGet, "/api/users", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}

	// Create user -> persisted + synced to core (with optional expiry days)
	req = httptest.NewRequest(http.MethodPost, "/api/users", bytes.NewBufferString(`{"id":"alice","password":"pw1","days":7}`))
	req.Header.Set("Authorization", "panel-secret")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/users failed: %d %s", rec.Code, rec.Body.String())
	}
	if coreUsers["alice"] != "pw1" {
		t.Fatalf("expected alice synced to core, got %+v", coreUsers)
	}
	aliceRec, ok := store.GetUser("alice")
	if !ok || aliceRec.ExpiresAt <= 0 {
		t.Fatalf("expected alice expires_at > 0, got %+v", aliceRec)
	}
	origExp := aliceRec.ExpiresAt

	// Extend user by 30 days
	req = httptest.NewRequest(http.MethodPost, "/api/users/alice/extend", bytes.NewBufferString(`{"days":30}`))
	req.Header.Set("Authorization", "panel-secret")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/users/alice/extend failed: %d %s", rec.Code, rec.Body.String())
	}
	aliceRec, _ = store.GetUser("alice")
	if aliceRec.ExpiresAt <= origExp {
		t.Fatalf("expected expires_at extended beyond %d, got %d", origExp, aliceRec.ExpiresAt)
	}

	// Disable user -> removed from core
	req = httptest.NewRequest(http.MethodPatch, "/api/users/alice", bytes.NewBufferString(`{"enabled":false}`))
	req.Header.Set("Authorization", "panel-secret")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/users/alice disable failed: %d %s", rec.Code, rec.Body.String())
	}
	if _, exists := coreUsers["alice"]; exists {
		t.Fatal("expected disabled alice removed from core")
	}

	// Re-enable user and clear expiry -> synced back to core
	req = httptest.NewRequest(http.MethodPatch, "/api/users/alice", bytes.NewBufferString(`{"enabled":true,"expires_at":0}`))
	req.Header.Set("Authorization", "panel-secret")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PATCH /api/users/alice enable failed: %d %s", rec.Code, rec.Body.String())
	}
	if coreUsers["alice"] != "pw1" {
		t.Fatalf("expected re-enabled alice synced back to core, got %+v", coreUsers)
	}
	aliceRec, _ = store.GetUser("alice")
	if aliceRec.ExpiresAt != 0 || !aliceRec.Enabled {
		t.Fatalf("expected enabled unlimited alice, got %+v", aliceRec)
	}

	// GET /api/users must never return raw password
	req = httptest.NewRequest(http.MethodGet, "/api/users", nil)
	req.Header.Set("Authorization", "panel-secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if bytes.Contains(rec.Body.Bytes(), []byte("pw1")) {
		t.Fatal("GET /api/users leaked raw password")
	}

	// Delete user -> removed from store and core
	req = httptest.NewRequest(http.MethodDelete, "/api/users/alice", nil)
	req.Header.Set("Authorization", "panel-secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("DELETE /api/users/alice failed: %d", rec.Code)
	}
	if _, exists := coreUsers["alice"]; exists {
		t.Fatal("expected alice removed from core")
	}

	// Bot start fails without token
	req = httptest.NewRequest(http.MethodPost, "/api/bot/start", nil)
	req.Header.Set("Authorization", "panel-secret")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 starting bot without token, got %d", rec.Code)
	}
}

func TestPrivacyModeRedactsStreamTargets(t *testing.T) {
	fakeCore := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/dump/streams" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"streams": []map[string]any{
					{"auth": "alice", "state": "ACTIVE", "req_addr": "secret.example.com:443", "hooked_req_addr": "1.2.3.4:443"},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer fakeCore.Close()

	store, err := OpenStore(filepath.Join(t.TempDir(), "panel.json"))
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	srv := &Server{store: store, core: NewCoreClient(fakeCore.URL, ""), webDir: filepath.Join("..", "web")}
	handler := srv.routes()

	// Default privacy_mode is true -> target must be redacted.
	req := httptest.NewRequest(http.MethodGet, "/api/dump/streams", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if bytes.Contains(rec.Body.Bytes(), []byte("secret.example.com")) {
		t.Fatalf("expected req_addr to be redacted by default, got %s", rec.Body.String())
	}

	// Disable privacy_mode -> target becomes visible.
	req = httptest.NewRequest(http.MethodPut, "/api/settings", bytes.NewBufferString(`{"privacy_mode":false}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT /api/settings failed: %d", rec.Code)
	}
	req = httptest.NewRequest(http.MethodGet, "/api/dump/streams", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if !bytes.Contains(rec.Body.Bytes(), []byte("secret.example.com")) {
		t.Fatalf("expected req_addr when privacy_mode=false, got %s", rec.Body.String())
	}
}

func TestBotCommandsAndFailClosedAdmin(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "panel.json"))
	if err != nil {
		t.Fatalf("OpenStore failed: %v", err)
	}
	// Empty admin list must deny everyone.
	bot := NewBotManager(store, NewCoreClient("http://127.0.0.1:1", ""), func(u UserRecord) string {
		return buildAetheriaLink(u, "vpn.example.com", "3478", "cdn.example.com", "deadbeef")
	})
	if bot.isAdmin(12345) {
		t.Fatal("expected fail-closed admin check when admin_ids is empty")
	}
	if _, err := store.UpdateBotConfig("tok", false, []int64{12345}, nil); err != nil {
		t.Fatalf("UpdateBotConfig failed: %v", err)
	}
	if !bot.isAdmin(12345) || bot.isAdmin(99999) {
		t.Fatal("unexpected admin authorization result")
	}

	reply := bot.processCommand(t.Context(), "/add bob secretpw")
	if !bytes.Contains([]byte(reply), []byte("aetheria://bob:secretpw@vpn.example.com:3478/")) {
		t.Fatalf("expected share URI in /add reply, got: %s", reply)
	}
	if got := bot.processCommand(t.Context(), "/privacy off"); !bytes.Contains([]byte(got), []byte("false")) {
		t.Fatalf("expected privacy mode off, got: %s", got)
	}
	if store.GetSettings().PrivacyMode {
		t.Fatal("expected privacy mode persisted as false")
	}
	if got := bot.processCommand(t.Context(), "/del bob"); !bytes.Contains([]byte(got), []byte("deleted bob")) {
		t.Fatalf("expected bob deleted, got: %s", got)
	}
}
