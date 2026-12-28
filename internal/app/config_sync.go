package app

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"reflect"
	"sort"
	"strings"
)

var (
	hostSpecificConfigKeys = map[string]bool{
		"port":        true,
		"host":        true,
		"db_path":     true,
		"cookie_file": true,
		"proxy":       true,
	}
	authConfigKeys = map[string]bool{
		"admin_token":       true,
		"admin_totp_secret": true,
	}
)

func deepCopyJSONValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = deepCopyJSONValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = deepCopyJSONValue(val)
		}
		return out
	default:
		return v
	}
}

func loadEffectiveConfigMap(path string) (map[string]any, string, error) {
	resolved := resolveConfigPath(path)
	if resolved == "" {
		return nil, "", fmt.Errorf("config.json not found (pass --config PATH)")
	}
	baseRaw, err := os.ReadFile(resolved)
	if err != nil {
		return nil, resolved, err
	}
	merged := map[string]any{}
	if err := json.Unmarshal(baseRaw, &merged); err != nil {
		return nil, resolved, fmt.Errorf("parse %s: %w", resolved, err)
	}
	if localPath := localConfigPath(resolved); localPath != "" {
		if localRaw, err := os.ReadFile(localPath); err == nil {
			localMap := map[string]any{}
			if err := json.Unmarshal(localRaw, &localMap); err != nil {
				return nil, resolved, fmt.Errorf("parse %s: %w", localPath, err)
			}
			for k, v := range localMap {
				if k == "account_routing" {
					if baseAR, ok := merged[k].(map[string]any); ok {
						if localAR, ok2 := v.(map[string]any); ok2 {
							arCopy := deepCopyJSONValue(baseAR).(map[string]any)
							for ak, av := range localAR {
								arCopy[ak] = deepCopyJSONValue(av)
							}
							merged[k] = arCopy
							continue
						}
					}
				}
				merged[k] = deepCopyJSONValue(v)
			}
		} else if !os.IsNotExist(err) {
			return nil, resolved, err
		}
	}
	return merged, resolved, nil
}

// extractSharedConfigMap returns the portable subset of a config map,
// stripping host-specific fields (and auth fields unless includeAuth is true).
func extractSharedConfigMap(src map[string]any, includeAuth bool) map[string]any {
	out := make(map[string]any, len(src))
	for k, v := range src {
		if hostSpecificConfigKeys[k] {
			continue
		}
		if authConfigKeys[k] && !includeAuth {
			continue
		}
		if k == "account_routing" {
			if ar, ok := v.(map[string]any); ok {
				arCopy := make(map[string]any, len(ar))
				for ak, av := range ar {
					if ak == "accounts" {
						continue
					}
					arCopy[ak] = deepCopyJSONValue(av)
				}
				if len(arCopy) > 0 {
					out[k] = arCopy
				}
				continue
			}
		}
		out[k] = deepCopyJSONValue(v)
	}
	return out
}

func formatDiffValue(key string, val any, present bool) string {
	if !present {
		return "<unset>"
	}
	if authConfigKeys[key] {
		s, _ := val.(string)
		if strings.TrimSpace(s) == "" {
			return "<empty>"
		}
		return "<redacted>"
	}
	b, err := json.Marshal(val)
	if err != nil {
		return fmt.Sprintf("%v", val)
	}
	return string(b)
}

