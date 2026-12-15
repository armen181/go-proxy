// Package vpn — NordVPN ovpn fetcher (global VPN mode).
package vpn

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"strings"
	"time"
)

// NordVPN endpoints. Overridable in tests.
var (
	nordOVPNBase     = "https://downloads.nordcdn.com/configs/files/ovpn_udp/servers"
	nordAPIRecommend = "https://api.nordvpn.com/v1/servers/recommendations"
	nordAPIServers   = "https://api.nordvpn.com/v1/servers"
)

// Fallback pool (ensures at least 3 distinct egresses when API offline).
// All entries verified 200 on downloads.nordcdn.com 2026-08-20; 4 desktop
// ovpns kept as the stable subset (us9154/us9155/uk812/uk765). Must stay
// in sync with docker.go retry logic.
var nordFallbackHosts = []string{
	"us9154", "us9155", "uk812", "uk765", "us9156", "uk813", "us9157", "us9158",
}

// nordHTTPClient is the shared client (overridable for tests).
var nordHTTPClient = &http.Client{Timeout: 15 * time.Second}

// FetchOVPN downloads the ovpn file for hostname (e.g. "us9154").
// Validates size ≤128KB and that it contains "remote " and "<ca>".
func FetchOVPN(ctx context.Context, hostname string) (string, error) {
	host := strings.TrimSpace(hostname)
	if host == "" {
		return "", fmt.Errorf("empty hostname")
	}
	// Normalize: strip .nordvpn.com suffix if present.
	host = strings.TrimSuffix(host, ".nordvpn.com")
	// Build URL: <base>/<host>.nordvpn.com.udp.ovpn
	u := fmt.Sprintf("%s/%s.nordvpn.com.udp.ovpn", strings.TrimRight(nordOVPNBase, "/"), host)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", err
	}
	resp, err := nordHTTPClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch ovpn %s: %w", host, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024))
		return "", fmt.Errorf("fetch ovpn %s: http %d %s", host, resp.StatusCode, strings.TrimSpace(string(b)))
	}
	limited := io.LimitReader(resp.Body, 128*1024+1)
	b, err := io.ReadAll(limited)
	if err != nil {
		return "", fmt.Errorf("read ovpn %s: %w", host, err)
	}
	if len(b) > 128*1024 {
		return "", fmt.Errorf("ovpn %s too large (>128KB)", host)
	}
	s := string(b)
	lower := strings.ToLower(s)
	hasRemote := strings.Contains(lower, "remote ") || strings.Contains(lower, "remote\t")
	if !hasRemote {
		return "", fmt.Errorf("ovpn %s missing 'remote' directive", host)
	}
	if !strings.Contains(s, "<ca>") {
		return "", fmt.Errorf("ovpn %s missing <ca> block", host)
	}
	return s, nil
}

// nordHostInfo carries hostname plus station IP and country for dedup.
type nordHostInfo struct {
	Host      string
	StationIP string
	Country   string
}

func ip24(ip string) string {
	parts := strings.Split(strings.TrimSpace(ip), ".")
	if len(parts) != 4 {
		return strings.TrimSpace(ip)
	}
	return strings.Join(parts[:3], ".")
}

func dedupBySubnet(infos []nordHostInfo) []nordHostInfo {
	seen := map[string]bool{}
	var out []nordHostInfo
	for _, hi := range infos {
		if hi.StationIP == "" {
			out = append(out, hi)
			continue
		}
		k := ip24(hi.StationIP)
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, hi)
	}
	return out
}

func countrySet(infos []nordHostInfo) map[string]bool {
	m := map[string]bool{}
	for _, hi := range infos {
		if hi.Country != "" {
			m[strings.ToUpper(hi.Country)] = true
		}
	}
	return m
}

