package main

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/sessions"
)

func TestNotifyNames(t *testing.T) {
	cfg := config.New()
	cfg.Accounts = []config.Account{{ID: "acc_1", Name: "Work", Key: "sk-test-1", Enabled: true}}
	cfg.Machines = []config.Machine{{ID: "00ff", Name: "HP", Host: "127.0.0.1"}}
	reg := accounts.NewRegistry(nil, nil)
	reg.ApplyConfig(cfg)
	sess := sessions.New("")
	sess.Observe(sessions.Request{ID: "titled", FirstPrompt: "private words", Time: time.Now()})
	sess.SetTitle("titled", "Fix login")
	sess.Observe(sessions.Request{ID: "untitled", FirstPrompt: "private words", Time: time.Now()})
	n := notifyNames(reg, machines.New(machines.Options{Live: config.NewLiveConfig(cfg)}), sess)

	for _, c := range []struct{ got, want string }{
		{n.Account("acc_1"), "Work"}, {n.Account("gone"), ""},
		{n.Machine("00ff"), "HP"}, {n.Machine("gone"), ""},
		{n.Session("titled"), "Fix login"},
		{n.Session("untitled"), ""}, // never the prompt
		{n.Session("gone"), ""},
		{n.Job("00ff", "gone"), ""},
	} {
		if c.got != c.want {
			t.Errorf("name = %q, want %q", c.got, c.want)
		}
	}
}

// Every job a PC page can start has a name: an id says nothing on a phone.
func TestEveryRemotePCJobHasAName(t *testing.T) {
	n := 0
	for _, f := range []string{"actions.go", "dsh.go"} {
		src, err := os.ReadFile(filepath.Join("..", "..", "internal", "machines", f))
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range regexp.MustCompile(`Action\w+\s+Action = "([a-z-]+)"`).FindAllStringSubmatch(string(src), -1) {
			n++
			if jobNames[machines.Action(m[1])] == "" {
				t.Errorf("job %q has no name", m[1])
			}
		}
	}
	if n < 12 {
		t.Fatalf("only %d actions found", n)
	}
}
