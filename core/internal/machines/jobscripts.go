package machines

import (
	"encoding/base64"
	"fmt"
	"regexp"
	"strings"
)

// A job is a command on a PC that goes on without GoProxy and its SSH
// connection. Everything about it is on the PC, in jobsDir/<id>/ (mode 700):
//
//	cmd      the command, run with "sh cmd"
//	run      the runner (jobRunner), the job's first process
//	meta     owner tag, start time, name and start of the command (base64)
//	pid      the runner's process number
//	out      stdout and stderr, at most maxJobOutput
//	exit     exit code and end time, written when the command has ended
//	stopped  when stop_job (or the end of the key's access) ended it
//
// The scripts are POSIX sh and use only what Linux (also busybox) and macOS
// have in common. They answer "@@ERR <code>" with exit 3 when they refuse.
const (
	jobsDir      = ".local/share/goproxy/jobs" // under $HOME
	maxPCJobs    = 4                           // running at once on a PC
	keepPCJobs   = 50                          // ended jobs kept on a PC
	maxJobOutput = 10 << 20                    // what a job may write to its output file
	jobPreview   = 200                         // characters of the command shown in lists
)

// jobIDRe is the only form of a job id GoProxy makes, and the only one it puts
// into a script.
var jobIDRe = regexp.MustCompile(`^job-[0-9a-f]{16}$`)

// scriptFail is the way out of a script that refuses; see scriptError.
const scriptFail = `gp_fail() { echo "@@ERR $1"; exit 3; }
`

// jobFuncs are the shell functions the job scripts share.
var jobFuncs = scriptFail + `case ${HOME:-} in /*) ;; *) gp_fail home ;; esac
GP_JOBS="$HOME/` + jobsDir + `"
GP_NOW=$(date +%s)

# gp_ids prints the jobs, the newest first. Anything in the folder that does
# not look exactly like a job of GoProxy is left alone.
gp_ids() {
  ls -t "$GP_JOBS" 2>/dev/null | while read -r gp_i; do
    case ${gp_i#job-} in *[!0123456789abcdef]*) continue ;; ????????????????) ;; *) continue ;; esac
    [ "${gp_i#job-}" != "$gp_i" ] && [ ! -L "$GP_JOBS/$gp_i" ] && [ -f "$GP_JOBS/$gp_i/pid" ] && echo "$gp_i"
  done
}

# gp_alive: does job $1 run? After a restart of the PC its number can belong to
# another program, so the command line has to be the job's.
gp_alive() {
  GP_PID=
  read -r GP_PID 2>/dev/null < "$GP_JOBS/$1/pid"
  case $GP_PID in ''|0*|1|*[!0123456789]*) return 1 ;; esac
  if [ -r /proc/self/cmdline ]; then
    gp_a=$(tr '\0' ' ' 2>/dev/null < "/proc/$GP_PID/cmdline")
  else
    gp_a=$(ps -ww -o args= -p "$GP_PID" 2>/dev/null)
  fi
  case "$gp_a " in *"/goproxy/jobs/$1/run "*) return 0 ;; esac
  return 1
}

# gp_mine: did the key GP_OWNER start job $1? Sets the fields of meta.
gp_mine() {
  gp_owner=
  read -r gp_owner gp_start gp_name gp_cmd 2>/dev/null < "$GP_JOBS/$1/meta"
  [ -n "$gp_owner" ] && [ "$gp_owner" = "$GP_OWNER" ]
}

# gp_show prints one line about job $1 (after gp_mine). It looks for the
# process first: a job that ends in between has written its exit code by then.
gp_show() {
  gp_rc=- gp_end=-
  if gp_alive "$1"; then gp_st=running; else gp_st=lost; fi
  if [ -f "$GP_JOBS/$1/exit" ]; then
    gp_st=done
    read -r gp_rc gp_end < "$GP_JOBS/$1/exit"
  fi
  if [ "$gp_st" != running ] && [ -f "$GP_JOBS/$1/stopped" ]; then
    gp_st=stopped gp_rc=-
    read -r gp_end < "$GP_JOBS/$1/stopped"
  fi
  gp_size=$(wc -c < "$GP_JOBS/$1/out") || gp_size=0
  gp_size=$((gp_size)) # macOS pads the number
  echo "@@JOB $1 $gp_st $gp_rc $gp_start $gp_end $GP_NOW $gp_size $gp_name $gp_cmd"
}

# gp_drop deletes an ended job: only the files a job has, never a folder tree.
gp_drop() {
  for gp_f in cmd meta out pipe run pid pid.new exit exit.new stopped; do rm -f "$GP_JOBS/$1/$gp_f"; done
  rmdir "$GP_JOBS/$1"
}

# gp_clean deletes the jobs in which nothing has changed for 7 days, and the
# oldest ones when there are too many. (find rounds -mtime differently on Linux
# and macOS, so the age is in minutes.)
gp_clean() {
  gp_n=0
  gp_ids | while read -r gp_j; do
    gp_alive "$gp_j" && continue
    gp_n=$((gp_n + 1))
    if [ "$gp_n" -gt ` + fmt.Sprint(keepPCJobs) + ` ] || { [ -n "$(find "$GP_JOBS/$gp_j" -prune -mmin +10080)" ] && [ -n "$(find "$GP_JOBS/$gp_j/out" -mmin +10080)" ]; }; then
      gp_drop "$gp_j"
    fi
  done 2>/dev/null
}

# gp_ps prints every process: number, parent, process group, state. Linux has
# it in /proc; the ps of a small system knows no -o.
gp_ps() {
  if [ -r /proc/self/stat ]; then
    cat /proc/[0-9]*/stat 2>/dev/null | sed 's/^\([0-9]*\) (.*) \(.\) \([0-9]*\) \([0-9]*\) .*/\1 \3 \4 \2/'
  else
    ps -A -o pid= -o ppid= -o pgid= -o stat=
  fi
}

# gp_procs prints the processes $1, those in the process groups $2 and all
# their descendants, as far as they still run. Groups alone are not enough:
# timeout(1), for example, moves the command it runs to a group of its own.
gp_procs() {
  gp_ps | awk -v procs="$1" -v groups="$2" -v me="$$" '
    BEGIN {
      n = split(procs, a, " "); for (i = 1; i <= n; i++) seed[a[i]] = 1
      n = split(groups, a, " "); for (i = 1; i <= n; i++) grp[a[i]] = 1
    }
    $4 !~ /^Z/ { up[$1] = $2; if (($1 in seed) || ($3 in grp)) on[$1] = 1 }
    END {
      do {
        more = 0
        for (p in up) if (!(p in on) && (up[p] in on)) { on[p] = 1; more = 1 }
      } while (more)
      for (p in on) if (p != me && p + 0 > 1) printf "%s ", p
    }'
}

# gp_stop ends the jobs $@ with everything they started: politely, and for good
# after 5 seconds.
gp_stop() {
  gp_run= gp_all=$*
  for gp_j do
    gp_alive "$gp_j" || continue
    echo "$GP_NOW" > "$GP_JOBS/$gp_j/stopped"
    gp_run="$gp_run $GP_PID"
  done
  [ -n "$gp_run" ] || return 0
  gp_grp=$(gp_ps | awk -v r="$gp_run" 'BEGIN { n = split(r, a, " "); for (i = 1; i <= n; i++) w[a[i]] = 1 } ($1 in w) && $3 > 1 { printf "%s ", $3 }')
  gp_l=$(gp_procs "$gp_run" "$gp_grp")
  kill -TERM ${gp_l:-$gp_run} 2>/dev/null
  gp_i=0
  while gp_l=$(gp_procs "$gp_l" "$gp_grp"); [ -n "$gp_l" ]; do
    gp_i=$((gp_i + 1))
    [ "$gp_i" -le 5 ] || kill -KILL $gp_l 2>/dev/null
    [ "$gp_i" -le 10 ] || return 1
    sleep 1
  done
  for gp_j in $gp_all; do gp_alive "$gp_j" && return 1; done
  return 0
}
`

