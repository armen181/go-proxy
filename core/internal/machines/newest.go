package machines

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// NewestURLs is where the newest versions are published. Both are public and
// get no more than the request itself.
type NewestURLs struct {
	Opencode string // {"version": "2.6.7"}, asked by the opencode installer too
	DSH      string // npm's dist-tags: {"latest": "0.3.0"}
}

// PublicNewestURLs are the real addresses.
var PublicNewestURLs = NewestURLs{
	Opencode: "https://opencode.ai/update/api/latest/cli/npm",
	DSH:      "https://registry.npmjs.org/-/package/@deepseek-ai/dsh/dist-tags",
}

// Newest holds the newest published versions ("" = not known).
type Newest struct {
	Opencode, DSH string
	Checked       time.Time
}

const (
	newestEvery = 24 * time.Hour
	newestRetry = 10 * time.Minute // after a failed try
)

// Newest returns the newest versions as last asked.
func (s *Service) Newest() Newest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.newest
}

// refreshNewest asks for the newest versions once a day, when there is a PC to
// compare them with. What cannot be read keeps its last value.
func (s *Service) refreshNewest(ctx context.Context) {
	now := s.now()
	s.mu.Lock()
	due := !now.Before(s.newestNext)
	if due {
		s.newestNext = now.Add(newestEvery)
	}
	s.mu.Unlock()
	if !due || s.newestFrom == (NewestURLs{}) || len(s.live.Get().Machines) == 0 {
		return
	}
	var oc struct{ Version string }
	var dsh struct{ Latest string }
	ocErr := GetSmallJSON(ctx, s.newestFrom.Opencode, &oc)
	dshErr := GetSmallJSON(ctx, s.newestFrom.DSH, &dsh)
	s.mu.Lock()
	defer s.mu.Unlock()
	if opencodeVersionRe.MatchString(oc.Version) {
		s.newest.Opencode = oc.Version
	}
	if dshVersionRe.MatchString(dsh.Latest) {
		s.newest.DSH = dsh.Latest
	}
	s.newest.Checked = now
	if ocErr != nil || dshErr != nil {
		s.newestNext = now.Add(newestRetry)
	}
}

// GetSmallJSON reads a small JSON document from a public address.
func GetSmallJSON(ctx context.Context, url string, v any) error {
	return getSmallJSON(ctx, http.DefaultClient, url, v)
}

// GetSmallJSONFrom is GetSmallJSON from one computer of the local network: it
// connects to ip, whatever the name in url leads to, without a proxy and
// without following a redirect.
func GetSmallJSONFrom(ctx context.Context, ip net.IP, url string, v any) error {
	c := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			_, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			var d net.Dialer
			return d.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return getSmallJSON(ctx, c, url, v)
}

func getSmallJSON(ctx context.Context, c *http.Client, url string, v any) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return errors.New(resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

var versionPartsRe = regexp.MustCompile(`[.-]`)

// OlderVersion reports whether version a comes before b. A pre-release
// (0.3.0-rc.4) comes before its release; its parts are compared as numbers
// where both are numbers. False when one is not known.
func OlderVersion(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	aCore, aPre, _ := strings.Cut(a, "-")
	bCore, bPre, _ := strings.Cut(b, "-")
	if c := compareParts(aCore, bCore); c != 0 {
		return c < 0
	}
	if aPre == "" || bPre == "" {
		return aPre != "" && bPre == ""
	}
	return compareParts(aPre, bPre) < 0
}

func compareParts(a, b string) int {
	x, y := versionPartsRe.Split(a, -1), versionPartsRe.Split(b, -1)
	for i := 0; i < len(x) && i < len(y); i++ {
		n, err1 := strconv.Atoi(x[i])
		m, err2 := strconv.Atoi(y[i])
		switch {
		case err1 == nil && err2 == nil && n != m:
			return n - m
		case (err1 != nil || err2 != nil) && x[i] != y[i]:
			return strings.Compare(x[i], y[i])
		}
	}
	return len(x) - len(y)
}

// updatesOf returns the newer versions a PC could have ("" = none known).
func (s *Service) updatesOf(st Status) (opencode, dsh string) {
	n := s.Newest()
	if OlderVersion(st.OpencodeVersion, n.Opencode) {
		opencode = n.Opencode
	}
	if OlderVersion(st.DSHVersion, n.DSH) {
		dsh = n.DSH
	}
	return opencode, dsh
}

// updateAll brings the PC's opencode and dsh to their newest versions. One
// failure does not keep the other from its update.
func (s *Service) updateAll(ctx context.Context, m config.Machine, emit func(string)) error {
	st := s.Check(ctx, m.ID)
	if !st.Online {
		return errors.New("the PC is offline: " + st.Error)
	}
	newest := s.Newest()
	var errs []error
	switch {
	case st.OpencodeVersion == "":
	case newest.Opencode != "" && !OlderVersion(st.OpencodeVersion, newest.Opencode):
		emit("opencode " + st.OpencodeVersion + " is the newest version")
	default:
		emit("Updating opencode " + st.OpencodeVersion)
		errs = append(errs, s.installOrUpdate(ctx, m, ActionUpdate, emit))
	}
	switch {
	case st.DSHVersion == "":
	case m.DSHSkipVersion != "" && newest.DSH == m.DSHSkipVersion:
		emit("DeepSeek Harness stays at " + st.DSHVersion + ": this PC went back from " + newest.DSH)
	default:
		errs = append(errs, s.dshUpdate(ctx, m, emit))
	}
	st = s.CheckAuto(ctx, m.ID)
	var has []string
	if st.OpencodeVersion != "" {
		has = append(has, "opencode "+st.OpencodeVersion)
	}
	if st.DSHVersion != "" {
		has = append(has, "DSH "+st.DSHVersion)
	}
	if len(has) > 0 {
		emit("Now " + strings.Join(has, ", "))
	}
	return errors.Join(errs...)
}
