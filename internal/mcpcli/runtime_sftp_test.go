package mcpcli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nodeshell/internal/apperror"
	"nodeshell/internal/sftpservice"
)

// TestSftpOpsBumpBusy: an in-flight sftp operation keeps the session from
// being reaped (close-under-op protection for every tool operation).
func TestSftpOpsBumpBusy(t *testing.T) {
	clk := newSettableClock()
	m := newFakeManager()
	sf := &fakeSFTP{listErr: &Error{Code: apperror.Unknown, Message: "boom"}}
	// Make List block so the operation is in-flight while we reap.
	blocked := make(chan struct{})
	release := make(chan struct{})
	sf.listErr = nil
	var blockedSFTP SFTP = &blockingSFTP{inner: sf, started: blocked, release: release}

	rt := newTestRuntime(4, time.Minute, m, blockedSFTP, clk.now)
	sid := connectOK(t, rt, "h1")

	done := make(chan struct{})
	go func() {
		defer close(done)
		if _, err := rt.SftpList(context.Background(), sid, ""); err != nil {
			t.Errorf("SftpList: %v", err)
		}
	}()
	waitChan(t, blocked, "sftp list start")

	clk.advance(time.Minute)
	if closed := rt.Reap(clk.now()); len(closed) != 0 {
		t.Fatalf("session must not be reaped mid-sftp-operation, got %v", closed)
	}
	close(release)
	waitChan(t, done, "sftp list done")
}

// blockingSFTP wraps a fakeSFTP and blocks List until release is closed.
type blockingSFTP struct {
	inner   SFTP
	started chan struct{}
	release chan struct{}
}

func (b *blockingSFTP) Chdir(sessionID, remotePath string) (string, error) {
	return b.inner.Chdir(sessionID, remotePath)
}
func (b *blockingSFTP) Cwd(sessionID string) (string, error) { return b.inner.Cwd(sessionID) }
func (b *blockingSFTP) List(sessionID, remotePath string) ([]sftpservice.Entry, error) {
	select {
	case b.started <- struct{}{}:
	default:
	}
	<-b.release
	return b.inner.List(sessionID, remotePath)
}
func (b *blockingSFTP) ReadText(sessionID, remotePath string, maxBytes int64) (string, string, error) {
	return b.inner.ReadText(sessionID, remotePath, maxBytes)
}
func (b *blockingSFTP) WriteText(sessionID, remotePath, content string, maxBytes int64) (string, error) {
	return b.inner.WriteText(sessionID, remotePath, content, maxBytes)
}
func (b *blockingSFTP) UploadAs(sessionID, localPath, remoteName string) error {
	return b.inner.UploadAs(sessionID, localPath, remoteName)
}
func (b *blockingSFTP) Download(sessionID, remotePath, localPath string) error {
	return b.inner.Download(sessionID, remotePath, localPath)
}
func (b *blockingSFTP) Dispose(sessionID string) { b.inner.Dispose(sessionID) }
func (b *blockingSFTP) Interrupt(sessionID string) {
	b.inner.Interrupt(sessionID)
}

// TestSftpDownloadGuardBeforeMkdir (F4 RED): SftpDownload must not create
// any local directory: a target whose parent is missing must error and leave
// no side effect, exactly like the Node guard (assertLocalPathUnderHome
// rejects a missing parent before any mkdir).
func TestSftpDownloadGuardBeforeMkdir(t *testing.T) {
	home := t.TempDir()
	svc := sftpservice.New(sftpservice.Deps{Opener: f4Opener{}, Home: home})
	m := newFakeManager()
	rt := newTestRuntime(4, time.Minute, m, svc, nil)
	sid := connectOK(t, rt, "h1")

	// Case A: parent outside home and absent — must error, parent uncreated.
	outside := filepath.Join(t.TempDir(), "absent-dir")
	outsideTarget := filepath.Join(outside, "file.txt")
	if _, err := rt.SftpDownload(context.Background(), sid, "/remote.txt", outsideTarget); err == nil {
		t.Fatalf("download into an absent out-of-home parent must fail")
	}
	if _, err := os.Stat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("out-of-home parent was created as a side effect: %v", err)
	}

	// Case B: parent inside home but absent — must error, parent uncreated.
	inside := filepath.Join(home, "absent-dir")
	insideTarget := filepath.Join(inside, "file.txt")
	if _, err := rt.SftpDownload(context.Background(), sid, "/remote.txt", insideTarget); err == nil {
		t.Fatalf("download into an absent in-home parent must fail (Node parity)")
	}
	if _, err := os.Stat(inside); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("in-home parent was created as a side effect: %v", err)
	}
}

type cwdCountingSFTP struct {
	*fakeSFTP
	cwdCalls int
}

