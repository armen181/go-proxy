package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestHeaderTimeoutDefaultsAndBounds(t *testing.T) {
	if DefaultHeaderTimeoutSec != 600 || MinHeaderTimeoutSec != 60 || MaxHeaderTimeoutSec != 3600 {
		t.Fatalf("constants = %d/%d/%d, want 600/60/3600", DefaultHeaderTimeoutSec, MinHeaderTimeoutSec, MaxHeaderTimeoutSec)
	}
	if got := (OpencodeSettings{}).EffectiveHeaderTimeoutSec(); got != 600 {
		t.Fatalf("zero general value = %d, want 600", got)
	}
	if got := (OpencodeSettings{HeaderTimeoutSec: 900}).EffectiveHeaderTimeoutSec(); got != 900 {
		t.Fatalf("general 900 = %d", got)
	}
	for _, sec := range []int{0, MinHeaderTimeoutSec, MaxHeaderTimeoutSec, 600} {
		c := New()
		c.Settings.Opencode.HeaderTimeoutSec = sec
		if err := c.Validate(); err != nil {
			t.Errorf("general %d rejected: %v", sec, err)
		}
	}
	for _, sec := range []int{-1, 59, 3601} {
		c := New()
		c.Settings.Opencode.HeaderTimeoutSec = sec
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "headerTimeoutSec") {
			t.Errorf("general %d: err = %v, want a headerTimeoutSec error", sec, err)
		}
	}
	for _, sec := range []int{59, 3601} {
		c := New()
		c.Machines = []Machine{{ID: "m1", Name: "pc-b", Host: "192.168.1.5", HeaderTimeoutSec: sec}}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "headerTimeoutSec") {
			t.Errorf("machine %d: err = %v, want a headerTimeoutSec error", sec, err)
		}
	}
	c := New()
	c.Machines = []Machine{{ID: "m1", Name: "pc-b", Host: "192.168.1.5", HeaderTimeoutSec: 0}}
	if err := c.Validate(); err != nil {
		t.Errorf("machine 0 (general) rejected: %v", err)
	}
}

func TestHeaderTimeoutForPCAndUser(t *testing.T) {
	general := OpencodeSettings{HeaderTimeoutSec: 300}
	pcWith := Machine{ID: "m1", ConsoleUserID: "u1", HeaderTimeoutSec: 1200}
	pcWithout := Machine{ID: "m2", ConsoleUserID: "u2"}
	machines := []Machine{pcWith, pcWithout}

	if got := PCHeaderTimeoutSec(general, pcWith); got != 1200 {
		t.Errorf("PC with own value = %d, want 1200", got)
	}
	if got := PCHeaderTimeoutSec(general, pcWithout); got != 300 {
		t.Errorf("PC without own value = %d, want the general 300", got)
	}
	if got := PCHeaderTimeoutSec(OpencodeSettings{}, pcWithout); got != 600 {
		t.Errorf("PC, general unset = %d, want 600", got)
	}
	if got := UserHeaderTimeoutSec(general, machines, "u1"); got != 1200 {
		t.Errorf("user of a PC with own value = %d, want 1200", got)
	}
	if got := UserHeaderTimeoutSec(general, machines, "u2"); got != 300 {
		t.Errorf("user of a PC without own value = %d, want 300", got)
	}
	if got := UserHeaderTimeoutSec(general, machines, "nobody"); got != 300 {
		t.Errorf("user of no PC = %d, want the general 300", got)
	}
	if got := UserHeaderTimeoutSec(OpencodeSettings{}, nil, ""); got != 600 {
		t.Errorf("no user, no PC = %d, want 600", got)
	}
}

func TestHeaderTimeoutJSONAndClone(t *testing.T) {
	// An old config without the field loads with 0 (general).
	var old Machine
	if err := json.Unmarshal([]byte(`{"id":"m1","name":"pc-b","host":"192.168.1.5"}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.HeaderTimeoutSec != 0 {
		t.Fatalf("old machine HeaderTimeoutSec = %d, want 0", old.HeaderTimeoutSec)
	}
	b, err := json.Marshal(Machine{ID: "m1"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "headerTimeoutSec") {
		t.Fatalf("zero value serialised: %s", b)
	}
	b, err = json.Marshal(OpencodeSettings{HeaderTimeoutSec: 900})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"headerTimeoutSec":900`) {
		t.Fatalf("general value not serialised: %s", b)
	}

	c := New()
	c.Settings.Opencode.HeaderTimeoutSec = 900
	c.Machines = []Machine{{ID: "m1", HeaderTimeoutSec: 1800}}
	cp := cloneConfig(c)
	if cp.Settings.Opencode.HeaderTimeoutSec != 900 || cp.Machines[0].HeaderTimeoutSec != 1800 {
		t.Fatalf("clone lost the header timeout: %+v %+v", cp.Settings.Opencode, cp.Machines[0])
	}
}

// Export and import are the config's JSON, so both values survive a round trip.
func TestHeaderTimeoutSurvivesExportImport(t *testing.T) {
	c := New()
	c.Settings.Opencode.HeaderTimeoutSec = 1500
	c.Machines = []Machine{{ID: "m1", Name: "pc-b", Host: "192.168.1.5", HeaderTimeoutSec: 900}}
	b, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	var back Config
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if back.Settings.Opencode.HeaderTimeoutSec != 1500 || back.Machines[0].HeaderTimeoutSec != 900 {
		t.Fatalf("round trip lost the wait: %+v %+v", back.Settings.Opencode, back.Machines[0])
	}
	if err := back.Validate(); err != nil {
		t.Fatalf("imported config rejected: %v", err)
	}
}
