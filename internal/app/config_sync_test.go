package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadConfigOverlaysLocalFile(t *testing.T) {
	saved := cfg
	t.Cleanup(func() { cfg = saved })

	dir := t.TempDir()
	basePath := filepath.Join(dir, "config.json")
	localPath := filepath.Join(dir, "config.local.json")

	baseJSON := `{
  "port": 8084,
  "host": "127.0.0.1",
  "default_model": "gemini-4-helium",
  "log_requests": true,
  "retry_attempts": 5,
  "db_path": "/shared/gemini.db",
  "admin_token": "shared-tok"
}`
	localJSON := `{
  "port": 8083,
  "db_path": "/host-local/gemini.db",
  "cookie_file": "/host-local/session"
}`
	if err := os.WriteFile(basePath, []byte(baseJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(localPath, []byte(localJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := loadConfig(basePath); err != nil {
		t.Fatalf("loadConfig failed: %v", err)
	}
	if cfg.Port != 8083 {
		t.Fatalf("port=%d, want 8083 from config.local.json", cfg.Port)
	}
	if cfg.DBPath != "/host-local/gemini.db" {
		t.Fatalf("db_path=%q, want local override", cfg.DBPath)
	}
	if cfg.CookieFile != "/host-local/session" {
		t.Fatalf("cookie_file=%q, want local override", cfg.CookieFile)
	}
	if cfg.DefaultModel != "gemini-4-helium" {
		t.Fatalf("default_model=%q, want shared value from config.json", cfg.DefaultModel)
	}
	if cfg.RetryAttempts != 5 {
		t.Fatalf("retry_attempts=%d, want 5 from config.json", cfg.RetryAttempts)
	}
	if cfg.AdminToken != "shared-tok" {
		t.Fatalf("admin_token=%q, want shared value from config.json", cfg.AdminToken)
	}
}

func TestExtractAndMergeSharedConfigPreservesHostFieldsAndRedactsAuth(t *testing.T) {
	local := map[string]any{
		"port":              float64(8084),
		"host":              "127.0.0.1",
		"db_path":           "/andy/gemini.db",
		"cookie_file":       "",
		"default_model":     "gemini-4-helium",
		"log_requests":      true,
		"strict_model":      true,
		"admin_token":       "new-shared-token",
		"admin_totp_secret": "JBSWY3DPEHPK3PXP",
		"account_routing": map[string]any{
			"mode":               "legacy",
			"verified_discovery": true,
			"accounts":           map[string]any{"2": "paid"},
		},
	}
	remote := map[string]any{
		"port":          float64(8083),
		"host":          "127.0.0.1",
		"db_path":       "/ai-mac/gemini.db",
		"cookie_file":   "/ai-mac/google.session",
		"default_model": "gemini-4-hydrogen",
		"log_requests":  false,
		"admin_token":   "old-remote-token",
		"account_routing": map[string]any{
			"mode":               "legacy",
			"verified_discovery": true,
			"accounts":           map[string]any{"1": "free"},
		},
	}

	// Without --include-auth: auth and host-specific keys stay untouched on remote.
	merged, changes := mergeSharedConfigMap(remote, local, false)
	if merged["port"] != float64(8083) {
		t.Fatalf("port overwritten: %v", merged["port"])
	}
	if merged["db_path"] != "/ai-mac/gemini.db" {
		t.Fatalf("db_path overwritten: %v", merged["db_path"])
	}
	if merged["cookie_file"] != "/ai-mac/google.session" {
		t.Fatalf("cookie_file overwritten: %v", merged["cookie_file"])
	}
	if merged["admin_token"] != "old-remote-token" {
		t.Fatalf("admin_token overwritten without includeAuth: %v", merged["admin_token"])
	}
	if _, hasTOTP := merged["admin_totp_secret"]; hasTOTP {
		t.Fatalf("admin_totp_secret copied without includeAuth")
	}
	if merged["default_model"] != "gemini-4-helium" || merged["log_requests"] != true || merged["strict_model"] != true {
		t.Fatalf("shared keys not merged: %+v", merged)
	}
	ar := merged["account_routing"].(map[string]any)
	accts := ar["accounts"].(map[string]any)
	if accts["1"] != "free" || accts["2"] != nil {
		t.Fatalf("remote account_routing.accounts clobbered: %+v", accts)
	}
	if len(changes) != 3 {
		t.Fatalf("expected 3 changes (default_model, log_requests, strict_model), got %d: %v", len(changes), changes)
	}

	// With --include-auth: auth keys sync and diff output redacts raw secrets.
	mergedAuth, authChanges := mergeSharedConfigMap(remote, local, true)
	if mergedAuth["admin_token"] != "new-shared-token" {
		t.Fatalf("admin_token not synced: %v", mergedAuth["admin_token"])
	}
	if mergedAuth["admin_totp_secret"] != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("admin_totp_secret not synced: %v", mergedAuth["admin_totp_secret"])
	}
	joined := strings.Join(authChanges, "\n")
	if strings.Contains(joined, "new-shared-token") || strings.Contains(joined, "old-remote-token") || strings.Contains(joined, "JBSWY3DPEHPK3PXP") {
		t.Fatalf("auth secret leaked in diff output:\n%s", joined)
	}
	if !strings.Contains(joined, "<redacted>") {
		t.Fatalf("expected <redacted> marker in auth diff:\n%s", joined)
	}
}
