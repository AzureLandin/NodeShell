package mcpcli

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"nodeshell/internal/apperror"
)

const (
	// JobRoot is the remote directory storing background job state under $HOME.
	JobRoot = "$HOME/.nodeshell-mcp-jobs"
	// JobRetentionDays is the age threshold after which finished jobs are pruned.
	JobRetentionDays = 7

	// DefaultJobTailBytes is the default trailing byte window for job_status without offset.
	DefaultJobTailBytes int64 = 8192
	// DefaultJobMaxBytes is the default output slice limit for job_status.
	DefaultJobMaxBytes int64 = 65536
	// MaxJobMaxBytes is the upper bound for job_status maxBytes.
	MaxJobMaxBytes int64 = 524288

	// DefaultJobListLimit is the default maximum number of jobs listed by job_list.
	DefaultJobListLimit int64 = 20
	// MinJobListLimit / MaxJobListLimit bound job_list limit.
	MinJobListLimit int64 = 1
	MaxJobListLimit int64 = 100

	// Per-operation SSH exec timeouts (in ms) for job control scripts.
	JobStartTimeoutMs  int64 = 20000
	JobStatusTimeoutMs int64 = 20000
	JobKillTimeoutMs   int64 = 30000
	JobListTimeoutMs   int64 = 20000
)

var jobIDPattern = regexp.MustCompile(`^job-[a-z0-9]{6,12}-[0-9a-f]{4}$`)

// generateJobID creates a remote-safe identifier of the form job-<ts36>-<4hex>.
func generateJobID() string {
	ts := strconv.FormatInt(time.Now().UnixMilli(), 36)
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		ns := time.Now().UnixNano()
		b[0] = byte(ns >> 8)
		b[1] = byte(ns)
	}
	return "job-" + ts + "-" + hex.EncodeToString(b[:])
}

// validateJobID strictly checks jobID against jobIDPattern before it is ever
// embedded in a shell script. Error messages never echo invalid payloads.
func validateJobID(jobID string) error {
	if !jobIDPattern.MatchString(jobID) {
		return &Error{Code: apperror.Unknown, Message: "jobId is invalid"}
	}
	return nil
}

// jobStateFn defines POSIX sh helpers `job_is_ours` and `job_state` to inspect
// a job directory and guard against PID reuse.
const jobStateFn = `job_is_ours() { if [ -r "/proc/$pid/cmdline" ]; then tr "\0" " " < "/proc/$pid/cmdline" | grep -q "$ID"; else ps -o args= -p "$pid" 2>/dev/null | grep -q "$ID"; fi; };` +
	` job_state() { J="$1"; ID="$2"; code=""; pid=$(cat "$J/pid" 2>/dev/null);` +
	` if [ -f "$J/exit" ]; then state=exited; code=$(cat "$J/exit");` +
	` elif [ -f "$J/killed" ]; then state=killed;` +
	` elif [ -n "$pid" ] && kill -0 "$pid" 2>/dev/null && job_is_ours; then state=running;` +
	` else state=lost; fi; }`

// jobWrapper runs inside `nohup [setsid] sh -c`; $1 = job dir, $2 = working dir or empty.
const jobWrapper = `echo $$ > "$1/pid";` +
	` if [ -n "$2" ]; then cd -- "$2" || { echo "cannot cd to $2"; echo 1 > "$1/exit"; exit 1; }; fi;` +
	` if command -v bash >/dev/null 2>&1; then bash "$1/cmd"; else sh "$1/cmd"; fi;` +
	` echo $? > "$1/exit.tmp" && mv "$1/exit.tmp" "$1/exit"`

// killTreeFn kills a process tree depth-first (children before parent) so
// reparenting cannot hide descendant processes on hosts without setsid.
const killTreeFn = `kill_tree() { for c in $(pgrep -P "$1" 2>/dev/null); do kill_tree "$c" "$2"; done; kill -s "$2" "$1" 2>/dev/null; }`

func jobDir(jobID string) string {
	if err := validateJobID(jobID); err != nil {
		panic("mcpcli: " + err.Error())
	}
	return `"` + JobRoot + `/` + jobID + `"`
}

// buildJobStartScript builds a POSIX sh script that initializes the remote job
// directory, prunes expired finished jobs, writes the command and timestamp,
// launches the command detached with nohup (and setsid when available), and
// waits briefly for the pid file.
func buildJobStartScript(jobID, command, directory string) string {
	dir := jobDir(jobID)
	pruneScript := `for marker do job=${marker%/*}; case "${job##*/}" in job-*) rm -rf -- "$job";; esac; done`
	lines := []string{
		"J=" + dir,
		`mkdir -p "$J" || echo "cannot create $J"`,
		fmt.Sprintf(`find "%s" -mindepth 2 -maxdepth 2 -type f \( -name exit -o -name killed \) -mtime +%d -exec sh -c %s sh {} + 2>/dev/null`, JobRoot, JobRetentionDays, shellQuote(pruneScript)),
		`printf '%s\n' ` + shellQuote(command) + ` > "$J/cmd"`,
		`date +%s > "$J/started"`,
		`S=""; command -v setsid >/dev/null 2>&1 && S=setsid`,
		fmt.Sprintf(`nohup $S sh -c %s _ "$J" %s > "$J/out" 2>&1 < /dev/null &`, shellQuote(jobWrapper), shellQuote(directory)),
		`i=0; while [ ! -s "$J/pid" ] && [ "$i" -lt 30 ]; do sleep 0.1 2>/dev/null || sleep 1; i=$((i+1)); done`,
		fmt.Sprintf(`if [ -s "$J/pid" ]; then echo "started %s (pid $(cat "$J/pid"))"; else echo "job %s did not report a pid"; fi`, jobID, jobID),
		"",
	}
	return strings.Join(lines, "\n")
}

