package vpn

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// nordAPICountries lists the countries NordVPN has servers in.
var nordAPICountries = "https://api.nordvpn.com/v1/servers/countries"

// countryLabel marks a VPN container with the NordVPN country it was made
// for ("" = NordVPN's recommendation), so a country change replaces it.
const countryLabel = "goproxy.vpn.country"

// countriesTTL is how long the country list is kept.
const countriesTTL = 24 * time.Hour

// NordCountry is a country NordVPN has servers in.
type NordCountry struct {
	ID      int    `json:"-"`
	Code    string `json:"code"`
	Name    string `json:"name"`
	Servers int    `json:"servers"`
}

var countriesCache struct {
	sync.Mutex
	list []NordCountry
	at   time.Time
}

// NordCountriesFunc is NordCountries; tests replace it.
var NordCountriesFunc = NordCountries

// NordCountries returns the countries NordVPN has servers in, sorted by
// name. The list is kept for a day; when NordVPN cannot be reached an older
// copy is used.
func NordCountries(ctx context.Context) ([]NordCountry, error) {
	countriesCache.Lock()
	defer countriesCache.Unlock()
	if countriesCache.list != nil && time.Since(countriesCache.at) < countriesTTL {
		return countriesCache.list, nil
	}
	list, err := fetchNordCountries(ctx)
	if err != nil {
		if countriesCache.list != nil {
			return countriesCache.list, nil
		}
		return nil, err
	}
	countriesCache.list, countriesCache.at = list, time.Now()
	return list, nil
}

func fetchNordCountries(ctx context.Context) ([]NordCountry, error) {
	ctx2, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx2, http.MethodGet, nordAPICountries, nil)
	if err != nil {
		return nil, err
	}
	resp, err := nordHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("nord api %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	var raw []struct {
		ID          int    `json:"id"`
		Name        string `json:"name"`
		Code        string `json:"code"`
		ServerCount int    `json:"serverCount"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, fmt.Errorf("parse nord countries: %w", err)
	}
	out := make([]NordCountry, 0, len(raw))
	for _, c := range raw {
		code := strings.ToUpper(strings.TrimSpace(c.Code))
		if c.ID == 0 || len(code) != 2 || c.Name == "" {
			continue
		}
		out = append(out, NordCountry{ID: c.ID, Code: code, Name: c.Name, Servers: c.ServerCount})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("nord api: no countries")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// CountryHostsFunc is CountryHostnames; tests replace it.
var CountryHostsFunc = CountryHostnames

// CountryHostnames returns up to count NordVPN OpenVPN servers (bare names
// like "de1234") in the country with this code, on different /24 networks
// where there are enough. It never returns a server of another country.
func CountryHostnames(ctx context.Context, code string, count int) ([]string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if count <= 0 {
		return nil, nil
	}
	countries, err := NordCountriesFunc(ctx)
	if err != nil {
		return nil, fmt.Errorf("NordVPN's country list: %w", err)
	}
	id := 0
	for _, c := range countries {
		if c.Code == code {
			id = c.ID
		}
	}
	if id == 0 {
		return nil, fmt.Errorf("NordVPN has no servers in %s", code)
	}
	q := "?limit=100&filters[servers_technologies][identifier]=openvpn_udp&filters[country_id]=" + strconv.Itoa(id)
	infos, err := fetchNordHostsFromURL(ctx, nordAPIRecommend+q)
	if err != nil || len(infos) == 0 {
		infos, err = fetchNordHostsFromURL(ctx, nordAPIServers+q)
	}
	var inCountry []nordHostInfo
	for _, hi := range infos {
		if hi.Country == "" || strings.EqualFold(hi.Country, code) {
			inCountry = append(inCountry, hi)
		}
	}
	if len(inCountry) == 0 {
		if err != nil {
			return nil, fmt.Errorf("NordVPN servers in %s: %w", code, err)
		}
		return nil, fmt.Errorf("NordVPN lists no OpenVPN servers in %s", code)
	}
	// Servers on different networks first, then the rest of the country.
	distinct := dedupBySubnet(inCountry)
	rand.Shuffle(len(distinct), func(i, j int) { distinct[i], distinct[j] = distinct[j], distinct[i] })
	var hosts []string
	seen := map[string]bool{}
	add := func(h string) {
		if len(hosts) < count && !seen[h] {
			seen[h] = true
			hosts = append(hosts, h)
		}
	}
	for _, hi := range distinct {
		add(hi.Host)
	}
	for _, hi := range inCountry {
		add(hi.Host)
	}
	return hosts, nil
}