// mergeSharedConfigMap overlays shared settings onto remote while preserving
// remote host-specific fields and remote account_routing.accounts.
func mergeSharedConfigMap(remote, shared map[string]any, includeAuth bool) (map[string]any, []string) {
	merged := map[string]any{}
	if remote != nil {
		merged = deepCopyJSONValue(remote).(map[string]any)
	}
	filtered := extractSharedConfigMap(shared, includeAuth)
	keys := make([]string, 0, len(filtered))
	for k := range filtered {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	var changes []string
	for _, k := range keys {
		newVal := filtered[k]
		if k == "account_routing" {
			newAR, ok := newVal.(map[string]any)
			if !ok {
				continue
			}
			oldAR, _ := merged[k].(map[string]any)
			mergedAR := map[string]any{}
			if oldAR != nil {
				mergedAR = deepCopyJSONValue(oldAR).(map[string]any)
			}
			arKeys := make([]string, 0, len(newAR))
			for ak := range newAR {
				arKeys = append(arKeys, ak)
			}
			sort.Strings(arKeys)
			for _, ak := range arKeys {
				if ak == "accounts" {
					continue
				}
				oldSub, hadOld := mergedAR[ak]
				if !hadOld || !reflect.DeepEqual(oldSub, newAR[ak]) {
					changes = append(changes, fmt.Sprintf("account_routing.%s: %s -> %s",
						ak, formatDiffValue(ak, oldSub, hadOld), formatDiffValue(ak, newAR[ak], true)))
					mergedAR[ak] = deepCopyJSONValue(newAR[ak])
				}
			}
			merged[k] = mergedAR
			continue
		}
		oldVal, hadOld := merged[k]
		if !hadOld || !reflect.DeepEqual(oldVal, newVal) {
			changes = append(changes, fmt.Sprintf("%s: %s -> %s",
				k, formatDiffValue(k, oldVal, hadOld), formatDiffValue(k, newVal, true)))
			merged[k] = deepCopyJSONValue(newVal)
		}
	}
	return merged, changes
}

func sshRun(host, script string, stdin []byte) (string, error) {
	cmd := exec.Command("ssh", "-o", "BatchMode=yes", "-o", "ConnectTimeout=10", host, script)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return stdout.String(), fmt.Errorf("%w: %s", err, msg)
		}
		return stdout.String(), err
	}
	return stdout.String(), nil
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

func detectRemoteConfigPath(host string) (string, error) {
	script := `for p in "$HOME/.config/gemini-web2api/config.json" "$HOME/.local/share/gemini-web2api/config.json"; do if [ -f "$p" ]; then printf '%s' "$p"; exit 0; fi; done; exit 1`
	out, err := sshRun(host, script, nil)
	if err != nil {
		return "", fmt.Errorf("could not auto-detect remote config.json on %s (pass --remote-config PATH): %w", host, err)
	}
	return strings.TrimSpace(out), nil
}

func readRemoteConfigMap(host, remotePath string) (map[string]any, error) {
	out, err := sshRun(host, "cat "+shellSingleQuote(remotePath), nil)
	if err != nil {
		return nil, fmt.Errorf("read %s:%s: %w", host, remotePath, err)
	}
	m := map[string]any{}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return nil, fmt.Errorf("parse %s:%s: %w", host, remotePath, err)
	}
	return m, nil
}

func writeRemoteConfigMap(host, remotePath string, m map[string]any) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	q := shellSingleQuote(remotePath)
	script := fmt.Sprintf(`set -e; umask 077; dst=%s; tmp="${dst}.sync.$$.tmp"; cat > "$tmp"; mv -f "$tmp" "$dst"`, q)
	if _, err := sshRun(host, script, raw); err != nil {
		return fmt.Errorf("write %s:%s: %w", host, remotePath, err)
	}
	return nil
}

func restartRemoteService(host, customCmd string) error {
	script := strings.TrimSpace(customCmd)
	if script == "" {
		script = `if command -v launchctl >/dev/null 2>&1; then
  uid=$(id -u)
  if launchctl print "gui/$uid/local.gemini-web2api" >/dev/null 2>&1; then
    launchctl kickstart -k "gui/$uid/local.gemini-web2api"
  elif launchctl print "gui/$uid/com.hongkongkiwi.gemini-web2api" >/dev/null 2>&1; then
    launchctl kickstart -k "gui/$uid/com.hongkongkiwi.gemini-web2api"
  elif launchctl print "system/com.hongkongkiwi.gemini-web2api" >/dev/null 2>&1; then
    pkill -TERM -f "gemini-web2api" || true
  else
    pkill -TERM -f "gemini-web2api" || true
  fi
elif command -v systemctl >/dev/null 2>&1; then
  systemctl --user restart gemini-web2api 2>/dev/null || systemctl restart gemini-web2api
else
  echo "no supported service manager found (pass --restart-cmd)" >&2
  exit 1
fi`
	}
	_, err := sshRun(host, script, nil)
	return err
}

