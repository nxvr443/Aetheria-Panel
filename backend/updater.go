package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// panelVersion is set at build time via -ldflags "-X main.panelVersion=vX.Y.Z".
var panelVersion = "v0.2.0"

const (
	panelLatestReleaseURL = "https://api.github.com/repos/nxvr443/Aetheria-Panel/releases/latest"
	updateCacheTTL        = 15 * time.Minute
	maxUpdateBinaryBytes  = 64 << 20 // 64 MiB
)

type UpdateStatus struct {
	CurrentVersion  string `json:"current_version"`
	LatestVersion   string `json:"latest_version,omitempty"`
	UpdateAvailable bool   `json:"update_available"`
	ReleaseURL      string `json:"release_url,omitempty"`
	AssetName       string `json:"asset_name,omitempty"`
	AssetURL        string `json:"asset_url,omitempty"`
	SHA256URL       string `json:"sha256_url,omitempty"`
	CheckedAt       string `json:"checked_at,omitempty"`
	Error           string `json:"error,omitempty"`
}

type githubRelease struct {
	TagName string `json:"tag_name"`
	HTMLURL string `json:"html_url"`
	Assets  []struct {
		Name               string `json:"name"`
		BrowserDownloadURL string `json:"browser_download_url"`
	} `json:"assets"`
}

type Updater struct {
	mu          sync.Mutex
	cached      UpdateStatus
	lastChecked time.Time
	httpClient  *http.Client
	releaseURL  string
}

func NewUpdater() *Updater {
	return &Updater{
		httpClient: &http.Client{Timeout: 30 * time.Second},
		releaseURL: panelLatestReleaseURL,
	}
}

func expectedAssetName() string {
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	return fmt.Sprintf("aetheria-panel-%s-%s%s", runtime.GOOS, runtime.GOARCH, ext)
}

func parseSemver(v string) ([3]int, bool) {
	v = strings.TrimSpace(strings.TrimPrefix(v, "v"))
	if idx := strings.IndexAny(v, "-+"); idx >= 0 {
		v = v[:idx]
	}
	parts := strings.Split(v, ".")
	if len(parts) < 2 || len(parts) > 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

func isNewerVersion(latest, current string) bool {
	lv, lok := parseSemver(latest)
	cv, cok := parseSemver(current)
	if !lok || !cok {
		return latest != "" && current != "" && latest != current
	}
	for i := 0; i < 3; i++ {
		if lv[i] != cv[i] {
			return lv[i] > cv[i]
		}
	}
	return false
}

func (u *Updater) Check(ctx context.Context, force bool) UpdateStatus {
	u.mu.Lock()
	if !force && !u.lastChecked.IsZero() && time.Since(u.lastChecked) < updateCacheTTL {
		st := u.cached
		u.mu.Unlock()
		return st
	}
	u.mu.Unlock()

	status := UpdateStatus{
		CurrentVersion: panelVersion,
		CheckedAt:      time.Now().UTC().Format(time.RFC3339),
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.releaseURL, nil)
	if err != nil {
		status.Error = err.Error()
		return status
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "Aetheria-Panel/"+panelVersion)

	resp, err := u.httpClient.Do(req)
	if err != nil {
		status.Error = err.Error()
		return status
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		status.Error = fmt.Sprintf("github api returned HTTP %d", resp.StatusCode)
		return status
	}

	var rel githubRelease
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&rel); err != nil {
		status.Error = err.Error()
		return status
	}

	wantAsset := expectedAssetName()
	wantSHA := wantAsset + ".sha256"

	status.LatestVersion = strings.TrimSpace(rel.TagName)
	status.ReleaseURL = rel.HTMLURL
	status.AssetName = wantAsset
	status.UpdateAvailable = isNewerVersion(status.LatestVersion, panelVersion)
	for _, a := range rel.Assets {
		if a.Name == wantAsset {
			status.AssetURL = a.BrowserDownloadURL
		} else if a.Name == wantSHA {
			status.SHA256URL = a.BrowserDownloadURL
		}
	}

	u.mu.Lock()
	u.cached = status
	u.lastChecked = time.Now()
	u.mu.Unlock()
	return status
}

func parseSHA256Line(content string) (string, error) {
	fields := strings.Fields(strings.TrimSpace(content))
	if len(fields) == 0 {
		return "", errors.New("empty sha256 file")
	}
	sum := strings.ToLower(fields[0])
	if len(sum) != 64 {
		return "", fmt.Errorf("invalid sha256 length: %d", len(sum))
	}
	if _, err := hex.DecodeString(sum); err != nil {
		return "", fmt.Errorf("invalid sha256 hex: %w", err)
	}
	return sum, nil
}

func (u *Updater) downloadAndVerify(ctx context.Context, assetURL, shaURL, destPath string) error {
	shaReq, err := http.NewRequestWithContext(ctx, http.MethodGet, shaURL, nil)
	if err != nil {
		return err
	}
	shaReq.Header.Set("User-Agent", "Aetheria-Panel/"+panelVersion)
	shaResp, err := u.httpClient.Do(shaReq)
	if err != nil {
		return err
	}
	defer shaResp.Body.Close()
	if shaResp.StatusCode != http.StatusOK {
		return fmt.Errorf("sha256 download returned HTTP %d", shaResp.StatusCode)
	}
	shaBody, err := io.ReadAll(io.LimitReader(shaResp.Body, 4096))
	if err != nil {
		return err
	}
	expectedHash, err := parseSHA256Line(string(shaBody))
	if err != nil {
		return err
	}

	binReq, err := http.NewRequestWithContext(ctx, http.MethodGet, assetURL, nil)
	if err != nil {
		return err
	}
	binReq.Header.Set("User-Agent", "Aetheria-Panel/"+panelVersion)
	binResp, err := u.httpClient.Do(binReq)
	if err != nil {
		return err
	}
	defer binResp.Body.Close()
	if binResp.StatusCode != http.StatusOK {
		return fmt.Errorf("binary download returned HTTP %d", binResp.StatusCode)
	}

	tmpPath := destPath + ".new"
	out, err := os.OpenFile(tmpPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	hasher := sha256.New()
	if _, err := io.Copy(io.MultiWriter(out, hasher), io.LimitReader(binResp.Body, maxUpdateBinaryBytes)); err != nil {
		_ = out.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}

	gotHash := hex.EncodeToString(hasher.Sum(nil))
	if !strings.EqualFold(gotHash, expectedHash) {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("sha256 mismatch: expected %s, got %s", expectedHash, gotHash)
	}

	if err := os.Rename(tmpPath, destPath); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return nil
}

func (u *Updater) Apply(ctx context.Context) (UpdateStatus, error) {
	status := u.Check(ctx, true)
	if status.Error != "" {
		return status, errors.New(status.Error)
	}
	if !status.UpdateAvailable {
		return status, nil
	}
	if status.AssetURL == "" || status.SHA256URL == "" {
		return status, fmt.Errorf("release %s is missing %s or its .sha256", status.LatestVersion, status.AssetName)
	}

	exePath, err := os.Executable()
	if err != nil {
		return status, err
	}
	exePath, err = filepath.EvalSymlinks(exePath)
	if err != nil {
		return status, err
	}

	if err := u.downloadAndVerify(ctx, status.AssetURL, status.SHA256URL, exePath); err != nil {
		return status, err
	}
	return status, nil
}
