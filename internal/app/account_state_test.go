package app

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestAppPageRedirectClassification(t *testing.T) {
	cookieWithOSID := "SID=a; OSID=o; SAPISID=b"
	cases := []struct {
		name           string
		status         int
		loc            string
		cookie         string
		wantKind       appPageBlockKind
		wantBlamesCk   bool
		wantBlamesExit bool
		wantMissingOS  bool
	}{
		{
			name:           "suspended account redirect",
			status:         302,
			loc:            "https://accounts.google.com/v3/signin/disabled/explanation?foo=1",
			cookie:         cookieWithOSID,
			wantKind:       appPageBlockSuspended,
			wantBlamesCk:   true,
			wantBlamesExit: false,
		},
		{
			name:           "support disabled account help",
			status:         302,
			loc:            "https://support.google.com/accounts/answer/40695",
			cookie:         cookieWithOSID,
			wantKind:       appPageBlockSuspended,
			wantBlamesCk:   true,
			wantBlamesExit: false,
		},
		{
			name:           "consent wall",
			status:         302,
			loc:            "https://consent.google.com/m?continue=https://gemini.google.com/app",
			cookie:         cookieWithOSID,
			wantKind:       appPageBlockConsent,
			wantBlamesCk:   true,
			wantBlamesExit: false,
		},
		{
			name:           "region or workspace unavailable",
			status:         302,
			loc:            "https://gemini.google.com/unavailable",
			cookie:         cookieWithOSID,
			wantKind:       appPageBlockUnavailable,
			wantBlamesCk:   true,
			wantBlamesExit: false,
		},
		{
			name:           "sorry exit block",
			status:         302,
			loc:            "https://www.google.com/sorry/index?continue=https://gemini.google.com/app",
			cookie:         cookieWithOSID,
			wantKind:       appPageBlockExit,
			wantBlamesCk:   false,
			wantBlamesExit: true,
		},
		{
			name:           "429 exit rate limit",
			status:         429,
			loc:            "",
			cookie:         cookieWithOSID,
			wantKind:       appPageBlockExit,
			wantBlamesCk:   false,
			wantBlamesExit: true,
		},
		{
			name:           "normal login missing OSID",
			status:         302,
			loc:            "https://accounts.google.com/ServiceLogin?osid=1",
			cookie:         "SID=a; SAPISID=b",
			wantKind:       appPageBlockLogin,
			wantBlamesCk:   true,
			wantBlamesExit: false,
			wantMissingOS:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := appPageError(tc.status, tc.loc, tc.cookie)
			if e.BlockKind != tc.wantKind {
				t.Fatalf("BlockKind = %q, want %q", e.BlockKind, tc.wantKind)
			}
			if got := xsrfErrBlamesCookie(e); got != tc.wantBlamesCk {
				t.Fatalf("xsrfErrBlamesCookie = %v, want %v", got, tc.wantBlamesCk)
			}
			if got := xsrfErrBlamesExit(e); got != tc.wantBlamesExit {
				t.Fatalf("xsrfErrBlamesExit = %v, want %v", got, tc.wantBlamesExit)
			}
			if e.MissingOSID != tc.wantMissingOS {
				t.Fatalf("MissingOSID = %v, want %v", e.MissingOSID, tc.wantMissingOS)
			}
		})
	}

	// Suspended/consent/unavailable must NEVER be exempted by loginRedirectWhileAlive
	// and must quarantine the account immediately via markXSRFFailure.
	id := addTestAccount(t, "state-suspended")
	t.Cleanup(func() {
		clearAccountBlocked(id)
		forgetSessionProof(id)
	})
	note1PSIDTSProof(id, []string{"__Secure-1PSIDTS"}, nil)
	suspErr := appPageError(302, "https://accounts.google.com/v3/signin/disabled", cookieWithOSID)
	if loginRedirectWhileAlive(id, suspErr) {
		t.Fatal("suspended account must not be exempted by loginRedirectWhileAlive")
	}
	markXSRFFailure(id, suspErr)
	entry, blocked := accountBlockInfo(id)
	if !blocked || entry.Reason != string(appPageBlockSuspended) {
		t.Fatalf("expected immediate quarantine with reason=%s, got blocked=%v entry=%+v", appPageBlockSuspended, blocked, entry)
	}
	if expl := explainCookieFailure(suspErr); !strings.Contains(expl, "封禁或停用") {
		t.Fatalf("unexpected explainCookieFailure for suspended: %q", expl)
	}
	if expl := explainCookieFailure(appPageError(302, "https://consent.google.com/m", cookieWithOSID)); !strings.Contains(expl, "隐私/条款") {
		t.Fatalf("unexpected explainCookieFailure for consent: %q", expl)
	}
	if expl := explainCookieFailure(appPageError(302, "https://gemini.google.com/unavailable", cookieWithOSID)); !strings.Contains(expl, "不可用 Gemini") {
		t.Fatalf("unexpected explainCookieFailure for unavailable: %q", expl)
	}
}

