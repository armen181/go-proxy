package store

import (
	"math"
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

// alignDown returns the start of the bucket containing t. Buckets align to
// the server's local clock, so daily bars start at local midnight.
func alignDown(t time.Time, size time.Duration) time.Time {
	_, off := t.In(time.Local).Zone()
	sec := int64(size / time.Second)
	u := t.Unix() + int64(off)
	return time.Unix((u-((u%sec)+sec)%sec)-int64(off), 0).UTC()
}

func (q SeriesQuery) matches(rec *RequestRecord) bool {
	if q.UserID != "" && rec.UserID != q.UserID {
		return false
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
	for b := start; b.Before(q.Until); b = b.Add(q.Bucket) {
		out.Buckets = append(out.Buckets, SeriesBucket{Time: b})
	}
	for i := range recs {
		rec := &recs[i]
		if rec.Time.Before(since) || !rec.Time.Before(q.Until) || !q.matches(rec) {
			continue
		}
		idx := int(rec.Time.Sub(start) / q.Bucket)
		if idx < 0 || idx >= len(out.Buckets) {
			continue
		}
		b := &out.Buckets[idx]
		b.FreshInput += freshInput(rec.Tokens)
		b.Cached += rec.Tokens.Cached
		b.Output += rec.Tokens.Output
		b.Requests++
		if rec.Status < 200 || rec.Status >= 400 {
			b.Errors++
		}
		b.sp.add(rec)
	}
	for i := range out.Buckets {
		out.Buckets[i].TPS, _, _ = out.Buckets[i].sp.result()
	}
	return out
}
