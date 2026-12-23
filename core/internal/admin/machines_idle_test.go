//go:build !windows

package admin

import (
	"net/http"
	"testing"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/console"
	"github.com/goproxy/goproxy-core/internal/machines"
)

// A page warns before it interrupts work, and can choose to wait: the PC says
// what runs on it, a waiting job can be run now or cancelled, and a second
// waiting one is refused.
func TestMachineActionWhenIdle(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	if _, err := f.live.Update(func(c *config.Config) error { c.Machines[0].ConsoleUserID = "u-oc"; return nil }); err != nil {
		t.Fatal(err)
	}
	f.svc.SetOpencodeDeps(machines.OpencodeDeps{Work: func(user string) machines.Work {
		if user == "u-oc" {
			return machines.Work{Open: 2, Since: f.clock.Now()}
		}
		return machines.Work{Ended: f.clock.Now().AddDate(-1, 0, 0)}
	}})
	pc := func() map[string]any {
		t.Helper()
		_, out := f.call(t, http.MethodGet, "/api/machines/"+id, testToken, nil)
		return out["machine"].(map[string]any)
	}
	work, _ := pc()["work"].(map[string]any)
	if oc, _ := work["opencode"].(map[string]any); oc["open"] != float64(2) || work["dsh"] != nil {
		t.Fatalf("work = %v", work)
	}

	path := "/api/machines/" + id
	jobID := f.startJob(t, path+"/actions/update", map[string]any{"whenIdle": true})
	job, _ := pc()["waitingJob"].(map[string]any)
	if job["id"] != jobID || job["action"] != "update" || pc()["job"] != nil {
		t.Fatalf("job of the PC = %v", job)
	}
	if code, out := f.call(t, http.MethodPost, path+"/webui", testToken, map[string]any{"whenIdle": true}); code != http.StatusConflict || out["error"] != machines.ErrWaiting.Error() {
		t.Fatalf("a second waiting job: %d %v", code, out)
	}
	if code, out := f.call(t, http.MethodPost, path+"/jobs/"+jobID, testToken, map[string]any{"do": "something"}); code != http.StatusBadRequest {
		t.Fatalf("odd order: %d %v", code, out)
	}
	if code, out := f.call(t, http.MethodPost, path+"/jobs/"+jobID, testToken, map[string]any{"do": "cancel"}); code != http.StatusOK {
		t.Fatalf("cancel: %d %v", code, out)
	}
	if j := f.waitJob(t, id, jobID); j["ok"] != false || pc()["waitingJob"] != nil {
		t.Fatalf("cancelled job = %v", j)
	}

	// The default model is a choice of the setup only.
	f.models = []console.Model{{ID: "glm-5.1"}}
	f.startAndWait(t, id, path+"/actions/dsh-restart", map[string]any{"defaultModel": "glm-5.1"})
	if m := f.live.Get().Machines[0]; m.DefaultModel != "" {
		t.Fatalf("a restart stored the default model %q", m.DefaultModel)
	}

	jobID = f.startJob(t, path+"/webui", map[string]any{"whenIdle": true})
	if code, out := f.call(t, http.MethodPost, path+"/jobs/"+jobID, testToken, map[string]any{"do": "now"}); code != http.StatusOK {
		t.Fatalf("now: %d %v", code, out)
	}
	if j := f.waitJob(t, id, jobID); j["ok"] != true {
		t.Fatalf("job = %v", j)
	}
	if code, _ := f.call(t, http.MethodPost, path+"/jobs/"+jobID, testToken, map[string]any{"do": "now"}); code != http.StatusConflict {
		t.Fatalf("now on a finished job: %d", code)
	}
}

func (f *termFixture) startAndWait(t *testing.T, id, path string, body any) {
	t.Helper()
	f.waitJob(t, id, f.startJob(t, path, body))
}

// Update everything starts one job per PC that can be reached and says why
// for the others.
func TestUpdateAllMachines(t *testing.T) {
	f, id, _ := newActionsFixture(t)
	if _, err := f.live.Update(func(c *config.Config) error {
		c.Machines = append(c.Machines, config.Machine{ID: "00ff", Name: "Asleep", Host: "127.0.0.1", Port: 1, User: "u", HostKey: c.Machines[0].HostKey},
			config.Machine{ID: "00fe", Name: "New", Host: "127.0.0.1", Port: 1, User: "u"})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, x := range []string{id, "00ff"} {
		f.svc.Check(t.Context(), x)
	}
	code, out := f.call(t, http.MethodPost, "/api/machines/update-all", testToken, map[string]any{"whenIdle": true})
	if code != http.StatusAccepted {
		t.Fatalf("%d %v", code, out)
	}
	res := map[string]map[string]any{}
	for _, x := range out["machines"].([]any) {
		m := x.(map[string]any)
		res[m["id"].(string)] = m
	}
	jobID, _ := res[id]["jobId"].(string)
	if jobID == "" || res["00ff"]["skipped"] != "offline" || res["00fe"]["skipped"] != "not confirmed" || len(res) != 3 {
		t.Fatalf("results %v", res)
	}
	if j := f.waitJob(t, id, jobID); j["ok"] != true || j["action"] != "update-all" {
		t.Fatalf("job = %v", j)
	}
	// Phone tokens cannot change PCs.
	if code, _ := f.call(t, http.MethodPost, "/api/machines/update-all", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("without a login: %d", code)
	}
}
