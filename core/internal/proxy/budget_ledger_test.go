package proxy

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/store"
	"github.com/goproxy/goproxy-core/internal/upstream"
	"github.com/goproxy/goproxy-core/internal/users"
)

// budgetRig is a proxy over one OpenCode account, a store (with its ledger)
// and one budgeted user.
type budgetRig struct {
	h      *failoverHarness
	st     *store.Store
	token  string
	userID string
}

func newBudgetRig(t *testing.T, budget float64) *budgetRig {
	t.Helper()
	oc, _ := newPathFake(t)
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	reg := users.NewRegistry()
	u, tok, err := reg.Create("alice", true, budget, 0, 0, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	h := newFailoverHarness(t, []config.Account{ocAccount("oc1")}, func(o *Options) {
		o.Client = upstream.New(oc.URL)
		o.Store = st
		o.Users = reg
	})
	return &budgetRig{h: h, st: st, token: tok, userID: u.ID}
}

// post sends one chat request with the user's token.
func (r *budgetRig) post(t *testing.T) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, r.h.ts.URL+"/v1/chat/completions", strings.NewReader(chatReq))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+r.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestBudgetCheckDoesNotReadLog: the budget decision comes from the usage
// ledger. Purging the request log must not reset a user's spend.
func TestBudgetCheckDoesNotReadLog(t *testing.T) {
	r := newBudgetRig(t, 5)
	r.st.Ledger.Add(store.RequestRecord{Time: time.Now().UTC(), UserID: r.userID, EstimatedCost: 6})
	if err := r.st.Log.Purge(); err != nil {
		t.Fatal(err)
	}
	status, body := r.post(t)
	if status != http.StatusTooManyRequests {
		t.Fatalf("status=%d body=%s, want 429 once the ledger shows the budget spent", status, body)
	}
}

// TestBudgetAllowsUnderLimit: under budget the request is served and its cost
// is folded into the ledger.
func TestBudgetAllowsUnderLimit(t *testing.T) {
	r := newBudgetRig(t, 5)
	r.st.Ledger.Add(store.RequestRecord{Time: time.Now().UTC(), UserID: r.userID, EstimatedCost: 1})
	status, body := r.post(t)
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if got := r.st.Ledger.Range(time.Now(), time.Now(), nil).Requests; got != 2 {
		t.Fatalf("ledger requests = %d, want 2 (seeded + served)", got)
	}
}
