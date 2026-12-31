package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

type Server struct {
	store      *Store
	core       *CoreClient
	bot        *BotManager
	updater    *Updater
	panelToken string
	webDir     string
	publicHost string
	publicPort string
	sni        string
	pinSHA256  string
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeJSONError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.panelToken != "" {
			got := r.Header.Get("Authorization")
			if subtle.ConstantTimeCompare([]byte(got), []byte(s.panelToken)) != 1 {
				writeJSONError(w, http.StatusUnauthorized, "unauthorized")
				return
			}
		}
		next(w, r)
	}
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	connected, h, synced := s.core.Status()
	status := "ok"
	if !connected {
		status = "core_offline"
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":         status,
		"panel_version":  panelVersion,
		"core_connected": connected,
		"synced_users":   synced,
		"privacy_mode":   s.store.GetSettings().PrivacyMode,
		"version":        h.Version,
		"obfs":           h.Obfs,
		"strict":         h.Strict,
		"uptime_sec":     h.UptimeSec,
	})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.store.GetSettings())
	case http.MethodPut:
		var req struct {
			PrivacyMode *bool `json:"privacy_mode"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid json payload")
			return
		}
		updated, err := s.store.UpdateSettings(req.PrivacyMode)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, updated)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleDumpStreams(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !s.store.GetSettings().PrivacyMode {
		s.core.Proxy(w, r, http.MethodGet, "/dump/streams")
		return
	}
	// Privacy mode: strip destination hostnames/IPs before returning stream metadata.
	req, err := s.core.newRequest(r.Context(), http.MethodGet, "/dump/streams", nil)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	resp, err := s.core.httpClient.Do(req)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "core unreachable: "+err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
		return
	}
	var payload struct {
		Streams []map[string]any `json:"streams"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		writeJSONError(w, http.StatusBadGateway, "invalid core streams response")
		return
	}
	for i := range payload.Streams {
		if payload.Streams[i] == nil {
			continue
		}
		payload.Streams[i]["req_addr"] = "[redacted]"
		payload.Streams[i]["hooked_req_addr"] = "[redacted]"
	}
	if payload.Streams == nil {
		payload.Streams = []map[string]any{}
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) syncUserState(ctx context.Context, rec UserRecord) error {
	if IsUserActive(rec, time.Now().Unix()) {
		return s.core.UpsertUser(ctx, rec.ID, rec.Password)
	}
	return s.core.DeleteUser(ctx, rec.ID)
}

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]any{"users": s.store.ListUsers()})
	case http.MethodPost:
		var req struct {
			ID       string `json:"id"`
			Password string `json:"password"`
			Days     int    `json:"days"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid json payload")
			return
		}
		if req.Days < 0 || req.Days > 3650 {
			writeJSONError(w, http.StatusBadRequest, "days must be between 0 and 3650")
			return
		}
		rec, err := s.store.UpsertUser(req.ID, req.Password)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, err.Error())
			return
		}
		if req.Days > 0 {
			exp := time.Now().Add(time.Duration(req.Days) * 24 * time.Hour).Unix()
			updated, _, err := s.store.SetUserExpiresAt(rec.ID, exp)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
			rec = updated
		}
		syncErr := s.syncUserState(r.Context(), rec)
		resp := map[string]any{
			"status":     "ok",
			"id":         rec.ID,
			"enabled":    rec.Enabled,
			"expires_at": rec.ExpiresAt,
			"synced":     syncErr == nil,
		}
		if syncErr != nil {
			resp["sync_error"] = syncErr.Error()
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleUserByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/users/")
	if strings.HasSuffix(rest, "/link") && r.Method == http.MethodGet {
		rawID := strings.TrimSuffix(rest, "/link")
		id, err := url.PathUnescape(rawID)
		if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
			writeJSONError(w, http.StatusBadRequest, "invalid user id")
			return
		}
		u, ok := s.store.GetUser(id)
		if !ok {
			writeJSONError(w, http.StatusNotFound, "user not found")
			return
		}
		link := buildAetheriaLink(u, s.publicHost, s.publicPort, s.sni, s.pinSHA256)
		if link == "" {
			writeJSONError(w, http.StatusBadRequest, "AETHERIA_PUBLIC_HOST is not configured")
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"id": u.ID, "uri": link})
		return
	}
	if strings.HasSuffix(rest, "/extend") && r.Method == http.MethodPost {
		rawID := strings.TrimSuffix(rest, "/extend")
		id, err := url.PathUnescape(rawID)
		if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
			writeJSONError(w, http.StatusBadRequest, "invalid user id")
			return
		}
		var req struct {
			Days int `json:"days"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid json payload")
			return
		}
		if req.Days <= 0 || req.Days > 3650 {
			writeJSONError(w, http.StatusBadRequest, "days must be between 1 and 3650")
			return
		}
		rec, ok, err := s.store.ExtendUser(id, req.Days)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if !ok {
			writeJSONError(w, http.StatusNotFound, "user not found")
			return
		}
		syncErr := s.syncUserState(r.Context(), rec)
		resp := map[string]any{
			"status":     "ok",
			"id":         rec.ID,
			"enabled":    rec.Enabled,
			"expires_at": rec.ExpiresAt,
			"synced":     syncErr == nil,
		}
		if syncErr != nil {
			resp["sync_error"] = syncErr.Error()
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if r.Method == http.MethodPatch {
		id, err := url.PathUnescape(rest)
		if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
			writeJSONError(w, http.StatusBadRequest, "invalid user id")
			return
		}
		var req struct {
			Enabled   *bool  `json:"enabled"`
			ExpiresAt *int64 `json:"expires_at"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid json payload")
			return
		}
		if req.Enabled == nil && req.ExpiresAt == nil {
			writeJSONError(w, http.StatusBadRequest, "nothing to update")
			return
		}
		rec, ok := s.store.GetUser(id)
		if !ok {
			writeJSONError(w, http.StatusNotFound, "user not found")
			return
		}
		if req.Enabled != nil {
			updated, _, err := s.store.SetUserEnabled(id, *req.Enabled)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
			rec = updated
		}
		if req.ExpiresAt != nil {
			if *req.ExpiresAt < 0 {
				writeJSONError(w, http.StatusBadRequest, "expires_at must be >= 0")
				return
			}
			updated, _, err := s.store.SetUserExpiresAt(id, *req.ExpiresAt)
			if err != nil {
				writeJSONError(w, http.StatusInternalServerError, err.Error())
				return
			}
			rec = updated
		}
		syncErr := s.syncUserState(r.Context(), rec)
		resp := map[string]any{
			"status":     "ok",
			"id":         rec.ID,
			"enabled":    rec.Enabled,
			"expires_at": rec.ExpiresAt,
			"synced":     syncErr == nil,
		}
		if syncErr != nil {
			resp["sync_error"] = syncErr.Error()
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}
	if r.Method != http.MethodDelete {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, err := url.PathUnescape(rest)
	if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
		writeJSONError(w, http.StatusBadRequest, "invalid user id")
		return
	}
	deleted, err := s.store.DeleteUser(id)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !deleted {
		writeJSONError(w, http.StatusNotFound, "user not found")
		return
	}
	syncErr := s.core.DeleteUser(r.Context(), id)
	resp := map[string]any{
		"status": "deleted",
		"id":     id,
		"synced": syncErr == nil,
	}
	if syncErr != nil {
		resp["sync_error"] = syncErr.Error()
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) publicBotView() PublicBotConfig {
	cfg := s.store.GetBotConfig()
	running := false
	note := "stopped"
	if s.bot != nil {
		running, note = s.bot.Status()
	} else if cfg.Enabled && cfg.Token == "" {
		note = "missing_token"
	}
	return PublicBotConfig{
		Enabled:    cfg.Enabled,
		HasToken:   cfg.Token != "",
		AdminIDs:   cfg.AdminIDs,
		Running:    running,
		StatusNote: note,
	}
}

func (s *Server) handleBot(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, s.publicBotView())
	case http.MethodPut:
		var req struct {
			Token    *string `json:"token"`
			AdminIDs []int64 `json:"admin_ids"`
			Enabled  *bool   `json:"enabled"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid json payload")
			return
		}
		token := ""
		keepToken := true
		if req.Token != nil {
			token = *req.Token
			keepToken = false
		}
		cfg, err := s.store.UpdateBotConfig(token, keepToken, req.AdminIDs, req.Enabled)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if s.bot != nil && req.Enabled != nil {
			if *req.Enabled {
				if err := s.bot.Start(cfg); err != nil {
					writeJSONError(w, http.StatusBadRequest, err.Error())
					return
				}
			} else {
				s.bot.Stop()
			}
		} else if s.bot != nil && !keepToken && cfg.Enabled {
			_ = s.bot.Start(cfg)
		}
		writeJSON(w, http.StatusOK, s.publicBotView())
	default:
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
	}
}

