package app

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestValidateProxyURLAndMasking(t *testing.T) {
	valid := []string{
		"http://127.0.0.1:8080",
		"https://proxy.example.com:8443",
		"socks5://user:pass@10.0.0.1:1080",
		"socks5h://[::1]:1080",
	}
	for _, u := range valid {
		if err := validateProxyURL(u); err != nil {
			t.Errorf("validateProxyURL(%q) unexpected error: %v", u, err)
		}
	}
	invalid := []string{
		"",
		"ftp://1.2.3.4:21",
		"http://",
		"http://bad host:8080",
		"http://1.2.3.4:99999",
		"http://:8080",
		"http://1.2.3.4:0",
		"http://1.2.3.4\n:8080",
		"socks5://1.2.3.4:abc",
	}
	for _, u := range invalid {
		if err := validateProxyURL(u); err == nil {
			t.Errorf("validateProxyURL(%q) expected error, got nil", u)
		}
	}

	masked := maskProxyURL("http://alice:s3cr3t@1.2.3.4:8080")
	if strings.Contains(masked, "s3cr3t") || !strings.Contains(masked, "alice:***@1.2.3.4:8080") {
		t.Fatalf("unexpected maskProxyURL output: %q", masked)
	}
	if !proxyHasCredentials("http://alice:s3cr3t@1.2.3.4:8080") {
		t.Fatal("proxyHasCredentials should be true")
	}
	redacted := redactProxySecrets("dial tcp: proxy http://alice:s3cr3t@1.2.3.4:8080 refused")
	if strings.Contains(redacted, "s3cr3t") || !strings.Contains(redacted, "alice:***@1.2.3.4:8080") {
		t.Fatalf("unexpected redactProxySecrets output: %q", redacted)
	}

	// getStdlibClient must fail closed on invalid proxy URL instead of leaking direct IP.
	c := getStdlibClient("http://bad host:8080")
	req, _ := http.NewRequest("GET", "https://example.com", nil)
	if _, err := c.Do(req); err == nil {
		t.Fatal("expected fail-closed error from getStdlibClient with invalid proxy URL")
	}
}

func TestWeightedProxyIndicesAndSecondaryProxyRespectsFallbackDirect(t *testing.T) {
	pool := []Proxy{
		{ID: 1, Name: "p1", URL: "http://1.1.1.1:8080", Weight: 1},
		{ID: 2, Name: "p2", URL: "http://2.2.2.2:8080", Weight: 3},
	}
	indices := weightedProxyIndices(pool)
	if len(indices) != 4 {
		t.Fatalf("expected 4 weighted slots, got %d (%v)", len(indices), indices)
	}
	var c0, c1 int
	for _, idx := range indices {
		if idx == 0 {
			c0++
		} else if idx == 1 {
			c1++
		}
	}
	if c0 != 1 || c1 != 3 {
		t.Fatalf("unexpected weight distribution: c0=%d c1=%d", c0, c1)
	}

	// Verify resolveSecondaryProxy fails closed when all proxies are disabled and fallback_direct=false.
	oldFallback := rtCfg().FallbackDirect
	rtMu.Lock()
	rtVal.FallbackDirect = false
	rtMu.Unlock()
	t.Cleanup(func() {
		rtMu.Lock()
		rtVal.FallbackDirect = oldFallback
		rtMu.Unlock()
	})
	pid, err := proxyCreate("disabled-sec-test", "http://127.0.0.1:19999", 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = proxyDelete(pid) })
	disabled := false
	if err := proxyUpdate(pid, "", "", &disabled, nil); err != nil {
		t.Fatal(err)
	}
	// If only disabled proxies exist in the pool, resolveSecondaryProxy must not silently return direct.
	if len(listProxies()) == 1 {
		if _, _, err := resolveSecondaryProxy(pid); err == nil {
			t.Fatal("expected resolveSecondaryProxy to fail closed when all proxies disabled and fallback_direct=false")
		}
	}
}

func TestAdminProxiesMaskCredentialsAndBulkImport(t *testing.T) {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/admin/api/proxies/bulk",
		strings.NewReader(`{"lines":"bulk-a|http://u1:supersecret@10.0.0.1:8080|2\nhttp://bad url\n"}`))
	handleAdminProxiesBulk(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("bulk status=%d body=%s", rec.Code, rec.Body.String())
	}
	var bulkResp struct {
		Created int      `json:"created"`
		Errors  []string `json:"errors"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &bulkResp); err != nil {
		t.Fatal(err)
	}
	if bulkResp.Created != 1 || len(bulkResp.Errors) != 1 {
		t.Fatalf("unexpected bulk response: %+v", bulkResp)
	}
	// Clean up created proxy and verify GET masks credentials.
	for _, p := range listProxies() {
		if p.Name == "bulk-a" {
			t.Cleanup(func() { _ = proxyDelete(p.ID) })
		}
	}
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/admin/api/proxies", nil)
	handleAdminProxies(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("list proxies status=%d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "supersecret") {
		t.Fatalf("GET /admin/api/proxies leaked plaintext proxy password: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"has_credentials":true`) {
		t.Fatalf("expected has_credentials:true in proxy list: %s", rec.Body.String())
	}
}

