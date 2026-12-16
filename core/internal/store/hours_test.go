package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var hoursBase = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// hourRec builds a request record with users, providers, models and failures
// spread over the index, so every key dimension is exercised.
func hourRec(at time.Time, i int) RequestRecord {
	users := []struct{ id, name string }{{"u1", "Ann"}, {"u2", "Bob"}, {"u3", "Cy"}}
	u := users[i%len(users)]
	status := 200
	if i%17 == 0 {
		status = 500
	}
	return RequestRecord{
		Time:          at,
		Model:         []string{"m-a", "m-b", "m-c"}[i%3],
		AccountID:     fmt.Sprintf("acc%d", i%2),
		Provider:      []string{"opencode", "commandcode"}[i%2],
		UserID:        u.id,
		UserName:      u.name,
		Status:        status,
		LatencyMS:     int64(100 + i%50),
		Tokens:        Tokens{Input: 100 + i, Output: 10 + i%7, Cached: i % 30, CacheWrite: i % 5, Reported: true},
		EstimatedCost: 0.001 * float64(i%9+1),
	}
}

// hourFixture is 200 requests over about seven hours.
func hourFixture() []RequestRecord {
	recs := make([]RequestRecord, 0, 200)
	for i := 0; i < 200; i++ {
		recs = append(recs, hourRec(hoursBase.Add(time.Duration(i)*2*time.Minute), i))
	}
	return recs
}

// providerTotals sums requests by provider from the per-user-model rows.
func providerTotals(s *Stats) map[string]int {
	out := map[string]int{}
	for _, um := range s.PerUserModel {
		for _, ms := range um {
			out[ms.Provider] += ms.Requests
		}
	}
	return out
}

func requireSameTotals(t *testing.T, want, got *Stats) {
	t.Helper()
	if want.TotalRequests != got.TotalRequests || want.ErrorRequests != got.ErrorRequests {
		t.Fatalf("requests/errors = %d/%d, want %d/%d", got.TotalRequests, got.ErrorRequests, want.TotalRequests, want.ErrorRequests)
	}
	if want.TotalTokensIn != got.TotalTokensIn || want.TotalTokensOut != got.TotalTokensOut ||
		want.CacheReadTokens != got.CacheReadTokens || want.CacheWriteTokens != got.CacheWriteTokens {
		t.Fatalf("tokens in/out/cache = %d/%d/%d/%d, want %d/%d/%d/%d",
			got.TotalTokensIn, got.TotalTokensOut, got.CacheReadTokens, got.CacheWriteTokens,
			want.TotalTokensIn, want.TotalTokensOut, want.CacheReadTokens, want.CacheWriteTokens)
	}
	if math.Abs(want.EstimatedCost-got.EstimatedCost) > 1e-9 {
		t.Fatalf("cost = %v, want %v", got.EstimatedCost, want.EstimatedCost)
	}
	if len(want.PerUser) != len(got.PerUser) {
		t.Fatalf("users = %d, want %d", len(got.PerUser), len(want.PerUser))
	}
	for id, w := range want.PerUser {
		g := got.PerUser[id]
		if g == nil || g.Requests != w.Requests || g.ErrorRequests != w.ErrorRequests || g.Tokens != w.Tokens ||
			math.Abs(g.EstimatedCost-w.EstimatedCost) > 1e-9 {
			t.Fatalf("user %s = %+v, want %+v", id, g, w)
		}
	}
	for name, w := range want.PerModel {
		g := got.PerModel[name]
		if g == nil || g.Requests != w.Requests || g.Tokens != w.Tokens || g.ErrorRequests != w.ErrorRequests {
			t.Fatalf("model %s = %+v, want %+v", name, g, w)
		}
	}
	wp, gp := providerTotals(want), providerTotals(got)
	for p, n := range wp {
		if gp[p] != n {
			t.Fatalf("provider %s requests = %d, want %d", p, gp[p], n)
		}
	}
}

func addAll(t *testing.T, s *Store, recs []RequestRecord) {
	t.Helper()
	for _, r := range recs {
		if err := s.RecordRequest(r); err != nil {
			t.Fatal(err)
		}
	}
}

