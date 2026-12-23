//go:build !windows

package machines

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/goproxy/goproxy-core/internal/config"
)

// pcKinds are the PCs the scripts have to work on. Each one changes what "sh"
// and the tools are on the fake PC; a shell that is not installed is left out.
func pcKinds(t *testing.T) map[string]func(t *testing.T, f *fixture) {
	t.Helper()
	script := func(t *testing.T, f *fixture, name, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(f.srv.Bin, name), []byte("#!/bin/sh\n"+text+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	kinds := map[string]func(*testing.T, *fixture){
		"this sh": func(*testing.T, *fixture) {},
		// macOS has no setsid and no /proc, and other options for some tools.
		"like macOS": func(t *testing.T, f *fixture) {
			script(t, f, "sh", `[ "$1" = -s ] || exec /bin/sh "$@"
sed -e 's/command -v setsid/command -v no-such-tool/' -e 's#/proc/#/no-proc/#g' | /bin/sh -s`)
			script(t, f, "stat", `[ "$1 $2" = "-f %Lp %u:%g" ] && exec /usr/bin/stat -c '%a %u:%g' "$3"; exit 1`)
			script(t, f, "base64", `case $1 in -D) exec /usr/bin/base64 -d ;; -*) exit 64 ;; esac; exec /usr/bin/base64 -w0`)
			script(t, f, "wc", `printf '%8d\n' "$(/usr/bin/wc "$@")"`)
		},
	}
	if dash, err := exec.LookPath("dash"); err == nil {
		kinds["dash"] = func(t *testing.T, f *fixture) { script(t, f, "sh", `exec `+dash+` "$@"`) }
	}
	for _, box := range []string{"/bin/busybox", "/usr/bin/busybox", "/usr/lib/initcpio/busybox"} {
		list, err := exec.Command(box, "--list").Output()
		if err != nil {
			continue
		}
		kinds["busybox"] = func(t *testing.T, f *fixture) {
			for _, tool := range strings.Fields(string(list)) {
				switch tool {
				case "awk", "base64", "cat", "chmod", "chown", "date", "head", "ls", "mkdir", "mkfifo", "mktemp", "mv",
					"ps", "readlink", "sed", "rm", "rmdir", "sleep", "stat", "tail", "tr", "wc", "find", "setsid":
					if err := os.Symlink(box, filepath.Join(f.srv.Bin, tool)); err != nil {
						t.Fatal(err)
					}
				}
			}
			script(t, f, "sh", `exec `+box+` sh "$@"`)
		}
		break
	}
	return kinds
}

// onEveryPC runs test on each kind of PC. Jobs still running at the end are
// ended, so that nothing outlives the test.
func onEveryPC(t *testing.T, test func(t *testing.T, f *fixture, v View)) {
	for name, setUp := range pcKinds(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, v := jobFixture(t)
			setUp(t, f)
			test(t, f, v)
		})
	}
}

func jobFixture(t *testing.T) (*fixture, View) {
	t.Helper()
	f, v := mcpFixture(t)
	t.Cleanup(func() {
		pids, _ := filepath.Glob(filepath.Join(f.srv.Home, jobsDir, "job-*", "pid"))
		for _, p := range pids {
			raw, _ := os.ReadFile(p)
			pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
			line, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
			if pid > 1 && strings.Contains(string(line), filepath.Dir(p)) {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
			}
		}
	})
	return f, v
}

// umask is the umask of this process, which the fake PC's shells inherit.
func umask(t *testing.T) os.FileMode {
	t.Helper()
	out, err := exec.Command("sh", "-c", "umask").Output()
	if err != nil {
		t.Fatal(err)
	}
	mask, err := strconv.ParseUint(strings.TrimSpace(string(out)), 8, 32)
	if err != nil {
		t.Fatal(err)
	}
	return os.FileMode(mask)
}

