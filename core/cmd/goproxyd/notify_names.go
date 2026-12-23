package main

import (
	"github.com/goproxy/goproxy-core/internal/accounts"
	"github.com/goproxy/goproxy-core/internal/machines"
	"github.com/goproxy/goproxy-core/internal/notify"
	"github.com/goproxy/goproxy-core/internal/sessions"
)

// jobNames is what the web UI calls each Remote PC job.
var jobNames = map[machines.Action]string{
	machines.ActionInstall:       "Install opencode",
	machines.ActionUpdate:        "Update opencode",
	machines.ActionConnect:       "Connect to GoProxy",
	machines.ActionDisconnect:    "Disconnect from GoProxy",
	machines.ActionWebUI:         "Apply web UI settings",
	machines.ActionSetup:         "Setup OpenCode",
	machines.ActionModels:        "Save models",
	machines.ActionHeaderTimeout: "Save wait for the first answer",
	machines.ActionDSHSetup:      "Set up DSH",
	machines.ActionDSHUpdate:     "Update DSH",
	machines.ActionDSHRestart:    "Restart the DSH web UI",
	machines.ActionDSHDisconnect: "Disconnect DSH",
	machines.ActionDSHRollback:   "Change the DSH version",
	machines.ActionDSHLinger:     "Keep DSH running after logout",
	machines.ActionDSHRefresh:    "Bring DSH up to date with GoProxy",
	machines.ActionUpdateAll:     "Update everything",
}

// notifyNames gives the notifications the owner's names for ids. A session
// has only its title: its first prompt must not leave for a push service.
func notifyNames(reg *accounts.Registry, pcs *machines.Service, sess *sessions.Registry) notify.Names {
	return notify.Names{
		Account: func(id string) string { a, _ := reg.Get(id); return a.Name },
		Machine: func(id string) string { v, _ := pcs.Get(id); return v.Name },
		Session: func(id string) string { return sess.Get(id).Title },
		Job: func(machineID, jobID string) string {
			j, _ := pcs.Job(machineID, jobID)
			return jobNames[j.Action]
		},
	}
}
