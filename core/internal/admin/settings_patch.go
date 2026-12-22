package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"

	"github.com/goproxy/goproxy-core/internal/config"
)

// applySettingsPatch merges a PUT /api/settings body over the current settings.
//
//   - An omitted key keeps its current value.
//   - JSON null resets the key to its default (for proxyToken: clears the
//     secret).
//   - A blank proxyToken or globalVpn.authPass keeps the current
//     secret: the settings form round-trips redacted values.
//   - Changing proxyBind or adminBind to a non-loopback address requires
//     "confirmLanBind": true in the patch.
//
// restartRequired lists the bind/port keys whose effective value changed.
// The proxy-auth precondition for a LAN proxy bind needs the user registry, so
// the handler checks it (see checkLanProxyAuth).
func applySettingsPatch(cur config.Settings, patch map[string]json.RawMessage) (config.Settings, []string, error) {
	confirm := false
	if raw, ok := patch["confirmLanBind"]; ok && !isJSONNull(raw) {
		if err := json.Unmarshal(raw, &confirm); err != nil {
			return cur, nil, fmt.Errorf("confirmLanBind must be a boolean")
		}
	}

	sent := patch["push"]
	base, err := settingsToMap(cur)
	if err != nil {
		return cur, nil, err
	}
	if raw, ok := patch["opencode"]; ok && !isJSONNull(raw) {
		merged, err := keepHeaderTimeout(cur.Opencode, raw)
		if err != nil {
			return cur, nil, fmt.Errorf("opencode must be an object")
		}
		patch = withPatchKey(patch, "opencode", merged)
	}
	if raw, ok := patch["lowWrite"]; ok && !isJSONNull(raw) {
		merged, err := mergeObjectPatch(cur.LowWrite, raw)
		if err != nil {
			return cur, nil, fmt.Errorf("lowWrite must be an object")
		}
		patch = withPatchKey(patch, "lowWrite", merged)
	}
	if raw, ok := patch["push"]; ok && !isJSONNull(raw) {
		merged, err := mergeObjectPatch(cur.Push, raw)
		if err != nil {
			return cur, nil, fmt.Errorf("push must be an object")
		}
		patch = withPatchKey(patch, "push", merged)
	}
	for k, raw := range patch {
		if k == "confirmLanBind" {
			continue
		}
		if isJSONNull(raw) {
			delete(base, k)
			continue
		}
		base[k] = raw
	}
	merged, err := json.Marshal(base)
	if err != nil {
		return cur, nil, err
	}
	var next config.Settings
	if err := json.Unmarshal(merged, &next); err != nil {
		return cur, nil, fmt.Errorf("invalid settings: %v", err)
	}

	present := func(k string) bool {
		raw, ok := patch[k]
		return ok && !isJSONNull(raw)
	}
	if present("proxyToken") && next.ProxyToken == "" {
		next.ProxyToken = cur.ProxyToken
	}
	if present("globalVpn") && next.GlobalVPN != nil && cur.GlobalVPN != nil {
		if next.GlobalVPN.AuthPass == "" {
			next.GlobalVPN.AuthPass = cur.GlobalVPN.AuthPass
		}
		if next.GlobalVPN.AuthUser == "" {
			next.GlobalVPN.AuthUser = cur.GlobalVPN.AuthUser
		}
		// A save without "country" (the on/off switch) keeps the country.
		var keys map[string]json.RawMessage
		if json.Unmarshal(patch["globalVpn"], &keys) == nil {
			if _, ok := keys["country"]; !ok {
				next.GlobalVPN.Country = cur.GlobalVPN.Country
			}
		}
	}

	if present("push") {
		var over map[string]json.RawMessage
		_ = json.Unmarshal(sent, &over) // it was merged above
		cleared := func(key string) bool { return isJSONNull(over[key]) }
		keepPushSecrets(cur.Push, next.Push, cleared)
	}
	// The MCP switch changes only through PUT /api/mcp (see handleMCP).
	next.MCP = cur.MCP
	// The nightly backup asks for the password (PUT /api/backup/nightly).
	next.NightlyBackup = cur.NightlyBackup

	var restart []string
	for _, k := range []string{"proxyBind", "adminBind"} {
		was, now := effectiveBind(cur, k), effectiveBind(next, k)
		if was == now {
			continue
		}
		if !isLoopbackBind(now) && !confirm {
			return cur, nil, fmt.Errorf("%s %q is not loopback: set confirmLanBind:true to expose it on the network", k, now)
		}
		restart = append(restart, k)
	}
	if effectivePort(cur.ProxyPort, config.DefaultProxyPort) != effectivePort(next.ProxyPort, config.DefaultProxyPort) {
		restart = append(restart, "proxyPort")
	}
	if effectivePort(cur.AdminPort, config.DefaultAdminPort) != effectivePort(next.AdminPort, config.DefaultAdminPort) {
		restart = append(restart, "adminPort")
	}
	return next, restart, nil
}

