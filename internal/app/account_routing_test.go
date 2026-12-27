package app

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func useRouting(t *testing.T, ar AccountRouting) {
	old := cfg.AccountRouting
	cfg.AccountRouting = ar
	t.Cleanup(func() { cfg.AccountRouting = old })
}

func TestAccountRoutingModes(t *testing.T) {
	free := addTestAccount(t, "route-free")
	plus := addTestAccount(t, "route-plus")
	ultra := addTestAccount(t, "route-ultra")
	ar := AccountRouting{Accounts: map[int64]string{free: "free", plus: "plus", ultra: "ultra"}}
	useRouting(t, ar)
	for _, tc := range []struct {
		mode, name string
		exclude    []int64
		want       int64
	}{
		{"legacy", "gemini-4-carbon", nil, free},
		{"prefer", "gemini-4-carbon", nil, ultra},
		{"prefer", "gemini-4-carbon", []int64{ultra, free}, plus},
		{"strict", "gemini-4-neon-thinking", nil, ultra},
		{"strict", "gemini-4-carbon", []int64{ultra}, 0},
		{"strict", "gemini-4-helium", []int64{ultra}, plus},
		{"strict", "gemini-4-hydrogen-thinking", nil, free},
		{"strict", "gemini-3.6-flash", []int64{free}, 0},
	} {
		cfg.AccountRouting.Mode = tc.mode
		_, mc, err := resolveModel(tc.name)
		if err != nil {
			t.Fatal(err)
		}
		skip := map[int64]bool{}
		for _, id := range tc.exclude {
			skip[id] = true
		}
		a, _, err := pickAccountForModel(mc, skip)
		if tc.want == 0 {
			if err == nil || a != nil {
				t.Fatalf("unexpected fallback for %+v", tc)
			}
			continue
		}
		if err != nil || a == nil || a.ID != tc.want {
			t.Fatalf("wrong selection for %+v: %v", tc, err)
		}
	}
}

func TestRouteHintsOverridesAndRetry(t *testing.T) {
	free := addTestAccount(t, "hint-free")
	paid := addTestAccount(t, "hint-paid")
	noteAccountTier(paid, 6)
	t.Cleanup(func() { seenTier.Delete(paid) })
	ar := AccountRouting{Mode: "prefer", Models: map[string]string{"gemini-4-hydrogen": "ultra"}}
	useRouting(t, ar)
	name, mc, err := resolveModel("gemini-4-hydrogen")
	if err != nil {
		t.Fatal(err)
	}
	mc = withThinking(name, mc, thinkingHigh)
	if a, ok := mc.Route.pick(nil, nil); !ok || a.ID != paid {
		t.Fatal("lost tier preference after effort change")
	}
	if a, ok := mc.Route.pick(nil, func(a *CookieAccount) bool { return a.ID != paid }); !ok || a.ID != free {
		t.Fatal("proxy fallback did not move to free")
	}
	mc.Route.Strict = true
	if _, ok := mc.Route.pick(nil, nil); ok || anonFirstEligible(mc, false) {
		t.Fatal("strict routing accepted inferred plan or anonymous session")
	}
	cfg.AccountRouting.Accounts = map[int64]string{free: "free", paid: "ultra"}
	if _, ok := mc.Route.pick(nil, func(a *CookieAccount) bool {
		if a.ID != paid {
			t.Error("tried another tier's proxy")
		}
		return false
	}); ok {
		t.Fatal("strict retry crossed pool")
	}
	other := mc
	other.Route = accountRoute{"free", true}
	if convScopeKey(mc, nil, nil, "same") == convScopeKey(other, nil, nil, "same") {
		t.Fatal("conversation reused across account routes")
	}
}

