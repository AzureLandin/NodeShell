package mcpcli

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"nodeshell/internal/apperror"
	"nodeshell/internal/hosts"
	"nodeshell/internal/knownhosts"
	"nodeshell/internal/permission"
	"nodeshell/internal/sessions"
	"nodeshell/internal/sshtest"
)

func TestGenerateAndValidateJobID(t *testing.T) {
	seen := make(map[string]bool, 32)
	for i := 0; i < 32; i++ {
		id := generateJobID()
		if err := validateJobID(id); err != nil {
			t.Fatalf("generated jobId %q failed validation: %v", id, err)
		}
		seen[id] = true
	}
	if len(seen) < 2 {
		t.Fatalf("generated jobIds lacked entropy: %v", seen)
	}

	valid := []string{
		"job-abcdef-0123",
		"job-1234567890ab-ffff",
		"job-lz0k9a1b-9a0f",
	}
	for _, id := range valid {
		if err := validateJobID(id); err != nil {
			t.Fatalf("validateJobID(%q) = %v, want nil", id, err)
		}
	}

	invalid := []string{
		"",
		"job-12345-0123",
		"job-abcdefghijklm-0123",
		"job-abcdef-012g",
		"job-abcdef-012",
		"job-abcdef-01234",
		"job-ABCdef-0123",
		"../job-abcdef-0123",
		"job-abcdef-0123; rm -rf /",
		"job-abcdef-0123\nid",
		"$(id)",
	}
	for _, id := range invalid {
		err := validateJobID(id)
		if err == nil {
			t.Fatalf("validateJobID(%q) = nil, want error", id)
		}
		assertErrorCode(t, err, apperror.Unknown)
		if id != "" && strings.Contains(err.Error(), id) {
			t.Fatalf("validateJobID error echoed dangerous payload %q: %v", id, err)
		}
	}
}

func TestBuildJobScripts(t *testing.T) {
	const id = "job-m1abc2d-9f0e"

	start := buildJobStartScript(id, "echo 'hi'; uname -a", "/tmp/my dir")
	if !strings.Contains(start, `J="$HOME/.nodeshell-mcp-jobs/`+id+`"`) {
		t.Fatalf("start script missing job dir: %s", start)
	}
	if !strings.Contains(start, `-mtime +7`) {
		t.Fatalf("start script missing retention prune: %s", start)
	}
	if !strings.Contains(start, `'echo '\''hi'\''; uname -a'`) {
		t.Fatalf("start script did not shell-quote command: %s", start)
	}
	if !strings.Contains(start, `'/tmp/my dir'`) {
		t.Fatalf("start script did not shell-quote directory: %s", start)
	}
	if !strings.Contains(start, `nohup $S sh -c`) {
		t.Fatalf("start script missing detached nohup launch: %s", start)
	}

	tailStatus := buildJobStatusScript(id, nil, 8192, 65536)
	if !strings.Contains(tailStatus, `if [ "$size" -gt 8192 ]; then start=$((size-8192)); else start=0; fi`) {
		t.Fatalf("tail status script missing tail calculation: %s", tailStatus)
	}
	if !strings.Contains(tailStatus, `/proc/$pid/cmdline`) || !strings.Contains(tailStatus, `ps -o args= -p "$pid"`) {
		t.Fatalf("status script missing PID reuse protection: %s", tailStatus)
	}
	if !strings.Contains(tailStatus, `if [ "$len" -gt 65536 ]; then len=65536; fi`) {
		t.Fatalf("status script missing maxBytes cap: %s", tailStatus)
	}

	var zero int64
	zeroStatus := buildJobStatusScript(id, &zero, 8192, 65536)
	if !strings.Contains(zeroStatus, `start=0; if [ "$start" -gt "$size" ]; then start=$size; fi`) {
		t.Fatalf("offset=0 status script must use explicit offset 0, not tail mode: %s", zeroStatus)
	}

	off := int64(128)
	offStatus := buildJobStatusScript(id, &off, 8192, 1024)
	if !strings.Contains(offStatus, `start=128; if [ "$start" -gt "$size" ]; then start=$size; fi`) {
		t.Fatalf("offset=128 status script missing start=128: %s", offStatus)
	}
	if !strings.Contains(offStatus, `if [ "$len" -gt 1024 ]; then len=1024; fi`) {
		t.Fatalf("offset=128 status script missing maxBytes=1024: %s", offStatus)
	}

	killScript := buildJobKillScript(id)
	if !strings.Contains(killScript, `kill -s TERM -- "-$pid"`) || !strings.Contains(killScript, `kill_tree "$pid" TERM`) {
		t.Fatalf("kill script missing TERM signal: %s", killScript)
	}
	if !strings.Contains(killScript, `kill -s KILL -- "-$pid"`) || !strings.Contains(killScript, `touch "$J/killed"`) {
		t.Fatalf("kill script missing KILL fallback or marker: %s", killScript)
	}

	listScript := buildJobListScript(15)
	if !strings.Contains(listScript, `ls -1t "$R"`) || !strings.Contains(listScript, `if [ "$n" -gt 15 ]; then break; fi`) {
		t.Fatalf("list script missing mtime sort or limit: %s", listScript)
	}
}

