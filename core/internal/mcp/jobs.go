package mcp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/goproxy/goproxy-core/internal/machines"
)

// The job tools: work on a PC that takes longer than one call may.

const defaultLines = 50 // what job_output shows without offset and last_lines

type startJobArgs struct {
	PC      string `json:"pc"`
	Command string `json:"command"`
	Folder  string `json:"folder"`
	Name    string `json:"name"`
}

func (h *Handler) startJob(ctx context.Context, t *toolCall) toolResult {
	var a startJobArgs
	if err := decodeArgs(t.args, &a); err != nil {
		return toolError(err.Error())
	}
	t.about(a.PC, a.Command)
	if a.PC == "" || a.Command == "" {
		return toolError("pc and command are required")
	}
	return h.withPC(ctx, t, a.PC, func(ctx context.Context, id string, by machines.Actor) (toolResult, error) {
		j, err := h.d.Machines.StartRemoteJob(ctx, id, by, machines.JobSpec{Name: a.Name, Command: a.Command, Folder: a.Folder})
		if err != nil {
			return toolResult{}, err
		}
		t.entry.Result = "started " + j.ID
		h.d.Log("mcp: start_job key=%s pc=%s job=%s", by.ID, id, j.ID)
		return textResult("Started "+j.ID+". It goes on by itself, also when this connection ends.\n"+
			"Look at it with job_status, not more often than every 30 seconds, and less often the longer it runs. "+
			"job_output shows what it printed.", jobJSON(j)), nil
	})
}

type jobArgs struct {
	PC  string `json:"pc"`
	Job string `json:"job"`
}

func (h *Handler) jobStatus(ctx context.Context, t *toolCall) toolResult {
	return h.oneJob(ctx, t, h.d.Machines.RemoteJobStatus)
}

func (h *Handler) stopJob(ctx context.Context, t *toolCall) toolResult {
	res := h.oneJob(ctx, t, h.d.Machines.StopRemoteJob)
	h.d.Log("mcp: stop_job key=%s pc=%s failed=%t", t.caller.KeyID, t.entry.PCID, res.IsError)
	return res
}

// oneJob is a tool that does something with one job and says how it is then.
func (h *Handler) oneJob(ctx context.Context, t *toolCall, do func(context.Context, string, machines.Actor, string) (machines.RemoteJob, error)) toolResult {
	var a jobArgs
	if err := decodeArgs(t.args, &a); err != nil {
		return toolError(err.Error())
	}
	t.about(a.PC, a.Job)
	if a.PC == "" || a.Job == "" {
		return toolError("pc and job are required")
	}
	return h.withPC(ctx, t, a.PC, func(ctx context.Context, id string, by machines.Actor) (toolResult, error) {
		j, err := do(ctx, id, by, a.Job)
		if err != nil {
			return toolResult{}, err
		}
		t.entry.Result = jobState(j)
		return textResult(jobLine(j), jobJSON(j)), nil
	})
}

func (h *Handler) listJobs(ctx context.Context, t *toolCall) toolResult {
	var a struct {
		PC string `json:"pc"`
	}
	if err := decodeArgs(t.args, &a); err != nil {
		return toolError(err.Error())
	}
	t.about(a.PC, "")
	if a.PC == "" {
		return toolError("pc is required")
	}
	return h.withPC(ctx, t, a.PC, func(ctx context.Context, id string, by machines.Actor) (toolResult, error) {
		jobs, err := h.d.Machines.RemoteJobs(ctx, id, by)
		if err != nil {
			return toolResult{}, err
		}
		list, lines := []any{}, []string{}
		for _, j := range jobs {
			list = append(list, jobJSON(j))
			lines = append(lines, jobLine(j)+"\n  "+strings.ReplaceAll(j.Command, "\n", "\n  "))
		}
		if len(lines) == 0 {
			lines = []string{"This key has no jobs on this PC."}
		}
		t.entry.Result = fmt.Sprintf("%d jobs", len(jobs))
		return textResult(strings.Join(lines, "\n"), map[string]any{"jobs": list}), nil
	})
}

