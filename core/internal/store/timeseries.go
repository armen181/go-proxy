package store

import (
	"time"
)

// TimeSeriesBucket is one time bucket of token usage for a user+model filter.
type TimeSeriesBucket struct {
	// Time is the bucket start (UTC).
	Time time.Time `json:"time"`
	// Input/Output/Cache are the tokens used in this bucket.
	Input  int `json:"input"`
	Output int `json:"output"`
	Cache  int `json:"cache"`
	// Requests is the number of requests in this bucket.
	Requests int `json:"requests"`
}

// UserTimeSeries is the per-user time series response.
type UserTimeSeries struct {
	UserID   string `json:"userId"`
	UserName string `json:"userName"`
	// Models present in the window (for the filter chips).
	Models []string `json:"models"`
	// Buckets are the aggregated token usage over time. When model is empty,
	// all models are included; otherwise only that model.
	Buckets []TimeSeriesBucket `json:"buckets"`
	// BucketSize is the duration of each bucket (e.g. 5m, 1h).
	BucketSize time.Duration `json:"-"`
}

// BuildUserTimeSeries aggregates request records into per-user time buckets.
//
// Window: records with Time >= since are included (zero = all).
// Model: when non-empty, only that model's records are included.
// Bucket: bucketSize (default 1h) determines the resolution.
func BuildUserTimeSeries(recs []RequestRecord, since time.Time, userID, model string, bucketSize time.Duration) *UserTimeSeries {
	if bucketSize <= 0 {
		bucketSize = time.Hour
	}
	// Buckets are whole seconds; a sub-second size would divide by zero.
	if bucketSize < time.Second {
		bucketSize = time.Second
	}
	// Empty lists marshal as [] (never null) so the API answers arrays.
	ts := &UserTimeSeries{UserID: userID, BucketSize: bucketSize, Models: []string{}, Buckets: []TimeSeriesBucket{}}
	modelSeen := map[string]bool{}
	buckets := map[int64]*TimeSeriesBucket{}
	order := []int64{}

	add := func(t time.Time, in, out, cache, requests int) {
		idx := t.UTC().Unix() / int64(bucketSize.Seconds())
		b, ok := buckets[idx]
		if !ok {
			b = &TimeSeriesBucket{Time: time.Unix(idx*int64(bucketSize.Seconds()), 0).UTC()}
			buckets[idx] = b
			// insert sorted
			pos := 0
			for pos < len(order) && order[pos] < idx {
				pos++
			}
			order = append(order, 0)
			copy(order[pos+1:], order[pos:])
			order[pos] = idx
		}
		b.Input += in
		b.Output += out
		b.Cache += cache
		b.Requests += requests
	}

	for i := range recs {
		rec := &recs[i]
		if !since.IsZero() && rec.Time.Before(since) {
			continue
		}
		if rec.UserID != userID {
			continue
		}
		if model != "" && rec.Model != model {
			continue
		}
		if rec.UserName != "" {
			ts.UserName = rec.UserName
		}
		if rec.Model != "" {
			modelSeen[rec.Model] = true
		}
		add(rec.Time, rec.Tokens.Input, rec.Tokens.Output, rec.Tokens.Cached, rec.Requests())
	}

	for m := range modelSeen {
		ts.Models = append(ts.Models, m)
	}
	// Stable sort.
	for i := 1; i < len(ts.Models); i++ {
		for j := i; j > 0 && ts.Models[j-1] > ts.Models[j]; j-- {
			ts.Models[j-1], ts.Models[j] = ts.Models[j], ts.Models[j-1]
		}
	}
	for _, idx := range order {
		ts.Buckets = append(ts.Buckets, *buckets[idx])
	}
	return ts
}