func TestCallJobToolsValidationAndSessionNotFound(t *testing.T) {
	m := newFakeManager()
	m.execOut = "ok"
	rt := newTestRuntime(2, time.Minute, m, &fakeSFTP{}, nil)
	sid := connectOK(t, rt, "h1")

	badCases := []struct {
		name string
		tool string
		args map[string]any
	}{
		{"job_start missing sessionId", "job_start", map[string]any{"command": "ls"}},
		{"job_start missing command", "job_start", map[string]any{"sessionId": sid}},
		{"job_start command non-string", "job_start", map[string]any{"sessionId": sid, "command": 1}},
		{"job_start directory null", "job_start", map[string]any{"sessionId": sid, "command": "ls", "directory": nil}},
		{"job_start directory int", "job_start", map[string]any{"sessionId": sid, "command": "ls", "directory": 9}},

		{"job_status missing sessionId", "job_status", map[string]any{"jobId": "job-abcdef-0123"}},
		{"job_status missing jobId", "job_status", map[string]any{"sessionId": sid}},
		{"job_status invalid jobId", "job_status", map[string]any{"sessionId": sid, "jobId": "job-abcdef-0123; id"}},
		{"job_status offset negative", "job_status", map[string]any{"sessionId": sid, "jobId": "job-abcdef-0123", "offset": float64(-1)}},
		{"job_status offset null", "job_status", map[string]any{"sessionId": sid, "jobId": "job-abcdef-0123", "offset": nil}},
		{"job_status offset string", "job_status", map[string]any{"sessionId": sid, "jobId": "job-abcdef-0123", "offset": "0"}},
		{"job_status tailBytes zero", "job_status", map[string]any{"sessionId": sid, "jobId": "job-abcdef-0123", "tailBytes": float64(0)}},
		{"job_status maxBytes zero", "job_status", map[string]any{"sessionId": sid, "jobId": "job-abcdef-0123", "maxBytes": float64(0)}},
		{"job_status maxBytes over", "job_status", map[string]any{"sessionId": sid, "jobId": "job-abcdef-0123", "maxBytes": float64(524289)}},

		{"job_kill missing sessionId", "job_kill", map[string]any{"jobId": "job-abcdef-0123"}},
		{"job_kill missing jobId", "job_kill", map[string]any{"sessionId": sid}},
		{"job_kill invalid jobId", "job_kill", map[string]any{"sessionId": sid, "jobId": "$(whoami)"}},

		{"job_list missing sessionId", "job_list", map[string]any{}},
		{"job_list limit zero", "job_list", map[string]any{"sessionId": sid, "limit": float64(0)}},
		{"job_list limit over", "job_list", map[string]any{"sessionId": sid, "limit": float64(101)}},
		{"job_list limit null", "job_list", map[string]any{"sessionId": sid, "limit": nil}},
	}
	for _, tc := range badCases {
		if _, err := rt.Call(context.Background(), tc.tool, tc.args); err == nil {
			t.Fatalf("%s: expected validation error", tc.name)
		} else {
			assertErrorCode(t, err, apperror.Unknown)
		}
	}

	// SESSION_NOT_FOUND for all four tools.
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"job_start", map[string]any{"sessionId": "ghost", "command": "ls"}},
		{"job_status", map[string]any{"sessionId": "ghost", "jobId": "job-abcdef-0123"}},
		{"job_kill", map[string]any{"sessionId": "ghost", "jobId": "job-abcdef-0123"}},
		{"job_list", map[string]any{"sessionId": "ghost"}},
	} {
		_, err := rt.Call(context.Background(), tc.tool, tc.args)
		assertErrorCode(t, err, apperror.SessionNotFound)
	}

	// Valid job_status with explicit offset=0 vs omitted offset reaches the exec layer differently.
	if _, err := rt.Call(context.Background(), "job_status", map[string]any{
		"sessionId": sid, "jobId": "job-abcdef-0123", "offset": float64(0),
	}); err != nil {
		t.Fatalf("job_status offset=0: %v", err)
	}
	if _, err := rt.Call(context.Background(), "job_status", map[string]any{
		"sessionId": sid, "jobId": "job-abcdef-0123",
	}); err != nil {
		t.Fatalf("job_status tail mode: %v", err)
	}
	m.mu.Lock()
	cmds := append([]string(nil), m.execCmds...)
	m.mu.Unlock()
	if len(cmds) != 2 {
		t.Fatalf("execCmds len = %d, want 2", len(cmds))
	}
	if !strings.Contains(cmds[0], "start=0;") {
		t.Fatalf("offset=0 script must set start=0: %s", cmds[0])
	}
	if !strings.Contains(cmds[1], `if [ "$size" -gt 8192 ]`) {
		t.Fatalf("omitted offset script must use tail mode: %s", cmds[1])
	}
}