func (s *Server) handleBotToggle(enabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
			return
		}
		if enabled && s.store.GetBotConfig().Token == "" {
			writeJSONError(w, http.StatusBadRequest, "configure bot token before starting")
			return
		}
		cfg, err := s.store.UpdateBotConfig("", true, nil, &enabled)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, err.Error())
			return
		}
		if s.bot != nil {
			if enabled {
				if err := s.bot.Start(cfg); err != nil {
					writeJSONError(w, http.StatusBadRequest, err.Error())
					return
				}
			} else {
				s.bot.Stop()
			}
		}
		writeJSON(w, http.StatusOK, s.publicBotView())
	}
}

func (s *Server) handleUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.updater == nil {
		s.updater = NewUpdater()
	}
	force := r.URL.Query().Get("force") == "1" || r.URL.Query().Get("force") == "true"
	writeJSON(w, http.StatusOK, s.updater.Check(r.Context(), force))
}

func (s *Server) handleUpdateApply(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if s.updater == nil {
		s.updater = NewUpdater()
	}
	st, err := s.updater.Apply(r.Context())
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	if !st.UpdateAvailable {
		writeJSON(w, http.StatusOK, map[string]any{"status": "up_to_date", "version": st.CurrentVersion})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"status":  "updated",
		"version": st.LatestVersion,
		"restart": true,
	})
	go func() {
		time.Sleep(1 * time.Second)
		os.Exit(0)
	}()
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("/api/health", s.requireAuth(s.handleHealth))
	mux.HandleFunc("/api/update", s.requireAuth(s.handleUpdate))
	mux.HandleFunc("/api/update/apply", s.requireAuth(s.handleUpdateApply))
	mux.HandleFunc("/api/settings", s.requireAuth(s.handleSettings))
	mux.HandleFunc("/api/users", s.requireAuth(s.handleUsers))
	mux.HandleFunc("/api/users/", s.requireAuth(s.handleUserByID))
	mux.HandleFunc("/api/bot", s.requireAuth(s.handleBot))
	mux.HandleFunc("/api/bot/start", s.requireAuth(s.handleBotToggle(true)))
	mux.HandleFunc("/api/bot/stop", s.requireAuth(s.handleBotToggle(false)))

	mux.HandleFunc("/api/traffic", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		s.core.Proxy(w, r, http.MethodGet, "/traffic")
	}))
	mux.HandleFunc("/api/traffic/history", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		path := "/traffic/history"
		if r.URL.RawQuery != "" {
			path += "?" + r.URL.RawQuery
		}
		s.core.Proxy(w, r, http.MethodGet, path)
	}))
	mux.HandleFunc("/api/online", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		s.core.Proxy(w, r, http.MethodGet, "/online")
	}))
	mux.HandleFunc("/api/dump/streams", s.requireAuth(s.handleDumpStreams))
	mux.HandleFunc("/api/kick", s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		s.core.Proxy(w, r, http.MethodPost, "/kick")
	}))

	// Serve standalone Web UI from ../web
	fs := http.FileServer(http.Dir(s.webDir))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.ServeFile(w, r, filepath.Join(s.webDir, "index.html"))
			return
		}
		fs.ServeHTTP(w, r)
	})

	return mux
}

