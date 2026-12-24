package mcpcli

import (
	"context"
	"errors"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"nodeshell/internal/apperror"
	"nodeshell/internal/hosts"
	"nodeshell/internal/knownhosts"
	"nodeshell/internal/sessions"
	"nodeshell/internal/sftpservice"
	"nodeshell/internal/sshclient"
	"nodeshell/internal/sshtest"
)

func splitPort(t *testing.T, addr string) int {
	t.Helper()
	idx := strings.LastIndex(addr, ":")
	if idx < 0 {
		t.Fatalf("bad addr %q", addr)
	}
	var port int
	for _, c := range addr[idx+1:] {
		port = port*10 + int(c-'0')
	}
	return port
}

func callString(t *testing.T, rt *Runtime, tool string, args map[string]any) any {
	t.Helper()
	got, err := rt.Call(context.Background(), tool, args)
	if err != nil {
		t.Fatalf("Call(%s, %v): %v", tool, args, err)
	}
	return got
}

// TestMcpIntegrationFullChain drives two real SSH servers (the sshtest
// server serves either exec OR sftp on one connection, so exec and SFTP use
// separate hosts) through the whole tool set: connect, exec, sftp
// write/read/list, download, upload (default and explicit remote name),
// disconnect.
func TestMcpIntegrationFullChain(t *testing.T) {
	srvExec := sshtest.New(t)
	srvExec.SetPasswordOK(func(user, pass string) bool { return user == "user" && pass == "secret" })
	srvExec.SetOnExec(sshtest.EchoExec)

	srvRoot := t.TempDir()
	srvSftp := sshtest.New(t)
	srvSftp.SetPasswordOK(func(user, pass string) bool { return user == "user" && pass == "secret" })
	srvSftp.EnableSFTP(srvRoot, false)

	home := t.TempDir()
	dir := t.TempDir()
	h := hosts.New(dir)
	execHost, err := h.Create(hosts.HostInput{Name: "exec", Host: "127.0.0.1", Port: splitPort(t, srvExec.Addr), Username: "user", AuthMethod: "password"})
	if err != nil {
		t.Fatalf("hosts.Create: %v", err)
	}
	sftpHost, err := h.Create(hosts.HostInput{Name: "sftp", Host: "127.0.0.1", Port: splitPort(t, srvSftp.Addr), Username: "user", AuthMethod: "password"})
	if err != nil {
		t.Fatalf("hosts.Create: %v", err)
	}
	k := knownhosts.New(dir)
	if err := k.Remember("127.0.0.1", splitPort(t, srvExec.Addr), srvExec.HostKeyFingerprint()); err != nil {
		t.Fatalf("knownhosts.Remember: %v", err)
	}
	if err := k.Remember("127.0.0.1", splitPort(t, srvSftp.Addr), srvSftp.HostKeyFingerprint()); err != nil {
		t.Fatalf("knownhosts.Remember: %v", err)
	}
	rt := New(Deps{Hosts: h, MaxSessions: 8, IdleTimeout: 10 * time.Minute})
	m := sessions.New(sessions.Deps{Hosts: h, HostKeys: k, Sink: rt.Sink()})
	rt.SetManager(m)
	svc := sftpservice.New(sftpservice.Deps{Opener: m, Home: home})
	rt.SetSFTP(svc)
	t.Cleanup(rt.DisposeAll)

	// list_hosts shows both saved hosts with the exact DTO.
	hostsList := callString(t, rt, "list_hosts", nil).([]HostDTO)
	if len(hostsList) != 2 || hostsList[0].ID != execHost.Id || hostsList[1].ID != sftpHost.Id {
		t.Fatalf("list_hosts = %+v", hostsList)
	}

	// connect_host (explicit password, no saved credentials).
	connExec := callString(t, rt, "connect_host", map[string]any{"hostId": execHost.Id, "password": "secret"}).(ConnectResult)
	if connExec.Title != "user@127.0.0.1" {
		t.Fatalf("connect title = %q", connExec.Title)
	}
	connSftp := callString(t, rt, "connect_host", map[string]any{"hostId": sftpHost.Id, "password": "secret"}).(ConnectResult)
	// The password must never end up in the metadata DTO.
	for _, s := range rt.ListSessions() {
		if strings.Contains(s.Title, "secret") {
			t.Fatal("session title leaks the password")
		}
	}

	// list_sessions shows the connected sessions in insertion order.
	ls := callString(t, rt, "list_sessions", nil).([]SessionDTO)
	if len(ls) != 2 || ls[0].SessionID != connExec.SessionID || ls[1].SessionID != connSftp.SessionID {
		t.Fatalf("list_sessions = %+v", ls)
	}

	// run_command echoes the command back through the real exec channel.
	out := callString(t, rt, "run_command", map[string]any{"sessionId": connExec.SessionID, "command": "echo hi"}).(string)
	if out != "echo hi" {
		t.Fatalf("run_command output = %q, want %q", out, "echo hi")
	}
	// timeoutMs is accepted.
	if _, err := rt.Call(context.Background(), "run_command", map[string]any{"sessionId": connExec.SessionID, "command": "ls", "timeoutMs": float64(5000)}); err != nil {
		t.Fatalf("run_command with timeoutMs: %v", err)
	}

	// sftp_write then sftp_read round-trip.
	wr := callString(t, rt, "sftp_write", map[string]any{"sessionId": connSftp.SessionID, "path": "notes.txt", "content": "hello world"}).(SftpWriteResult)
	if !wr.OK || !strings.HasSuffix(wr.Path, "notes.txt") {
		t.Fatalf("sftp_write result = %+v, want ok + resolved path", wr)
	}
	rd := callString(t, rt, "sftp_read", map[string]any{"sessionId": connSftp.SessionID, "path": "notes.txt"}).(SftpReadResult)
	if rd.Content != "hello world" || rd.Path != wr.Path {
		t.Fatalf("sftp_read = %+v, want content round-trip from %s", rd, wr.Path)
	}

	// sftp_list lists the remote cwd containing the written file.
	list := callString(t, rt, "sftp_list", map[string]any{"sessionId": connSftp.SessionID}).(SftpListResult)
	if len(list.Entries) != 1 || list.Entries[0].Name != "notes.txt" || !strings.HasPrefix(list.Cwd, "/") {
		t.Fatalf("sftp_list = %+v", list)
	}

	// sftp_download to a home-bound path.
	down := callString(t, rt, "sftp_download", map[string]any{"sessionId": connSftp.SessionID, "remotePath": "notes.txt", "localPath": filepath.Join(home, "notes.txt")}).(SftpDownloadResult)
	if !down.OK {
		t.Fatalf("sftp_download result = %+v", down)
	}
	raw, err := os.ReadFile(filepath.Join(home, "notes.txt"))
	if err != nil || string(raw) != "hello world" {
		t.Fatalf("downloaded file = %q, err %v", raw, err)
	}

	// sftp_upload: default basename then explicit remoteName.
	src := filepath.Join(home, "local.txt")
	if err := os.WriteFile(src, []byte("uploaded"), 0o600); err != nil {
		t.Fatalf("write local: %v", err)
	}
	up := callString(t, rt, "sftp_upload", map[string]any{"sessionId": connSftp.SessionID, "localPath": src}).(SftpUploadResult)
	if !up.OK || up.RemoteName != nil {
		t.Fatalf("sftp_upload result = %+v", up)
	}
	rd = callString(t, rt, "sftp_read", map[string]any{"sessionId": connSftp.SessionID, "path": "local.txt"}).(SftpReadResult)
	if rd.Content != "uploaded" {
		t.Fatalf("uploaded content = %q", rd.Content)
	}
	up2 := callString(t, rt, "sftp_upload", map[string]any{"sessionId": connSftp.SessionID, "localPath": src, "remoteName": "renamed.txt"}).(SftpUploadResult)
	if up2.RemoteName == nil || *up2.RemoteName != "renamed.txt" {
		t.Fatalf("sftp_upload remoteName result = %+v", up2)
	}
	rd = callString(t, rt, "sftp_read", map[string]any{"sessionId": connSftp.SessionID, "path": "renamed.txt"}).(SftpReadResult)
	if rd.Content != "uploaded" {
		t.Fatalf("renamed upload content = %q", rd.Content)
	}

	// disconnect_session.
	callString(t, rt, "disconnect_session", map[string]any{"sessionId": connExec.SessionID})
	callString(t, rt, "disconnect_session", map[string]any{"sessionId": connSftp.SessionID})
	if got := rt.ListSessions(); len(got) != 0 {
		t.Fatalf("ListSessions after disconnect = %+v", got)
	}
}