// jobRunner is the script of a job's first process: "sh run <umask>", started
// in the folder the command runs in.
//
// The output goes through a pipe to a cat that may write only so much: the
// kernel keeps the limit (ulimit -f), however fast the job prints, and nothing
// is buffered, so that job_output shows a line as soon as it is printed. The
// limit is for that cat alone, not for the files the job makes. When it is
// reached the rest is read and thrown away, and the job goes on.
//
// A program the command leaves running in the background can hold the pipe
// open; the job has ended all the same when the command has.
var jobRunner = `# A GoProxy job: see the file cmd.
D=${0%/*}
echo "$$" > "$D/pid.new" && mv "$D/pid.new" "$D/pid" || exit 1
{
  (trap '' XFSZ; ulimit -f ` + fmt.Sprint(maxJobOutput/512) + `; exec cat >> "$D/out") 2>/dev/null ||
    printf '\n[GoProxy: the output is cut here: it reached the limit of ` + fmt.Sprint(maxJobOutput>>20) + ` MB, or the disk is full. The job goes on.]\n' >> "$D/out"
  exec cat > /dev/null
} < "$D/pipe" &
GP_C=$!
(umask "$1"; exec sh "$D/cmd") < /dev/null > "$D/pipe" 2>&1
GP_RC=$?
i=0
while [ "$i" -lt 15 ] && kill -0 "$GP_C" 2>/dev/null; do
  sleep 0.2 2>/dev/null || { sleep 1; i=$((i + 4)); }
  i=$((i + 1))
done
rm -f "$D/pipe"
echo "$GP_RC $(date +%s)" > "$D/exit.new" && mv "$D/exit.new" "$D/exit"
`