func TestAccountBlockQuarantineAnd1061Failover(t *testing.T) {
	bad := addTestAccount(t, "blocked-1061")
	good := addTestAccount(t, "healthy-fallback")
	t.Cleanup(func() {
		clearAccountBlocked(bad)
		clearAccountBlocked(good)
	})

	_, mc, err := resolveModel("gemini-4-hydrogen")
	if err != nil {
		t.Fatal(err)
	}

	// 1061 retryOnAnotherAccount triggers failover when unpinned and nothing emitted.
	exclude := map[int64]bool{}
	if !retryOnAnotherAccount(&StreamResult{AccountID: bad}, errAccountNoGemini, mc, exclude) {
		t.Fatal("expected retryOnAnotherAccount=true for 1061 on unpinned account")
	}
	if !exclude[bad] {
		t.Fatal("expected bad account to be added to exclude set")
	}

	// Emitted output or pinned account must NOT fail over.
	if retryOnAnotherAccount(&StreamResult{AccountID: bad, Emitted: "partial"}, errAccountNoGemini, mc, map[int64]bool{}) {
		t.Fatal("must not fail over after emitting output")
	}
	pinned := mc
	pinned.PinAccountID = bad
	if retryOnAnotherAccount(&StreamResult{AccountID: bad}, errAccountNoGemini, pinned, map[int64]bool{}) {
		t.Fatal("must not fail over when account is pinned")
	}

	// Quarantined account is skipped by pickAccountForModel in favor of healthy account.
	markAccountBlocked(bad, string(appPageBlockUnavailable), errAccountNoGemini.Error(), 10*time.Minute)
	picked, _, err := pickAccountForModel(mc, nil)
	if err != nil || picked == nil || picked.ID != good {
		t.Fatalf("expected healthy account #%d, got %+v err=%v", good, picked, err)
	}

	// When all enabled accounts are quarantined, fail closed instead of falling back to anon.
	markAccountBlocked(good, string(appPageBlockSuspended), "suspended", 10*time.Minute)
	oldStrict := rtCfg().StrictModel
	setStrictModelForTest(t, false)
	defer setStrictModelForTest(t, oldStrict)
	if a, _, err := pickAccountForModel(mc, nil); a != nil || !errors.Is(err, errAccountNoGemini) {
		t.Fatalf("expected errAccountNoGemini when all accounts blocked, got a=%+v err=%v", a, err)
	}

	// Re-enabling or succeeding clears quarantine.
	if err := accountSetStatus(good, "enabled"); err != nil {
		t.Fatal(err)
	}
	if _, blocked := accountBlockInfo(good); blocked {
		t.Fatal("accountSetStatus(enabled) should clear quarantine")
	}
	markAccountResult(bad, true, "")
	if _, blocked := accountBlockInfo(bad); blocked {
		t.Fatal("markAccountResult(ok=true) should clear quarantine")
	}
}

func setStrictModelForTest(t *testing.T, v bool) {
	t.Helper()
	rc := rtCfg()
	rc.StrictModel = v
	rtMu.Lock()
	rtVal = rc
	rtMu.Unlock()
}