// TestMcpHomeEscape: upload sources and download targets outside the user
// home are rejected with coded errors that never echo the path.
func TestMcpHomeEscape(t *testing.T) {
	srvRoot := t.TempDir()
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	srv.EnableSFTP(srvRoot, false)

	home := t.TempDir()
	rt, _, _, _, created := newIntegrationRuntimeWithServer(t, srv, home)
	t.Cleanup(rt.DisposeAll)
	sid := callString(t, rt, "connect_host", map[string]any{"hostId": created.Id, "password": "secret"}).(ConnectResult).SessionID

	// A real file outside the home boundary.
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideFile, []byte("x"), 0o600); err != nil {
		t.Fatalf("write outside file: %v", err)
	}
	_, err := rt.Call(context.Background(), "sftp_upload", map[string]any{"sessionId": sid, "localPath": outsideFile})
	assertErrorCode(t, err, apperror.Unknown)
	if strings.Contains(err.Error(), outsideFile) {
		t.Fatalf("upload error must not echo the local path: %v", err)
	}

	// A download target outside home.
	outsideTarget := filepath.Join(outside, "out.txt")
	_, err = rt.Call(context.Background(), "sftp_download", map[string]any{"sessionId": sid, "remotePath": "notes.txt", "localPath": outsideTarget})
	assertErrorCode(t, err, apperror.Unknown)
	if strings.Contains(err.Error(), outsideTarget) {
		t.Fatalf("download error must not echo the local path: %v", err)
	}
}

