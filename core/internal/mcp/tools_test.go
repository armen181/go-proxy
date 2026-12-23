//go:build !windows

package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

func data(res map[string]any) map[string]any {
	d, _ := res["structuredContent"].(map[string]any)
	return d
}

// ok calls a tool that has to work.
func (e *env) ok(name string, args map[string]any) map[string]any {
	e.t.Helper()
	args["pc"] = e.pc
	res := e.call(name, args)
	if isError(res) {
		e.t.Fatalf("%s: %s", name, text(res))
	}
	return res
}

// as sends one tools/call with another key.
func (e *env) as(token, name string, args map[string]any) map[string]any {
	e.t.Helper()
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": name, "arguments": args}})
	code, _, body := e.postWith(context.Background(), "Bearer "+token, string(raw))
	var out struct {
		Result map[string]any `json:"result"`
	}
	if err := json.Unmarshal(body, &out); err != nil || code != http.StatusOK || out.Result == nil {
		e.t.Fatalf("%s: status %d, %s", name, code, body)
	}
	return out.Result
}

// stopJobs ends the jobs of the test at its end.
func (e *env) stopJobs() {
	e.t.Cleanup(func() {
		for _, j := range data(e.ok("list_jobs", map[string]any{}))["jobs"].([]any) {
			if j := j.(map[string]any); j["state"] == "running" {
				e.call("stop_job", map[string]any{"pc": e.pc, "job": j["job"]})
			}
		}
	})
}

func (e *env) waitState(job any, want string) map[string]any {
	e.t.Helper()
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		res := e.ok("job_status", map[string]any{"job": job})
		if data(res)["state"] == want {
			return res
		}
		if time.Now().After(end) {
			e.t.Fatalf("still %s, want %s", text(res), want)
		}
	}
}