type jobOutputArgs struct {
	PC        string `json:"pc"`
	Job       string `json:"job"`
	Offset    *int64 `json:"offset"`
	LastLines *int   `json:"last_lines"`
}

func (h *Handler) jobOutput(ctx context.Context, t *toolCall) toolResult {
	var a jobOutputArgs
	if err := decodeArgs(t.args, &a); err != nil {
		return toolError(err.Error())
	}
	t.about(a.PC, a.Job)
	offset, lines := int64(0), 0
	switch {
	case a.PC == "" || a.Job == "":
		return toolError("pc and job are required")
	case a.Offset != nil && a.LastLines != nil:
		return toolError("use offset or last_lines, not both")
	case a.Offset != nil && *a.Offset < 0:
		return toolError("offset must be 0 or more")
	case a.LastLines != nil && (*a.LastLines < 1 || *a.LastLines > machines.MaxJobLines):
		return toolError(fmt.Sprintf("last_lines must be between 1 and %d", machines.MaxJobLines))
	case a.Offset != nil:
		offset = *a.Offset
	case a.LastLines != nil:
		lines = *a.LastLines
	default:
		lines = defaultLines
	}
	return h.withPC(ctx, t, a.PC, func(ctx context.Context, id string, by machines.Actor) (toolResult, error) {
		out, err := h.d.Machines.RemoteJobOutput(ctx, id, by, a.Job, offset, lines)
		if err != nil {
			return toolResult{}, err
		}
		t.entry.Result = fmt.Sprintf("%s, %d bytes read", jobState(out.Job), out.Next-out.Start)
		text := jobLine(out.Job) + "\n"
		switch {
		case out.Text == "":
			text += fmt.Sprintf("No new output. Next offset: %d", out.Next)
		case out.Next < out.Job.Output:
			text += fmt.Sprintf("Bytes %d to %d. There is more: call again with offset %d.\n\n%s", out.Start, out.Next, out.Next, out.Text)
		default:
			text += fmt.Sprintf("Bytes %d to %d. Next offset: %d\n\n%s", out.Start, out.Next, out.Next, out.Text)
		}
		data := jobJSON(out.Job)
		data["output"], data["offset"], data["nextOffset"] = out.Text, out.Start, out.Next
		return textResult(text, data), nil
	})
}

// jobState is a job's state in a few words.
func jobState(j machines.RemoteJob) string {
	if j.State == machines.JobDone {
		return fmt.Sprintf("done, exit %d", j.ExitCode)
	}
	return j.State
}

// jobLine says in one line how a job is doing.
func jobLine(j machines.RemoteJob) string {
	line := j.ID
	if j.Name != "" {
		line += fmt.Sprintf(" (%s)", j.Name)
	}
	switch line += ": " + j.State; j.State {
	case machines.JobRunning:
		line += " for " + j.RunTime.String()
	case machines.JobDone:
		line += fmt.Sprintf(" with exit code %d after %s", j.ExitCode, j.RunTime)
	case machines.JobStopped:
		line += " after " + j.RunTime.String()
	case machines.JobLost:
		line += ": it ended without an exit code, probably because the PC restarted"
	}
	return line + fmt.Sprintf(", %d bytes of output", j.Output)
}

func jobJSON(j machines.RemoteJob) map[string]any {
	out := map[string]any{
		"job": j.ID, "state": j.State, "command": j.Command,
		"started": j.Started.UTC().Format(time.RFC3339), "outputBytes": j.Output,
	}
	if j.Name != "" {
		out["name"] = j.Name
	}
	if j.State == machines.JobDone {
		out["exitCode"] = j.ExitCode
	}
	if j.State != machines.JobLost {
		out["runSeconds"] = int64(j.RunTime / time.Second)
	}
	return out
}