// newIntegrationRuntimeWithServer wires the production chain over a caller-
// provided server.
func newIntegrationRuntimeWithServer(t *testing.T, srv *sshtest.Server, home string) (*Runtime, *sshtest.Server, *sessions.Manager, *sftpservice.Service, hosts.HostConfig) {
	t.Helper()
	dir := t.TempDir()
	h := hosts.New(dir)
	created, err := h.Create(hosts.HostInput{Name: "lab", Host: "127.0.0.1", Port: splitPort(t, srv.Addr), Username: "user", AuthMethod: "password"})
	if err != nil {
		t.Fatalf("hosts.Create: %v", err)
	}
	k := knownhosts.New(dir)
	if err := k.Remember("127.0.0.1", splitPort(t, srv.Addr), srv.HostKeyFingerprint()); err != nil {
		t.Fatalf("knownhosts.Remember: %v", err)
	}
	rt := New(Deps{Hosts: h, MaxSessions: 8, IdleTimeout: 10 * time.Minute})
	m := sessions.New(sessions.Deps{Hosts: h, HostKeys: k, Sink: rt.Sink()})
	rt.SetManager(m)
	svc := sftpservice.New(sftpservice.Deps{Opener: m, Home: home})
	rt.SetSFTP(svc)
	return rt, srv, m, svc, created
}