// setKeys makes these the MCP keys, for all PCs, and switches the server.
func (f *fixture) setKeys(t *testing.T, on bool, keys ...Actor) {
	t.Helper()
	if _, err := f.live.Update(func(c *config.Config) error {
		c.Settings.MCP, c.MCPKeys = &config.MCPSettings{Enabled: on}, nil
		for _, a := range keys {
			c.MCPKeys = append(c.MCPKeys, config.MCPKey{ID: a.ID, Name: a.Name, Hash: config.HashMCPKey("gpm_" + a.ID), AllMachines: true})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *fixture) startJob(t *testing.T, v View, by Actor, command string) RemoteJob {
	t.Helper()
	j, err := f.svc.StartRemoteJob(context.Background(), v.ID, by, JobSpec{Command: command})
	if err != nil {
		t.Fatalf("StartRemoteJob: %v", err)
	}
	return j
}

// waitJob waits until the job is not running any more.
func (f *fixture) waitJob(t *testing.T, v View, by Actor, id string) RemoteJob {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		j, err := f.svc.RemoteJobStatus(context.Background(), v.ID, by, id)
		if err != nil {
			t.Fatalf("RemoteJobStatus: %v", err)
		}
		if j.State != JobRunning {
			return j
		}
		if time.Now().After(end) {
			t.Fatalf("the job is still running: %+v", j)
		}
	}
}

func (f *fixture) jobText(t *testing.T, v View, by Actor, id string) string {
	t.Helper()
	out, err := f.svc.RemoteJobOutput(context.Background(), v.ID, by, id, 0, 0)
	if err != nil {
		t.Fatalf("RemoteJobOutput: %v", err)
	}
	return out.Text
}

func (f *fixture) jobDir(id string) string { return filepath.Join(f.srv.Home, jobsDir, id) }

// A job goes on after the SSH connection and GoProxy are gone, and a new
// GoProxy finds its exit code and output. The command, the name and the folder
// arrive exactly as sent.
func TestJobOutlivesTheConnectionAndGoProxy(t *testing.T) {
	onEveryPC(t, func(t *testing.T, f *fixture, v View) {
		folder := `-it's a "$(touch pwned)" folder`
		if err := os.Mkdir(filepath.Join(f.srv.Home, folder), 0o755); err != nil {
			t.Fatal(err)
		}
		name := "it's `touch pwned`"
		command := "sleep 2\nprintf '%s\\n' \"it's\" '$(touch pwned)' -n \"${PWD##*/}\"\ncat <<'EOF'\nGOPROXY_EOF\n`touch pwned`\nEOF\numask\necho err >&2; exit 7"
		began := time.Now()
		j, err := f.svc.StartRemoteJob(context.Background(), v.ID, testActor, JobSpec{Name: name, Command: command, Folder: folder})
		if err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took > 1800*time.Millisecond {
			t.Errorf("the start waited for the job: %s", took)
		}
		if j.State != JobRunning || !jobIDRe.MatchString(j.ID) {
			t.Fatalf("started: %+v", j)
		}
		f.svc = New(Options{Live: f.live}) // the restart

		j = f.waitJob(t, v, testActor, j.ID)
		if j.State != JobDone || j.ExitCode != 7 || j.Name != name || !strings.HasPrefix(command, j.Command) || j.Command == "" {
			t.Errorf("ended: %+v", j)
		}
		if j.RunTime < 2*time.Second || j.RunTime > 10*time.Second || time.Since(j.Started) > time.Minute {
			t.Errorf("run time %s, started %s", j.RunTime, j.Started)
		}
		want := "it's\n$(touch pwned)\n-n\n" + folder + "\nGOPROXY_EOF\n`touch pwned`\n" + fmt.Sprintf("%04o", umask(t)) + "\nerr\n"
		if got := f.jobText(t, v, testActor, j.ID); got != want {
			t.Errorf("output %q\nwant   %q", got, want)
		}
		if found, _ := exec.Command("find", f.srv.Home, "-name", "pwned").Output(); len(found) > 0 {
			t.Errorf("something from the command ran in GoProxy's own script: %s", found)
		}
		for path, want := range map[string]os.FileMode{filepath.Dir(f.jobDir(j.ID)): 0o700, f.jobDir(j.ID): 0o700,
			filepath.Join(f.jobDir(j.ID), "out"): 0o600, filepath.Join(f.jobDir(j.ID), "cmd"): 0o600} {
			if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != want {
				t.Errorf("%s: %v, %v, want %v", path, fi.Mode(), err, want)
			}
		}
	})
}

// Stopping ends everything the job started: a child that ignores the polite
// signal and one in a process group of its own, too.
func TestStopJobEndsAllItsProcesses(t *testing.T) {
	onEveryPC(t, func(t *testing.T, f *fixture, v View) {
		beat := func(name string) string {
			return `sh -c 'trap "" TERM; while :; do echo x >> "$HOME/` + name + `"; sleep 0.1; done'`
		}
		j := f.startJob(t, v, testActor, beat("group")+" &\n"+"setsid "+beat("own-group")+" &\nwait")
		size := func(name string) int64 {
			fi, err := os.Stat(filepath.Join(f.srv.Home, name))
			if err != nil {
				return 0
			}
			return fi.Size()
		}
		for end := time.Now().Add(10 * time.Second); size("group") == 0 || size("own-group") == 0; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatal("the job does not run")
			}
		}
		got, err := f.svc.StopRemoteJob(context.Background(), v.ID, testActor, j.ID)
		if err != nil || got.State != JobStopped {
			t.Fatalf("StopRemoteJob: %+v, %v", got, err)
		}
		a, b := size("group"), size("own-group")
		time.Sleep(500 * time.Millisecond)
		if size("group") != a || size("own-group") != b {
			t.Error("a process of the job goes on")
		}
		if again, err := f.svc.StopRemoteJob(context.Background(), v.ID, testActor, j.ID); err == nil || !strings.Contains(err.Error(), "not running") {
			t.Errorf("a second stop: %+v, %v", again, err)
		}
		if j := f.waitJob(t, v, testActor, j.ID); j.State != JobStopped {
			t.Errorf("afterwards: %+v", j)
		}
	})
}