func TestRoutingEndpoints(t *testing.T) {
	id := addTestAccount(t, "route-provider")
	useRouting(t, AccountRouting{Accounts: map[int64]string{id: "free"}})
	key := getAPIKey()
	apiKeyRuntime.Store("test-routing-key")
	t.Cleanup(func() { apiKeyRuntime.Store(key) })
	mux := http.NewServeMux()
	registerAccountRoutes(mux)
	old := generateWithFiles
	t.Cleanup(func() { generateWithFiles = old })
	var route accountRoute
	generateWithFiles = func(_, _ string, mc ModelConfig, _ []pendingUpload, _, _ func(string)) (*StreamResult, error) {
		route = mc.Route
		return &StreamResult{}, errors.New("stop before network")
	}
	for _, tc := range []struct {
		path   string
		auth   bool
		status int
	}{
		{"free/v1/models", false, 401}, {"fake/v1/models", true, 404}, {"paid/v1/models", true, 200},
		{"paid/v1/chat/completions", true, 503}, {"ultra/v1/responses", true, 503},
		{"free/v1/chat/completions", true, 0}, {"free/v1/responses", true, 0},
	} {
		route = accountRoute{}
		method := "POST"
		if strings.HasSuffix(tc.path, "models") {
			method = "GET"
		}
		req := httptest.NewRequest(method, "/routing/"+tc.path, strings.NewReader(`{"model":"gemini-4-hydrogen","messages":[{"role":"user","content":"hello"}],"input":"hello","reasoning_effort":"high"}`))
		if tc.auth {
			req.Header.Set("Authorization", "Bearer test-routing-key")
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		if tc.status == 0 {
			if route != (accountRoute{"free", true}) {
				t.Fatalf("%s: route missing (%d)", tc.path, w.Code)
			}
		} else if w.Code != tc.status || route.Plan != "" {
			t.Errorf("%s: status %d, route %+v", tc.path, w.Code, route)
		}
		if tc.path == "paid/v1/models" && !strings.Contains(w.Body.String(), `"data":[]`) {
			t.Error("empty pool advertised models")
		}
	}
}
func TestRoutingValidation(t *testing.T) {
	for _, ar := range []AccountRouting{{Mode: "typo"}, {Accounts: map[int64]string{0: "free"}}, {Accounts: map[int64]string{1: "unknown"}}, {Models: map[string]string{"no-model": "paid"}}} {
		if ar.validate() == nil {
			t.Fatalf("invalid config accepted: %+v", ar)
		}
	}
}

func TestProviderSelectors(t *testing.T) {
	useRouting(t, AccountRouting{Mode: "strict"})
	mc := Models["gemini-4-neon"]
	mc.Route = cfg.AccountRouting.route("gemini-4-neon", mc)
	for selector, want := range map[string]accountRoute{
		"": {"pro", true}, "prefer": {"pro", false}, "legacy": {}, "strict": {"pro", true}, "free": {"free", true}, "paid": {"paid", true}, "ultra": {"ultra", true},
	} {
		if got := providerRoute(selector, "gemini-4-neon", mc); got != want {
			t.Errorf("%s: %+v", selector, got)
		}
	}
}

func TestStrictRoutingNoAnonymousOrCrossPlanRetry(t *testing.T) {
	free := addTestAccount(t, "free-only")
	ultra := addTestAccount(t, "ultra-disabled")
	useRouting(t, AccountRouting{Mode: "strict", Accounts: map[int64]string{free: "free", ultra: "ultra"}})
	if err := accountSetStatus(ultra, "disabled"); err != nil {
		t.Fatal(err)
	}
	_, mc, err := resolveModel("gemini-4-carbon")
	if err != nil {
		t.Fatal(err)
	}
	if a, _, err := pickAccountForModel(mc, nil); a != nil || err == nil {
		t.Fatal("unavailable tier failed open")
	}
	if mc.Route.available(enabledPlans()) {
		t.Fatal("disabled tier advertised")
	}
	if accountByID(free).LastUsedAt != 0 {
		t.Fatal("nonmatching account rotation changed")
	}
}