func (s *cwdCountingSFTP) Cwd(sessionID string) (string, error) {
	s.cwdCalls++
	return s.fakeSFTP.Cwd(sessionID)
}

func TestSftpListWithPathReusesChdirCwd(t *testing.T) {
	m := newFakeManager()
	sf := &cwdCountingSFTP{fakeSFTP: &fakeSFTP{cwd: "/home/user/docs"}}
	rt := newTestRuntime(2, time.Minute, m, sf, nil)
	sid := connectOK(t, rt, "h1")

	res, err := rt.SftpList(context.Background(), sid, "docs")
	if err != nil {
		t.Fatalf("SftpList: %v", err)
	}
	if res.Cwd != "/home/user/docs" {
		t.Fatalf("Cwd = %q, want /home/user/docs", res.Cwd)
	}
	if sf.cwdCalls != 0 {
		t.Fatalf("Cwd called %d times after Chdir, want 0 (should reuse Chdir result)", sf.cwdCalls)
	}
}

type phase2SpySFTP struct {
	*fakeSFTP
	rangeCalls []struct {
		path           string
		offset, length int64
	}
	rangeRes    sftpservice.ReadRangeResult
	rangeErr    error
	writeOpts   []sftpservice.WriteTextOptions
	uploadCalls []struct{ local, target string }
	uploadRes   sftpservice.TreeTransferResult
	dlCalls     []struct{ remote, local string }
	dlRes       sftpservice.TreeTransferResult
}

func (s *phase2SpySFTP) ReadTextRange(sessionID, remotePath string, offset, length int64) (sftpservice.ReadRangeResult, error) {
	s.rangeCalls = append(s.rangeCalls, struct {
		path           string
		offset, length int64
	}{remotePath, offset, length})
	return s.rangeRes, s.rangeErr
}

func (s *phase2SpySFTP) WriteTextWithOptions(sessionID, remotePath, content string, maxBytes int64, opts sftpservice.WriteTextOptions) (string, error) {
	s.writeOpts = append(s.writeOpts, opts)
	return s.WriteText(sessionID, remotePath, content, maxBytes)
}

func (s *phase2SpySFTP) UploadPathTree(_ context.Context, sessionID, localPath, remoteTarget string) (sftpservice.TreeTransferResult, error) {
	s.uploadCalls = append(s.uploadCalls, struct{ local, target string }{localPath, remoteTarget})
	return s.uploadRes, nil
}

func (s *phase2SpySFTP) DownloadPathTree(_ context.Context, sessionID, remotePath, localPath string) (sftpservice.TreeTransferResult, error) {
	s.dlCalls = append(s.dlCalls, struct{ remote, local string }{remotePath, localPath})
	return s.dlRes, nil
}

