package mcpcli

import (
	"context"
	"errors"
	"fmt"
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
	"nodeshell/internal/sshclient"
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
	if !strings.Contains(start, fmt.Sprintf("-mtime +%d", JobRetentionDays-1)) {
		t.Fatalf("start script missing retention prune: %s", start)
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

	listScript := buildJobListScript(15)
	if !strings.Contains(listScript, `ls -1t "$R"`) || !strings.Contains(listScript, `if [ "$n" -ge 15 ]; then break; fi`) {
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

	// Without setsid the job's observed tree is signalled, but complete
	// termination cannot be certified because descendants can detach.
	jobDir := filepath.Join(remoteHome, ".nodeshell-mcp-jobs", start2.JobID)
	_, groupErr := os.Stat(filepath.Join(jobDir, "pgid"))
	killOut, err := rt.JobKill(ctx, sid, start2.JobID)
	if errors.Is(groupErr, os.ErrNotExist) {
		if err == nil || !strings.Contains(killOut, "partial termination") {
			t.Fatalf("job_kill without setsid = %q, %v", killOut, err)
		}
		if _, err := os.Stat(filepath.Join(jobDir, "killed")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("partial termination wrote killed marker: %v", err)
		}
	} else {
		if groupErr != nil || err != nil || !strings.Contains(killOut, "terminated") {
			t.Fatalf("job_kill with isolated group = %q, %v (group: %v)", killOut, err, groupErr)
		}
		status := callString(t, rt, "job_status", map[string]any{"sessionId": sid, "jobId": start2.JobID}).(string)
		if !strings.Contains(status, "[state] killed") {
			t.Fatalf("job status after kill = %q", status)
		}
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

func TestJobStartRequiresValidReceiptAndReturnsIDOnCancellation(t *testing.T) {
	m := &jobReceiptManager{fakeManager: newFakeManager()}
	rt := newTestRuntime(2, time.Minute, m, nil, nil)
	sid := connectOK(t, rt, "h1")
	for _, test := range []struct {
		name, receipt string
		code          int
		ok            bool
	}{
		{"valid", "started ID (pid 423)", 0, true},
		{"no receipt", "nothing started", 0, false},
		{"unrelated ID", "started job-abcdef-0000 (pid 423)", 0, false},
		{"zero PID", "started ID (pid 0)", 0, false},
		{"malformed PID", "started ID (pid 42x)", 0, false},
		{"non-zero exit", "started ID (pid 423)", 1, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			m.run = func(_ context.Context, id string) (sshclient.ExecResult, error) {
				return sshclient.ExecResult{Stdout: strings.ReplaceAll(test.receipt, "ID", id), HasExitCode: true, ExitCode: test.code}, nil
			}
			got, err := rt.JobStart(context.Background(), sid, "true", "")
			if got.OK != test.ok || (err == nil) != test.ok || (got.OK && !jobIDPattern.MatchString(got.JobID)) {
				t.Fatalf("JobStart = %+v, %v", got, err)
			}
		})
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var launched string
	m.run = func(_ context.Context, id string) (sshclient.ExecResult, error) {
		launched = id
		cancel()
		return sshclient.ExecResult{}, context.Canceled
	}
	got, err := rt.JobStart(ctx, sid, "true", "")
	assertErrorCode(t, err, apperror.Cancelled)
	if got.OK || !jobIDPattern.MatchString(launched) || !strings.Contains(err.Error(), launched) || !strings.Contains(err.Error(), "job_status or job_list") {
		t.Fatalf("cancelled JobStart = %+v, %v, launched ID %s", got, err, launched)
	}
	m.run = func(_ context.Context, id string) (sshclient.ExecResult, error) {
		launched = id
		return sshclient.ExecResult{}, &Error{Code: apperror.Timeout, Message: "remote exec timed out"}
	}
	got, err = rt.JobStart(context.Background(), sid, "true", "")
	assertErrorCode(t, err, apperror.Timeout)
	if got.OK || !strings.Contains(err.Error(), launched) {
		t.Fatalf("timed out JobStart = %+v, %v, launched ID %s", got, err, launched)
	}
}

type jobReceiptManager struct {
	*fakeManager
	run func(context.Context, string) (sshclient.ExecResult, error)
}

func (m *jobReceiptManager) ExecDetailed(_ string, ctx context.Context, command string, _ sshclient.ExecOptions) (sshclient.ExecResult, error) {
	var id string
	// The validation helper's regex is present in the script too. Read the
	// generated ID after the job directory path, where it is used literally.
	if _, suffix, ok := strings.Cut(command, JobRoot+"/job-"); ok {
		id, _, _ = strings.Cut("job-"+suffix, `"`)
	}
	return m.run(ctx, id)
}

func jobShell(home, script string) *exec.Cmd {
	cmd := exec.Command("/bin/sh", "-c", "umask 000\n"+script)
	cmd.Env = append(os.Environ(), "HOME="+home)
	return cmd
}

func TestJobScriptsConfirmStartupAndCapPrivateLogs(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	home := t.TempDir()
	root := filepath.Join(home, ".nodeshell-mcp-jobs")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	id := generateJobID()
	dir := filepath.Join(root, id)
	command := `printf '%s\n' "quoted 'message'"; head -c 54525952 /dev/zero`
	script := buildJobStartScript(id, command, "")
	out, err := jobShell(home, script).CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "started "+id+" (pid ") {
		t.Fatalf("job_start = %q, %v", out, err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		if got, _ := os.ReadFile(filepath.Join(dir, "exit")); strings.TrimSpace(string(got)) == "0" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not finish writing output")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if got, err := os.ReadFile(filepath.Join(dir, "cmd")); err != nil || string(got) != command+"\n" {
		t.Fatalf("command file = %q, %v", got, err)
	}
	for _, path := range []string{root, dir, filepath.Join(dir, "cmd"), filepath.Join(dir, "started"), filepath.Join(dir, "startup"), filepath.Join(dir, "pid"), filepath.Join(dir, "out"), filepath.Join(dir, "exit")} {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		want := os.FileMode(0o600)
		if fi.IsDir() {
			want = 0o700
		}
		if fi.Mode().Perm() != want {
			t.Errorf("%s permissions = %o, want %o", path, fi.Mode().Perm(), want)
		}
		if fi.Name() == "out" && fi.Size() != MaxJobLogBytes {
			t.Errorf("job log size = %d, want %d", fi.Size(), MaxJobLogBytes)
		}
	}
	if out, err := jobShell(home, script).CombinedOutput(); err == nil || strings.HasPrefix(string(out), "started ") {
		t.Fatalf("duplicate start = %q, %v", out, err)
	}

	invalid := generateJobID()
	marker := filepath.Join(home, "unexpected")
	badStart := buildJobStartScript(invalid, "touch "+shellQuote(marker), filepath.Join(home, "missing dir"))
	if out, err := jobShell(home, badStart).CombinedOutput(); err == nil || !strings.Contains(string(out), "did not report a valid pid") {
		t.Fatalf("failed start = %q, %v", out, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("command ran despite startup failure: %v", err)
	}
}

func TestJobListPrunesOldAndExcessHistory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	home := t.TempDir()
	root := filepath.Join(home, ".nodeshell-mcp-jobs")
	create := func(id, marker string, stamp time.Time) string {
		t.Helper()
		dir := filepath.Join(root, id)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{marker, "started"} {
			if name == "" {
				continue
			}
			path := filepath.Join(dir, name)
			if err := os.WriteFile(path, []byte("0\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(path, stamp, stamp); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chtimes(dir, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	now := time.Now()
	expired := now.Add(-time.Duration(JobRetentionDays)*24*time.Hour - time.Hour)
	oldLost := create("job-expire-0000", "", expired)
	oldExit := create("job-expire-0001", "exit", expired)
	oldKilled := create("job-expire-0002", "killed", expired)
	active := create("job-expire-0003", "", expired)
	cmd := exec.Command("/bin/sh", "-c", "read line", active)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
	if err := os.WriteFile(filepath.Join(active, "pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(active, expired, expired); err != nil {
		t.Fatal(err)
	}
	for i := range MaxRetainedJobs + 1 {
		create(fmt.Sprintf("job-recent-%04x", i), "exit", now.Add(time.Duration(i-MaxRetainedJobs)*time.Minute))
	}
	freshest := "job-recent-" + fmt.Sprintf("%04x", MaxRetainedJobs)
	if output, err := jobShell(home, buildJobListScript(1)).CombinedOutput(); err != nil || !strings.HasPrefix(string(output), freshest) {
		t.Fatalf("pruning job_list = %q, %v", output, err)
	}
	for _, dir := range []string{oldLost, oldExit, oldKilled, filepath.Join(root, "job-recent-0000")} {
		if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("job not pruned: %s: %v", dir, err)
		}
	}
	if _, err := os.Stat(active); err != nil {
		t.Fatalf("pruned an active job: %v", err)
	}
	matches, err := filepath.Glob(filepath.Join(root, "job-*"))
	if err != nil || len(matches) != MaxRetainedJobs+1 {
		t.Fatalf("retained %d jobs, want %d including one active: %v", len(matches), MaxRetainedJobs+1, err)
	}
}

func TestJobStartEnforcesQuotaAcrossConcurrentStarts(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	home := t.TempDir()
	root := filepath.Join(home, ".nodeshell-mcp-jobs")
	for i := range MaxActiveJobs - 1 {
		dir := filepath.Join(root, fmt.Sprintf("job-active-%04x", i))
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("/bin/sh", "-c", "read line", dir)
		in, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = in.Close(); _ = cmd.Wait() })
		if err := os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	type receipt struct {
		id, text string
		err      error
	}
	results := make(chan receipt, 2)
	release := make(chan struct{})
	for _, id := range []string{"job-startq-0001", "job-startq-0002"} {
		go func() {
			<-release
			out, err := jobShell(home, buildJobStartScript(id, "sleep 30", "")).CombinedOutput()
			results <- receipt{id: id, text: string(out), err: err}
		}()
	}
	close(release)
	accepted, rejected := 0, 0
	for range 2 {
		result := <-results
		switch {
		case result.err == nil && strings.HasPrefix(result.text, "started "+result.id):
			accepted++
			t.Cleanup(func() { _, _ = jobShell(home, buildJobKillScript(result.id)).CombinedOutput() })
		case result.err != nil && strings.Contains(result.text, "active job limit"):
			rejected++
		default:
			t.Errorf("unexpected job receipt: %+v", result)
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("accepted=%d rejected=%d", accepted, rejected)
	}
}

func TestJobKillEscalatesForSurvivingGroupAfterWrapperExits(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires POSIX sh")
	}
	home := t.TempDir()
	path := os.Getenv("PATH")
	if _, err := exec.LookPath("setsid"); err != nil {
		perl, err := exec.LookPath("perl")
		if err != nil {
			t.Skip("requires setsid or Perl POSIX::setsid")
		}
		bin := t.TempDir()
		launcher := "#!/bin/sh\nexec " + shellQuote(perl) + ` -MPOSIX=setsid -e 'setsid() >= 0 or die $!; exec @ARGV or die $!' -- "$@"` + "\n"
		if err := os.WriteFile(filepath.Join(bin, "setsid"), []byte(launcher), 0o700); err != nil {
			t.Fatal(err)
		}
		path = bin + string(os.PathListSeparator) + path
	}
	id := generateJobID()
	dir := filepath.Join(home, ".nodeshell-mcp-jobs", id)
	ready := filepath.Join(home, "ready")
	// The command and its children ignore TERM, but the wrapper does not.
	command := "trap '' TERM\nprintf ready > " + shellQuote(ready) + "\nwhile :; do sleep 1; done"
	start := jobShell(home, buildJobStartScript(id, command, ""))
	start.Env = append(start.Env, "PATH="+path)
	if out, err := start.CombinedOutput(); err != nil {
		t.Fatalf("job_start = %q, %v", out, err)
	}
	group, err := os.ReadFile(filepath.Join(dir, "pgid"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := jobShell(home, `kill -KILL -- "-$1" 2>/dev/null || kill -KILL "-$1" 2>/dev/null || :`)
		cleanup.Args = append(cleanup.Args, "_", strings.TrimSpace(string(group)))
		_ = cleanup.Run()
	})
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("command never became ready")
		}
		time.Sleep(10 * time.Millisecond)
	}
	kill := jobShell(home, buildJobKillScript(id))
	if out, err := kill.CombinedOutput(); err != nil || !strings.Contains(string(out), "SIGKILL after 5s") {
		t.Fatalf("job_kill = %q, %v", out, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "killed")); err != nil {
		t.Fatalf("missing killed marker: %v", err)
	}
	check := jobShell(home, jobStateFn+"\n"+`pgid="$1"; ! job_group_alive`)
	check.Args = append(check.Args, "_", strings.TrimSpace(string(group)))
	if out, err := check.CombinedOutput(); err != nil {
		t.Fatalf("job group survived: %q, %v", out, err)
	}
}
