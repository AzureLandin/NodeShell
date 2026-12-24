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
	MaxActiveJobs    = 20
	MaxRetainedJobs  = 200
	MaxJobLogBytes   = 50 << 20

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

// jobStateFn loads job metadata and distinguishes a live owner from a reused PID.
const jobStateFn = `job_pid() {
  case "$1" in ''|0*|*[!0-9]*) return 1;; esac
  [ "$1" -le 2147483647 ] 2>/dev/null
}
job_is_ours() {
  job_pid "$pid" && kill -0 "$pid" 2>/dev/null || return 1
  if [ -r "/proc/$pid/cmdline" ]; then
    tr "\0" " " < "/proc/$pid/cmdline"
  else
    ps -o args= -p "$pid" 2>/dev/null
  fi | grep -Fq "$J"
}
job_group_alive() {
  [ -n "$pgid" ] || return 1
  kill -0 -- "-$pgid" 2>/dev/null || kill -0 "-$pgid" 2>/dev/null || return 1
  # A zombie cannot keep running, even when its new parent hasn't reaped it.
  snapshot=$(ps -e -o pgid= -o stat=) || return 0
  printf '%s\n' "$snapshot" | awk -v group="$pgid" '$1 == group && $2 !~ /^Z/ { live=1 } END { exit !live }'
}
job_state() {
  J="$1"; ID="$2"; code=""
  pid=$(cat "$J/pid" 2>/dev/null); pgid=$(cat "$J/pgid" 2>/dev/null)
  if ! job_pid "$pgid" || [ "$pgid" != "$pid" ]; then pgid=""; fi
  if [ -f "$J/killed" ]; then state=killed
  elif job_is_ours || job_group_alive; then state=running
  elif [ -f "$J/exit" ]; then state=exited; code=$(cat "$J/exit")
  else state=lost; fi
}`

// jobWrapper runs inside nohup [setsid] sh -c. It publishes the PID only
// after the command is launched and the group and logging setup are ready.
const jobWrapper = `J="$1"
if [ "$3" = setsid ]; then
  group=$(ps -o pgid= -p "$$" | tr -d ' ')
  [ "$group" = "$$" ] && printf '%s\n' "$group" > "$J/pgid" || exit 1
fi
if [ -n "$2" ]; then cd -- "$2" || { echo "cannot change job working directory"; exit 1; }; fi
# Once the cap is reached, keep draining stdout/stderr so the job can finish.
{ head -c "$4"; cat > /dev/null; } < "$J/logpipe" > "$J/out" &
logger=$!
runner=sh; command -v bash >/dev/null 2>&1 && runner=bash
"$runner" "$J/cmd" > "$J/logpipe" 2>&1 < /dev/null &
child=$!
if ! { printf '%s\n' "$$" > "$J/pid.tmp" && mv "$J/pid.tmp" "$J/pid"; }; then
  kill "$child" "$logger" 2>/dev/null
  exit 1
fi
wait "$child"; result=$?
wait "$logger"
rm -f "$J/logpipe"
printf '%s\n' "$result" > "$J/exit.tmp" && mv "$J/exit.tmp" "$J/exit"`

// jobTreeFn retains observed descendants even after their parents exit.
// Record a process start time to avoid signalling a PID that has been reused.
const jobTreeFn = `job_tree() {
  snapshot=$(LC_ALL=C ps -e -o pid= -o ppid= -o pgid= -o stat= -o lstart=) || return 1
  tracked=$(printf '%s\n' "$snapshot" | awk -v root="$pid" -v group="$pgid" -v owned="$owned" -v previous="$tracked" '
    BEGIN { split(previous, old, " "); for (i in old) seen[old[i]]=1 }
    NF >= 9 && $4 !~ /^Z/ {
      parent[$1]=$2
      identity[$1]=$1 ":" $5 ":" $6 ":" $7 ":" $8 ":" $9
      if (($1 == root && owned == "yes") || (group != "" && $3 == group) || seen[identity[$1]]) live[$1]=1
    }
    END {
      do {
        found=0
        for (p in parent) if (!live[p] && live[parent[p]]) { live[p]=1; found=1 }
      } while (found)
      for (p in live) if (live[p]) print identity[p]
    }' | tr '\n' ' ')
}
job_signal() {
  if [ -n "$pgid" ]; then
    kill -s "$1" -- "-$pgid" 2>/dev/null || kill -s "$1" "-$pgid" 2>/dev/null || :
  fi
  for member in $tracked; do kill -s "$1" "${member%%:*}" 2>/dev/null || :; done
}
job_refresh_tree() {
  owned=no; job_is_ours && owned=yes
  # Once this group disappears, never reacquire it using only its number.
  job_group_alive || pgid=""
  job_tree
}`