// TestMcpFileSizeCaps: the 512KiB MCP file cap is enforced exactly on write
// and read; 512KiB passes, one byte more is rejected.
func TestMcpFileSizeCaps(t *testing.T) {
	srvRoot := t.TempDir()
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	srv.EnableSFTP(srvRoot, false)

	home := t.TempDir()
	rt, _, _, svc, created := newIntegrationRuntimeWithServer(t, srv, home)
	t.Cleanup(rt.DisposeAll)
	sid := callString(t, rt, "connect_host", map[string]any{"hostId": created.Id, "password": "secret"}).(ConnectResult).SessionID

	exact := strings.Repeat("a", MaxFileBytes)
	wr := callString(t, rt, "sftp_write", map[string]any{"sessionId": sid, "path": "exact.txt", "content": exact}).(SftpWriteResult)
	if !wr.OK {
		t.Fatalf("sftp_write at exactly %d bytes must succeed: %+v", MaxFileBytes, wr)
	}
	rd := callString(t, rt, "sftp_read", map[string]any{"sessionId": sid, "path": "exact.txt"}).(SftpReadResult)
	if rd.Content != exact {
		t.Fatalf("sftp_read round-trip mismatch: got %d bytes, want %d", len(rd.Content), len(exact))
	}

	// One byte over the cap is rejected up front on write.
	_, err := rt.Call(context.Background(), "sftp_write", map[string]any{"sessionId": sid, "path": "over.txt", "content": exact + "a"})
	if err == nil {
		t.Fatal("sftp_write one byte over 512KiB must error")
	}
	assertErrorCode(t, err, apperror.Unknown)

	// A remote file larger than 512KiB is rejected on read (written through
	// the raw service with a larger cap).
	if _, err := svc.WriteText(sid, "big.txt", strings.Repeat("b", MaxFileBytes+1), 1<<20); err != nil {
		t.Fatalf("raw WriteText of a big file: %v", err)
	}
	if _, err := rt.Call(context.Background(), "sftp_read", map[string]any{"sessionId": sid, "path": "big.txt"}); err == nil {
		t.Fatal("sftp_read of a >512KiB file must error")
	} else {
		assertErrorCode(t, err, apperror.Unknown)
	}
}

// TestMcpRemoteCloseRemovesSession: when the server closes the headless SSH
// connection after connect, the closed event removes the metadata so
// list_sessions updates without an explicit disconnect.
func TestMcpRemoteCloseRemovesSession(t *testing.T) {
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	srv.SetOnExec(sshtest.EchoExec)

	home := t.TempDir()
	rt, _, _, _, created := newIntegrationRuntimeWithServer(t, srv, home)
	t.Cleanup(rt.DisposeAll)

	conn := callString(t, rt, "connect_host", map[string]any{"hostId": created.Id, "password": "secret"}).(ConnectResult)
	if opened := srv.TotalSessionsOpened(); opened != 0 {
		t.Fatalf("ConnectHost opened %d session channels, want 0 (headless mode)", opened)
	}
	if len(rt.ListSessions()) != 1 {
		t.Fatalf("ListSessions right after connect = %+v", rt.ListSessions())
	}
	srv.CloseConnections()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if len(rt.ListSessions()) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote close did not remove the session metadata: %+v", rt.ListSessions())
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := rt.Call(context.Background(), "run_command", map[string]any{"sessionId": conn.SessionID, "command": "ls"}); err == nil {
		t.Fatal("run_command on a remote-closed session must error")
	} else {
		assertErrorCode(t, err, apperror.SessionNotFound)
	}
}

// TestMcpDisposeAllEndsSessions: after DisposeAll every session is gone and
// operations fail with SESSION_NOT_FOUND.
func TestMcpDisposeAllEndsSessions(t *testing.T) {
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	srv.EnableSFTP(t.TempDir(), false)

	home := t.TempDir()
	rt, _, _, _, created := newIntegrationRuntimeWithServer(t, srv, home)
	sid := callString(t, rt, "connect_host", map[string]any{"hostId": created.Id, "password": "secret"}).(ConnectResult).SessionID

	rt.DisposeAll()
	if got := rt.ListSessions(); len(got) != 0 {
		t.Fatalf("ListSessions after DisposeAll = %+v", got)
	}
	_, err := rt.Call(context.Background(), "run_command", map[string]any{"sessionId": sid, "command": "ls"})
	assertErrorCode(t, err, apperror.SessionNotFound)
}