// buildJobStatusScript builds a POSIX sh script that reports job state,
// exit code, elapsed seconds, command summary, and a bounded output slice.
func buildJobStatusScript(jobID string, offset *int64, tailBytes, maxBytes int64) string {
	dir := jobDir(jobID)
	if tailBytes <= 0 {
		tailBytes = DefaultJobTailBytes
	}
	if maxBytes <= 0 {
		maxBytes = DefaultJobMaxBytes
	}
	if maxBytes > MaxJobMaxBytes {
		maxBytes = MaxJobMaxBytes
	}
	var offsetExpr string
	if offset == nil {
		offsetExpr = fmt.Sprintf(`if [ "$size" -gt %d ]; then start=$((size-%d)); else start=0; fi`, tailBytes, tailBytes)
	} else {
		off := *offset
		if off < 0 {
			off = 0
		}
		offsetExpr = fmt.Sprintf(`start=%d; if [ "$start" -gt "$size" ]; then start=$size; fi`, off)
	}
	lines := []string{
		jobStateFn,
		"J=" + dir + "; ID=" + jobID,
		fmt.Sprintf(`if [ ! -d "$J" ]; then echo "[job] $ID not found (never started, or pruned after %d days)";`, JobRetentionDays),
		"else",
		`  job_state "$J" "$ID"`,
		`  now=$(date +%s); st=$(cat "$J/started" 2>/dev/null || echo "$now")`,
		`  size=$(wc -c < "$J/out" 2>/dev/null | tr -d " "); size=${size:-0}`,
		"  " + offsetExpr,
		fmt.Sprintf(`  len=$((size-start)); if [ "$len" -gt %d ]; then len=%d; fi; end=$((start+len))`, maxBytes, maxBytes),
		`  echo "[job] $ID"`,
		`  echo "[state] $state"`,
		`  if [ -n "$code" ]; then echo "[exit code] $code"; fi`,
		`  echo "[elapsed] $((now-st))s"`,
		`  echo "[command] $(head -c 200 "$J/cmd" 2>/dev/null | head -n 1)"`,
		`  echo "[output] bytes $start-$end of $size (next offset $end)"`,
		`  echo "---"`,
		`  if [ "$len" -gt 0 ]; then tail -c +$((start+1)) "$J/out" 2>/dev/null | head -c "$len"; fi`,
		"fi",
		"",
	}
	return strings.Join(lines, "\n")
}

// buildJobKillScript builds a POSIX sh script that verifies job ownership,
// terminates the job process group/tree with SIGTERM (escalating to SIGKILL
// after 5s), and marks the job directory as killed.
func buildJobKillScript(jobID string) string {
	dir := jobDir(jobID)
	lines := []string{
		jobStateFn,
		killTreeFn,
		"J=" + dir + "; ID=" + jobID,
		`if [ ! -d "$J" ]; then echo "[job] $ID not found";`,
		"else",
		`  job_state "$J" "$ID"`,
		`  if [ "$state" != running ]; then echo "[job] $ID is not running (state: $state${code:+, exit code $code})";`,
		"  else",
		`    kill -s TERM -- "-$pid" 2>/dev/null; kill_tree "$pid" TERM`,
		`    i=0; while kill -0 "$pid" 2>/dev/null && [ "$i" -lt 5 ]; do sleep 1; i=$((i+1)); done`,
		`    if kill -0 "$pid" 2>/dev/null; then kill -s KILL -- "-$pid" 2>/dev/null; kill_tree "$pid" KILL; echo "[job] $ID killed (SIGKILL after 5s)";`,
		`    else echo "[job] $ID terminated (SIGTERM)"; fi`,
		`    touch "$J/killed"`,
		"  fi",
		"fi",
		"",
	}
	return strings.Join(lines, "\n")
}

// buildJobListScript builds a POSIX sh script that lists up to limit recent
// background jobs sorted by modification time.
func buildJobListScript(limit int64) string {
	if limit < 1 {
		limit = 1
	}
	lines := []string{
		jobStateFn,
		fmt.Sprintf(`R="%s"`, JobRoot),
		`if [ ! -d "$R" ]; then echo "(no jobs)";`,
		"else",
		`  n=0; for ID in $(ls -1t "$R" 2>/dev/null); do`,
		`    case "$ID" in job-*) ;; *) continue;; esac`,
		fmt.Sprintf(`    n=$((n+1)); if [ "$n" -gt %d ]; then break; fi`, limit),
		`    J="$R/$ID"; job_state "$J" "$ID"`,
		`    echo "$ID  $state${code:+ (exit $code)}  $(head -c 100 "$J/cmd" 2>/dev/null | head -n 1)"`,
		"  done",
		`  if [ "$n" -eq 0 ]; then echo "(no jobs)"; fi`,
		"fi",
		"",
	}
	return strings.Join(lines, "\n")
}