func runConfigCommand(args []string) {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(`Usage:
  gemini-web2api-go config export [--config PATH] [--include-auth]
  gemini-web2api-go config diff <ssh-host> [--config PATH] [--remote-config PATH] [--include-auth]
  gemini-web2api-go config sync <ssh-host> [--config PATH] [--remote-config PATH] [--include-auth] [--dry-run] [--restart] [--restart-cmd CMD]

Notes:
  - Per-host overrides can also live in a sibling "config.local.json" next to "config.json".
  - Host-specific keys (port, host, db_path, cookie_file, proxy, account_routing.accounts)
    are never overwritten on the remote host during sync.
`)
		return
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "export":
		fs := flag.NewFlagSet("config export", flag.ExitOnError)
		configPath := fs.String("config", "", "path to config.json")
		includeAuth := fs.Bool("include-auth", false, "include admin_token and admin_totp_secret")
		_ = fs.Parse(rest)

		effective, _, err := loadEffectiveConfigMap(*configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "config export: %v\n", err)
			os.Exit(1)
		}
		shared := extractSharedConfigMap(effective, *includeAuth)
		out, err := json.MarshalIndent(shared, "", "  ")
		if err != nil {
			fmt.Fprintf(os.Stderr, "config export: %v\n", err)
			os.Exit(1)
		}
		fmt.Println(string(out))

	case "diff", "sync":
		fs := flag.NewFlagSet("config "+sub, flag.ExitOnError)
		configPath := fs.String("config", "", "local config.json path")
		remoteConfig := fs.String("remote-config", "", "remote config.json path (auto-detected if omitted)")
		includeAuth := fs.Bool("include-auth", false, "also sync admin_token and admin_totp_secret")
		dryRun := fs.Bool("dry-run", sub == "diff", "show diff without writing remote config")
		restart := fs.Bool("restart", false, "restart remote gemini-web2api service after writing")
		restartCmd := fs.String("restart-cmd", "", "custom remote restart shell command")
		_ = fs.Parse(rest)

		if fs.NArg() < 1 {
			fmt.Fprintf(os.Stderr, "config %s: missing <ssh-host>\n", sub)
			os.Exit(2)
		}
		host := fs.Arg(0)

		localMap, localPath, err := loadEffectiveConfigMap(*configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "config %s: %v\n", sub, err)
			os.Exit(1)
		}
		rPath := strings.TrimSpace(*remoteConfig)
		if rPath == "" {
			rPath, err = detectRemoteConfigPath(host)
			if err != nil {
				fmt.Fprintf(os.Stderr, "config %s: %v\n", sub, err)
				os.Exit(1)
			}
		}
		remoteMap, err := readRemoteConfigMap(host, rPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "config %s: %v\n", sub, err)
			os.Exit(1)
		}

		merged, changes := mergeSharedConfigMap(remoteMap, localMap, *includeAuth)
		fmt.Printf("Source: %s\nTarget: %s:%s\n", localPath, host, rPath)
		if len(changes) == 0 {
			fmt.Println("Already in sync (0 shared keys differ).")
			return
		}
		for _, c := range changes {
			fmt.Printf("  ~ %s\n", c)
		}
		if *dryRun {
			fmt.Printf("Dry run: %d key(s) would be updated.\n", len(changes))
			return
		}
		if err := writeRemoteConfigMap(host, rPath, merged); err != nil {
			fmt.Fprintf(os.Stderr, "config sync: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("Synced %d key(s) to %s:%s\n", len(changes), host, rPath)
		if *restart {
			if err := restartRemoteService(host, *restartCmd); err != nil {
				fmt.Fprintf(os.Stderr, "config sync: remote restart failed: %v\n", err)
				os.Exit(1)
			}
			fmt.Printf("Restarted remote service on %s\n", host)
		}

	default:
		fmt.Fprintf(os.Stderr, "config: unknown subcommand %q (expected export, diff, or sync)\n", sub)
		os.Exit(2)
	}
}