func TestPhase2SFTPDispatchAndJSON(t *testing.T) {
	next := int64(65536)
	sf := &phase2SpySFTP{
		fakeSFTP: &fakeSFTP{cwd: "/home/user", readResolved: "/home/user/a.txt", readContent: "legacy", writeResolved: "/home/user/w.txt"},
		rangeRes: sftpservice.ReadRangeResult{
			Path:       "/home/user/big.log",
			Content:    "chunk",
			Offset:     0,
			End:        5,
			TotalSize:  100,
			NextOffset: &next,
			EOF:        false,
		},
		uploadRes: sftpservice.TreeTransferResult{FilesTransferred: 3, Skipped: 1, IsDirectory: true, TargetPath: "/remote/dir"},
		dlRes:     sftpservice.TreeTransferResult{FilesTransferred: 2, Skipped: 0, IsDirectory: true, TargetPath: "/local/dir"},
	}
	rt := newTestRuntime(4, time.Minute, newFakeManager(), sf, nil)
	sid := connectOK(t, rt, "h1")

	// Unpaged sftp_read uses legacy ReadText and omits range fields.
	got, err := rt.Call(context.Background(), "sftp_read", map[string]any{"sessionId": sid, "path": "a.txt"})
	if err != nil {
		t.Fatalf("legacy sftp_read: %v", err)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "offset") || strings.Contains(string(raw), "eof") {
		t.Fatalf("legacy sftp_read JSON should omit range fields: %s", raw)
	}

	// Paged sftp_read with only offset defaults length to 65536.
	got, err = rt.Call(context.Background(), "sftp_read", map[string]any{"sessionId": sid, "path": "big.log", "offset": float64(10)})
	if err != nil {
		t.Fatalf("paged sftp_read: %v", err)
	}
	if len(sf.rangeCalls) != 1 || sf.rangeCalls[0].offset != 10 || sf.rangeCalls[0].length != DefaultReadRangeBytes {
		t.Fatalf("rangeCalls = %+v", sf.rangeCalls)
	}
	rd := got.(SftpReadResult)
	if rd.EOF == nil || *rd.EOF || rd.NextOffset == nil || *rd.NextOffset != 65536 {
		t.Fatalf("paged SftpReadResult = %+v", rd)
	}

	// sftp_write with append + mode dispatches to WriteTextWithOptions.
	if _, err := rt.Call(context.Background(), "sftp_write", map[string]any{
		"sessionId": sid, "path": "w.txt", "content": "line\n", "append": true, "mode": float64(0o640),
	}); err != nil {
		t.Fatalf("sftp_write with options: %v", err)
	}
	if len(sf.writeOpts) != 1 || !sf.writeOpts[0].Append || sf.writeOpts[0].Mode == nil || *sf.writeOpts[0].Mode != 0o640 {
		t.Fatalf("writeOpts = %+v", sf.writeOpts)
	}

	// sftp_upload with remotePath takes precedence over remoteName.
	upRes, err := rt.Call(context.Background(), "sftp_upload", map[string]any{
		"sessionId": sid, "localPath": "/tmp/src", "remoteName": "ignored", "remotePath": "/custom/target",
	})
	if err != nil {
		t.Fatalf("sftp_upload remotePath: %v", err)
	}
	if len(sf.uploadCalls) != 1 || sf.uploadCalls[0].target != "/custom/target" {
		t.Fatalf("uploadCalls = %+v", sf.uploadCalls)
	}
	up := upRes.(SftpUploadResult)
	if up.RemotePath != "/remote/dir" || up.FilesTransferred == nil || *up.FilesTransferred != 3 || up.Skipped == nil || *up.Skipped != 1 {
		t.Fatalf("SftpUploadResult = %+v", up)
	}

	// sftp_download uses DownloadPathTree when TreeSFTP is implemented.
	dlRes, err := rt.Call(context.Background(), "sftp_download", map[string]any{
		"sessionId": sid, "remotePath": "/remote/dir", "localPath": "/local/dir",
	})
	if err != nil {
		t.Fatalf("sftp_download tree: %v", err)
	}
	if len(sf.dlCalls) != 1 {
		t.Fatalf("dlCalls = %+v", sf.dlCalls)
	}
	dl := dlRes.(SftpDownloadResult)
	if dl.FilesTransferred == nil || *dl.FilesTransferred != 2 || dl.IsDirectory == nil || !*dl.IsDirectory {
		t.Fatalf("SftpDownloadResult = %+v", dl)
	}
}

type interleavedListSFTP struct {
	*fakeSFTP
	firstListed chan struct{}
	cwdChanged  chan struct{}
}

func (s *interleavedListSFTP) Chdir(_ string, remotePath string) (string, error) {
	s.mu.Lock()
	s.cwd = remotePath
	s.mu.Unlock()
	if remotePath == "/second" {
		close(s.cwdChanged)
	}
	return remotePath, nil
}

func (s *interleavedListSFTP) List(_ string, remotePath string) ([]sftpservice.Entry, error) {
	s.mu.Lock()
	first := s.cwd == "/first"
	s.mu.Unlock()
	if first {
		close(s.firstListed)
		<-s.cwdChanged
	}
	if remotePath == "" {
		s.mu.Lock()
		remotePath = s.cwd
		s.mu.Unlock()
	}
	return []sftpservice.Entry{{Name: remotePath[1:]}}, nil
}

func TestSftpListCwdAndEntriesStayPairedAcrossConcurrentChdir(t *testing.T) {
	for _, path := range []string{"/first", ""} {
		t.Run("path="+path, func(t *testing.T) {
			sf := &interleavedListSFTP{
				fakeSFTP:    &fakeSFTP{cwd: "/first"},
				firstListed: make(chan struct{}), cwdChanged: make(chan struct{}),
			}
			rt := newTestRuntime(2, time.Minute, newFakeManager(), sf, nil)
			sid := connectOK(t, rt, "h1")
			first := make(chan sftpResult[SftpListResult], 1)
			go func() {
				res, err := rt.SftpList(context.Background(), sid, path)
				first <- sftpResult[SftpListResult]{value: res, err: err}
			}()
			select {
			case <-sf.firstListed:
			case <-time.After(time.Second):
				t.Fatal("first List never started")
			}
			second, err := rt.SftpList(context.Background(), sid, "/second")
			one := <-first
			if one.err != nil || one.value.Cwd != "/first" || len(one.value.Entries) != 1 || one.value.Entries[0].Name != "first" {
				t.Errorf("first listing = %+v", one)
			}
			if err != nil || second.Cwd != "/second" || len(second.Entries) != 1 || second.Entries[0].Name != "second" {
				t.Errorf("second listing = %+v, %v", second, err)
			}
		})
	}
}
