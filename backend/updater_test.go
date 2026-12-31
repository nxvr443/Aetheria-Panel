package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestIsNewerVersion(t *testing.T) {
	cases := []struct {
		latest, current string
		want            bool
	}{
		{"v0.2.1", "v0.2.0", true},
		{"v0.3.0", "v0.2.9", true},
		{"v1.0.0", "v0.9.9", true},
		{"v0.2.0", "v0.2.0", false},
		{"v0.1.9", "v0.2.0", false},
		{"0.2.1", "v0.2.0", true},
	}
	for _, tc := range cases {
		if got := isNewerVersion(tc.latest, tc.current); got != tc.want {
			t.Errorf("isNewerVersion(%q, %q) = %v, want %v", tc.latest, tc.current, got, tc.want)
		}
	}
}

func TestUpdaterCheckAndDownloadVerify(t *testing.T) {
	payload := []byte("fake-panel-binary-v9.9.9")
	sum := sha256.Sum256(payload)
	goodSHA := hex.EncodeToString(sum[:]) + "  " + expectedAssetName() + "\n"
	badSHA := "0000000000000000000000000000000000000000000000000000000000000000  " + expectedAssetName() + "\n"

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/latest":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"tag_name": "v9.9.9",
				"html_url": srv.URL + "/release",
				"assets": []map[string]string{
					{"name": expectedAssetName(), "browser_download_url": srv.URL + "/bin"},
					{"name": expectedAssetName() + ".sha256", "browser_download_url": srv.URL + "/sha-good"},
				},
			})
		case "/bin":
			_, _ = w.Write(payload)
		case "/sha-good":
			_, _ = w.Write([]byte(goodSHA))
		case "/sha-bad":
			_, _ = w.Write([]byte(badSHA))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	u := NewUpdater()
	u.releaseURL = srv.URL + "/latest"

	st := u.Check(t.Context(), true)
	if !st.UpdateAvailable || st.LatestVersion != "v9.9.9" || st.AssetURL == "" || st.SHA256URL == "" {
		t.Fatalf("unexpected update status: %+v", st)
	}

	dest := filepath.Join(t.TempDir(), "aetheria-panel")
	if err := u.downloadAndVerify(t.Context(), srv.URL+"/bin", srv.URL+"/sha-bad", dest); err == nil {
		t.Fatal("expected sha256 mismatch error")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatal("expected bad binary not to be written")
	}

	if err := u.downloadAndVerify(t.Context(), srv.URL+"/bin", srv.URL+"/sha-good", dest); err != nil {
		t.Fatalf("expected valid download, got: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil || string(got) != string(payload) {
		t.Fatalf("unexpected binary contents: %q err=%v", got, err)
	}
}