// textResult is the answer of a tool that worked.
func textResult(text string, data map[string]any) toolResult {
	return toolResult{Content: []textContent{{Type: "text", Text: text}}, StructuredContent: data}
}

// pcArg and jobArg describe the arguments most tools have.
var (
	pcArg  = map[string]any{"type": "string", "description": "PC id or exact name (see list_pcs)."}
	jobArg = map[string]any{"type": "string", "description": "The job id from start_job or list_jobs."}
)

// jobTools describes the job tools for tools/list. Models read these texts:
// they say when to use a job and how to follow it with few calls.
func jobTools() []any {
	return []any{
		map[string]any{
			"name": "start_job",
			"description": "Start a long shell command on a Remote PC and return its job id at once. Use it instead of run_command for work that may take " +
				"more than a minute or two (a build, a test run, a download). The job runs as the PC's user, without input, terminal or login profile, " +
				"and goes on when the connection or GoProxy ends. There is no time limit. " +
				"Then wait on your side before you look: at least 30 seconds between job_status calls, some minutes for work of half an hour. " +
				"Do not read the output just to see whether the job still runs. " +
				"At most 4 jobs run on a PC. The first 10 MB of output are kept; send more to a file of your own. " +
				"Ended jobs are removed after 7 days.",
			"inputSchema": objectSchema(map[string]any{
				"pc":      pcArg,
				"command": map[string]any{"type": "string", "description": "The shell command or script, run with sh. Its exit code is the job's."},
				"folder":  map[string]any{"type": "string", "description": "The folder to run in; a relative one is in the user's home folder. Default: the home folder."},
				"name":    map[string]any{"type": "string", "maxLength": 64, "description": "A short name to recognize the job by."},
			}, []string{"pc", "command"}),
			"annotations": map[string]any{"destructiveHint": true, "openWorldHint": true},
		},
		map[string]any{
			"name": "job_status",
			"description": "How a job is doing: running, done (with its exit code), stopped, or lost (the PC restarted), with the run time and the size of its output. " +
				"This is the cheap way to follow a job. Wait at least 30 seconds between two calls, longer for long work.",
			"inputSchema": objectSchema(map[string]any{"pc": pcArg, "job": jobArg}, []string{"pc", "job"}),
			"annotations": map[string]any{"readOnlyHint": true},
		},
		map[string]any{
			"name": "job_output",
			"description": "Read what a job printed (stdout and stderr together), at most 32 KB per call. Without offset and last_lines: the last 50 lines. " +
				"For only what is new since the last call, give the next offset that call returned. " +
				"To judge a finished job, the last lines are usually enough.",
			"inputSchema": objectSchema(map[string]any{
				"pc":         pcArg,
				"job":        jobArg,
				"offset":     map[string]any{"type": "integer", "minimum": 0, "description": "Start at this byte (0 is the beginning). Not together with last_lines."},
				"last_lines": map[string]any{"type": "integer", "minimum": 1, "maximum": machines.MaxJobLines, "description": "Only the last lines."},
			}, []string{"pc", "job"}),
			"annotations": map[string]any{"readOnlyHint": true},
		},
		map[string]any{
			"name":        "stop_job",
			"description": "End a running job and everything it started: politely first, and for good after 5 seconds. Its output stays readable.",
			"inputSchema": objectSchema(map[string]any{"pc": pcArg, "job": jobArg}, []string{"pc", "job"}),
			"annotations": map[string]any{"destructiveHint": true},
		},
		map[string]any{
			"name":        "list_jobs",
			"description": "List the jobs this key started on a Remote PC, the newest first: running ones and those that ended in the last 7 days.",
			"inputSchema": objectSchema(map[string]any{"pc": pcArg}, []string{"pc"}),
			"annotations": map[string]any{"readOnlyHint": true},
		},
	}
}