// A job that prints without end fills neither the PC's disk nor stops: its
// output is cut at the limit and says so. The limit is not for its own files.
func TestRunawayOutputIsCut(t *testing.T) {
	onEveryPC(t, func(t *testing.T, f *fixture, v View) {
		j := f.startJob(t, v, testActor, `head -c 12000000 /dev/zero > own-file
head -c 30000000 /dev/zero | tr '\0' x
echo the end; exit 3`)
		j = f.waitJob(t, v, testActor, j.ID)
		if j.State != JobDone || j.ExitCode != 3 {
			t.Errorf("the job did not go on to its end: %+v", j)
		}
		if j.Output < maxJobOutput || j.Output > maxJobOutput+300 {
			t.Errorf("%d bytes on disk, want the limit of %d and a note", j.Output, maxJobOutput)
		}
		out, err := f.svc.RemoteJobOutput(context.Background(), v.ID, testActor, j.ID, 0, 1)
		if err != nil || !strings.Contains(out.Text, "cut here") || strings.Contains(out.Text, "the end") {
			t.Errorf("last line %q, %v", out.Text, err)
		}
		if fi, err := os.Stat(filepath.Join(f.srv.Home, "own-file")); err != nil || fi.Size() != 12000000 {
			t.Errorf("the job's own file: %v, %v", fi, err)
		}
	})
}

