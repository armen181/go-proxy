//go:build !windows

package machines

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSetJSONString(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"replaces", `{"a": 1, "model": "acct-a/acct-a-deep", "b": {"model": "inner"}}`, `{"a": 1, "model": "goproxy/x", "b": {"model": "inner"}}`},
		{"keeps comments and trailing commas", "{\n  // default \"model\": \"no\"\n  \"model\": \"old\", /* keep */\n  \"x\": [1, 2,],\n}\n", "{\n  // default \"model\": \"no\"\n  \"model\": \"goproxy/x\", /* keep */\n  \"x\": [1, 2,],\n}\n"},
		{"adds first", "{\n  \"x\": 1\n}", "{\n  \"model\": \"goproxy/x\",\n  \"x\": 1\n}"},
		{"adds to empty", "{}", "{\n  \"model\": \"goproxy/x\"\n}"},
		{"replaces another type", `{"model": null}`, `{"model": "goproxy/x"}`},
	} {
		got, changed, err := SetJSONString([]byte(c.in), "model", "goproxy/x")
		if err != nil || !changed || string(got) != c.want {
			t.Errorf("%s: %q (changed %v, %v)\nwant %q", c.name, got, changed, err, c.want)
		}
	}
	if _, changed, err := SetJSONString([]byte(`{"model": "goproxy/x"}`), "model", "goproxy/x"); changed || err != nil {
		t.Errorf("same value: changed %v, err %v", changed, err)
	}
	for _, bad := range []string{"", "[1]", `{"a":`, "{ // open"} {
		if _, _, err := SetJSONString([]byte(bad), "model", "x"); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func (af *actFixture) pc(t *testing.T) View {
	t.Helper()
	v, ok := af.svc.Get(af.machineID)
	if !ok {
		t.Fatal("PC gone")
	}
	return v
}

func TestSetModelsPerPC(t *testing.T) {
	af := newActFixture(t)
	if _, set := af.svc.ModelsForUser("nobody"); set {
		t.Error("an unknown user has its own list")
	}
	if err := af.svc.SetModels(af.machineID, []string{"b", "a", "b"}, "a"); err != nil {
		t.Fatal(err)
	}
	if v := af.pc(t); !v.ModelsSet || !slices.Equal(v.Models, []string{"b", "a"}) || v.DefaultModel != "a" {
		t.Errorf("stored = %+v", v.Machine)
	}
	af.setConsoleUser(t, "user-9")
	if ids, set := af.svc.ModelsForUser("user-9"); !set || !slices.Equal(ids, []string{"b", "a"}) {
		t.Errorf("ModelsForUser = %v, %v", ids, set)
	}
	for name, bad := range map[string][]string{"default not in list": {"b"}, "bad id": {"a", "x y"}, "empty": {}} {
		if err := af.svc.SetModels(af.machineID, bad, "a"); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

// Setup on a fresh PC leaves one model on and makes it opencode's default.
func TestSetupSetsDefaultModel(t *testing.T) {
	af := newActFixture(t)
	af.arm(t)
	port := af.webUI(t)
	p := filepath.Join(af.configDir(), "opencode.jsonc")
	const before = "{\n  // mine\n  \"model\": \"acct-a/acct-a-deep\",\n  \"provider\": {\"acct-a\": {}}\n}\n"
	if err := os.WriteFile(p, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, Password: setupPassword})
	if !job.OK {
		t.Fatalf("job: %s\n%s", job.Error, strings.Join(job.Lines, "\n"))
	}
	raw, _ := os.ReadFile(p)
	if want := strings.Replace(before, "acct-a/acct-a-deep", "goproxy/deepseek-v4.1-flash", 1); string(raw) != want {
		t.Errorf("config =\n%s", raw)
	}
	b, _ := filepath.Glob(p + ".bak-goproxy-*")
	if len(b) != 1 {
		t.Fatalf("backups = %v", b)
	}
	if old, _ := os.ReadFile(b[0]); string(old) != before {
		t.Errorf("backup = %s", old)
	}
	if v := af.pc(t); !slices.Equal(v.Models, []string{DefaultOpencodeModel}) || v.DefaultModel != DefaultOpencodeModel {
		t.Errorf("models = %v, default %q", v.Models, v.DefaultModel)
	}
}

// A later setup keeps the owner's own choice, and another default can be
// picked in the dialog.
func TestSetupKeepsChosenModels(t *testing.T) {
	af := newActFixture(t)
	af.arm(t)
	port := af.webUI(t)
	if err := af.svc.SetModels(af.machineID, []string{"glm-5.3", "kimi-k3"}, "glm-5.3"); err != nil {
		t.Fatal(err)
	}
	if job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, Password: setupPassword}); !job.OK {
		t.Fatalf("job: %s", job.Error)
	}
	v := af.pc(t)
	if !slices.Equal(v.Models, []string{"glm-5.3", "kimi-k3"}) || v.DefaultModel != "glm-5.3" {
		t.Errorf("models = %v, default %q", v.Models, v.DefaultModel)
	}
	af.resetApproval(t)
	if job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, DefaultModel: "qwen4"}); !job.OK {
		t.Fatalf("job: %s", job.Error)
	}
	v = af.pc(t)
	if !slices.Contains(v.Models, "qwen4") || len(v.Models) != 3 || v.DefaultModel != "qwen4" {
		t.Errorf("after picking qwen4: models = %v, default %q", v.Models, v.DefaultModel)
	}
	// No config file existed, so one was made.
	var doc map[string]any
	raw, _ := os.ReadFile(filepath.Join(af.configDir(), "opencode.json"))
	if err := json.Unmarshal(raw, &doc); err != nil || doc["model"] != "goproxy/qwen4" {
		t.Errorf("opencode.json = %s (%v)", raw, err)
	}
}

