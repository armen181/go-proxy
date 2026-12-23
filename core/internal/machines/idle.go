package machines

import (
	"context"
	"errors"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// Work is what a program on a PC (opencode or dsh) is doing with GoProxy. Only
// the requests are known: a turn also runs tools between two of them.
type Work struct {
	Open  int       // requests open now
	Since time.Time // when the oldest open one came
	Ended time.Time // when the last one ended
}

const (
	// workQuiet is how long a program must be without a request to count as
	// idle.
	workQuiet = 5 * time.Minute
	// waitIdleMax is how long an action waits for that.
	waitIdleMax = 24 * time.Hour
)

// idlePoll is how often a waiting action looks again.
var idlePoll = 10 * time.Second

var (
	// ErrWaiting is returned when an action already waits for the PC's
	// programs to be idle.
	ErrWaiting = errors.New("another action already waits on this PC; cancel it first")

	errWaitCancelled = errors.New("cancelled; nothing was changed")
	errNeverIdle     = errors.New("the PC was busy for 24 hours; nothing was changed")
)

// work returns what the program of a GoProxy user is doing, or nil when a
// restart interrupts nothing.
func (s *Service) work(userID string) *Work {
	d := s.opencodeDeps()
	if d.Work == nil || userID == "" {
		return nil
	}
	w := d.Work(userID)
	if w.Open == 0 && s.now().Sub(w.Ended) > workQuiet {
		return nil
	}
	return &w
}

// interrupts reports whether an action would stop a program at work.
func (s *Service) interrupts(m config.Machine, a Action) bool {
	switch a {
	case ActionUpdate, ActionSetup, ActionModels, ActionHeaderTimeout, ActionWebUI, ActionDisconnect:
		return s.work(m.ConsoleUserID) != nil
	case ActionDSHSetup, ActionDSHUpdate, ActionDSHRestart, ActionDSHRollback, ActionDSHDisconnect:
		return s.work(m.DSHUserID) != nil
	case ActionUpdateAll:
		return s.work(m.ConsoleUserID) != nil || s.work(m.DSHUserID) != nil
	}
	return false
}

// EndWait ends the wait of a job: now runs it at once, else it is cancelled.
func (s *Service) EndWait(id, jobID string, now bool) error {
	s.act.mu.Lock()
	defer s.act.mu.Unlock()
	j := s.act.jobs[jobID]
	if j == nil || j.MachineID != id || !j.Waiting {
		return errors.New("this action does not wait any more")
	}
	select {
	case j.endWait <- now:
	default: // asked before
	}
	return nil
}

// waitIdle returns once the job may run; the PC is then taken for it. Until
// then other actions can run on the PC.
func (s *Service) waitIdle(ctx context.Context, job *Job) error {
	ctx, cancel := context.WithTimeout(ctx, waitIdleMax)
	defer cancel()
	t := time.NewTicker(idlePoll)
	defer t.Stop()
	forced := false
	for {
		select {
		case <-ctx.Done():
			return errNeverIdle
		case now := <-job.endWait:
			if !now {
				return errWaitCancelled
			}
			forced = true
		case <-t.C:
		}
		m, ok := s.find(job.MachineID)
		if !ok {
			return ErrNotFound
		}
		if (forced || !s.interrupts(m, job.Action)) && s.take(job) {
			return nil
		}
	}
}

// take marks the PC busy with a waiting job, unless another action runs.
func (s *Service) take(job *Job) bool {
	s.act.mu.Lock()
	defer s.act.mu.Unlock()
	if _, busy := s.act.busy[job.MachineID]; busy {
		return false
	}
	s.act.busy[job.MachineID] = job.ID
	job.Waiting = false
	return true
}

// openJobs returns the PC's running job and the one that waits (nil: none).
func (s *Service) openJobs(id string) (running, waiting *Job) {
	s.act.mu.Lock()
	defer s.act.mu.Unlock()
	jobID := s.act.busy[id]
	for _, j := range s.act.jobs {
		if j.MachineID != id {
			continue
		}
		c := &Job{ID: j.ID, MachineID: id, Action: j.Action, Started: j.Started, Waiting: j.Waiting}
		switch {
		case j.ID == jobID:
			running = c
		case j.Waiting:
			waiting = c
		}
	}
	return running, waiting
}
