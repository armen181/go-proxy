package machines

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/goproxy/goproxy-core/internal/config"
	"github.com/goproxy/goproxy-core/internal/sshx"
)

// Remote jobs are commands for the MCP tools that go on without GoProxy: a
// build or a test run of half an hour. jobscripts.go has what happens on the
// PC. (The jobs in actions.go are GoProxy's own work on a PC, such as an
// install.)

const (
	// MaxJobOutputRead is the most one RemoteJobOutput call returns.
	MaxJobOutputRead = 32 << 10
	// MaxJobLines is the most lines "the last lines" can be.
	MaxJobLines = 1000
	// scriptTimeout is for one short script: connect, run, answer.
	scriptTimeout = 30 * time.Second
	maxJobNameLen = 64
)

// Job states.
const (
	JobRunning = "running"
	JobDone    = "done"    // ended by itself, ExitCode is set
	JobStopped = "stopped" // ended by StopRemoteJob or with the key's access
	JobLost    = "lost"    // gone without an exit code: the PC restarted
)

// RemoteJob is a job as its PC reports it.
type RemoteJob struct {
	ID       string
	Name     string
	Command  string // the start of it
	State    string
	ExitCode int           // only for JobDone
	Started  time.Time     // on the PC's clock
	RunTime  time.Duration // 0 for JobLost: nobody saw the end
	Output   int64         // bytes in the output file
}

// JobSpec is a job to start. Folder is "" (the home folder) or a path.
type JobSpec struct {
	Name, Command, Folder string
}

// JobOutput is a piece of a job's output: Text starts at byte Start of the
// output file, and Next is the offset to go on from.
type JobOutput struct {
	Job         RemoteJob
	Text        string
	Start, Next int64
}

// pcLocks is one lock per PC. The zero value is ready.
type pcLocks struct {
	mu    sync.Mutex
	locks map[string]chan struct{}
}

// lock takes the lock of a PC and returns the unlock function.
func (p *pcLocks) lock(machineID string) func() {
	unlock, _ := p.lockCtx(context.Background(), machineID)
	return unlock
}

// lockCtx is lock for a caller that may go away while it waits.
func (p *pcLocks) lockCtx(ctx context.Context, machineID string) (unlock func(), err error) {
	p.mu.Lock()
	l := p.locks[machineID]
	if l == nil {
		if p.locks == nil {
			p.locks = map[string]chan struct{}{}
		}
		l = make(chan struct{}, 1)
		p.locks[machineID] = l
	}
	p.mu.Unlock()
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// errJobID also answers for a job of another key: the caller cannot tell.
var errJobID = errors.New("unknown job; call list_jobs to see the jobs this key started")

// scriptErrors are the texts for the codes the scripts answer with.
var scriptErrors = map[string]error{
	"home":  errors.New("the PC's HOME folder is not set"),
	"jobs":  errors.New("could not write to ~/" + jobsDir + " on the PC"),
	"busy":  fmt.Errorf("%d jobs are running on this PC already; wait for one to end or stop one", maxPCJobs),
	"cwd":   errors.New("the folder does not exist, or this user may not open it"),
	"start": errors.New("the job did not start"),
	"job":   errJobID,
	"ended": errors.New("the job is not running any more; job_status says how it ended"),
	"stop":  errors.New("some processes of the job could not be ended"),
}

// runScript runs one short script on the PC and returns what it printed.
func (s *Service) runScript(ctx context.Context, m config.Machine, script string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, scriptTimeout)
	defer cancel()
	fail := func(err error) error {
		if err = s.stopped(ctx, cctx, err, "the PC did not answer"); errors.Is(err, ErrCommandTimeout) {
			return errors.New("the PC did not answer in time")
		}
		return err
	}
	c, err := s.connect(cctx, m)
	if err != nil {
		return nil, fail(err)
	}
	defer func() { _ = c.Close() }()
	res, err := c.Run(cctx, script)
	if err != nil {
		return nil, fail(err)
	}
	if code, ok := strings.CutPrefix(string(res.Stdout), "@@ERR "); ok && res.Exit == 3 {
		if err := scriptErrors[strings.TrimSpace(code)]; err != nil {
			return nil, err
		}
	}
	if res.Exit != 0 {
		return nil, errors.New("the PC could not do this")
	}
	return res.Stdout, nil
}