// checkLanProxyAuth refuses a LAN-reachable proxy unless it has a proxy token
// or at least one enabled user (an unauthenticated LAN proxy spends the
// subscriptions for anyone on the network).
func checkLanProxyAuth(next config.Settings, users []config.User, restart []string) error {
	changed := false
	for _, k := range restart {
		if k == "proxyBind" {
			changed = true
		}
	}
	if !changed || isLoopbackBind(effectiveBind(next, "proxyBind")) {
		return nil
	}
	if next.ProxyToken != "" {
		return nil
	}
	for _, u := range users {
		if u.Enabled {
			return nil
		}
	}
	return fmt.Errorf("proxyBind %q needs a proxyToken or at least one enabled user", effectiveBind(next, "proxyBind"))
}

func settingsToMap(s config.Settings) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func isJSONNull(raw json.RawMessage) bool {
	return bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

func effectiveBind(s config.Settings, key string) string {
	v := s.AdminBind
	if key == "proxyBind" {
		v = s.ProxyBind
	}
	if v == "" {
		return config.DefaultProxyBind
	}
	return v
}

func isLoopbackBind(v string) bool {
	ip := net.ParseIP(v)
	return ip != nil && ip.IsLoopback()
}

func effectivePort(p, def int) int {
	if p == 0 {
		return def
	}
	return p
}

// keepHeaderTimeout keeps the stored general wait for an opencode object that
// leaves headerTimeoutSec out. The rest of the object is replaced as before;
// null or 0 in the patch resets the wait to the default.
func keepHeaderTimeout(cur config.OpencodeSettings, raw json.RawMessage) (json.RawMessage, error) {
	var over map[string]json.RawMessage
	if err := json.Unmarshal(raw, &over); err != nil {
		return nil, err
	}
	if _, ok := over["headerTimeoutSec"]; !ok {
		v, err := json.Marshal(cur.HeaderTimeoutSec)
		if err != nil {
			return nil, err
		}
		over["headerTimeoutSec"] = v
	}
	return json.Marshal(over)
}

// keepPushSecrets fills the blank addresses and token of a push object from
// the stored one: no answer returns them, so a form sends them back empty.
// cleared tells which keys were sent as null; those stay empty.
func keepPushSecrets(cur, next *config.PushSettings, cleared func(key string) bool) {
	if cur == nil || next == nil {
		return
	}
	for _, f := range []struct {
		key       string
		cur, next *string
	}{
		{"ntfyUrl", &cur.NtfyURL, &next.NtfyURL},
		{"gotifyUrl", &cur.GotifyURL, &next.GotifyURL},
		{"gotifyToken", &cur.GotifyToken, &next.GotifyToken},
		{"webhookUrl", &cur.WebhookURL, &next.WebhookURL},
	} {
		// The shown Gotify address has no login: sent back, it is unchanged.
		same := *f.next == "" || f.key == "gotifyUrl" && *f.next == withoutLogin(*f.cur)
		if same && !cleared(f.key) {
			*f.next = *f.cur
		}
	}
}

// mergeObjectPatch overlays the keys of a partial settings object on the
// stored one, so {"enabled":true} keeps the stored memoryMB of lowWrite. A
// null key resets that key to its default.
func mergeObjectPatch(cur any, raw json.RawMessage) (json.RawMessage, error) {
	var over map[string]json.RawMessage
	if err := json.Unmarshal(raw, &over); err != nil {
		return nil, err
	}
	b, err := json.Marshal(cur)
	if err != nil {
		return nil, err
	}
	base := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &base); err != nil {
		return nil, err
	}
	if base == nil { // nothing stored yet
		base = map[string]json.RawMessage{}
	}
	for k, v := range over {
		if isJSONNull(v) {
			delete(base, k)
			continue
		}
		base[k] = v
	}
	return json.Marshal(base)
}

// withPatchKey returns a copy of patch with key set to raw (the caller's map
// is left as it was).
func withPatchKey(patch map[string]json.RawMessage, key string, raw json.RawMessage) map[string]json.RawMessage {
	out := make(map[string]json.RawMessage, len(patch))
	for k, v := range patch {
		out[k] = v
	}
	out[key] = raw
	return out
}