// jobHistoryFn returns the current active count while removing old or excess
// inactive directories. Job IDs are restricted to the application's format.
var jobHistoryFn = fmt.Sprintf(`job_ids() {
  ls -1t "$R" | LC_ALL=C grep -E '^job-[a-z0-9]{6,12}-[0-9a-f]{4}$'
}
job_prune() {
  job_ids | while IFS= read -r ID; do
    J="$R/$ID"
    [ -d "$J" ] && [ ! -L "$J" ] || continue
    job_state "$J" "$ID"
    if [ "$state" = running ]; then echo active; continue; fi
    # Legacy jobs may still have a command process after the wrapper exits.
    if printf '%%s\n' "$processes" | grep -Fq "$J/cmd"; then
      echo active; continue
    fi
    case "$state" in
      exited) stamp="$J/exit";;
      killed) stamp="$J/killed";;
      *) stamp="$J/started"; [ -f "$stamp" ] || stamp="$J";;
    esac
    # find rounds down to whole days, so +6 means at least 7 days old.
    expired=$(find "$stamp" -prune -mtime +%d -print) || return 1
    if [ -n "$expired" ] || [ "${retained:-0}" -ge %d ]; then
      rm -rf -- "$J" || return 1
    else
      retained=$((${retained:-0}+1))
    fi
  done
}`, JobRetentionDays-1, MaxRetainedJobs)