// connected returns a fixture whose PC is signed in to GoProxy, with the
// models a and b chosen and a as the default.
func connected(t *testing.T) *actFixture {
	t.Helper()
	af := newActFixture(t)
	af.arm(t)
	if job := af.run(t, ActionConnect, ActionParams{}); !job.OK {
		t.Fatalf("connect: %s", job.Error)
	}
	if err := af.svc.SetModels(af.machineID, []string{"a", "b"}, "a"); err != nil {
		t.Fatal(err)
	}
	return af
}

// Saving the models restarts opencode and ends only when the running opencode
// has the new list and default, even though it first answers with nothing.
func TestModelsActionRestartsAndChecks(t *testing.T) {
	af := connected(t)
	af.writeCtl(t, "late", "2")
	af.writeCtl(t, "active", `{"data":{"ses_1":{"type":"running"}}}`)
	job := af.run(t, ActionModels, ActionParams{})
	out := strings.Join(job.Lines, "\n")
	if !job.OK {
		t.Fatalf("job: %s\n%s", job.Error, out)
	}
	if n := strings.Count(af.calls(t), "service restart"); n != 1 {
		t.Errorf("restarts = %d, want 1", n)
	}
	if !strings.Contains(out, "1 session was working") {
		t.Errorf("no word about the working session:\n%s", out)
	}
	if last := job.Lines[len(job.Lines)-1]; last != "Live: opencode lists 2 models and starts with goproxy/a." {
		t.Errorf("last line = %q", last)
	}
	raw, _ := os.ReadFile(filepath.Join(af.configDir(), "opencode.json"))
	if !strings.Contains(string(raw), `"goproxy/a"`) {
		t.Errorf("opencode.json = %s", raw)
	}
}

// What is not live is an error, with the reason.
func TestModelsActionFailsWhenNotLive(t *testing.T) {
	for name, tc := range map[string]struct{ file, content, want string }{
		"old list":      {"stale", "", "still shows another model list"},
		"other default": {"default", `{"data":{"id":"acct-a-deep","providerID":"acct-a"}}`, "starts with acct-a/acct-a-deep"},
	} {
		t.Run(name, func(t *testing.T) {
			af := connected(t)
			af.svc.liveWait = 300 * time.Millisecond
			af.writeCtl(t, tc.file, tc.content)
			job := af.run(t, ActionModels, ActionParams{})
			if job.OK || !strings.Contains(job.Error, tc.want) {
				t.Errorf("ok %v, error %q; want %q", job.OK, job.Error, tc.want)
			}
		})
	}
}

// A PC that is not connected keeps its own config: the choice waits for setup.
func TestModelsActionBeforeSetup(t *testing.T) {
	af := newActFixture(t)
	if err := af.svc.SetModels(af.machineID, []string{"a"}, "a"); err != nil {
		t.Fatal(err)
	}
	job := af.run(t, ActionModels, ActionParams{})
	if !job.OK || !strings.Contains(strings.Join(job.Lines, "\n"), "Setup OpenCode") {
		t.Fatalf("job ok %v %q: %v", job.OK, job.Error, job.Lines)
	}
	if strings.Contains(af.calls(t), "service restart") {
		t.Error("restarted an opencode that does not use GoProxy")
	}
	if _, err := os.Stat(filepath.Join(af.configDir(), "opencode.json")); !os.IsNotExist(err) {
		t.Errorf("opencode.json was written (%v)", err)
	}
}

// Setup ends with the same check.
func TestSetupChecksTheModelsAreLive(t *testing.T) {
	af := newActFixture(t)
	af.arm(t)
	port := af.webUI(t)
	af.svc.liveWait = 300 * time.Millisecond
	af.writeCtl(t, "stale", "")
	job := af.run(t, ActionSetup, ActionParams{LAN: true, Port: port, Password: setupPassword})
	if job.OK || !strings.Contains(job.Error, "still shows another model list") {
		t.Errorf("ok %v, error %q", job.OK, job.Error)
	}
}
