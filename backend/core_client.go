package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// CoreHealth mirrors the JSON payload returned by Aetheria core GET /health.
type CoreHealth struct {
	Status    string `json:"status"`
	Version   string `json:"version,omitempty"`
	Obfs      string `json:"obfs,omitempty"`
	Strict    bool   `json:"strict"`
	UptimeSec int64  `json:"uptime_sec"`
}

// CoreClient communicates with an Aetheria node's HTTP/JSON control API.
type CoreClient struct {
	baseURL    string
	secret     string
	httpClient *http.Client

	mu          sync.RWMutex
	connected   bool
	lastUptime  int64
	lastHealth  CoreHealth
	syncedCount int
}

func NewCoreClient(baseURL, secret string) *CoreClient {
	return &CoreClient{
		baseURL: strings.TrimRight(baseURL, "/"),
		secret:  secret,
		httpClient: &http.Client{
			Timeout: 5 * time.Second,
		},
	}
}

func (c *CoreClient) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	if c.secret != "" {
		req.Header.Set("Authorization", c.secret)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func (c *CoreClient) Health(ctx context.Context) (CoreHealth, error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/health", nil)
	if err != nil {
		return CoreHealth{}, err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return CoreHealth{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return CoreHealth{}, fmt.Errorf("core /health returned %d", resp.StatusCode)
	}
	var h CoreHealth
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return CoreHealth{}, err
	}
	return h, nil
}

func (c *CoreClient) UpsertUser(ctx context.Context, id, password string) error {
	payload, err := json.Marshal(map[string]string{
		"id":       id,
		"password": password,
	})
	if err != nil {
		return err
	}
	req, err := c.newRequest(ctx, http.MethodPost, "/users", bytes.NewReader(payload))
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("core POST /users returned %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (c *CoreClient) DeleteUser(ctx context.Context, id string) error {
	req, err := c.newRequest(ctx, http.MethodDelete, "/users/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("core DELETE /users returned %d: %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	return nil
}

func (c *CoreClient) Proxy(w http.ResponseWriter, r *http.Request, method, corePath string) {
	var body io.Reader
	if r.Body != nil && method != http.MethodGet && method != http.MethodHead {
		body = r.Body
	}
	req, err := c.newRequest(r.Context(), method, corePath, body)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, err.Error())
		return
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		writeJSONError(w, http.StatusBadGateway, "core unreachable: "+err.Error())
		return
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (c *CoreClient) Status() (connected bool, health CoreHealth, syncedCount int) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.connected, c.lastHealth, c.syncedCount
}

// SyncAllUsers pushes all enabled users from store to the Aetheria core.
func (c *CoreClient) SyncAllUsers(ctx context.Context, store *Store) (int, error) {
	users := store.EnabledUsers()
	synced := 0
	for _, u := range users {
		if err := c.UpsertUser(ctx, u.ID, u.Password); err != nil {
			return synced, err
		}
		synced++
	}
	c.mu.Lock()
	c.syncedCount = synced
	c.mu.Unlock()
	return synced, nil
}

// RunSyncLoop monitors core /health and re-pushes users automatically whenever
// the core comes online or restarts (uptime_sec drops).
func (c *CoreClient) RunSyncLoop(ctx context.Context, store *Store, interval time.Duration) {
	check := func() {
		h, err := c.Health(ctx)
		if err != nil {
			c.mu.Lock()
			c.connected = false
			c.mu.Unlock()
			return
		}

		c.mu.Lock()
		needsSync := !c.connected || h.UptimeSec < c.lastUptime
		c.connected = true
		c.lastUptime = h.UptimeSec
		c.lastHealth = h
		c.mu.Unlock()

		if needsSync {
			n, syncErr := c.SyncAllUsers(ctx, store)
			if syncErr != nil {
				log.Printf("core sync failed after %d user(s): %v", n, syncErr)
				return
			}
			log.Printf("core connected (%s, obfs=%s); synced %d user(s)", h.Version, h.Obfs, n)
		}
	}

	check()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check()
		}
	}
}
