package app

import "time"

// verifiedModels is a conservative discovery hint, never an authorization
// check. Read only reported results, without probing Google or fetching cookies.
// Bound work on busy servers and fail closed when there is no evidence.
func verifiedModels(selector string) map[string]bool {
	out := make(map[string]bool)
	rows, err := getDB().Query(`SELECT r.account_id,r.model,r.upstream_model,r.status
 FROM requests r JOIN accounts a ON a.id=r.account_id
 WHERE a.status='enabled' AND r.ts>=? AND r.ts>=a.created_at
 AND r.upstream_model<>'' AND r.status IN (200,429)
 ORDER BY r.ts DESC,r.id DESC LIMIT 4096`, time.Now().Add(-24*time.Hour).Unix())
	if err != nil {
		logf("[discovery] %v", err)
		return out
	}
	defer rows.Close()
	type key struct {
		id   int64
		name string
	}
	seen := map[key]bool{}
	for rows.Next() {
		var id int64
		var name, reported string
		var status int
		if err := rows.Scan(&id, &name, &reported, &status); err != nil {
			continue
		}
		k := key{id, name}
		mc, ok := Models[name]
		if !ok || mc.Tool != 0 || mc.Upstream == "" || seen[k] {
			continue
		}
		seen[k] = true
		if status != 200 || modelDowngraded(mc, reported) {
			continue
		}
		mc.Route = cfg.AccountRouting.route(name, mc)
		route := providerRoute(selector, name, mc)
		if route.Strict && !route.matches(cfg.AccountRouting.Accounts[id]) {
			continue
		}
		out[name] = true
	}
	if err := rows.Err(); err != nil {
		logf("[discovery] %v", err)
		return map[string]bool{}
	}
	return out
}