// Run quota reservation and prune under one remote lock, including across
// independent SSH sessions. The detached wrapper closes flock's descriptor.
func lockJobScript(body string) string {
	return `umask 077
R="` + JobRoot + `"
mkdir -p "$R" && [ ! -L "$R" ] && chmod 700 "$R" || exit 1
body=` + shellQuote(body) + `
if command -v flock >/dev/null 2>&1; then
  exec 9> "$R/.lock" || exit 1
  flock -w 5 9 || { echo "job directory lock is busy"; exit 1; }
  sh -c "$body"
elif command -v lockf >/dev/null 2>&1; then
  lockf -k -t 5 "$R/.lock" sh -c "$body"
else
  i=0
  until mkdir "$R/.lockdir" 2>/dev/null; do
    [ "$i" -lt 5 ] || { echo "job directory lock is busy"; exit 1; }
    sleep 1; i=$((i+1))
  done
  trap 'rmdir "$R/.lockdir"' EXIT
  trap 'exit 1' HUP INT TERM
  sh -c "$body"
fi`
}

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
	return lockJobScript(strings.Join([]string{
		`R="` + JobRoot + `"`,
		jobStateFn,
		jobHistoryFn,
		`processes=$(ps -e -o args=) || exit 1`,
		`active=$(job_prune) || exit 1`,
		fmt.Sprintf(`if [ "$(printf '%%s' "$active" | awk 'END { print NR }')" -ge %d ]; then echo "active job limit (%d) reached"; exit 1; fi`, MaxActiveJobs, MaxActiveJobs),
		"J=" + jobDir(jobID),
		`mkdir "$J" || exit 1`,
		`printf '%s\n' ` + shellQuote(command) + ` > "$J/cmd" || exit 1`,
		`date +%s > "$J/started" && : > "$J/out" && mkfifo "$J/logpipe" || exit 1`,
		`S=""; command -v setsid >/dev/null 2>&1 && S=setsid`,
		fmt.Sprintf(`nohup $S sh -c %s _ "$J" %s "$S" %d > "$J/startup" 2>&1 < /dev/null 9>&- &`, shellQuote(jobWrapper), shellQuote(directory), MaxJobLogBytes),
		`i=0; while [ ! -s "$J/pid" ] && [ "$i" -lt 30 ]; do sleep 0.1 2>/dev/null || sleep 0.2; i=$((i+1)); done`,
		`pid=$(cat "$J/pid" 2>/dev/null)`,
		fmt.Sprintf(`if ! job_pid "$pid"; then echo "job %s did not report a valid pid"; head -c 2048 "$J/startup"; exit 1; fi`, jobID),
		fmt.Sprintf(`printf 'started %s (pid %%s)\n' "$pid"`, jobID),
	}, "\n"))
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
	return strings.Join([]string{
		`umask 077`,
		jobStateFn,
		jobTreeFn,
		"J=" + jobDir(jobID) + "; ID=" + jobID,
		`if [ ! -d "$J" ]; then echo "[job] $ID not found"; exit 0; fi`,
		`job_state "$J" "$ID"`,
		`if [ "$state" = lost ]; then echo "[job] $ID termination unknown: no verified running job process"; exit 1; fi`,
		`if [ "$state" != running ]; then echo "[job] $ID is not running (state: $state${code:+, exit code $code})"; exit 0; fi`,
		`if ! job_is_ours; then echo "[job] $ID termination unknown: cannot verify process-group ownership"; exit 1; fi`,
		`if [ -n "$pgid" ] && [ "$(ps -o pgid= -p "$pid" | tr -d ' ')" != "$pgid" ]; then pgid=""; fi`,
		`isolated="$pgid"; tracked=""`,
		`job_refresh_tree || { echo "[job] $ID cannot inspect process tree"; exit 1; }`,
		`job_signal TERM`,
		`i=0; escalated=no
while [ -n "$pgid$tracked" ] && [ "$i" -lt 5 ]; do
  sleep 1; i=$((i+1)); job_refresh_tree || exit 1
done
if [ -n "$pgid$tracked" ]; then
  escalated=yes; job_signal KILL
  i=0
  while [ -n "$pgid$tracked" ] && [ "$i" -lt 2 ]; do
    sleep 1; i=$((i+1)); job_refresh_tree || exit 1
  done
fi
if [ -n "$pgid$tracked" ] || [ -z "$isolated" ]; then
  echo "[job] $ID partial termination: cannot confirm that all job processes stopped"
  exit 1
fi
: > "$J/killed" || exit 1
if [ "$escalated" = yes ]; then echo "[job] $ID killed (SIGKILL after 5s)"
else echo "[job] $ID terminated (SIGTERM)"; fi`,
	}, "\n")
}

// buildJobListScript builds a POSIX sh script that lists up to limit recent
// background jobs sorted by modification time.
func buildJobListScript(limit int64) string {
	if limit < 1 {
		limit = 1
	}
	return lockJobScript(strings.Join([]string{
		`R="` + JobRoot + `"`,
		jobStateFn,
		jobHistoryFn,
		`processes=$(ps -e -o args=) || exit 1`,
		`job_prune >/dev/null || exit 1`,
		`job_ids | { n=0; while IFS= read -r ID; do`,
		`  J="$R/$ID"; [ -d "$J" ] && [ ! -L "$J" ] || continue`,
		fmt.Sprintf(`  if [ "$n" -ge %d ]; then break; fi; n=$((n+1))`, limit),
		`  job_state "$J" "$ID"`,
		`  echo "$ID  $state${code:+ (exit $code)}  $(head -c 100 "$J/cmd" 2>/dev/null | head -n 1)"`,
		`done; if [ "$n" -eq 0 ]; then echo "(no jobs)"; fi; }`,
	}, "\n"))
}
