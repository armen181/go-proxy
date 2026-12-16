package machines

import "strings"

// maxCommandLen keeps a command below the length one argument may have on
// Linux (128 KB).
const maxCommandLen = 100_000

// commandScript runs command as one single-quoted "sh -c" argument with stdin
// from /dev/null. Single quotes keep quotes, newlines, heredocs, $() and
// backslashes exactly as sent.
//
// sshd does not stop a command when the connection closes, so the script does:
// a watcher reads the session's stdin, which GoProxy keeps open (RunAttached).
// When that ends before the command does, the watcher ends the command and
// everything it started, first politely and two seconds later for good.
// Everything is inside a function, so that the shell has read the whole script
// before the watcher starts to read the same stdin.
func commandScript(command string) string {
	return `gp_main() {
exec 3<&0
sh -c ` + shellQuote(command) + ` </dev/null 3<&- &
GP_P=$!
(
trap '' TERM
cat <&3
GP_L=$(ps -A -o pid= -o ppid= | awk -v r="$GP_P" '{ c[$2] = c[$2] " " $1 }
END { q = r; while (q != "") { n = split(q, a, " "); q = ""; for (i = 1; i <= n; i++) { print a[i]; q = q c[a[i]] }; sub(/^ +/, "", q) } }')
[ -n "$GP_L" ] || GP_L=$GP_P
kill -TERM $GP_L
sleep 2
kill -KILL $GP_L
) >/dev/null 2>&1 &
GP_W=$!
exec 3<&-
wait "$GP_P"
GP_RC=$?
kill -KILL "$GP_W" 2>/dev/null
exit "$GP_RC"
}
gp_main
`
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