// A job without an exit code whose process is gone is lost, also when another
// program has its number by now, and that program is never signalled.
func TestLostJobIsNotAnotherProgram(t *testing.T) {
	onEveryPC(t, func(t *testing.T, f *fixture, v View) {
		j := f.startJob(t, v, testActor, "sleep 60")
		pidFile := filepath.Join(f.jobDir(j.ID), "pid")
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		pgid, err := syscall.Getpgid(pid)
		if err != nil || pgid <= 1 || pgid == syscall.Getpgrp() {
			t.Fatalf("process group %d, %v", pgid, err)
		}
		if err := syscall.Kill(-pgid, syscall.SIGKILL); err != nil { // the power cut
			t.Fatal(err)
		}
		if got := f.waitJob(t, v, testActor, j.ID); got.State != JobLost || got.RunTime != 0 {
			t.Errorf("after the end of the PC: %+v", got)
		}

		// The other program has a session of its own. Were the check broken, the
		// stop would reach this one process and not the tests or whoever runs them.
		other := exec.Command("sleep", "60")
		other.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := other.Start(); err != nil {
			t.Fatal(err)
		}
		ended := make(chan error, 1)
		go func() { ended <- other.Wait() }()
		defer func() { _ = other.Process.Kill() }()
		// Numbers that mean "everything" to kill are only looked at, never stopped.
		for _, number := range []string{"1", "-1", "0", "", "$(id)", strconv.Itoa(other.Process.Pid)} {
			if err := os.WriteFile(pidFile, []byte(number+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if got, err := f.svc.RemoteJobStatus(context.Background(), v.ID, testActor, j.ID); err != nil || got.State != JobLost {
				t.Fatalf("number %q: %+v, %v", number, got, err)
			}
		}
		if _, err := f.svc.StopRemoteJob(context.Background(), v.ID, testActor, j.ID); err == nil {
			t.Error("the other program was stopped as if it were the job")
		}
		select {
		case err := <-ended:
			t.Errorf("another program was ended: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
	})
}

// A program the command leaves behind may keep the output open. The job has
// ended all the same.
func TestJobEndsWithItsCommand(t *testing.T) {
	f, v := jobFixture(t)
	j := f.startJob(t, v, testActor, "sleep 20 & echo started")
	began := time.Now()
	if j = f.waitJob(t, v, testActor, j.ID); j.State != JobDone || j.ExitCode != 0 {
		t.Errorf("%+v", j)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("done after %s", took)
	}
}

// A key sees, reads and stops only the jobs it started. For another key a job
// looks like one that does not exist.
func TestJobsBelongToTheirKey(t *testing.T) {
	f, v := jobFixture(t)
	ctx := context.Background()
	other := Actor{ID: "other", Name: "tester"} // the same name is not enough
	j := f.startJob(t, v, testActor, "echo mine; sleep 30")
	const unknown = "job-0123456789abcdef"
	for _, id := range []string{j.ID, unknown} {
		_, err1 := f.svc.RemoteJobStatus(ctx, v.ID, other, id)
		_, err2 := f.svc.RemoteJobOutput(ctx, v.ID, other, id, 0, 0)
		_, err3 := f.svc.StopRemoteJob(ctx, v.ID, other, id)
		for _, err := range []error{err1, err2, err3} {
			if err != errJobID {
				t.Errorf("%s: %v", id, err)
			}
		}
	}
	if jobs, err := f.svc.RemoteJobs(ctx, v.ID, other); err != nil || len(jobs) != 0 {
		t.Errorf("the other key's list: %+v, %v", jobs, err)
	}
	second := f.startJob(t, v, testActor, "sleep 30")
	jobs, err := f.svc.RemoteJobs(ctx, v.ID, testActor)
	if err != nil || len(jobs) != 2 || jobs[0].State != JobRunning || jobs[0].ID == jobs[1].ID {
		t.Fatalf("own list: %+v, %v (second %s)", jobs, err, second.ID)
	}
	if raw, _ := os.ReadFile(filepath.Join(f.jobDir(j.ID), "meta")); !strings.HasPrefix(string(raw), testActor.ID+" ") {
		t.Errorf("meta %q", raw)
	}
}

// Nothing but an id of GoProxy's own form gets to the PC.
func TestJobIDsAreCheckedBeforeTheShell(t *testing.T) {
	f, v := jobFixture(t)
	ctx := context.Background()
	before := len(f.srv.Commands())
	for _, id := range []string{"", "job-", "job-..", "../job-0123456789abcdef", "job-0123456789abcdef/", "job-0123456789ABCDEF",
		"job-0123456789abcde", "job-0123456789abcdef0", "job-0123456789abcdef\n", "job-0123456789abcdef;id", "$(touch pwned)", "job-*"} {
		if _, err := f.svc.RemoteJobStatus(ctx, v.ID, testActor, id); err != errJobID {
			t.Errorf("status %q: %v", id, err)
		}
		if _, err := f.svc.RemoteJobOutput(ctx, v.ID, testActor, id, 0, 0); err != errJobID {
			t.Errorf("output %q: %v", id, err)
		}
		if _, err := f.svc.StopRemoteJob(ctx, v.ID, testActor, id); err != errJobID {
			t.Errorf("stop %q: %v", id, err)
		}
	}
	if n := len(f.srv.Commands()) - before; n != 0 {
		t.Errorf("%d scripts ran on the PC", n)
	}
}

// A PC runs four jobs at once, also when more are asked for at the same moment.
func TestJobsPerPCAreLimited(t *testing.T) {
	f, v := jobFixture(t)
	var wg sync.WaitGroup
	errs := make([]error, maxPCJobs+3)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = f.svc.StartRemoteJob(context.Background(), v.ID, Actor{ID: fmt.Sprint("k", i), Name: "k"}, JobSpec{Command: "sleep 60"})
		}()
	}
	wg.Wait()
	refused := 0
	for _, err := range errs {
		if err != nil {
			if refused++; !strings.Contains(err.Error(), "jobs are running") {
				t.Errorf("refused with %v", err)
			}
		}
	}
	if refused != 3 {
		t.Errorf("%d of %d refused, want 3: %v", refused, len(errs), errs)
	}
	if dirs, _ := os.ReadDir(filepath.Join(f.srv.Home, jobsDir)); len(dirs) != maxPCJobs {
		t.Errorf("%d job folders", len(dirs))
	}
}

func TestJobStartRefusals(t *testing.T) {
	f, v := jobFixture(t)
	for want, spec := range map[string]JobSpec{
		"empty":              {Command: " \n"},
		"NUL byte":           {Command: "echo \x00"},
		"too long":           {Command: strings.Repeat("a", maxCommandLen+1)},
		"name is too long":   {Command: "true", Name: strings.Repeat("я", maxJobNameLen+1)},
		"does not exist":     {Command: "true", Folder: "nowhere"},
		"path contains":      {Command: "true", Folder: "a\x00"},
		"may not open it":    {Command: "true", Folder: "/dev/null"},
		"path is too long (": {Command: "true", Folder: strings.Repeat("a", maxPathLen+1)},
	} {
		if _, err := f.svc.StartRemoteJob(context.Background(), v.ID, testActor, spec); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", want, err)
		}
	}
	if dirs, _ := os.ReadDir(filepath.Join(f.srv.Home, jobsDir)); len(dirs) != 0 {
		t.Errorf("%d folders of jobs that never started", len(dirs))
	}
	longest := "echo ok #" + strings.Repeat("a", maxCommandLen-9)
	j := f.waitJob(t, v, testActor, f.startJob(t, v, testActor, longest).ID)
	if out := f.jobText(t, v, testActor, j.ID); out != "ok\n" || len(j.Command) != jobPreview {
		t.Errorf("the longest command: %q, %d characters of it shown", out, len(j.Command))
	}
}

// endedJob puts an ended job on the PC, as old as age.
func (f *fixture) endedJob(t *testing.T, n int, age time.Duration) string {
	t.Helper()
	id := fmt.Sprintf("job-%016x", n)
	if err := os.MkdirAll(f.jobDir(id), 0o700); err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-age)
	for name, text := range map[string]string{"pid": "999999999", "out": "x", "cmd": "true", "run": "",
		"meta": "tester 1 - dHJ1ZQ==", "exit": fmt.Sprint("0 ", at.Unix())} {
		p := filepath.Join(f.jobDir(id), name)
		if err := os.WriteFile(p, []byte(text+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(f.jobDir(id), at, at); err != nil {
		t.Fatal(err)
	}
	return id
}

// Ended jobs go after 7 days. Everything in the folder that is not exactly a
// job of GoProxy stays, and so does a job that still runs.
func TestOldJobsAreRemoved(t *testing.T) {
	const day = 24 * time.Hour
	onEveryPC(t, func(t *testing.T, f *fixture, v View) {
		old, young := f.endedJob(t, 1, 7*day+time.Hour), f.endedJob(t, 2, 6*day)
		long := f.startJob(t, v, testActor, "sleep 60").ID
		root := filepath.Join(f.srv.Home, jobsDir)
		keep := []string{young, long}
		// A folder of somebody else, one with a name nearly right, a link to a
		// folder elsewhere, and a job folder in which somebody put a file.
		elsewhere := filepath.Join(f.srv.Home, "elsewhere")
		for _, dir := range []string{filepath.Join(root, "notes"), filepath.Join(root, "job-0123456789abcdeX"), elsewhere} {
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			for _, name := range []string{"pid", "out"} {
				if err := os.WriteFile(filepath.Join(dir, name), []byte("1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			keep = append(keep, filepath.Base(dir)+"/out")
		}
		link := "job-00000000000000ff"
		if err := os.Symlink(elsewhere, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
		mixed := f.endedJob(t, 3, 30*day)
		if err := os.WriteFile(filepath.Join(root, mixed, "mine.txt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		keep = append(keep, link, mixed+"/mine.txt")
		ago := time.Now().Add(-30 * day)
		for _, p := range []string{long, long + "/out", "notes", "notes/out", "notes/pid", "job-0123456789abcdeX", "job-0123456789abcdeX/out",
			"../../../../elsewhere", "../../../../elsewhere/out", mixed} {
			if err := os.Chtimes(filepath.Join(root, p), ago, ago); err != nil {
				t.Fatal(err)
			}
		}

		if _, err := f.svc.RemoteJobs(context.Background(), v.ID, testActor); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(root, old)); !os.IsNotExist(err) {
			t.Errorf("the job that ended a week ago is still there (%v)", err)
		}
		for _, p := range keep {
			if filepath.Dir(p) == "elsewhere" {
				p = "../../../../" + p
			}
			if _, err := os.Lstat(filepath.Join(root, p)); err != nil {
				t.Errorf("%s is gone: %v", p, err)
			}
		}
	})
}

// Many short jobs do not pile up for a week either: the oldest go first.
func TestEndedJobsAreLimited(t *testing.T) {
	f, v := jobFixture(t)
	for i := range keepPCJobs + 5 {
		f.endedJob(t, i, time.Duration(i+1)*time.Hour)
	}
	if err := os.Chmod(filepath.Join(f.srv.Home, jobsDir), 0o755); err != nil {
		t.Fatal(err)
	}
	j := f.startJob(t, v, testActor, "sleep 60")
	dirs, _ := os.ReadDir(filepath.Join(f.srv.Home, jobsDir))
	if len(dirs) != keepPCJobs+1 {
		t.Errorf("%d job folders, want %d ended ones and the new one", len(dirs), keepPCJobs)
	}
	for id, want := range map[string]bool{j.ID: true, "job-0000000000000000": true, fmt.Sprintf("job-%016x", keepPCJobs): false} {
		if _, err := os.Stat(f.jobDir(id)); (err == nil) != want {
			t.Errorf("%s there: %v, want %v", id, err == nil, want)
		}
	}
	if fi, err := os.Stat(filepath.Join(f.srv.Home, jobsDir)); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("the jobs folder: %v, %v", fi.Mode(), err)
	}
}

// Reading piece by piece gives the whole text, although the pieces end in the
// middle of characters.
func TestJobOutputInPieces(t *testing.T) {
	onEveryPC(t, func(t *testing.T, f *fixture, v View) {
		ctx := context.Background()
		j := f.startJob(t, v, testActor, `i=0; while [ $i -lt 9000 ]; do echo "я€😀$i"; i=$((i+1)); done`)
		f.waitJob(t, v, testActor, j.ID)
		var want, got strings.Builder
		for i := range 9000 {
			fmt.Fprintf(&want, "я€😀%d\n", i)
		}
		var off int64
		pieces := 0
		for {
			out, err := f.svc.RemoteJobOutput(ctx, v.ID, testActor, j.ID, off, 0)
			if err != nil {
				t.Fatal(err)
			}
			if out.Start != off || out.Next != off+int64(len(out.Text)) || out.Job.Output != int64(want.Len()) || len(out.Text) > MaxJobOutputRead {
				t.Fatalf("piece at %d: start %d, next %d, %d bytes, size %d", off, out.Start, out.Next, len(out.Text), out.Job.Output)
			}
			if out.Text == "" {
				break
			}
			got.WriteString(out.Text)
			off = out.Next
			pieces++
		}
		if got.String() != want.String() || pieces < 3 {
			t.Errorf("%d pieces with %d bytes, want %d bytes", pieces, got.Len(), want.Len())
		}

		last, err := f.svc.RemoteJobOutput(ctx, v.ID, testActor, j.ID, 0, 2)
		if err != nil || last.Text != "я€😀8998\nя€😀8999\n" || last.Next != int64(want.Len()) || last.Start != last.Next-int64(len(last.Text)) {
			t.Errorf("last lines: %+v, %v", last, err)
		}
		// More lines than fit: their end, from a whole character on.
		last, err = f.svc.RemoteJobOutput(ctx, v.ID, testActor, j.ID, 0, MaxJobLines)
		if err != nil || !strings.HasSuffix(want.String(), last.Text) || strings.Count(last.Text, "\n") != MaxJobLines {
			t.Errorf("last %d lines: %d bytes, %v", MaxJobLines, len(last.Text), err)
		}
		// An offset inside a character starts at the next one; one behind the
		// end gives nothing.
		if out, err := f.svc.RemoteJobOutput(ctx, v.ID, testActor, j.ID, 1, 0); err != nil || !strings.HasPrefix(out.Text, "€😀0\n") || out.Start != 2 {
			t.Errorf("offset 1: start %d, %.20q, %v", out.Start, out.Text, err)
		}
		if out, err := f.svc.RemoteJobOutput(ctx, v.ID, testActor, j.ID, 1<<40, 0); err != nil || out.Text != "" || out.Next != int64(want.Len()) {
			t.Errorf("behind the end: %+v, %v", out, err)
		}
	})
}

// A character a running job has printed only half of comes with the next read.
func TestJobOutputWaitsForAWholeCharacter(t *testing.T) {
	f, v := jobFixture(t)
	ctx := context.Background()
	j := f.startJob(t, v, testActor, `printf 'a\342\202'; while [ ! -e go ]; do sleep 0.1; done; printf '\254b\377'`)
	var out JobOutput
	for end := time.Now().Add(10 * time.Second); out.Job.Output < 3; time.Sleep(20 * time.Millisecond) {
		var err error
		if out, err = f.svc.RemoteJobOutput(ctx, v.ID, testActor, j.ID, 0, 0); err != nil || time.Now().After(end) {
			t.Fatalf("%+v, %v", out, err)
		}
	}
	if out.Text != "a" || out.Next != 1 || out.Job.State != JobRunning {
		t.Errorf("half a character: %+v", out)
	}
	if err := os.WriteFile(filepath.Join(f.srv.Home, "go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.waitJob(t, v, testActor, j.ID)
	if out, err := f.svc.RemoteJobOutput(ctx, v.ID, testActor, j.ID, out.Next, 0); err != nil || out.Text != "€b�" || out.Next != 6 {
		t.Errorf("the rest: %+v, %v", out, err)
	}
}

// Taking a key's access away ends its jobs, and only its own; switching the
// server off or removing the PC ends those of all keys.
func TestEndOfAccessEndsJobs(t *testing.T) {
	other := Actor{ID: "other", Name: "other"}
	// As the admin API does it: first the config, then EndAccess.
	for name, c := range map[string]struct {
		end       func(t *testing.T, f *fixture, id string) error
		otherToo  bool
		restarted bool
	}{
		"key deleted": {end: func(t *testing.T, f *fixture, _ string) error {
			f.setKeys(t, true, other)
			f.svc.EndAccess(testActor.ID)
			return nil
		}, restarted: true},
		"PC taken from the key": {end: func(t *testing.T, f *fixture, id string) error {
			if _, err := f.live.Update(func(c *config.Config) error { c.MCPKeys[0].AllMachines = false; return nil }); err != nil {
				return err
			}
			f.svc.EndAccess(testActor.ID, id)
			return nil
		}},
		"server off": {end: func(t *testing.T, f *fixture, _ string) error {
			f.setKeys(t, false, testActor, other)
			f.svc.EndAccess("")
			return nil
		}, otherToo: true},
		"PC removed":         {end: func(_ *testing.T, f *fixture, id string) error { return f.svc.Remove(context.Background(), id, false) }, otherToo: true},
		"PC and key removed": {end: func(_ *testing.T, f *fixture, id string) error { return f.svc.Remove(context.Background(), id, true) }, otherToo: true},
	} {
		t.Run(name, func(t *testing.T) {
			f, v := jobFixture(t)
			f.setKeys(t, true, testActor, other)
			mine, theirs := f.startJob(t, v, testActor, "sleep 60"), f.startJob(t, v, other, "sleep 60")
			if c.restarted {
				f.svc = New(Options{Live: f.live})
			}
			if err := c.end(t, f, v.ID); err != nil {
				t.Fatal(err)
			}
			ended := func(j RemoteJob) bool {
				_, err := os.Stat(filepath.Join(f.jobDir(j.ID), "stopped"))
				return err == nil
			}
			for end := time.Now().Add(15 * time.Second); !ended(mine) || ended(theirs) != c.otherToo; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(end) {
					t.Fatalf("own job ended: %v, the other key's: %v, want %v", ended(mine), ended(theirs), c.otherToo)
				}
			}
			if !c.otherToo {
				if j, err := f.svc.RemoteJobStatus(context.Background(), v.ID, other, theirs.ID); err != nil || j.State != JobRunning {
					t.Errorf("the other key's job: %+v, %v", j, err)
				}
			}
		})
	}
}

// The PC was off when its key lost access, and is tried again later. By then the
// owner has given the access back: what the key does since is not touched.
func TestAccessGivenBackKeepsNewJobs(t *testing.T) {
	f, v := jobFixture(t)
	f.svc.grants.retry = 4 * time.Second // both jobs start before the second try
	other := Actor{ID: "other", Name: "other"}
	f.setKeys(t, true, testActor, other)
	keys, away := filepath.Join(f.srv.Home, ".ssh", "authorized_keys"), filepath.Join(f.srv.Home, "away")
	if err := os.Rename(keys, away); err != nil { // GoProxy cannot log in
		t.Fatal(err)
	}
	f.setKeys(t, false, testActor, other)
	before := f.srv.Refused.Load()
	f.svc.EndAccess("")
	for end := time.Now().Add(20 * time.Second); f.srv.Refused.Load() == before; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("GoProxy did not try to end the jobs")
		}
	}
	f.svc.jobLocks.lock(v.ID)() // until this try is over
	f.setKeys(t, true, testActor)
	if err := os.Rename(away, keys); err != nil {
		t.Fatal(err)
	}
	mine, theirs := f.startJob(t, v, testActor, "sleep 60"), f.startJob(t, v, other, "sleep 60")
	if j := f.waitJob(t, v, other, theirs.ID); j.State != JobStopped {
		t.Errorf("the job of the key without access: %+v", j)
	}
	time.Sleep(700 * time.Millisecond)
	if j, err := f.svc.RemoteJobStatus(context.Background(), v.ID, testActor, mine.ID); err != nil || j.State != JobRunning {
		t.Errorf("the job of the key with access: %+v, %v", j, err)
	}
}

// A job that is being started while its key loses access does not stay.
func TestEndOfAccessWhileAJobStarts(t *testing.T) {
	for i := range 6 {
		f, v := jobFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = f.svc.StartRemoteJob(ctx, v.ID, testActor, JobSpec{Command: "sleep 60"})
		}()
		time.Sleep(time.Duration(i*10) * time.Millisecond)
		cancel() // what EndCalls does
		f.svc.EndAccess(testActor.ID)
		<-done
		for end := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
			jobs, err := f.svc.RemoteJobs(context.Background(), v.ID, testActor)
			if err != nil {
				t.Fatal(err)
			}
			if len(jobs) == 0 || jobs[0].State == JobStopped {
				break
			}
			if time.Now().After(end) {
				t.Fatalf("round %d: %+v", i, jobs)
			}
		}
	}
}

// A script that arrives only in part, because the connection broke, does
// nothing at all.
func TestAPartOfAScriptDoesNothing(t *testing.T) {
	home := t.TempDir()
	file := filepath.Join(home, "file")
	if err := os.WriteFile(file, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, script := range map[string]string{
		"start": startJobScript("job-0123456789abcdef", "k", "n", "touch ran", `"$HOME"`),
		"write": writeFileScript(shellQuote(file), []byte(strings.Repeat("new", 1000)), false, true),
	} {
		for part := 1; part < 12; part++ {
			c := exec.Command("sh", "-s")
			c.Env = append(os.Environ(), "HOME="+home)
			c.Stdin = strings.NewReader(script[:len(script)*part/12])
			_ = c.Run()
		}
		c := exec.Command("sh", "-s")
		c.Env = append(os.Environ(), "HOME="+home)
		c.Stdin = strings.NewReader(script[:len(script)-len("gp_main\n")])
		_ = c.Run()
		if left, _ := os.ReadDir(home); len(left) != 1 {
			t.Errorf("%s: %v", name, left)
		}
		if b, _ := os.ReadFile(file); string(b) != "old" {
			t.Errorf("%s: the file is %q", name, b)
		}
	}
}

// What the PC answers is made from files any program there can change.
func TestParseJobTakesNothingElse(t *testing.T) {
	good := "@@JOB job-0123456789abcdef done 0 100 160 200 5 bmFtZQ== dHJ1ZQ=="
	if j, ok := parseJob(good); !ok || j.Name != "name" || j.Command != "true" || j.RunTime != time.Minute || j.Output != 5 {
		t.Errorf("%+v, %v", j, ok)
	}
	for _, bad := range []string{"", "@@JOB", strings.Replace(good, "done", "sleeping", 1), strings.Replace(good, " 0 ", " x ", 1),
		strings.Replace(good, "cdef", "CDEF", 1), good + " more", "x" + good, strings.Replace(good, "100", strings.Repeat("9", 30), 1)} {
		if j, ok := parseJob(bad); ok {
			t.Errorf("%q: %+v", bad, j)
		}
	}
	if j, ok := parseJob(strings.Replace(good, "bmFtZQ==", "%%%", 1)); !ok || j.Name != "" {
		t.Errorf("a damaged name: %+v, %v", j, ok)
	}
}
