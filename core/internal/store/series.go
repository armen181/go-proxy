package store

import (
	"math"
	"sort"
	"time"
)

// NoSession selects, in SeriesQuery.SessionID, the requests without an
// opencode session ("Other traffic").
const NoSession = "-"

// SeriesQuery selects the records and bucketing of an activity series.
type SeriesQuery struct {
	// Since is the window start (zero = from the oldest matching record).
	Since time.Time
	// Until is the window end (zero = now).
	Until time.Time
	// Bucket is the bucket size (zero = BucketFor(24)).
	Bucket time.Duration
	// UserID keeps one user's requests (empty = all users).
	UserID string
	// SessionID keeps one root session, subagents included (empty = all;
	// NoSession = requests without a session).
	SessionID string
}

// SeriesBucket is one time slot. Fresh input, cached input and output are
// disjoint, so they stack without double counting.
type SeriesBucket struct {
	Time       time.Time `json:"time"`
	FreshInput int       `json:"freshInput"`
	Cached     int       `json:"cached"`
	Output     int       `json:"output"`
	Requests   int       `json:"requests"`
	Errors     int       `json:"errors"`
	// TPS is the generation speed of the bucket's measured requests (0 when
	// none was measured).
	TPS float64 `json:"tps"`

	sp speedAcc
}

// Series is a zero-filled activity series: every bucket of the window is
// present, empty ones with zeros.
type Series struct {
	BucketSeconds int64          `json:"bucketSeconds"`
	Buckets       []SeriesBucket `json:"buckets"`
}

// BucketFor picks the bucket size for a window of the given hours (0 = all):
// about 30–48 bars.
func BucketFor(hours int) time.Duration {
	switch hours {
	case 0:
		return 24 * time.Hour
	case 1:
		return 2 * time.Minute
	case 24:
		return 30 * time.Minute
	case 168:
		return 6 * time.Hour
	}
	return time.Duration(math.Ceil(float64(hours)*60/48)) * time.Minute
}

// alignDown returns the start of the bucket containing t. Buckets of one hour
// or longer align to the server's local clock (daily bars start at local
// midnight, hourly at the local hour) and the local offset is taken at the
// bucket boundary itself, so DST changes do not drift the bars. Shorter
// buckets align to the UTC grid: a half-hour or 45-minute offset zone must
// not move 2-minute buckets onto odd minutes.
func alignDown(t time.Time, size time.Duration) time.Time {
	sec := int64(size / time.Second)
	if size < time.Hour {
		return time.Unix(t.Unix()-floorMod(t.Unix(), sec), 0).UTC()
	}
	_, off := t.In(time.Local).Zone()
	start := alignLocal(t.Unix(), int64(off), sec)
	// The offset in force at the candidate start may differ (DST): realign
	// with that offset so the boundary is the local-clock boundary.
	if _, off2 := time.Unix(start, 0).In(time.Local).Zone(); off2 != off {
		start = alignLocal(t.Unix(), int64(off2), sec)
	}
	return time.Unix(start, 0).UTC()
}

// alignLocal floors unix to a multiple of sec on the local clock whose UTC
// offset is off seconds.
func alignLocal(unix, off, sec int64) int64 {
	u := unix + off
	return u - floorMod(u, sec) - off
}

// floorMod is the non-negative remainder of a / m (m > 0) with floor
// semantics, so instants before the Unix epoch align correctly.
func floorMod(a, m int64) int64 {
	return ((a % m) + m) % m
}

// nextBucketStart returns the start of the bucket after the one starting at
// b. It floors b+1.5 buckets, which lands on b+1 bucket on every grid even
// when a DST change makes the local day 23 or 25 hours long.
func nextBucketStart(b time.Time, size time.Duration) time.Time {
	return alignDown(b.Add(size+size/2), size)
}

func (q SeriesQuery) matches(rec *RequestRecord) bool {
	if q.UserID != "" && rec.UserID != q.UserID {
		return false
	}
	if rec.hourly && q.SessionID != "" {
		return false // summary rows have no session: only the unfiltered series keeps them
	}
	switch q.SessionID {
	case "":
		return true
	case NoSession:
		return SessionKey(rec) == ""
	default:
		return SessionKey(rec) == q.SessionID
	}
}

// BuildSeries buckets the records selected by q.
func BuildSeries(recs []RequestRecord, q SeriesQuery) *Series {
	if q.Bucket <= 0 {
		q.Bucket = BucketFor(24)
	}
	if q.Until.IsZero() {
		q.Until = time.Now()
	}
	since := q.Since
	if since.IsZero() {
		for i := range recs {
			if q.matches(&recs[i]) && (since.IsZero() || recs[i].Time.Before(since)) {
				since = recs[i].Time
			}
		}
	}
	out := &Series{BucketSeconds: int64(q.Bucket / time.Second), Buckets: []SeriesBucket{}}
	if since.IsZero() {
		return out
	}
	start := alignDown(since, q.Bucket)
	for b := start; b.Before(q.Until); {
		out.Buckets = append(out.Buckets, SeriesBucket{Time: b})
		next := nextBucketStart(b, q.Bucket)
		if !next.After(b) { // defensive: alignment must always advance
			break
		}
		b = next
	}
	for i := range recs {
		rec := &recs[i]
		if rec.Time.Before(since) || !rec.Time.Before(q.Until) || !q.matches(rec) {
			continue
		}
		// Buckets are not uniform across a DST change, so find the bucket by
		// its start time rather than by dividing the offset by the size.
		idx := sort.Search(len(out.Buckets), func(i int) bool { return out.Buckets[i].Time.After(rec.Time) }) - 1
		if idx < 0 || idx >= len(out.Buckets) {
			continue
		}
		b := &out.Buckets[idx]
		b.FreshInput += freshInput(rec.Tokens)
		b.Cached += rec.Tokens.Cached
		b.Output += rec.Tokens.Output
		b.Requests += rec.Requests()
		if rec.Status < 200 || rec.Status >= 400 {
			b.Errors += rec.Requests()
		}
		b.sp.add(rec)
	}
	for i := range out.Buckets {
		out.Buckets[i].TPS, _, _ = out.Buckets[i].sp.result()
	}
	return out
}