// jobScript is body with the shared functions and the caller's key. The shell
// reads all of it before anything runs, so a connection that breaks half way
// leaves nothing half done.
func jobScript(owner, body string) string {
	return "gp_main() {\n" + jobFuncs + "GP_OWNER=" + shellQuote(ownerTagOf(owner)) + "\n" + body + "}\ngp_main\n"
}

// startJobScript makes the folder of job id and starts it. folder is a shell
// word from pathWord.
func startJobScript(id, owner, name, command, folder string) string {
	return jobScript(owner, `GP_UMASK=$(umask)
umask 077
mkdir -p "$GP_JOBS" && chmod 700 "$GP_JOBS" || gp_fail jobs
gp_clean
gp_n=0
for gp_j in $(gp_ids); do gp_alive "$gp_j" && gp_n=$((gp_n + 1)); done
[ "$gp_n" -lt `+fmt.Sprint(maxPCJobs)+` ] || gp_fail busy
cd `+folder+` 2>/dev/null || gp_fail cwd
D="$GP_JOBS/`+id+`"
mkdir "$D" || gp_fail jobs
mkfifo "$D/pipe" && : > "$D/out" &&
printf '%s\n' `+shellQuote(command)+` > "$D/cmd" &&
printf '%s %s %s %s\n' "$GP_OWNER" "$GP_NOW" `+field64(name)+` `+field64(firstRunes(command, jobPreview))+` > "$D/meta" &&
cat > "$D/run" <<'GOPROXY_EOF' || { gp_drop `+id+`; gp_fail jobs; }
`+jobRunner+`GOPROXY_EOF
if command -v setsid >/dev/null 2>&1; then
  setsid sh "$D/run" "$GP_UMASK" </dev/null >/dev/null 2>&1 &
else
  # macOS has no setsid: job control gives the job a process group of its own.
  # Ignoring HUP is all nohup does, and Apple's nohup can refuse to run in an
  # SSH session.
  set -m 2>/dev/null
  (trap '' HUP; exec sh "$D/run" "$GP_UMASK") </dev/null >/dev/null 2>&1 &
  set +m 2>/dev/null
fi
gp_n=0
while [ ! -s "$D/pid" ] && [ "$gp_n" -lt 50 ]; do
  sleep 0.1 2>/dev/null || { sleep 1; gp_n=$((gp_n + 9)); }
  gp_n=$((gp_n + 1))
done
[ -s "$D/pid" ] || gp_fail start
gp_mine `+id+` && gp_show `+id+`
`)
}

func listJobsScript(owner string) string {
	return jobScript(owner, `for gp_j in $(gp_ids); do gp_mine "$gp_j" && gp_show "$gp_j"; done
gp_clean
exit 0
`)
}

// ownJob is the start of every script about one job.
func ownJob(id string) string {
	return "[ -f \"$GP_JOBS/" + id + "/pid\" ] && gp_mine " + id + " || gp_fail job\n"
}

func jobStatusScript(owner, id string) string {
	return jobScript(owner, ownJob(id)+"gp_show "+id+"\n")
}

// jobOutputScript prints the status line, "@@OUT <size>" and then the output:
// at most limit bytes from offset on, or of the last lines when lines > 0.
func jobOutputScript(owner, id string, offset int64, lines, limit int) string {
	read := fmt.Sprintf(`tail -c +%d "$GP_JOBS/%s/out" | head -c %d`, offset+1, id, limit)
	if lines > 0 {
		read = fmt.Sprintf(`head -c "$gp_size" "$GP_JOBS/%s/out" | tail -n %d | tail -c %d`, id, lines, limit)
	}
	return jobScript(owner, ownJob(id)+"gp_show "+id+"\necho \"@@OUT $gp_size\"\n"+read+"\n")
}

func stopJobScript(owner, id string) string {
	return jobScript(owner, ownJob(id)+"gp_alive "+id+" || gp_fail ended\ngp_stop "+id+" || gp_fail stop\ngp_show "+id+"\n")
}

// stopKeysJobsScript ends every running job of the keys owners and prints how
// many there were.
func stopKeysJobsScript(owners []string) string {
	tags := make([]string, len(owners))
	for i, o := range owners {
		tags[i] = ownerTagOf(o)
	}
	return jobScript("", `gp_l2=
for gp_k in $(gp_ids); do
  for GP_OWNER in `+strings.Join(tags, " ")+`; do
    if gp_mine "$gp_k" && gp_alive "$gp_k"; then gp_l2="$gp_l2 $gp_k"; fi
  done
done
set -- $gp_l2
gp_stop "$@" || gp_fail stop
echo "@@STOPPED $#"
`)
}

// field64 is s as one word for a line of fields: base64, "-" when empty.
func field64(s string) string {
	if s == "" {
		return "-"
	}
	return base64.StdEncoding.EncodeToString([]byte(s))
}