// StartRemoteJob starts a job for the key by and returns once it runs.
func (s *Service) StartRemoteJob(ctx context.Context, id string, by Actor, spec JobSpec) (RemoteJob, error) {
	m, ok := s.find(id)
	if !ok {
		return RemoteJob{}, ErrNotFound
	}
	switch {
	case strings.TrimSpace(spec.Command) == "":
		return RemoteJob{}, errors.New("the command is empty")
	case strings.ContainsRune(spec.Command, 0):
		return RemoteJob{}, errors.New("the command contains a NUL byte")
	case len(spec.Command) > maxCommandLen:
		return RemoteJob{}, fmt.Errorf("the command is too long (%d bytes, at most %d); write a script with write_file and run it", len(spec.Command), maxCommandLen)
	case utf8.RuneCountInString(spec.Name) > maxJobNameLen:
		return RemoteJob{}, fmt.Errorf("the name is too long (at most %d characters)", maxJobNameLen)
	}
	folder := `"$HOME"`
	if spec.Folder != "" {
		var err error
		if folder, err = pathWord(spec.Folder); err != nil {
			return RemoteJob{}, err
		}
	}
	rnd, err := newID()
	if err != nil {
		return RemoteJob{}, err
	}
	jobID := "job-" + rnd

	// One start at a time, so that the limit per PC holds. The script runs to
	// its end even when the caller goes away: ending the key's access takes the
	// same lock, and then finds every job there is.
	job, err := func() (RemoteJob, error) {
		unlock, err := s.jobLocks.lockCtx(ctx, id)
		if err != nil {
			return RemoteJob{}, err
		}
		defer unlock()
		if err := ctx.Err(); err != nil {
			return RemoteJob{}, err
		}
		out, err := s.runScript(context.WithoutCancel(ctx), m, startJobScript(jobID, by.ID, spec.Name, spec.Command, folder))
		if err != nil {
			return RemoteJob{}, err
		}
		return oneJob(out)
	}()
	s.record(id, "Job started by "+by.Name, resultOf(err), strings.TrimSpace(job.ID+" "+s.Shorten(spec.Command)))
	return job, err
}

// RemoteJobs lists the jobs the key by started on the PC, the newest first.
func (s *Service) RemoteJobs(ctx context.Context, id string, by Actor) ([]RemoteJob, error) {
	m, ok := s.find(id)
	if !ok {
		return nil, ErrNotFound
	}
	out, err := s.runScript(ctx, m, listJobsScript(by.ID))
	if err != nil {
		return nil, err
	}
	var jobs []RemoteJob
	for line := range strings.Lines(string(out)) {
		if j, ok := parseJob(strings.TrimSpace(line)); ok {
			jobs = append(jobs, j)
		}
	}
	slices.SortStableFunc(jobs, func(a, b RemoteJob) int { return cmp.Compare(b.Started.Unix(), a.Started.Unix()) })
	return jobs, nil
}

// aboutJob runs the script for one job. The id is checked before the script is
// made: nothing but an id of GoProxy's own form gets into a shell.
func (s *Service) aboutJob(ctx context.Context, id, jobID string, script func() string) ([]byte, error) {
	if !jobIDRe.MatchString(jobID) {
		return nil, errJobID
	}
	m, ok := s.find(id)
	if !ok {
		return nil, ErrNotFound
	}
	return s.runScript(ctx, m, script())
}

// RemoteJobStatus says how a job of the key by is doing.
func (s *Service) RemoteJobStatus(ctx context.Context, id string, by Actor, jobID string) (RemoteJob, error) {
	out, err := s.aboutJob(ctx, id, jobID, func() string { return jobStatusScript(by.ID, jobID) })
	if err != nil {
		return RemoteJob{}, err
	}
	return oneJob(out)
}

