package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"time"
)

func adminSessionID(token string) string {
	norm := token
	if !strings.HasPrefix(norm, "sha256:") {
		norm = hashSessionToken(norm)
	}
	sum := sha256.Sum256([]byte(norm))
	return hex.EncodeToString(sum[:8])
}

func auditAdmin(action, ip, detail string) {
	_, _ = getDB().Exec(`INSERT INTO admin_audit (ts, ip, action, detail) VALUES (?,?,?,?)`,
		time.Now().Unix(), ip, action, detail)
}

func handleAdminSessions(w http.ResponseWriter, r *http.Request) {
	currentToken := ""
	currentHashed := ""
	if c, err := r.Cookie(sessionCookieName); err == nil {
		currentToken = c.Value
		if currentToken != "" {
			currentHashed = hashSessionToken(currentToken)
		}
	}
	isCurrent := func(tok string) bool {
		return tok != "" && (tok == currentHashed || tok == currentToken)
	}
	switch r.Method {
	case http.MethodGet:
		rows, err := getDB().Query(`SELECT token, created_at, expires_at FROM sessions WHERE expires_at > ? ORDER BY created_at DESC`, time.Now().Unix())
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		defer rows.Close()
		var items []map[string]interface{}
		for rows.Next() {
			var token string
			var created, expires int64
			if err := rows.Scan(&token, &created, &expires); err != nil {
				continue
			}
			preview := token
			if len(preview) > 10 {
				preview = preview[:4] + "…" + preview[len(preview)-4:]
			}
			items = append(items, map[string]interface{}{
				"id": adminSessionID(token), "created_at": created, "expires_at": expires,
				"current": isCurrent(token), "token_preview": preview,
			})
		}
		writeJSON(w, 200, map[string]interface{}{"sessions": items})
	case http.MethodDelete:
		id := strings.TrimSpace(r.URL.Query().Get("id"))
		if id == "" && r.Body != nil {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
			var p struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(body, &p)
			id = strings.TrimSpace(p.ID)
		}
		rows, err := getDB().Query(`SELECT token FROM sessions WHERE expires_at > ?`, time.Now().Unix())
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		var tokens []string
		for rows.Next() {
			var tok string
			if rows.Scan(&tok) == nil {
				tokens = append(tokens, tok)
			}
		}
		rows.Close()
		revoked := 0
		for _, tok := range tokens {
			if id != "" {
				if adminSessionID(tok) != id {
					continue
				}
			} else if isCurrent(tok) {
				continue // revoke all other sessions by default
			}
			_, _ = getDB().Exec(`DELETE FROM sessions WHERE token=?`, tok)
			revoked++
		}
		auditAdmin("sessions_revoked", clientIP(r), id)
		writeJSON(w, 200, map[string]interface{}{"ok": true, "revoked": revoked})
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}

func handleAdminAudit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
		return
	}
	limit := atoiDefault(r.URL.Query().Get("limit"), 100)
	if limit <= 0 || limit > 1000 {
		limit = 100
	}
	rows, err := getDB().Query(`SELECT ts, ip, action, detail FROM admin_audit ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	defer rows.Close()
	var items []map[string]interface{}
	for rows.Next() {
		var ts int64
		var ip, action, detail string
		if rows.Scan(&ts, &ip, &action, &detail) == nil {
			items = append(items, map[string]interface{}{"ts": ts, "ip": ip, "action": action, "detail": detail})
		}
	}
	writeJSON(w, 200, map[string]interface{}{"items": items})
}

func handleAdminUpdate(w http.ResponseWriter, r *http.Request) {
	// Always lock updates to the server-configured repo (never accept caller-supplied repo over HTTP).
	repo := effectiveUpdateRepo("")
	switch r.Method {
	case http.MethodGet:
		rel, err := fetchLatestRelease(repo)
		if err != nil {
			writeJSON(w, 502, map[string]interface{}{
				"current": Version,
				"repo":    repo,
				"error":   err.Error(),
			})
			return
		}
		latest := strings.TrimPrefix(rel.TagName, "v")
		writeJSON(w, 200, map[string]interface{}{
			"current":          Version,
			"latest":           latest,
			"tag":              rel.TagName,
			"repo":             repo,
			"update_available": versionNewer(latest, Version),
			"asset":            updateAssetName(rel.TagName, runtime.GOOS, runtime.GOARCH),
		})
	case http.MethodPost:
		var body struct {
			Restart bool `json:"restart"`
		}
		if r.Body != nil {
			_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body)
		}
		rel, err := fetchLatestRelease(repo)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		latest := strings.TrimPrefix(rel.TagName, "v")
		if !versionNewer(latest, Version) {
			writeJSON(w, 200, map[string]interface{}{
				"ok":      true,
				"updated": false,
				"current": Version,
				"latest":  latest,
			})
			return
		}
		exe, err := os.Executable()
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		if err := applyRelease(rel, repo, exe); err != nil {
			auditAdmin("update_failed", clientIP(r), latest+": "+err.Error())
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		auditAdmin("update_applied", clientIP(r), Version+" -> "+latest)
		writeJSON(w, 200, map[string]interface{}{
			"ok":         true,
			"updated":    true,
			"previous":   Version,
			"installed":  latest,
			"restarting": body.Restart,
		})
		if body.Restart {
			go func() {
				time.Sleep(300 * time.Millisecond)
				os.Exit(0)
			}()
		}
	default:
		writeJSON(w, 405, map[string]string{"error": "method not allowed"})
	}
}