// The way a client uses a job: start, look, read only what is new, stop.
func TestJobTools(t *testing.T) {
	e := newEnv(t)
	e.stopJobs()
	res := e.ok("start_job", map[string]any{"command": "echo one; while [ ! -e go ]; do sleep 0.05; done; echo two; exit 4", "name": "build"})
	job := data(res)["job"]
	if data(res)["state"] != "running" || !strings.Contains(text(res), "30 seconds") || !strings.Contains(text(res), job.(string)) {
		t.Fatalf("start_job: %v", res)
	}
	var out map[string]any
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if out = e.ok("job_output", map[string]any{"job": job}); data(out)["output"] == "one\n" {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("job_output: %v", out)
		}
	}
	next := data(out)["nextOffset"]
	if out = e.ok("job_output", map[string]any{"job": job, "offset": next}); data(out)["output"] != "" || !strings.Contains(text(out), "No new output") {
		t.Errorf("nothing new: %v", out)
	}
	if err := os.WriteFile(filepath.Join(e.srv[e.pc].Home, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	res = e.waitState(job, "done")
	if data(res)["exitCode"] != 4.0 || data(res)["name"] != "build" || data(res)["outputBytes"] != 8.0 || !strings.Contains(text(res), "exit code 4") {
		t.Errorf("done: %v", res)
	}
	if out = e.ok("job_output", map[string]any{"job": job, "offset": next}); data(out)["output"] != "two\n" || data(out)["nextOffset"] != 8.0 {
		t.Errorf("only the new output: %v", out)
	}
	if out = e.ok("job_output", map[string]any{"job": job, "last_lines": 1}); data(out)["output"] != "two\n" {
		t.Errorf("last line: %v", out)
	}

	second := data(e.ok("start_job", map[string]any{"command": "sleep 60"}))["job"]
	if list := data(e.ok("list_jobs", map[string]any{}))["jobs"].([]any); len(list) != 2 {
		t.Errorf("list_jobs: %v", list)
	}
	if res = e.ok("stop_job", map[string]any{"job": second}); data(res)["state"] != "stopped" {
		t.Errorf("stop_job: %v", res)
	}
	if res = e.call("stop_job", map[string]any{"pc": e.pc, "job": second}); !isError(res) {
		t.Errorf("a second stop: %v", res)
	}
}

// Long output comes in parts, and each answer says how to go on.
func TestJobOutputSaysThereIsMore(t *testing.T) {
	e := newEnv(t)
	job := data(e.ok("start_job", map[string]any{"command": "head -c 40000 /dev/zero | tr '\\0' x"}))["job"]
	e.waitState(job, "done")
	first := e.ok("job_output", map[string]any{"job": job, "offset": 0})
	next := data(first)["nextOffset"].(float64)
	if next <= 0 || next >= 40000 || !strings.Contains(text(first), fmt.Sprintf("offset %.0f", next)) {
		t.Fatalf("the first part ends at %v: %.100s", next, text(first))
	}
	rest := e.ok("job_output", map[string]any{"job": job, "offset": next})
	if data(rest)["nextOffset"] != 40000.0 || len(data(first)["output"].(string))+len(data(rest)["output"].(string)) != 40000 {
		t.Errorf("the second part: %.100s", text(rest))
	}
}

func TestToolArguments(t *testing.T) {
	e := newEnv(t)
	const id = "job-0123456789abcdef"
	for _, c := range []struct {
		tool, args, want string
	}{
		{"start_job", `{"pc":"x"}`, "required"},
		{"start_job", `{"command":"true"}`, "required"},
		{"job_status", `{"pc":"x"}`, "required"},
		{"stop_job", `{"job":"` + id + `"}`, "required"},
		{"list_jobs", `{}`, "required"},
		{"job_output", `{"pc":"x"}`, "required"},
		{"job_output", `{"pc":"x","job":"` + id + `","offset":0,"last_lines":5}`, "not both"},
		{"job_output", `{"pc":"x","job":"` + id + `","offset":-1}`, "0 or more"},
		{"job_output", `{"pc":"x","job":"` + id + `","last_lines":0}`, "between 1 and 1000"},
		{"job_output", `{"pc":"x","job":"` + id + `","last_lines":1001}`, "between 1 and 1000"},
		{"read_file", `{"pc":"x"}`, "required"},
		{"read_file", `{"pc":"x","path":"a","offset":-1}`, "0 or more"},
		{"read_file", `{"pc":"x","path":"a","limit":0}`, "between 1 and 65536"},
		{"read_file", `{"pc":"x","path":"a","limit":65537}`, "between 1 and 65536"},
		{"write_file", `{"pc":"x","path":"a"}`, "content"},
		{"write_file", `{"pc":"x","content":"a"}`, "required"},
	} {
		if res := e.call(c.tool, json.RawMessage(c.args)); !isError(res) || !strings.Contains(text(res), c.want) {
			t.Errorf("%s %s: %v, want %q", c.tool, c.args, res, c.want)
		}
	}
	if res := e.call("job_status", map[string]any{"pc": e.pc, "job": "../../etc"}); !isError(res) || !strings.Contains(text(res), "job") {
		t.Errorf("a bad job id: %v", res)
	}
}

func TestFileTools(t *testing.T) {
	e := newEnv(t)
	res := e.ok("write_file", map[string]any{"path": "a/b.txt", "content": "я one\n", "create_folders": true})
	if data(res)["size"] != 7.0 {
		t.Errorf("write_file: %v", res)
	}
	res = e.ok("write_file", map[string]any{"path": "a/b.txt", "content": "two\n", "append": true})
	if data(res)["size"] != 11.0 || data(res)["written"] != 4.0 {
		t.Errorf("append: %v", res)
	}
	res = e.ok("read_file", map[string]any{"path": "~/a/b.txt"})
	if data(res)["content"] != "я one\ntwo\n" || !strings.Contains(text(res), "the end of the file") {
		t.Errorf("read_file: %v", res)
	}
	res = e.ok("read_file", map[string]any{"path": "a/b.txt", "offset": 3, "limit": 4})
	if data(res)["content"] != "one\n" || !strings.Contains(text(res), "offset 7") {
		t.Errorf("a part: %v", res)
	}
	if err := os.WriteFile(filepath.Join(e.srv[e.pc].Home, "latin"), []byte("caf\xe9 au lait"), 0o600); err != nil {
		t.Fatal(err)
	}
	if res = e.ok("read_file", map[string]any{"path": "latin"}); !strings.Contains(text(res), "do not write this text back") {
		t.Errorf("not UTF-8: %v", res)
	}
	if res = e.ok("write_file", map[string]any{"path": "a/b.txt", "content": ""}); data(res)["size"] != 0.0 {
		t.Errorf("empty: %v", res)
	}
	if res = e.call("read_file", map[string]any{"pc": e.pc, "path": "nothing"}); !isError(res) || !strings.Contains(text(res), "does not exist") {
		t.Errorf("missing: %v", res)
	}
}

// Every tool refuses a PC the key may not use, in the words for a PC that does
// not exist, and nothing gets there.
func TestNoToolReachesAnotherPC(t *testing.T) {
	e := newEnv(t)
	before := len(e.srv[e.other].Commands())
	const id = "job-0123456789abcdef"
	for tool, args := range map[string]map[string]any{
		"start_job": {"command": "true"}, "job_status": {"job": id}, "job_output": {"job": id}, "stop_job": {"job": id}, "list_jobs": {},
		"read_file": {"path": "a"}, "write_file": {"path": "a", "content": "b"},
	} {
		for _, pc := range []string{e.other, "Other PC", "nowhere"} {
			args["pc"] = pc
			if res := e.call(tool, args); !isError(res) || text(res) != unknownPC {
				t.Errorf("%s on %s: %v", tool, pc, res)
			}
		}
	}
	if n := len(e.srv[e.other].Commands()) - before; n != 0 {
		t.Errorf("%d scripts ran on the other PC", n)
	}
}

// A second key with the same PC does not find the jobs of the first one.
func TestJobsOfAnotherKey(t *testing.T) {
	e := newEnv(t)
	e.stopJobs()
	second := "gpm_" + strings.Repeat("b", 43)
	e.addKey("phone", second, []string{e.pc})
	job := data(e.ok("start_job", map[string]any{"command": "echo mine; sleep 60"}))["job"]
	for _, tool := range []string{"job_status", "job_output", "stop_job"} {
		if res := e.as(second, tool, map[string]any{"pc": e.pc, "job": job}); !isError(res) || strings.Contains(text(res), "mine") {
			t.Errorf("%s with another key: %v", tool, res)
		}
	}
	if res := e.as(second, "list_jobs", map[string]any{"pc": e.pc}); len(data(res)["jobs"].([]any)) != 0 {
		t.Errorf("list_jobs with another key: %v", res)
	}
	e.waitState(job, "running")
}

// A quick tool that is running ends with the key's access, and a key that lost
// it meanwhile does not get to the PC.
func TestQuickToolsEndWithTheAccess(t *testing.T) {
	e := newEnv(t)
	if err := os.WriteFile(filepath.Join(e.srv[e.pc].Bin, "wc"), []byte("#!/bin/sh\nexec sleep 20\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.srv[e.pc].Home, "file"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan map[string]any, 1)
	go func() { done <- e.call("read_file", map[string]any{"pc": e.pc, "path": "file"}) }()
	waitRunning(t, e, e.keyID)
	time.Sleep(200 * time.Millisecond)
	e.h.EndCalls(e.keyID)
	select {
	case res := <-done:
		if !isError(res) || !strings.Contains(text(res), "access ended") {
			t.Errorf("%v", res)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call goes on")
	}
}

// More quick calls than there is room for wait for their turn.
func TestQuickToolsWait(t *testing.T) {
	e := newEnv(t)
	place := e.h.placesOn(e.pc)
	for range maxShort {
		place <- struct{}{}
	}
	done := make(chan map[string]any, 1)
	go func() { done <- e.call("list_jobs", map[string]any{"pc": e.pc}) }()
	select {
	case res := <-done:
		t.Fatalf("did not wait: %v", res)
	case <-time.After(300 * time.Millisecond):
	}
	<-place
	if res := <-done; isError(res) {
		t.Errorf("%v", res)
	}
}

// A PC that does not answer holds up its own calls only.
func TestQuickToolsOfAnotherPC(t *testing.T) {
	e := newEnv(t)
	for range maxShort {
		e.h.placesOn(e.other) <- struct{}{}
	}
	done := make(chan map[string]any, 1)
	go func() { done <- e.call("list_jobs", map[string]any{"pc": e.pc}) }()
	select {
	case res := <-done:
		if isError(res) {
			t.Errorf("%v", res)
		}
	case <-time.After(5 * time.Second):
		t.Error("the call waits for the other PC")
	}
}

// A key deleted while its call waits for a turn does not get to the PC any more.
func TestQuickToolsLookAtTheKeyAgain(t *testing.T) {
	e := newEnv(t)
	place := e.h.placesOn(e.pc)
	for range maxShort {
		place <- struct{}{}
	}
	before := len(e.srv[e.pc].Commands())
	done := make(chan map[string]any, 1)
	go func() {
		done <- e.call("write_file", map[string]any{"pc": e.pc, "path": "file", "content": "x"})
	}()
	time.Sleep(200 * time.Millisecond)
	if _, err := e.live.Update(func(c *config.Config) error { c.MCPKeys = nil; return nil }); err != nil {
		t.Fatal(err)
	}
	<-place
	if res := <-done; !isError(res) || len(e.srv[e.pc].Commands()) != before {
		t.Errorf("%v", res)
	}
}

// The texts models read: when to use a job, and to wait between two looks.
func TestTextsLeadToJobs(t *testing.T) {
	e := newEnv(t)
	desc := map[string]string{}
	for _, raw := range e.rpc("tools/list", map[string]any{})["tools"].([]any) {
		tl := raw.(map[string]any)
		desc[tl["name"].(string)] = tl["description"].(string)
	}
	for tool, want := range map[string]string{"run_command": "start_job", "start_job": "instead of run_command", "job_status": "30 seconds", "job_output": "next offset"} {
		if !strings.Contains(desc[tool], want) {
			t.Errorf("%s does not say %q", tool, want)
		}
	}
	for _, args := range []map[string]any{{"command": "sleep 5", "timeout_seconds": 1}, {"command": "true", "timeout_seconds": 1800}} {
		args["pc"] = e.pc
		if res := e.call("run_command", args); !isError(res) || !strings.Contains(text(res), "start_job") {
			t.Errorf("%v: %v", args, res)
		}
	}
}
