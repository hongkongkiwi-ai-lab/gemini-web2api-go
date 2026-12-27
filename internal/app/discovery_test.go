package app

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestReportedShortNames(t *testing.T) {
	for name, expected := range map[string]string{"gemini-4-neon": "Neon", "gemini-4-neon-thinking": "Neon High", "gemini-3.1-pro": "Neon", "gemini-4-argon": "Carbon", "gemini-4-carbon": "Carbon", "gemini-4-argon-thinking": "Carbon High"} {
		mc := Models[name]
		if mc.Upstream == "" || modelDowngraded(mc, expected) || !modelDowngraded(mc, "4 Hydrogen") || !modelDowngraded(mc, strings.Fields(expected)[0]+"X") {
			t.Error(name)
		}
	}
}

func TestVerifiedDiscovery(t *testing.T) {
	free := addTestAccount(t, "disc-free")
	paid := addTestAccount(t, "disc-paid")
	ar := AccountRouting{Accounts: map[int64]string{free: "free", paid: "ultra"}, VerifiedDiscovery: true}
	useRouting(t, ar)
	const he = "gemini-4-helium"
	const h = "gemini-4-hydrogen"
	add := func(id int64, model, reported string, status int) {
		insertRequest(&RequestRow{TS: time.Now().Unix(), AccountID: &id, Model: model, UpstreamModel: reported, Status: status})
	}
	has := func(plan, model string) bool {
		r := httptest.NewRequest("GET", "/v1/models", nil)
		r.SetPathValue("plan", plan)
		w := httptest.NewRecorder()
		handleModels(w, r)
		return strings.Contains(w.Body.String(), `"id":"`+model+`"`)
	}
	add(free, h, "4 Hydrogen", 200)
	add(free, he, "4 Hydrogen", 200)
	add(paid, he, "Helium", 200)
	if !has("free", h) || has("free", he) || has("paid", h) || !has("strict", he) || !has("prefer", he) || !has("legacy", he) || !has("", he) || has("prefer", "gemini-4-neon") {
		t.Fatal("route filtering")
	}
	add(paid, he, "4 Hydrogen", 429)
	if has("paid", he) {
		t.Fatal("stale result")
	}
	add(paid, he, "Helium", 200)
	if !has("paid", he) {
		t.Fatal("did not recover")
	}
	if err := accountSetStatus(paid, "disabled"); err != nil {
		t.Fatal(err)
	}
	if has("prefer", he) {
		t.Fatal("disabled account")
	}
	cfg.AccountRouting.VerifiedDiscovery = false
	if !has("free", he) {
		t.Fatal("changed default")
	}
}

func TestModelMismatchIsNotProofOfQuota(t *testing.T) {
	for _, confirmed := range []bool{true, false} {
		w := httptest.NewRecorder()
		writeModelDowngraded(w, &ModelDowngradedError{Requested: "4 Helium", RetryAfter: time.Minute, QuotaConfirmed: confirmed})
		if w.Code != 429 || w.Header().Get("Retry-After") != "60" || strings.Contains(w.Body.String(), "insufficient_quota") != confirmed || !strings.Contains(w.Body.String(), "model_downgraded") {
			t.Error(w.Body.String())
		}
	}
}