func TestCallJobToolsPermissionGating(t *testing.T) {
	m := newFakeManager()
	m.execOut = "ok"
	var seen []permission.Request
	auth := permission.NewService(permission.ServiceDeps{
		Gate: recordingPermGate{fn: func(req permission.Request) permission.Decision {
			seen = append(seen, req)
			return permission.DecisionDeny
		}},
	})
	rt := New(Deps{
		Hosts: newFakeHostStore(testHost("h1", "lab")), Manager: m, SFTP: &fakeSFTP{},
		MaxSessions: 2, IdleTimeout: time.Minute, Auth: auth,
	})
	sid := connectOK(t, rt, "h1")

	_, err := rt.Call(context.Background(), "job_start", map[string]any{
		"sessionId": sid, "command": "sleep 5", "directory": "/tmp",
	})
	assertErrorCode(t, err, apperror.PermissionDenied)

	_, err = rt.Call(context.Background(), "job_kill", map[string]any{
		"sessionId": sid, "jobId": "job-abcdef-0123",
	})
	assertErrorCode(t, err, apperror.PermissionDenied)

	// Read-only job tools must not prompt and must execute.
	if _, err := rt.Call(context.Background(), "job_status", map[string]any{
		"sessionId": sid, "jobId": "job-abcdef-0123",
	}); err != nil {
		t.Fatalf("job_status under deny gate: %v", err)
	}
	if _, err := rt.Call(context.Background(), "job_list", map[string]any{
		"sessionId": sid,
	}); err != nil {
		t.Fatalf("job_list under deny gate: %v", err)
	}

	if len(seen) != 2 || seen[0].Tool != "job_start" || seen[1].Tool != "job_kill" {
		t.Fatalf("permission asks = %+v, want [job_start, job_kill]", seen)
	}
	m.mu.Lock()
	execCount := len(m.execCmds)
	m.mu.Unlock()
	if execCount != 2 {
		t.Fatalf("exec count = %d, want 2 (only job_status and job_list)", execCount)
	}
}

