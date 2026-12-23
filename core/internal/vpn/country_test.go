package vpn

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

const testCountriesJSON = `[
 {"id":81,"name":"Germany","code":"DE","serverCount":281},
 {"id":10,"name":"Armenia","code":"AM","serverCount":4},
 {"id":228,"name":"United States","code":"US","serverCount":1900}]`

// nordFake serves NordVPN's countries list and server lists. servers maps a
// country id to the JSON it answers; failing makes every call a 503.
type nordFake struct {
	srv       *httptest.Server
	countries atomic.Int32
	failing   atomic.Bool
	mu        sync.Mutex
	queries   []string
}

func newNordFake(t *testing.T, servers map[string]string) *nordFake {
	t.Helper()
	f := &nordFake{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.failing.Load() {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		f.mu.Lock()
		f.queries = append(f.queries, r.URL.Path+"?"+r.URL.RawQuery)
		f.mu.Unlock()
		if strings.HasSuffix(r.URL.Path, "/countries") {
			f.countries.Add(1)
			_, _ = w.Write([]byte(testCountriesJSON))
			return
		}
		body, ok := servers[r.URL.Query().Get("filters[country_id]")]
		if !ok {
			body = "[]"
		}
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(f.srv.Close)
	oldC, oldR, oldS := nordAPICountries, nordAPIRecommend, nordAPIServers
	nordAPICountries = f.srv.URL + "/v1/servers/countries"
	nordAPIRecommend = f.srv.URL + "/v1/servers/recommendations"
	nordAPIServers = f.srv.URL + "/v1/servers"
	resetCountriesCache()
	t.Cleanup(func() {
		nordAPICountries, nordAPIRecommend, nordAPIServers = oldC, oldR, oldS
		resetCountriesCache()
	})
	return f
}

func nordServer(host, station, country string) string {
	return fmt.Sprintf(`{"hostname":%q,"station":%q,"status":"online","locations":[{"country":{"code":%q}}]}`, host, station, country)
}

// The country list comes from NordVPN, sorted by name, and is kept: a second
// call does not ask again, and an older copy is used when NordVPN is down.
func TestNordCountries(t *testing.T) {
	f := newNordFake(t, nil)
	list, err := NordCountries(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := []string{}
	for _, c := range list {
		got = append(got, fmt.Sprintf("%s %s %d", c.Code, c.Name, c.Servers))
	}
	if strings.Join(got, ",") != "AM Armenia 4,DE Germany 281,US United States 1900" {
		t.Fatalf("countries = %v", got)
	}
	if _, err := NordCountries(context.Background()); err != nil || f.countries.Load() != 1 {
		t.Fatalf("second call asked NordVPN again (%d calls, %v)", f.countries.Load(), err)
	}
	expireCountriesCache()
	f.failing.Store(true)
	if list, err := NordCountries(context.Background()); err != nil || len(list) != 3 {
		t.Fatalf("NordVPN down: %d countries, %v; want the older copy", len(list), err)
	}
	resetCountriesCache()
	if _, err := NordCountries(context.Background()); err == nil {
		t.Fatal("no copy and NordVPN down gave no error")
	}
}

// Servers come only from the chosen country, on different /24 networks
// first; an unknown or empty country is an error, never another country.
func TestCountryHostnames(t *testing.T) {
	f := newNordFake(t, map[string]string{
		"81": "[" + strings.Join([]string{
			nordServer("de1.nordvpn.com", "10.0.1.1", "DE"),
			nordServer("de2.nordvpn.com", "10.0.1.2", "DE"),
			nordServer("de3.nordvpn.com", "10.0.2.1", "DE"),
			nordServer("us9.nordvpn.com", "10.9.9.9", "US"),
		}, ",") + "]",
	})
	hosts, err := CountryHostnames(context.Background(), "de", 2)
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 2 || !strings.HasPrefix(hosts[0], "de") || !strings.HasPrefix(hosts[1], "de") {
		t.Fatalf("hosts = %v", hosts)
	}
	if (hosts[0] == "de1" || hosts[0] == "de2") == (hosts[1] == "de1" || hosts[1] == "de2") {
		t.Fatalf("hosts %v share a /24 while another network was free", hosts)
	}
	f.mu.Lock()
	q := strings.Join(f.queries, " ")
	f.mu.Unlock()
	if !strings.Contains(q, "filters[country_id]=81") || !strings.Contains(q, "openvpn_udp") {
		t.Fatalf("queries = %s", q)
	}
	// More than there are networks: filled with the same country's servers.
	if hosts, err := CountryHostnames(context.Background(), "DE", 3); err != nil || len(hosts) != 3 || strings.Contains(strings.Join(hosts, ","), "us9") {
		t.Fatalf("3 hosts = %v, %v", hosts, err)
	}
	if _, err := CountryHostnames(context.Background(), "XX", 1); err == nil || !strings.Contains(err.Error(), "XX") {
		t.Fatalf("unknown country: %v", err)
	}
	if _, err := CountryHostnames(context.Background(), "AM", 1); err == nil {
		t.Fatal("a country without servers gave no error")
	}
}

// countryExec fakes docker for the country tests: containers run, their
// country label is label[name], and run/rm calls are recorded.
type countryExec struct {
	mu    sync.Mutex
	label map[string]string
	runs  []string
	rms   int
}

func (c *countryExec) exec(t *testing.T, imageHash string) func(ctx context.Context, args ...string) ([]byte, error) {
	base := fakeExecOK(t, nil)
	return func(ctx context.Context, args ...string) ([]byte, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		key := strings.Join(args, " ")
		switch {
		case args[0] == "image":
			return []byte(imageHash + "\n"), nil
		case args[0] == "inspect" && strings.Contains(key, countryLabel):
			return []byte(c.label[args[len(args)-1]] + "\n"), nil
		case args[0] == "run":
			c.runs = append(c.runs, key)
			name := ""
			for i, a := range args {
				if a == "--name" {
					name = args[i+1]
				}
			}
			c.label[name] = ""
			for i, a := range args {
				if a == "--label" && strings.HasPrefix(args[i+1], countryLabel+"=") {
					c.label[name] = strings.TrimPrefix(args[i+1], countryLabel+"=")
				}
			}
		case args[0] == "rm":
			c.rms++
		}
		return base(ctx, args...)
	}
}

func stubNordForSync(t *testing.T, hostsErr error) *[]string {
	t.Helper()
	var asked []string
	oldC, oldR, oldO := CountryHostsFunc, GetRecommendedHostsFunc, FetchOVPNFunc
	CountryHostsFunc = func(ctx context.Context, code string, count int) ([]string, error) {
		asked = append(asked, code)
		if hostsErr != nil {
			return nil, hostsErr
		}
		return []string{strings.ToLower(code) + "1", strings.ToLower(code) + "2", strings.ToLower(code) + "3"}[:min(count, 3)], nil
	}
	GetRecommendedHostsFunc = func(ctx context.Context, count int) ([]string, error) {
		asked = append(asked, "any")
		return []string{"us1", "us2", "us3"}[:count], nil
	}
	FetchOVPNFunc = func(ctx context.Context, host string) (string, error) { return "remote " + host + "\n", nil }
	t.Cleanup(func() { CountryHostsFunc, GetRecommendedHostsFunc, FetchOVPNFunc = oldC, oldR, oldO })
	return &asked
}

func globalManager(t *testing.T, country string) *DockerManager {
	m := NewDockerManager(t.TempDir(), nil)
	m.SetGlobalVPN(&config.GlobalVPNConfig{Enabled: true, AuthUser: "svc-user", AuthPass: "svc-pass", Country: country})
	return m
}

var oneAccount = []VPNAccountRef{{ID: "a1", Name: "A", Enabled: true}}

// With a country, the exits come from that country; the container carries
// it, and a country change replaces a running container.
func TestSyncAccountsGlobalCountry(t *testing.T) {
	asked := stubNordForSync(t, nil)
	_, hash, _ := imageContext(imageDockerfile, imageEntrypoint)
	ce := &countryExec{label: map[string]string{}}
	m := globalManager(t, "DE")
	m.SetExecFn(ce.exec(t, hash))

	if err := m.SyncAccounts(oneAccount); err != nil {
		t.Fatal(err)
	}
	if len(ce.runs) != 1 || !strings.Contains(ce.runs[0], "--label "+countryLabel+"=DE") {
		t.Fatalf("runs = %v", ce.runs)
	}
	if st := m.List()["a1"]; st.Country != "DE" || st.Error != "" {
		t.Fatalf("status = %+v", st)
	}
	if strings.Join(*asked, ",") != "DE" {
		t.Fatalf("asked NordVPN for %v, want only DE", *asked)
	}
	// Same country: the running container is kept.
	if err := m.SyncAccounts(oneAccount); err != nil || len(ce.runs) != 1 {
		t.Fatalf("same country: runs = %d, %v", len(ce.runs), err)
	}
	// Another country: replaced.
	m.SetGlobalVPN(&config.GlobalVPNConfig{Enabled: true, AuthUser: "svc-user", AuthPass: "svc-pass", Country: "US"})
	if err := m.SyncAccounts(oneAccount); err != nil {
		t.Fatal(err)
	}
	if len(ce.runs) != 2 || !strings.Contains(ce.runs[1], countryLabel+"=US") {
		t.Fatalf("after the change runs = %v", ce.runs)
	}
	// Back to any country: replaced again, and the old recommendation is used.
	m.SetGlobalVPN(&config.GlobalVPNConfig{Enabled: true, AuthUser: "svc-user", AuthPass: "svc-pass"})
	if err := m.SyncAccounts(oneAccount); err != nil {
		t.Fatal(err)
	}
	if len(ce.runs) != 3 || m.List()["a1"].Country != "" || (*asked)[len(*asked)-1] != "any" {
		t.Fatalf("any country: runs = %v, asked %v", ce.runs, *asked)
	}
}

// No servers for the country: the VPN shows why, and no exit in another
// country is started.
func TestSyncAccountsCountryWithoutServers(t *testing.T) {
	stubNordForSync(t, errors.New("NordVPN lists no OpenVPN servers in AM"))
	_, hash, _ := imageContext(imageDockerfile, imageEntrypoint)
	ce := &countryExec{label: map[string]string{}}
	m := globalManager(t, "AM")
	m.SetExecFn(ce.exec(t, hash))
	_ = m.SyncAccounts(oneAccount)
	st := m.List()["a1"]
	if len(ce.runs) != 0 || !strings.Contains(st.Error, "AM") || st.Connected {
		t.Fatalf("runs %v, status %+v", ce.runs, st)
	}
}

func resetCountriesCache() {
	countriesCache.Lock()
	countriesCache.list, countriesCache.at = nil, time.Time{}
	countriesCache.Unlock()
}

func expireCountriesCache() {
	countriesCache.Lock()
	countriesCache.at = time.Time{}
	countriesCache.Unlock()
}