func TestCookieKeyStableAcrossTSRotationAndDeleteCleanup(t *testing.T) {
	c1 := "SAPISID=abc123; __Secure-1PSID=psidXYZ; __Secure-1PSIDTS=ts-old-1; __Secure-1PSIDCC=cc-1"
	c2 := "SAPISID=abc123; __Secure-1PSID=psidXYZ; __Secure-1PSIDTS=ts-new-2; __Secure-1PSIDCC=cc-2"
	if cookieKey(c1) != cookieKey(c2) {
		t.Fatalf("cookieKey changed on TS/CC rotation: %q vs %q", cookieKey(c1), cookieKey(c2))
	}

	id := addTestAccount(t, "delete-cleanup")
	markAccountBlocked(id, string(appPageBlockSuspended), "suspended", 10*time.Minute)
	recordCheckDead(id, "expired")
	downgradeMu.Lock()
	downgradeUntil[downgradeKey{id, "4 Carbon"}] = time.Now().Add(10 * time.Minute)
	downgradeMu.Unlock()

	if err := accountDelete(id); err != nil {
		t.Fatal(err)
	}
	if _, blocked := accountBlockInfo(id); blocked {
		t.Fatal("accountDelete did not clear accountBlocked")
	}
	if len(accountCoolingModels(id)) != 0 {
		t.Fatal("accountDelete did not clear downgradeUntil")
	}
}

func TestTOTPReplayAndAuthBypassAndLogoutCSRF(t *testing.T) {
	resetTOTPReplayState()
	secret := generateTOTPSecret()
	now := time.Now()
	code, err := totpCode(secret, now)
	if err != nil {
		t.Fatal(err)
	}
	if !verifyTOTP(secret, code, now) {
		t.Fatal("first TOTP verification failed")
	}
	if verifyTOTP(secret, code, now.Add(5*time.Second)) {
		t.Fatal("replayed TOTP code was accepted")
	}

	// Bearer token must NOT bypass TOTP when AdminTOTPSecret is configured.
	oldToken, oldTOTP := cfg.AdminToken, cfg.AdminTOTPSecret
	cfg.AdminToken, cfg.AdminTOTPSecret = "tok-123", secret
	t.Cleanup(func() { cfg.AdminToken, cfg.AdminTOTPSecret = oldToken, oldTOTP })
	req := httptest.NewRequest(http.MethodGet, "/admin/api/stats", nil)
	req.Header.Set("Authorization", "Bearer tok-123")
	if authOK(req) {
		t.Fatal("Bearer admin_token bypassed TOTP 2FA")
	}

	// Logout must reject GET and cross-origin cookie POST.
	rec := httptest.NewRecorder()
	handleAdminLogout(rec, httptest.NewRequest(http.MethodGet, "/admin/api/logout", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("GET logout status=%d, want 405", rec.Code)
	}
	sess := newSessionToken()
	createSession(sess, time.Minute)
	t.Cleanup(func() { deleteSession(sess) })
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8083/admin/api/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sess})
	req.Header.Set("Origin", "https://evil.example")
	handleAdminLogout(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin POST logout status=%d, want 403", rec.Code)
	}
}

func TestAdminCORSStrippedAndOpenLoopbackCSRF(t *testing.T) {
	oldToken, oldTOTP := cfg.AdminToken, cfg.AdminTOTPSecret
	cfg.AdminToken, cfg.AdminTOTPSecret = "", ""
	t.Cleanup(func() { cfg.AdminToken, cfg.AdminTOTPSecret = oldToken, oldTOTP })

	h := requireAuth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})

	// Same-origin loopback GET succeeds and must NOT emit wildcard CORS header.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8083/admin/api/stats", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	h(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("loopback GET status=%d, want 200", rec.Code)
	}
	if acao := rec.Header().Get("Access-Control-Allow-Origin"); acao != "" {
		t.Fatalf("admin endpoint emitted Access-Control-Allow-Origin=%q", acao)
	}

	// Cross-origin POST in open-loopback mode must be blocked (CSRF).
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8083/admin/api/proxies", strings.NewReader(`{}`))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Origin", "https://evil.example")
	h(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin open-loopback POST status=%d, want 403", rec.Code)
	}

	// Sec-Fetch-Site: cross-site without Origin must also be blocked.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8083/admin/api/proxies", strings.NewReader(`{}`))
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("Sec-Fetch-Site", "cross-site")
	h(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("Sec-Fetch-Site cross-site POST status=%d, want 403", rec.Code)
	}

	// handleAdminLogin must reject when no admin auth is configured.
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8083/admin/api/login", strings.NewReader(`{}`))
	req.RemoteAddr = "127.0.0.1:54321"
	handleAdminLogin(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("open-loopback login status=%d, want 403", rec.Code)
	}
}

