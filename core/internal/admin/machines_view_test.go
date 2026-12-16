package admin

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/machines"
)

// The PC page's opencode, Web UI and Usage sections read these fields; the
// view must carry them, and must never carry the web UI password.
func TestMachineViewCarriesSignInAndWebUIState(t *testing.T) {
	used := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	v := machines.View{
		Machine: config.Machine{
			ID: "m1", Name: "Office Mac", Host: "192.168.5.20", Port: 22, User: "me",
			ConsoleUserID: "user-1", WebUILAN: true, WebUIPort: 49374,
			WebUIPassword: "secret-web-password-1",
		},
		Confirmed: true,
		Status: machines.Status{
			Online: true, Connected: true, LastUsed: used,
			WebUIHost: "0.0.0.0", WebUIPort: 49374, WebUIOn: true,
		},
	}
	raw, err := json.Marshal(machineView(v))
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		ConsoleUserID string `json:"consoleUserID"`
		WebUILAN      bool   `json:"webUILAN"`
		WebUIPort     int    `json:"webUIPort"`
		Status        struct {
			Connected bool       `json:"connected"`
			LastUsed  *time.Time `json:"lastUsed"`
			WebUIHost string     `json:"webUIHost"`
			WebUIPort int        `json:"webUIPort"`
			WebUIOn   bool       `json:"webUIOn"`
		} `json:"status"`
	}
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.ConsoleUserID != "user-1" || !got.WebUILAN || got.WebUIPort != 49374 {
		t.Errorf("machine fields = %+v", got)
	}
	st := got.Status
	if !st.Connected || st.LastUsed == nil || !st.LastUsed.Equal(used) || st.WebUIHost != "0.0.0.0" || st.WebUIPort != 49374 || !st.WebUIOn {
		t.Errorf("status fields = %+v", st)
	}
	if strings.Contains(string(raw), "secret-web-password-1") || strings.Contains(strings.ToLower(string(raw)), "webuipassword") {
		t.Fatalf("view leaks the web UI password: %s", raw)
	}
}