func TestMcpPhase2RunCommandDetailed(t *testing.T) {
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	var gotCmd string
	srv.SetOnExec(func(ch ssh.Channel, reqs <-chan *ssh.Request, command string) {
		gotCmd = command
		switch {
		case strings.Contains(command, "fail-with-output"):
			sshtest.ExitExec("partial out", "err detail", 2)(ch, reqs, command)
		case strings.Contains(command, "fail-empty"):
			sshtest.ExitExec("", "", 1)(ch, reqs, command)
		case strings.Contains(command, "big-output"):
			sshtest.ExitExec("1234567890", "", 0)(ch, reqs, command)
		default:
			sshtest.EchoExec(ch, reqs, command)
		}
	})

	rt, _, _, _, created := newIntegrationRuntimeWithServer(t, srv, t.TempDir())
	t.Cleanup(rt.DisposeAll)
	sid := callString(t, rt, "connect_host", map[string]any{"hostId": created.Id, "password": "secret"}).(ConnectResult).SessionID

	// directory wraps command with POSIX single-quote escaping.
	out := callString(t, rt, "run_command", map[string]any{
		"sessionId": sid, "command": "pwd", "directory": "/var/my dir",
	}).(string)
	wantCmd := "cd -- '/var/my dir' || exit $?\npwd"
	if gotCmd != wantCmd || out != wantCmd {
		t.Fatalf("gotCmd=%q out=%q, want %q", gotCmd, out, wantCmd)
	}

	// A non-zero remote command is an MCP tool failure with the full output.
	ms := newMCPSession(t, rt)
	for i, tc := range []struct{ command, output string }{
		{"fail-with-output", "partial out\n[stderr]\nerr detail\n[exit code] 2"},
		{"fail-empty", "[exit code] 1"},
	} {
		r := resultOf(t, ms.send(toolRunRequest(i+1, sid, tc.command)))
		if r["isError"] != true || toolText(t, r) != tc.output {
			t.Fatalf("%s result = %v, want isError with %q", tc.command, r, tc.output)
		}
	}
	if err := ms.close(); err != nil {
		t.Fatal(err)
	}

	// maxOutputBytes truncation returns coded Unknown error with [truncated] tag.
	_, err := rt.Call(context.Background(), "run_command", map[string]any{
		"sessionId": sid, "command": "big-output", "maxOutputBytes": float64(5),
	})
	assertErrorCode(t, err, apperror.Unknown)
	if !strings.Contains(err.Error(), "[truncated] Output exceeded maxOutputBytes=5") {
		t.Fatalf("truncated err = %v", err)
	}
}