func lowWrite(t *testing.T, s *Store) {
	t.Helper()
	if err := s.SetMode(StorageMode{LowWrite: true, RequestsBytes: 4 << 20, BodiesBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
}

// writeRequestsLog writes records as the request log's JSON lines.
func writeRequestsLog(t *testing.T, path string, recs []RequestRecord) {
	t.Helper()
	var b strings.Builder
	for _, r := range recs {
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
		b.WriteByte('\n')
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestHistoryLowWriteSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	lowWrite(t, s)
	recs := hourFixture()
	addAll(t, s, recs)
	if n := len(s.History()); n != 200 {
		t.Fatalf("before restart History = %d rows, want 200", n)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	got := s2.History()
	requireSameTotals(t, BuildStatsQuery(recs, StatsQuery{}), BuildStatsQuery(got, StatsQuery{}))
	for _, r := range got {
		if !r.hourly {
			t.Fatalf("after restart the request list is empty, but got a list record %+v", r)
		}
	}
}

func TestHistoryNormalModeMatchesListAndTrimmedList(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	recs := hourFixture()
	addAll(t, s, recs)
	full := s.History()
	if len(full) != 200 {
		t.Fatalf("full list History = %d, want 200 (no synthetic rows)", len(full))
	}
	requireSameTotals(t, BuildStatsQuery(recs, StatsQuery{}), BuildStatsQuery(full, StatsQuery{}))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// The request list keeps only its newest 50 records; the hourly rows fill
	// the rest without double counting the 50 that are still listed.
	writeRequestsLog(t, filepath.Join(dir, "requests.log"), recs[150:])
	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	requireSameTotals(t, BuildStatsQuery(recs, StatsQuery{}), BuildStatsQuery(s2.History(), StatsQuery{}))
}

func TestHistoryAfterKillKeepsFlushedHours(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	lowWrite(t, s)
	recs := hourFixture()
	addAll(t, s, recs[:100])
	if err := s.Hours.Flush(); err != nil {
		t.Fatal(err)
	}
	addAll(t, s, recs[100:]) // not flushed; the process is "killed" here (no Close)

	// A torn last line, as a power cut leaves it.
	path := filepath.Join(dir, hoursFileName)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"hour":"2026-12-0`); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	requireSameTotals(t, BuildStatsQuery(recs[:100], StatsQuery{}), BuildStatsQuery(s2.History(), StatsQuery{}))
	// The next append must start on a fresh line and must not corrupt.
	addAll(t, s2, recs[100:101])
	if err := s2.Close(); err != nil {
		t.Fatal(err)
	}
	s3, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s3.Close()
	requireSameTotals(t, BuildStatsQuery(recs[:101], StatsQuery{}), BuildStatsQuery(s3.History(), StatsQuery{}))
}

func TestHourFileIsOwnerOnlyAndSeededOnce(t *testing.T) {
	dir := t.TempDir()
	recs := hourFixture()
	lg, err := NewRequestLog(filepath.Join(dir, "requests.log"), DefaultMaxLogBytes)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range recs {
		if err := lg.Append(r); err != nil {
			t.Fatal(err)
		}
	}
	_ = lg.Close()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	requireSameTotals(t, BuildStatsQuery(recs, StatsQuery{}), BuildStatsQuery(s.History(), StatsQuery{}))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(dir, hoursFileName))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("usage-hours.jsonl mode = %v, want 0600", fi.Mode().Perm())
	}
	// Second open: the file exists, so nothing is seeded again.
	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	requireSameTotals(t, BuildStatsQuery(recs, StatsQuery{}), BuildStatsQuery(s2.History(), StatsQuery{}))
}

func TestHourFileCompactsStaleRowsAndSkipsBadClock(t *testing.T) {
	dir := t.TempDir()
	now := time.Now().UTC().Truncate(time.Hour)
	line := func(h time.Time, req int64) string {
		data, _ := json.Marshal(hourLine{Hour: h, UserID: "u1", Model: "m", Requests: req})
		return string(data) + "\n"
	}
	content := line(now.AddDate(0, 0, -500), 7) + line(now.Add(-time.Hour), 3) + line(time.Unix(0, 0), 9)
	path := filepath.Join(dir, hoursFileName)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	st := BuildStatsQuery(s.History(), StatsQuery{})
	if st.TotalRequests != 3 {
		t.Fatalf("requests = %d, want 3 (stale and 1970 rows skipped)", st.TotalRequests)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(data), "\n"); n != 1 {
		t.Fatalf("compacted file has %d lines, want 1", n)
	}
}

func TestHistorySinceWindowCountsEachRequestOnce(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	h := hoursBase.Add(10 * time.Hour)
	a, b := hourRec(h.Add(10*time.Minute), 1), hourRec(h.Add(50*time.Minute), 2)
	addAll(t, s, []RequestRecord{a, b})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	// Only the later record stays in the list.
	writeRequestsLog(t, filepath.Join(dir, "requests.log"), []RequestRecord{b})
	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	// Starts inside hour h: the list part is exact (b), the hour's residual
	// (a) is included once because its hour overlaps the window.
	if n := BuildStatsQuery(s2.HistorySince(h.Add(30*time.Minute)), StatsQuery{}).TotalRequests; n != 2 {
		t.Fatalf("mid-hour window = %d requests, want 2", n)
	}
	// Starts at the end of hour h: nothing of that hour is in the window.
	if n := BuildStatsQuery(s2.HistorySince(h.Add(time.Hour)), StatsQuery{}).TotalRequests; n != 0 {
		t.Fatalf("window after the hour = %d requests, want 0", n)
	}
}

func TestSyntheticRowsCountAndSkipLatency(t *testing.T) {
	recs := []RequestRecord{
		{Time: hoursBase, Status: 200, Count: 3, hourly: true, UserID: "u1", Model: "m"},
		{Time: hoursBase, Status: 200, LatencyMS: 100, UserID: "u1", Model: "m"},
	}
	st := BuildStatsQuery(recs, StatsQuery{})
	if st.TotalRequests != 4 || st.PerUser["u1"].Requests != 4 || st.PerModel["m"].Requests != 4 {
		t.Fatalf("requests = %d/%d/%d, want 4 everywhere", st.TotalRequests, st.PerUser["u1"].Requests, st.PerModel["m"].Requests)
	}
	if st.AvgLatencyMS != 100 {
		t.Fatalf("avg latency = %v, want 100 (summary rows carry no latency)", st.AvgLatencyMS)
	}
	if (RequestRecord{}).Requests() != 1 || (RequestRecord{Count: 5}).Requests() != 5 {
		t.Fatal("Requests() must be 1 for Count 0 and Count otherwise")
	}
}

func TestHourLogConcurrentAddAndFlushLosesNothing(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	lowWrite(t, s)
	recs := hourFixture()
	var wg sync.WaitGroup
	for g := 0; g < 4; g++ {
		wg.Add(1)
		go func(part []RequestRecord) {
			defer wg.Done()
			for _, r := range part {
				if err := s.RecordRequest(r); err != nil {
					t.Error(err)
					return
				}
			}
		}(recs[g*50 : (g+1)*50])
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 20; i++ {
			if err := s.Hours.Flush(); err != nil {
				t.Error(err)
				return
			}
			_ = s.History()
		}
	}()
	wg.Wait()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	requireSameTotals(t, BuildStatsQuery(recs, StatsQuery{}), BuildStatsQuery(s2.History(), StatsQuery{}))
}

// "Last 30 minutes" right after a restart: the hour that overlaps the window
// is on the page in the totals, per user, in the chart and in the user series.
func TestStatisticsKeepTheOverlappingHour(t *testing.T) {
	dir := t.TempDir()
	st, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetMode(StorageMode{LowWrite: true, RequestsBytes: 1 << 20, BodiesBytes: 1 << 20}); err != nil {
		t.Fatal(err)
	}
	hour := time.Now().UTC().Truncate(time.Hour)
	for i := range 4 {
		_ = st.RecordRequest(RequestRecord{Time: hour.Add(time.Duration(i) * time.Second), UserID: "u", UserName: "U", AccountID: "a", Provider: "p", Model: "m", Status: 200, Tokens: Tokens{Input: 10, Output: 5}})
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if st, err = New(dir); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	since := hour.Add(20 * time.Minute)
	recs := st.HistorySince(since)
	stats := BuildStatsQuery(recs, StatsQuery{Since: since})
	if stats.TotalRequests != 4 || stats.TotalTokensIn != 40 || stats.PerUser["u"] == nil || stats.PerUser["u"].Requests != 4 {
		t.Errorf("totals = %d requests, %d in, user %+v; want 4, 40, 4", stats.TotalRequests, stats.TotalTokensIn, stats.PerUser["u"])
	}
	n := 0
	for _, b := range BuildSeries(recs, SeriesQuery{Since: since, Until: hour.Add(time.Hour), Bucket: 5 * time.Minute}).Buckets {
		n += b.Requests
	}
	if n != 4 {
		t.Errorf("chart shows %d requests, want 4", n)
	}
	n = 0
	for _, b := range BuildUserTimeSeries(recs, since, "u", "", time.Hour).Buckets {
		n += b.Requests
	}
	if n != 4 {
		t.Errorf("user series shows %d requests, want 4", n)
	}
}

// A write that fails half way is taken back, so the retry counts nothing twice.
func TestHoursFailedWriteIsNotCountedTwice(t *testing.T) {
	path := filepath.Join(t.TempDir(), hoursFileName)
	h, err := openHourLog(path, func() []RequestRecord { return nil }, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	h.add(RequestRecord{Time: time.Now(), UserID: "u", Status: 200})
	h.write = func(f *os.File, b []byte) (int, error) {
		n, _ := f.Write(b) // everything lands, then the disk reports an error
		return n, errors.New("no space left on device")
	}
	if h.Flush() == nil {
		t.Fatal("the failed write was not reported")
	}
	h.write = nil
	if err := h.Flush(); err != nil {
		t.Fatal(err)
	}
	again, err := openHourLog(path, func() []RequestRecord { return nil }, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	total := int64(0)
	for _, v := range again.rows {
		total += v.Requests
	}
	if total != 1 {
		t.Errorf("%d requests on disk, want 1", total)
	}
}