// RemoteJobOutput reads output of a job of the key by: from the byte offset on, or
// the last lines when lines > 0. A character that is not complete at an edge is
// left out, so that the next piece starts with it.
func (s *Service) RemoteJobOutput(ctx context.Context, id string, by Actor, jobID string, offset int64, lines int) (JobOutput, error) {
	if offset < 0 || lines < 0 || lines > MaxJobLines {
		return JobOutput{}, errors.New("the offset or the number of lines is out of range")
	}
	out, err := s.aboutJob(ctx, id, jobID, func() string { return jobOutputScript(by.ID, jobID, offset, lines, MaxJobOutputRead) })
	if err != nil {
		return JobOutput{}, err
	}
	head, rest, _ := bytes.Cut(out, []byte("\n"))
	sizeLine, data, _ := bytes.Cut(rest, []byte("\n"))
	job, err := oneJob(head)
	if err != nil {
		return JobOutput{}, err
	}
	size, err := strconv.ParseInt(strings.TrimPrefix(string(sizeLine), "@@OUT "), 10, 64)
	if err != nil {
		return JobOutput{}, errBadAnswer
	}
	res := JobOutput{Job: job, Start: min(offset, size)}
	if lines > 0 {
		res.Start = size - int64(len(data))
	}
	end := res.Start + int64(len(data))
	// The output can have grown between the two looks at it.
	res.Job.Output = max(size, end)
	more := job.State == JobRunning || end < res.Job.Output
	skip, cut := cutRunes(data, res.Start > 0, more)
	res.Start += int64(skip)
	res.Next = res.Start + int64(cut-skip)
	res.Text = strings.ToValidUTF8(string(data[skip:cut]), "�")
	return res, nil
}

// StopRemoteJob ends a job of the key by with everything it started.
func (s *Service) StopRemoteJob(ctx context.Context, id string, by Actor, jobID string) (RemoteJob, error) {
	out, err := s.aboutJob(ctx, id, jobID, func() string { return stopJobScript(by.ID, jobID) })
	if errors.Is(err, errJobID) || errors.Is(err, ErrNotFound) {
		return RemoteJob{}, err
	}
	s.record(id, "Job stopped by "+by.Name, resultOf(err), jobID)
	if err != nil {
		return RemoteJob{}, err
	}
	return oneJob(out)
}

// endJobs ends the running jobs of the key owner ("" means every key of this
// GoProxy) on the given PCs. It returns at once.
// A PC that does not answer is tried again for as long as a temporary login
// could last; one that is off has no running jobs. A key that has its access
// back by then keeps its jobs.
func (s *Service) endJobs(owner string, pcs []config.Machine) {
	owners := s.jobOwners(owner)
	if len(owners) == 0 {
		return
	}
	for _, m := range pcs {
		if m.HostKey == "" {
			continue
		}
		go func() {
			for until := s.now().Add(MaxAccessDuration); s.now().Before(until); time.Sleep(s.grants.retry) {
				if s.endJobsOnce(m, owners) {
					return
				}
			}
		}()
	}
}

// jobOwners is owner, or the ids of all MCP keys when it is "".
func (s *Service) jobOwners(owner string) []string {
	if owner != "" {
		return []string{owner}
	}
	var ids []string
	for _, k := range s.live.Get().MCPKeys {
		ids = append(ids, k.ID)
	}
	return ids
}

// endJobsOnce ends the jobs of those owners that may not use the PC now. It
// reports whether nothing is left to do.
func (s *Service) endJobsOnce(m config.Machine, owners []string) bool {
	defer s.jobLocks.lock(m.ID)()
	cfg := s.live.Get()
	owners = slices.DeleteFunc(slices.Clone(owners), func(o string) bool { return cfg.MCPKeyMayUse(o, m.ID) })
	if len(owners) == 0 {
		return true
	}
	out, err := s.runScript(context.Background(), m, stopKeysJobsScript(owners))
	if err != nil {
		if errors.Is(err, scriptErrors["stop"]) {
			s.record(m.ID, "Jobs ended with the access", err.Error(), "")
			return true
		}
		return false
	}
	if n := strings.TrimSpace(strings.TrimPrefix(string(out), "@@STOPPED ")); n != "0" {
		s.record(m.ID, "Jobs ended with the access", "ok", firstRunes(n, 5))
	}
	return true
}