func TestMcpPhase2SftpReadPagedWriteAppendAndTrees(t *testing.T) {
	srvRoot := t.TempDir()
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(user, pass string) bool { return true })
	srv.EnableSFTP(srvRoot, false)

	home := t.TempDir()
	rt, _, _, _, created := newIntegrationRuntimeWithServer(t, srv, home)
	t.Cleanup(rt.DisposeAll)
	sid := callString(t, rt, "connect_host", map[string]any{"hostId": created.Id, "password": "secret"}).(ConnectResult).SessionID

	// Create a >512KiB file directly on remote root: unpaged read fails, paged read succeeds.
	bigContent := strings.Repeat("0123456789abcdef", 40*1024) // 640 KiB
	if err := os.WriteFile(filepath.Join(srvRoot, "large.txt"), []byte(bigContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Call(context.Background(), "sftp_read", map[string]any{
		"sessionId": sid, "path": "large.txt",
	}); err == nil {
		t.Fatal("unpaged sftp_read on >512KiB file must still fail")
	}

	var reassembled strings.Builder
	var offset int64
	for {
		rd := callString(t, rt, "sftp_read", map[string]any{
			"sessionId": sid, "path": "large.txt", "offset": offset, "length": int64(262144),
		}).(SftpReadResult)
		reassembled.WriteString(rd.Content)
		if rd.EOF != nil && *rd.EOF {
			if rd.NextOffset != nil {
				t.Fatalf("EOF result must omit NextOffset, got %v", *rd.NextOffset)
			}
			break
		}
		if rd.NextOffset == nil {
			t.Fatal("non-EOF paged read must return NextOffset")
		}
		offset = *rd.NextOffset
	}
	if reassembled.String() != bigContent {
		t.Fatalf("paged reassembled len = %d, want %d", reassembled.Len(), len(bigContent))
	}

	// Binary file rejected by paged sftp_read.
	if err := os.WriteFile(filepath.Join(srvRoot, "bin.dat"), []byte{0x7f, 'E', 'L', 'F', 0x00, 0x01}, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Call(context.Background(), "sftp_read", map[string]any{
		"sessionId": sid, "path": "bin.dat", "offset": float64(0),
	}); err == nil || !strings.Contains(err.Error(), "binary") {
		t.Fatalf("binary paged read err = %v", err)
	}

	// sftp_write with mode and append.
	callString(t, rt, "sftp_write", map[string]any{
		"sessionId": sid, "path": "run.sh", "content": "#!/bin/sh\n", "mode": float64(0o755),
	})
	callString(t, rt, "sftp_write", map[string]any{
		"sessionId": sid, "path": "run.sh", "content": "echo ok\n", "append": true,
	})
	gotScript, err := os.ReadFile(filepath.Join(srvRoot, "run.sh"))
	if err != nil || string(gotScript) != "#!/bin/sh\necho ok\n" {
		t.Fatalf("appended script = %q (err=%v)", gotScript, err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(srvRoot, "run.sh"))
		if err != nil || fi.Mode().Perm() != 0o755 {
			t.Fatalf("script mode = %v (err=%v), want 0755", fi.Mode().Perm(), err)
		}
	}

	// sftp_upload with remotePath override for single file.
	single := filepath.Join(home, "one.txt")
	if err := os.WriteFile(single, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	upSingle := callString(t, rt, "sftp_upload", map[string]any{
		"sessionId": sid, "localPath": single, "remoteName": "ignored.txt", "remotePath": "custom.txt",
	}).(SftpUploadResult)
	if !upSingle.OK || !strings.HasSuffix(upSingle.RemotePath, "/custom.txt") || upSingle.RemoteName != nil {
		t.Fatalf("upSingle = %+v", upSingle)
	}
	if got, err := os.ReadFile(filepath.Join(srvRoot, "custom.txt")); err != nil || string(got) != "one" {
		t.Fatalf("remote custom.txt = %q (err=%v)", got, err)
	}

	// Recursive directory upload and download.
	localTree := filepath.Join(home, "proj")
	if err := os.MkdirAll(filepath.Join(localTree, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(localTree, "nested", "item.txt"), []byte("item"), 0o600); err != nil {
		t.Fatal(err)
	}
	upTree := callString(t, rt, "sftp_upload", map[string]any{
		"sessionId": sid, "localPath": localTree, "remotePath": "remote-proj",
	}).(SftpUploadResult)
	if upTree.IsDirectory == nil || !*upTree.IsDirectory || upTree.FilesTransferred == nil || *upTree.FilesTransferred != 1 {
		t.Fatalf("upTree = %+v", upTree)
	}

	dlTree := filepath.Join(home, "dl-proj")
	dlRes := callString(t, rt, "sftp_download", map[string]any{
		"sessionId": sid, "remotePath": "remote-proj", "localPath": dlTree,
	}).(SftpDownloadResult)
	if dlRes.IsDirectory == nil || !*dlRes.IsDirectory || dlRes.FilesTransferred == nil || *dlRes.FilesTransferred != 1 {
		t.Fatalf("dlRes = %+v", dlRes)
	}
	if got, err := os.ReadFile(filepath.Join(dlTree, "nested", "item.txt")); err != nil || string(got) != "item" {
		t.Fatalf("downloaded nested/item.txt = %q (err=%v)", got, err)
	}
}

func TestMCPHostKeyRetryCannotApproveRotatedKey(t *testing.T) {
	for _, known := range []bool{false, true} {
		name := "unknown"
		if known {
			name = "changed"
		}
		t.Run(name, func(t *testing.T) {
			srv := sshtest.New(t)
			srv.SetPasswordOK(func(_, pass string) bool { return pass == "secret" })
			dir := t.TempDir()
			h, k := hosts.New(dir), knownhosts.New(dir)
			const host = "127.0.0.1"
			port := splitPort(t, srv.Addr)
			cfg, err := h.Create(hosts.HostInput{Name: "rotate", Host: host, Port: port, Username: "user", AuthMethod: "password"})
			if err != nil {
				t.Fatal(err)
			}
			knownPath := filepath.Join(dir, "known_hosts.json")
			var before []byte
			var code = apperror.HostKeyUnknown
			if known {
				code = apperror.HostKeyChanged
				if err := k.Remember(host, port, srv.HostKeyFingerprint()); err != nil {
					t.Fatal(err)
				}
				before, err = os.ReadFile(knownPath)
				if err != nil {
					t.Fatal(err)
				}
				srv.SetHostKey()
			}
			rt := New(Deps{Hosts: h})
			m := sessions.New(sessions.Deps{Hosts: h, HostKeys: k, Sink: rt.Sink()})
			rt.SetManager(m)
			t.Cleanup(rt.DisposeAll)
			args := map[string]any{"hostId": cfg.Id, "password": "secret"}
			_, err = rt.Call(context.Background(), "connect_host", args)
			var first *sshclient.Error
			if !errors.As(err, &first) || first.Code != code || first.Fingerprint != srv.HostKeyFingerprint() {
				t.Fatalf("first connect: %v", err)
			}
			srv.SetHostKey()
			args["acceptHostKey"], args["expectedFingerprint"] = true, "SHA256:"+first.Fingerprint
			_, err = rt.Call(context.Background(), "connect_host", args)
			var mismatch *sshclient.Error
			if !errors.As(err, &mismatch) || mismatch.Code != code || mismatch.Fingerprint != srv.HostKeyFingerprint() || mismatch.Previous != first.Previous || !strings.Contains(err.Error(), "does not match") || srv.AuthAttempts() != 0 {
				t.Fatalf("mismatch=%+v, auth=%d", mismatch, srv.AuthAttempts())
			}
			after, err := os.ReadFile(knownPath)
			if known && (err != nil || string(before) != string(after)) || !known && !os.IsNotExist(err) {
				t.Fatalf("rejected retry changed trust store: %v", err)
			}
			args["expectedFingerprint"] = mismatch.Fingerprint
			res := callString(t, rt, "connect_host", args).(ConnectResult)
			if res.SessionID == "" || srv.AuthAttempts() == 0 {
				t.Fatal("verified retry did not authenticate")
			}
			fresh := knownhosts.New(dir)
			if err := fresh.Load(); err != nil {
				t.Fatal(err)
			}
			check, err := fresh.Check(host, port, mismatch.Fingerprint)
			if err != nil || check.Status != "ok" {
				t.Fatalf("on-disk fingerprint: %+v (%v)", check, err)
			}
		})
	}
}

func TestMCPIsolatedSFTPCancelKeepsOtherRequestAndGUICwd(t *testing.T) {
	root := t.TempDir()
	cwd := filepath.Join(root, "work")
	if err := os.Mkdir(cwd, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cwd, "keep.txt"), []byte("healthy"), 0600); err != nil {
		t.Fatal(err)
	}
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(_, pass string) bool { return pass == "secret" })
	var channels atomic.Int32
	slowReady, slowClosed, goodReady, allowGood := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	srv.SetOnShell(func(ch ssh.Channel, reqs <-chan *ssh.Request) {
		req, ok := <-reqs
		if !ok || req.Type != "subsystem" {
			return
		}
		switch channels.Add(1) {
		case 2:
			_ = req.Reply(true, nil)
			var init [9]byte
			if _, err := io.ReadFull(ch, init[:]); err != nil {
				return
			}
			if _, err := ch.Write([]byte{0, 0, 0, 5, 2, 0, 0, 0, 3}); err != nil {
				return
			}
			var firstPacketHeader [5]byte
			if _, err := io.ReadFull(ch, firstPacketHeader[:]); err != nil || firstPacketHeader[4] != 16 {
				return
			}
			close(slowReady)
			_, _ = io.Copy(io.Discard, ch)
			close(slowClosed)
			return
		case 3:
			close(goodReady)
			select {
			case <-allowGood:
			case <-reqs:
				return
			}
		}
		_ = req.Reply(true, nil)
		server, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(root))
		if err == nil {
			_ = server.Serve()
		}
		_ = ch.Close()
	})
	dir := t.TempDir()
	h, k := hosts.New(dir), knownhosts.New(dir)
	port := splitPort(t, srv.Addr)
	cfg, err := h.Create(hosts.HostInput{Name: "isolated", Host: "127.0.0.1", Port: port, Username: "user", AuthMethod: "password"})
	if err != nil {
		t.Fatal(err)
	}
	if err := k.Remember("127.0.0.1", port, srv.HostKeyFingerprint()); err != nil {
		t.Fatal(err)
	}
	manager := sessions.New(sessions.Deps{Hosts: h, HostKeys: k})
	t.Cleanup(manager.DisposeAll)
	svc := sftpservice.New(sftpservice.Deps{Opener: manager, Home: t.TempDir()})
	t.Cleanup(svc.DisposeAll)
	connected, err := manager.ConnectHeadless(context.Background(), cfg.Id, sessions.ConnectOptions{Password: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	id := connected.SessionID
	wantCwd, err := svc.Chdir(id, "work")
	if err != nil {
		t.Fatal(err)
	}
	// Guest models the built-in Agent sharing this GUI session.
	rt := New(Deps{GuestSessions: true, Manager: manager, SFTP: svc})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	slow := make(chan error, 1)
	go func() { _, err := rt.SftpRead(ctx, id, "keep.txt"); slow <- err }()
	select {
	case <-slowReady:
	case <-time.After(time.Second):
		t.Fatal("first request did not reach live SFTP stall")
	}
	good := make(chan error, 1)
	go func() {
		got, err := rt.SftpRead(context.Background(), id, "keep.txt")
		if err == nil && got.Content != "healthy" {
			err = errors.New("unexpected read content")
		}
		good <- err
	}()
	select {
	case <-goodReady:
	case <-time.After(time.Second):
		t.Fatal("second request was not isolated")
	}
	cancel()
	select {
	case err := <-slow:
		if apperror.CodeOf(err) != apperror.Cancelled {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("cancelled request hung")
	}
	select {
	case <-slowClosed:
	case <-time.After(time.Second):
		t.Fatal("cancelled channel was not closed")
	}
	if got, err := svc.Cwd(id); err != nil || got != wantCwd {
		t.Fatalf("GUI cwd changed: %q %v", got, err)
	}
	if _, got, err := svc.ReadText(id, "keep.txt", 128); err != nil || got != "healthy" {
		t.Fatalf("GUI read after cancellation: %q %v", got, err)
	}
	close(allowGood)
	select {
	case err := <-good:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("healthy request did not finish")
	}
	if n := channels.Load(); n != 3 {
		t.Fatalf("expected shared GUI channel plus two leases, got %d", n)
	}
}

func TestMcpConcurrentSftpListReturnsMatchingEntries(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"first", "second"} {
		if err := os.Mkdir(filepath.Join(root, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, name, name+".txt"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	srv := sshtest.New(t)
	srv.SetPasswordOK(func(string, string) bool { return true })
	srv.EnableSFTP(root, false)
	rt, _, _, _, host := newIntegrationRuntimeWithServer(t, srv, t.TempDir())
	t.Cleanup(rt.DisposeAll)
	sid := callString(t, rt, "connect_host", map[string]any{"hostId": host.Id, "password": "secret"}).(ConnectResult).SessionID

	base, err := rt.SftpList(context.Background(), sid, "")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, name := range []string{"first", "second"} {
		wg.Go(func() {
			<-start
			remoteDir := path.Join(base.Cwd, name)
			for range 20 {
				res, err := rt.SftpList(context.Background(), sid, remoteDir)
				if err != nil || res.Cwd != remoteDir || len(res.Entries) != 1 || res.Entries[0].Name != name+".txt" {
					t.Errorf("listing %s = %+v, %v", remoteDir, res, err)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
}
