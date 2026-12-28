package app

import (
	"fmt"
	"net/http"
)

// AccountRouting is immutable after startup. Pool IDs, unlike display labels,
// are unique. A plan is a routing declaration, not a subscription check.
type AccountRouting struct {
	VerifiedDiscovery bool              `json:"verified_discovery"`
	Mode              string            `json:"mode"`
	Accounts          map[int64]string  `json:"accounts"`
	Models            map[string]string `json:"models"`
	Endpoints         bool              `json:"endpoints"`
}

type accountRoute struct {
	Plan   string
	Strict bool
}

func validPlan(plan string) bool {
	switch plan {
	case "free", "paid", "plus", "pro", "ultra", "workspace":
		return true
	}
	return false
}

func (ar AccountRouting) validate() error {
	switch ar.Mode {
	case "", "legacy", "prefer", "strict":
	default:
		return fmt.Errorf("invalid account_routing mode %q", ar.Mode)
	}
	for id, plan := range ar.Accounts {
		if id <= 0 || !validPlan(plan) {
			return fmt.Errorf("invalid account_routing entry %d: %q", id, plan)
		}
	}
	for name, plan := range ar.Models {
		mc, ok := Models[name]
		if !ok || mc.Tool != 0 || mc.Retired != "" || !validPlan(plan) {
			return fmt.Errorf("invalid account_routing model %q: %q", name, plan)
		}
	}
	return nil
}

// Only text generation participates. Media jobs have their own quota and
// continuation semantics. Apply overrides to the original client model ID.
func (ar AccountRouting) route(name string, mc ModelConfig) accountRoute {
	if mc.Tool != 0 || (ar.Mode != "prefer" && ar.Mode != "strict") {
		return accountRoute{}
	}
	plan := ar.Models[name]
	if plan == "" {
		switch mc.Upstream {
		case "4 Helium":
			plan = "paid"
		case "4 Neon", "3.1 Pro":
			plan = "pro"
		case "4 Carbon", "4 Argon":
			plan = "ultra"
		default:
			plan = "free"
		}
	}
	return accountRoute{plan, ar.Mode == "strict"}
}

func (ar AccountRouting) plan(id int64, strict bool) string {
	if plan := ar.Accounts[id]; plan != "" || strict {
		return plan
	}
	// Observations are hints for prefer mode only. Unknown and stale
	// observations must never authorize a strict route.
	if tier, ok := seenTier.Load(id); ok {
		switch n := tier.(int); {
		case n == tierWorkspace:
			return "workspace"
		case n == 1:
			return "free"
		case n == 6:
			return "ultra"
		case n > 1:
			return "paid"
		}
	}
	return ""
}

func (route accountRoute) matches(plan string) bool {
	switch route.Plan {
	case "paid":
		return plan == "paid" || plan == "plus" || plan == "pro" || plan == "ultra"
	case "pro":
		return plan == "pro" || plan == "ultra"
	case "plus":
		return plan == "plus" || plan == "pro" || plan == "ultra"
	default:
		return plan == route.Plan
	}
}

// Filter before trying proxy slots or touching last_used_at. Each pass keeps
// the pool's health/LRU ordering. Never retry a rejected slot in the fallback pass.
func (route accountRoute) pick(skip map[int64]bool, accept func(*CookieAccount) bool) (*CookieAccount, bool) {
	if route.Plan == "" {
		return pickCookieAccountWhere(skip, accept)
	}
	pass := func(preferred bool) (*CookieAccount, bool) {
		return pickCookieAccountWhere(skip, func(a *CookieAccount) bool {
			return route.matches(cfg.AccountRouting.plan(a.ID, route.Strict)) == preferred && (accept == nil || accept(a))
		})
	}
	if a, ok := pass(true); ok || route.Strict {
		return a, ok
	}
	return pass(false)
}

// Explicit provider URLs use the same API key as /v1. They are account
// selectors for trusted clients, not a separate authorization boundary.
func registerAccountRoutes(mux *http.ServeMux) {
	for _, path := range []string{"models", "chat/completions", "responses"} {
		mux.HandleFunc("/routing/{plan}/v1/"+path, requireAPIKey(func(w http.ResponseWriter, r *http.Request) {
			plan := r.PathValue("plan")
			if !validPlan(plan) && plan != "prefer" && plan != "strict" && plan != "legacy" {
				http.NotFound(w, r)
				return
			}
			if r.Method == http.MethodOptions {
				handleOptions(w, r)
				return
			}
			if path == "models" && r.Method == http.MethodGet {
				handleModels(w, r)
				return
			}
			if r.Method != http.MethodPost || path == "models" {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if path == "responses" {
				handleResponses(w, r)
			} else {
				handleChatCompletions(w, r)
			}
		}))
	}
}

func providerRoute(selector, name string, mc ModelConfig) accountRoute {
	if selector == "" {
		return mc.Route
	}
	if validPlan(selector) {
		return accountRoute{selector, true}
	}
	ar := cfg.AccountRouting
	ar.Mode = selector
	return ar.route(name, mc)
}

// Snapshot only IDs for discovery. The picker rechecks status before use.
func enabledPlans() map[string]bool {
	plans := map[string]bool{}
	blocked := blockedAccounts()
	rows, err := getDB().Query("SELECT id FROM accounts WHERE status='enabled'")
	if err != nil {
		return plans
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if rows.Scan(&id) == nil {
			if blocked[id] {
				continue
			}
			if plan := cfg.AccountRouting.Accounts[id]; plan != "" {
				plans[plan] = true
			}
		}
	}
	return plans
}

func (route accountRoute) available(plans map[string]bool) bool {
	if !route.Strict {
		return true
	}
	for plan := range plans {
		if route.matches(plan) {
			return true
		}
	}
	return false
}

func applyAccountRoute(w http.ResponseWriter, r *http.Request, name string, mc *ModelConfig) bool {
	selector := r.PathValue("plan")
	if selector != "" && mc.Tool != 0 {
		writeJSON(w, 400, map[string]any{"error": map[string]string{"message": "Scoped account endpoints support text models only"}})
		return false
	}
	mc.Route = providerRoute(selector, name, *mc)
	if !mc.Route.Strict || mc.Route.available(enabledPlans()) {
		return true
	}
	writeJSON(w, 503, map[string]any{"error": map[string]string{"code": "account_route_unavailable", "message": mc.Route.unavailable().Error()}})
	return false
}

func (route accountRoute) unavailable() error {
	return fmt.Errorf("no eligible %s account available for strict routing", route.Plan)
}