func TestWorkspaceRoutingAndAdminAccountState(t *testing.T) {
	ws := addTestAccount(t, "acct-workspace")
	free := addTestAccount(t, "acct-free")
	t.Cleanup(func() {
		seenTier.Delete(ws)
		seenTier.Delete(free)
		clearAccountBlocked(ws)
		clearAccountBlocked(free)
	})

	if !validPlan("workspace") {
		t.Fatal("workspace should be a valid plan")
	}
	ar := AccountRouting{
		Mode:     "strict",
		Accounts: map[int64]string{ws: "workspace", free: "free"},
		Models:   map[string]string{"gemini-4-hydrogen": "workspace"},
	}
	if err := ar.validate(); err != nil {
		t.Fatalf("workspace routing validation failed: %v", err)
	}
	useRouting(t, ar)

	_, mc, err := resolveModel("gemini-4-hydrogen")
	if err != nil {
		t.Fatal(err)
	}
	picked, _, err := pickAccountForModel(mc, nil)
	if err != nil || picked == nil || picked.ID != ws {
		t.Fatalf("strict workspace route expected #%d, got %+v err=%v", ws, picked, err)
	}

	// Prefer mode infers workspace from seenTier == tierWorkspace (-1).
	noteAccountTier(ws, tierWorkspace)
	useRouting(t, AccountRouting{Mode: "prefer"})
	if got := cfg.AccountRouting.plan(ws, false); got != "workspace" {
		t.Fatalf("inferred plan = %q, want workspace", got)
	}

	// Provider endpoint /routing/workspace/v1/models works.
	key := getAPIKey()
	apiKeyRuntime.Store("test-ws-key")
	t.Cleanup(func() { apiKeyRuntime.Store(key) })
	mux := http.NewServeMux()
	registerAccountRoutes(mux)
	req := httptest.NewRequest(http.MethodGet, "/routing/workspace/v1/models", nil)
	req.Header.Set("Authorization", "Bearer test-ws-key")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/routing/workspace/v1/models status = %d, body = %s", rec.Code, rec.Body.String())
	}

	// Admin view exposes structured state, plan, tier, block_reason, and cooling_models.
	acct := accountByID(ws)
	acct.LastOkAt = time.Now().Unix()
	view := cookieAcctView(*acct)
	if view["state"] != "healthy" || view["plan"] != "workspace" || view["tier"] != tierWorkspace {
		t.Fatalf("unexpected healthy workspace view: %+v", view)
	}

	markAccountBlocked(ws, string(appPageBlockConsent), "consent wall", 10*time.Minute)
	viewBlocked := cookieAcctView(*acct)
	if viewBlocked["state"] != "blocked" || viewBlocked["block_reason"] != string(appPageBlockConsent) || viewBlocked["block_until"].(int64) == 0 {
		t.Fatalf("unexpected blocked view: %+v", viewBlocked)
	}
	clearAccountBlocked(ws)

	downgradeMu.Lock()
	downgradeUntil[downgradeKey{ws, "4 Carbon"}] = time.Now().Add(15 * time.Minute)
	quotaConfirmed[downgradeKey{ws, "4 Carbon"}] = true
	downgradeMu.Unlock()
	t.Cleanup(func() {
		downgradeMu.Lock()
		delete(downgradeUntil, downgradeKey{ws, "4 Carbon"})
		delete(quotaConfirmed, downgradeKey{ws, "4 Carbon"})
		downgradeMu.Unlock()
	})
	viewCool := cookieAcctView(*acct)
	if viewCool["state"] != "quota_cooling" {
		t.Fatalf("expected state=quota_cooling, got %+v", viewCool)
	}
	cooling, ok := viewCool["cooling_models"].([]accountCoolingModel)
	if !ok || len(cooling) != 1 || cooling[0].Model != "4 Carbon" || !cooling[0].QuotaConfirmed {
		t.Fatalf("unexpected cooling_models: %+v", viewCool["cooling_models"])
	}
}