func TestJobToolsEndToEndSSH(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh remote job test requires Unix /bin/sh")
	}

	remoteHome := t.TempDir()
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return user == "user" && pass == "secret" })
	srv.SetOnExec(func(ch ssh.Channel, reqs <-chan *ssh.Request, command string) {
		go func() {
			for req := range reqs {
				_ = req.Reply(false, nil)
			}
		}()
		cmd := exec.Command("/bin/sh", "-c", command)
		cmd.Env = append(os.Environ(), "HOME="+remoteHome)
		cmd.Stdout = ch
		cmd.Stderr = ch.Stderr()
		err := cmd.Run()
		var status uint32
		if err != nil {
			var exitErr *exec.ExitError
			if errors.As(err, &exitErr) {
				status = uint32(exitErr.ExitCode())
			} else {
				status = 1
			}
		}
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
		_ = ch.Close()
	})

	dir := t.TempDir()
	h := hosts.New(dir)
	created, err := h.Create(hosts.HostInput{
		Name: "sh-exec", Host: "127.0.0.1", Port: splitPort(t, srv.Addr),
		Username: "user", AuthMethod: "password",
	})
	if err != nil {
		t.Fatalf("hosts.Create: %v", err)
	}
	k := knownhosts.New(dir)
	if err := k.Remember("127.0.0.1", splitPort(t, srv.Addr), srv.HostKeyFingerprint()); err != nil {
		t.Fatalf("knownhosts.Remember: %v", err)
	}

	rt := New(Deps{Hosts: h, MaxSessions: 4, IdleTimeout: 5 * time.Minute})
	mgr := sessions.New(sessions.Deps{Hosts: h, HostKeys: k, Sink: rt.Sink()})
	rt.SetManager(mgr)
	t.Cleanup(rt.DisposeAll)

	ctx := context.Background()
	connRes := callString(t, rt, "connect_host", map[string]any{"hostId": created.Id, "password": "secret"}).(ConnectResult)
	sid := connRes.SessionID

	// Empty list initially.
	listOut := callString(t, rt, "job_list", map[string]any{"sessionId": sid}).(string)
	if strings.TrimSpace(listOut) != "(no jobs)" {
		t.Fatalf("initial job_list = %q, want (no jobs)", listOut)
	}

	// Start a quick job that writes output and exits with code 7.
	workDir := filepath.Join(remoteHome, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("mkdir work: %v", err)
	}
	start1 := callString(t, rt, "job_start", map[string]any{
		"sessionId": sid,
		"command":   "pwd; printf 'alpha-beta-gamma'; exit 7",
		"directory": workDir,
	}).(JobStartResult)
	if !start1.OK || !strings.HasPrefix(start1.Message, "started "+start1.JobID) {
		t.Fatalf("job_start 1 = %+v", start1)
	}

	// Poll until job 1 exits.
	var status1 string
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status1 = callString(t, rt, "job_status", map[string]any{
			"sessionId": sid, "jobId": start1.JobID, "offset": float64(0), "maxBytes": float64(10),
		}).(string)
		if strings.Contains(status1, "[state] exited") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(status1, "[state] exited") || !strings.Contains(status1, "[exit code] 7") {
		t.Fatalf("job 1 status did not report exit 7:\n%s", status1)
	}
	if !strings.Contains(status1, "[output] bytes 0-10 of ") {
		t.Fatalf("job 1 paged status header unexpected:\n%s", status1)
	}

	// Read the next slice using next offset = 10.
	status1Next := callString(t, rt, "job_status", map[string]any{
		"sessionId": sid, "jobId": start1.JobID, "offset": float64(10),
	}).(string)
	if !strings.Contains(status1Next, "alpha-beta-gamma") && !strings.Contains(status1+status1Next, "alpha-beta-gamma") {
		t.Fatalf("job 1 paged slices did not reconstruct output:\nfirst:\n%s\nsecond:\n%s", status1, status1Next)
	}

	// Start a long-running job, verify it appears as running, then kill it.
	start2 := callString(t, rt, "job_start", map[string]any{
		"sessionId": sid,
		"command":   "echo running-now; sleep 30",
	}).(JobStartResult)
	if !start2.OK {
		t.Fatalf("job_start 2 = %+v", start2)
	}
	t.Cleanup(func() {
		_, _ = rt.Call(context.Background(), "job_kill", map[string]any{"sessionId": sid, "jobId": start2.JobID})
	})

	// Wait briefly until running-now appears in output.
	var status2 string
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		status2 = callString(t, rt, "job_status", map[string]any{
			"sessionId": sid, "jobId": start2.JobID, "offset": float64(0),
		}).(string)
		if strings.Contains(status2, "running-now") {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !strings.Contains(status2, "[state] running") {
		t.Fatalf("job 2 status = %q, want running", status2)
	}

	// job_list should include both jobs.
	listAfter := callString(t, rt, "job_list", map[string]any{"sessionId": sid, "limit": float64(10)}).(string)
	if !strings.Contains(listAfter, start1.JobID) || !strings.Contains(listAfter, start2.JobID) {
		t.Fatalf("job_list missing started jobs:\n%s", listAfter)
	}
	if !strings.Contains(listAfter, "exited (exit 7)") || !strings.Contains(listAfter, "running") {
		t.Fatalf("job_list missing states:\n%s", listAfter)
	}

	// Kill job 2 and verify state becomes killed.
	killOut := callString(t, rt, "job_kill", map[string]any{"sessionId": sid, "jobId": start2.JobID}).(string)
	if !strings.Contains(killOut, "terminated") && !strings.Contains(killOut, "killed") {
		t.Fatalf("job_kill output = %q", killOut)
	}
	status2Killed := callString(t, rt, "job_status", map[string]any{
		"sessionId": sid, "jobId": start2.JobID,
	}).(string)
	if !strings.Contains(status2Killed, "[state] killed") {
		t.Fatalf("job 2 status after kill:\n%s", status2Killed)
	}

	// Also ensure PID file was numeric.
	pidBytes, err := os.ReadFile(filepath.Join(remoteHome, ".nodeshell-mcp-jobs", start2.JobID, "pid"))
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	if _, err := strconv.Atoi(strings.TrimSpace(string(pidBytes))); err != nil {
		t.Fatalf("pid file not numeric: %q", pidBytes)
	}
	_ = ctx
}