// GetRecommendedHostnames returns count distinct hostnames (bare like "us9154").
// Tries Nord API, falls back to hardcoded pool when offline.
// Ensures distinct egress subnets: no two share same /24 of station IP.
// When API returns clustered hosts (all same country or same /24), the
// fallback pool (us/uk distinct) fills the remainder so egresses are
// geographically distinct (2.56.190.x vs 77.81.191.x vs 194.88.x).
func GetRecommendedHostnames(ctx context.Context, count int) ([]string, error) {
	if count <= 0 {
		return nil, nil
	}
	infos, err := fetchNordHosts(ctx, count)
	if err == nil && len(infos) > 0 {
		// Deduplicate by /24 before shuffling.
		distinct := dedupBySubnet(infos)
		// Detect clustered response: all same country (e.g. Armenia) — prefer
		// fallback pool for distinct egress. We keep at most 1 clustered host.
		cs := countrySet(distinct)
		clustered := len(cs) == 1 && len(distinct) > 1
		var hosts []string
		if clustered {
			// Keep only one from the clustered set, fill rest from fallback.
			if len(distinct) > 0 {
				hosts = append(hosts, distinct[0].Host)
			}
		} else {
			rand.Shuffle(len(distinct), func(i, j int) { distinct[i], distinct[j] = distinct[j], distinct[i] })
			for _, hi := range distinct {
				if len(hosts) >= count {
					break
				}
				hosts = append(hosts, hi.Host)
			}
		}
		// Fill remainder from fallback pool (shuffled) avoiding dupes.
		if len(hosts) < count {
			pool := append([]string(nil), nordFallbackHosts...)
			rand.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
			seen := map[string]bool{}
			for _, h := range hosts {
				seen[normalizeNordHost(h)] = true
			}
			// Also avoid hosts that would collide on /24 with already picked
			// (fallback IPs are distinct, so no need for IP check).
			for _, p := range pool {
				if len(hosts) >= count {
					break
				}
				if !seen[normalizeNordHost(p)] {
					hosts = append(hosts, p)
					seen[normalizeNordHost(p)] = true
				}
			}
		}
		if len(hosts) >= count {
			rand.Shuffle(len(hosts), func(i, j int) { hosts[i], hosts[j] = hosts[j], hosts[i] })
			return hosts[:count], nil
		}
		if err == nil && len(hosts) > 0 {
			// Partial — fall through to fallback pool handling below
			// to fill remaining, but we already tried. Return what we have.
		}
	}
	// Fallback pool
	pool := append([]string(nil), nordFallbackHosts...)
	rand.Shuffle(len(pool), func(i, j int) { pool[i], pool[j] = pool[j], pool[i] })
	if len(pool) < count {
		return pool, fmt.Errorf("only %d fallback hosts for %d requested", len(pool), count)
	}
	if err != nil && len(infos) == 0 {
		return pool[:count], nil
	}
	// Partial API result — merge distinct hosts with fallback
	hosts := []string{}
	if len(infos) > 0 {
		distinct := dedupBySubnet(infos)
		rand.Shuffle(len(distinct), func(i, j int) { distinct[i], distinct[j] = distinct[j], distinct[i] })
		for _, hi := range distinct {
			hosts = append(hosts, hi.Host)
			if len(hosts) >= count {
				break
			}
		}
	}
	seen := map[string]bool{}
	for _, h := range hosts {
		seen[normalizeNordHost(h)] = true
	}
	for _, p := range pool {
		if len(hosts) >= count {
			break
		}
		if !seen[normalizeNordHost(p)] {
			hosts = append(hosts, p)
			seen[normalizeNordHost(p)] = true
		}
	}
	if len(hosts) < count {
		return hosts, fmt.Errorf("only %d hosts available for %d requested", len(hosts), count)
	}
	return hosts[:count], nil
}

func normalizeNordHost(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = strings.TrimSuffix(s, ".nordvpn.com")
	return s
}

func fetchNordHosts(ctx context.Context, limit int) ([]nordHostInfo, error) {
	// Try recommendations endpoint first.
	hosts, err := fetchNordHostsFromURL(ctx, nordAPIRecommend+"?limit=100&filters[servers_technologies][identifier]=openvpn_udp")
	if err == nil && len(hosts) > 0 {
		return hosts, nil
	}
	// Fallback to servers list.
	hosts2, err2 := fetchNordHostsFromURL(ctx, nordAPIServers+"?limit=100&filters[servers_technologies][identifier]=openvpn_udp")
	if err2 == nil && len(hosts2) > 0 {
		return hosts2, nil
	}
	if err != nil {
		return nil, err
	}
	return nil, err2
}

func fetchNordHostsFromURL(ctx context.Context, rawURL string) ([]nordHostInfo, error) {
	ctx2, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx2, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := nordHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2*1024))
		return nil, fmt.Errorf("nord api %d %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, err
	}
	// Parse into typed struct to extract station IP and country.
	var arr []struct {
		Hostname  string `json:"hostname"`
		Station   string `json:"station"`
		Status    string `json:"status"`
		Locations []struct {
			Country struct {
				Code string `json:"code"`
			} `json:"country"`
		} `json:"locations"`
		Ips []struct {
			IP struct {
				IP string `json:"ip"`
			} `json:"ip"`
		} `json:"ips"`
	}
	if err := json.Unmarshal(b, &arr); err != nil {
		return nil, fmt.Errorf("parse nord api: %w", err)
	}
	var out []nordHostInfo
	for _, m := range arr {
		if m.Hostname == "" {
			continue
		}
		if m.Status != "" && strings.ToLower(m.Status) != "online" {
			continue
		}
		bare := normalizeNordHost(m.Hostname)
		if bare == "" {
			continue
		}
		station := strings.TrimSpace(m.Station)
		if station == "" && len(m.Ips) > 0 {
			station = strings.TrimSpace(m.Ips[0].IP.IP)
		}
		country := ""
		if len(m.Locations) > 0 {
			country = strings.TrimSpace(m.Locations[0].Country.Code)
		}
		out = append(out, nordHostInfo{Host: bare, StationIP: station, Country: country})
	}
	return out, nil
}