func main() {
	listenAddr := envOrDefault("PANEL_LISTEN", "127.0.0.1:8080")
	coreURL := envOrDefault("AETHERIA_CORE_URL", "http://127.0.0.1:9999")
	coreSecret := strings.TrimSpace(os.Getenv("AETHERIA_API_SECRET"))
	panelToken := strings.TrimSpace(os.Getenv("PANEL_TOKEN"))
	dataFile := envOrDefault("PANEL_DATA_FILE", filepath.Join("data", "panel.json"))
	webDir := envOrDefault("PANEL_WEB_DIR", filepath.Join("..", "web"))

	publicHost := strings.TrimSpace(os.Getenv("AETHERIA_PUBLIC_HOST"))
	publicPort := envOrDefault("AETHERIA_PUBLIC_PORT", "3478")
	sni := strings.TrimSpace(os.Getenv("AETHERIA_SNI"))
	pinSHA256 := strings.TrimSpace(os.Getenv("AETHERIA_PIN_SHA256"))

	store, err := OpenStore(dataFile)
	if err != nil {
		log.Fatalf("failed to open store: %v", err)
	}

	core := NewCoreClient(coreURL, coreSecret)
	botMgr := NewBotManager(store, core, func(u UserRecord) string {
		return buildAetheriaLink(u, publicHost, publicPort, sni, pinSHA256)
	})
	srv := &Server{
		store:      store,
		core:       core,
		bot:        botMgr,
		updater:    NewUpdater(),
		panelToken: panelToken,
		webDir:     webDir,
		publicHost: publicHost,
		publicPort: publicPort,
		sni:        sni,
		pinSHA256:  pinSHA256,
	}

	if botCfg := store.GetBotConfig(); botCfg.Enabled && botCfg.Token != "" {
		if err := botMgr.Start(botCfg); err != nil {
			log.Printf("telegram bot failed to auto-start: %v", err)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	defer botMgr.Stop()

	go core.RunSyncLoop(ctx, store, 3*time.Second)

	httpServer := &http.Server{
		Addr:              listenAddr,
		Handler:           srv.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	go func() {
		log.Printf("Aetheria-Panel listening on http://%s (core=%s)", listenAddr, coreURL)
		if err := httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("http server failed: %v", err)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
}