// endJobsBeforeRemoval ends the jobs of all keys over an open connection:
// afterwards GoProxy cannot log in to the PC any more. It is best effort, a job
// that stays must not keep the owner from removing the PC.
func (s *Service) endJobsBeforeRemoval(ctx context.Context, c *sshx.Client, machineID string) {
	if owners := s.jobOwners(""); len(owners) > 0 {
		defer s.jobLocks.lock(machineID)()
		_, _ = c.Run(ctx, stopKeysJobsScript(owners))
	}
}

// EndAccess takes the access of the MCP key owner ("" means every key) to the
// given PCs (all PCs when none is given) away: its temporary logins and its
// running jobs end in the background. The config must say so already.
func (s *Service) EndAccess(owner string, machineIDs ...string) {
	s.endAccess(owner, s.machinesOf(machineIDs))
}

func (s *Service) endAccess(owner string, pcs []config.Machine) {
	s.revokeAccess(owner, pcs)
	s.endJobs(owner, pcs)
}

// byKey are the starts of the actions an MCP key can cause; the key's name
// follows.
var byKey = []string{"Command by ", "SSH access by ", "Job started by ", "Job stopped by ", "File read by ", "File written by "}

// ByMCPKey reports whether an MCP key did this. Detail is then a command, a
// path or a grant, which not every client of the admin API may see.
func (a Activity) ByMCPKey() bool {
	return slices.ContainsFunc(byKey, func(start string) bool { return strings.HasPrefix(a.Action, start) })
}

// Shorten makes text a client sent fit for a log: without the secrets GoProxy
// recognizes, and not longer than a command in the activity list.
func (s *Service) Shorten(text string) string {
	return firstRunes(s.redactDetail(text), activityDetailLen)
}

var errBadAnswer = errors.New("the PC's answer could not be read")

// jobLineRe is a line of gp_show. The files it is made from are on the PC and
// any program there can change them, so nothing else is accepted.
var jobLineRe = regexp.MustCompile(`^@@JOB (job-[0-9a-f]{16}) (running|done|stopped|lost) (-|\d{1,3}) (\d{1,12}) (-|\d{1,12}) (\d{1,12}) (\d{1,15}) (\S+) (\S+)$`)

func oneJob(out []byte) (RemoteJob, error) {
	if j, ok := parseJob(strings.TrimSpace(string(out))); ok {
		return j, nil
	}
	return RemoteJob{}, errBadAnswer
}

func parseJob(line string) (RemoteJob, bool) {
	f := jobLineRe.FindStringSubmatch(line)
	if f == nil {
		return RemoteJob{}, false
	}
	num := func(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }
	start, end := num(f[4]), num(f[5])
	if f[2] == JobRunning {
		end = num(f[6]) // now
	}
	j := RemoteJob{
		ID: f[1], State: f[2], ExitCode: int(num(f[3])), Started: time.Unix(start, 0), Output: num(f[7]),
		Name: unfield64(f[8]), Command: unfield64(f[9]),
	}
	if end > start {
		j.RunTime = time.Duration(end-start) * time.Second
	}
	return j, true
}

// unfield64 reads what field64 wrote.
func unfield64(s string) string {
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return ""
	}
	return strings.ToValidUTF8(string(b), "�")
}

// cutRunes returns the part of b without the pieces of characters at its
// edges: the end of one that began before b (when b starts in the middle of a
// file) and the start of one that goes on after it (when more follows).
func cutRunes(b []byte, middle, more bool) (from, to int) {
	to = len(b)
	if middle {
		for from < min(utf8.UTFMax-1, to) && !utf8.RuneStart(b[from]) {
			from++
		}
	}
	if more {
		for i := to - 1; i >= max(from, to-utf8.UTFMax+1); i-- {
			if utf8.RuneStart(b[i]) {
				if !utf8.FullRune(b[i:to]) {
					to = i
				}
				break
			}
		}
	}
	return from, to
}