func TestMediaFetchSSRFValidation(t *testing.T) {
	blockedURLs := []string{
		"http://127.0.0.1:8083/admin/api/cookies",
		"http://localhost:8083/admin/api/cookies",
		"http://[::1]:8083/admin/api/cookies",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/internal",
		"http://192.168.1.1/router",
		"http://100.64.0.1/tailscale",
		"http://service.local/secret",
		"http://metadata.internal/secret",
		"file:///etc/passwd",
		"ftp://example.com/img.png",
	}
	for _, u := range blockedURLs {
		if _, err := validateMediaFetchURL(u); err == nil {
			t.Errorf("validateMediaFetchURL(%q) unexpectedly succeeded", u)
		}
	}
	if _, err := validateMediaFetchURL("https://example.com/photo.png"); err != nil {
		t.Errorf("validateMediaFetchURL(public https) failed: %v", err)
	}
	if !isBlockedMediaIP(net.ParseIP("100.100.100.100")) {
		t.Error("expected CGNAT IP 100.100.100.100 to be blocked")
	}
	if isBlockedMediaIP(net.ParseIP("8.8.8.8")) {
		t.Error("expected public IP 8.8.8.8 to be allowed")
	}
}

func TestSessionTokenHashedInSQLite(t *testing.T) {
	raw := newSessionToken()
	createSession(raw, time.Minute)
	t.Cleanup(func() { deleteSession(raw) })

	if !validSession(raw) {
		t.Fatal("validSession returned false for freshly created session")
	}
	var rawCount int
	if err := getDB().QueryRow(`SELECT COUNT(*) FROM sessions WHERE token=?`, raw).Scan(&rawCount); err != nil {
		t.Fatal(err)
	}
	if rawCount != 0 {
		t.Fatal("raw plaintext session token was stored in SQLite")
	}
	var hashedCount int
	if err := getDB().QueryRow(`SELECT COUNT(*) FROM sessions WHERE token=?`, hashSessionToken(raw)).Scan(&hashedCount); err != nil {
		t.Fatal(err)
	}
	if hashedCount != 1 {
		t.Fatalf("expected 1 hashed session row, got %d", hashedCount)
	}
	deleteSession(raw)
	if validSession(raw) {
		t.Fatal("session still valid after deleteSession")
	}
}

func TestAPIKeyCORSPreflightOptionsAllowed(t *testing.T) {
	oldKey := getAPIKey()
	apiKeyRuntime.Store("secret-api-key")
	t.Cleanup(func() { apiKeyRuntime.Store(oldKey) })

	next := func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("OPTIONS preflight should not invoke protected handler")
	}
	for name, mw := range map[string]func(http.HandlerFunc) http.HandlerFunc{
		"openai":    requireAPIKey,
		"anthropic": requireAPIKeyAnthropic,
	} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodOptions, "/v1/messages", nil)
		req.Header.Set("Origin", "https://app.example.com")
		mw(next)(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Errorf("%s OPTIONS preflight status=%d, want 204", name, rec.Code)
		}
	}
}

func TestMergeAccountSetCookiePreservesConcurrentRotation(t *testing.T) {
	id := addTestAccount(t, "merge-cookie-race")
	initial := "__Secure-1PSID=sid1; __Secure-1PSIDTS=ts-old; __Secure-1PSIDCC=cc-old; NID=nid1"
	if _, err := getDB().Exec(`UPDATE accounts SET cookie=? WHERE id=?`, initial, id); err != nil {
		t.Fatal(err)
	}
	// Simulate background rotate refreshing 1PSIDTS to ts-new.
	merged1 := mergeAccountSetCookie(id, []string{"__Secure-1PSIDTS=ts-new; Path=/"})
	if !strings.Contains(merged1, "__Secure-1PSIDTS=ts-new") {
		t.Fatalf("first merge failed: merged=%q", merged1)
	}
	// Simulate an in-flight request finishing with only a new 1PSIDCC (stale snapshot would have had ts-old).
	merged2 := mergeAccountSetCookie(id, []string{"__Secure-1PSIDCC=cc-new; Path=/"})
	if !strings.Contains(merged2, "__Secure-1PSIDTS=ts-new") || !strings.Contains(merged2, "__Secure-1PSIDCC=cc-new") {
		t.Fatalf("concurrent rotation lost: %q", merged2)
	}
}

func TestProxySecretRedactionAndMaskNoTrailingSlash(t *testing.T) {
	got := redactProxySecrets("dial failed via http://user:p@ss@1.2.3.4:8080/path")
	if strings.Contains(got, "p@ss") {
		t.Fatalf("password with @ leaked: %q", got)
	}
	masked := maskProxyURL("http://user:p@ss@1.2.3.4:8080")
	if masked != "http://user:***@1.2.3.4:8080" {
		t.Fatalf("maskProxyURL=%q, want http://user:***@1.2.3.4:8080", masked)
	}
}
