// Helpers that were only referenced from tests. They were removed from the
// production code by the Task 37 dead-code sweep and kept here so the
// package's tests keep compiling.

package users

import (
	"time"

	"github.com/goproxy/goproxy-core/internal/store"
)

// Count returns the number of users.
func (r *Registry) Count() int {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return len(r.users)
}

// MonthlySpend sums the estimated USD cost of the user's requests in the UTC
// calendar month containing now, over the given records. It is a thin wrapper
// over the usage ledger: the proxy's budget check reads the durable ledger
// (store.UsageLedger.MonthSpend) directly, not a request-log slice.
func (r *Registry) MonthlySpend(recs []store.RequestRecord, userID string, now time.Time) float64 {
	l := store.NewUsageLedger()
	for i := range recs {
		l.Add(recs[i])
	}
	return l.MonthSpend(userID, now)
}
