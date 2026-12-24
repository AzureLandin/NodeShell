package sshclient

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"github.com/pkg/sftp"

	"golang.org/x/crypto/ssh"

	"nodeshell/internal/apperror"
)

// SFTPClient is the minimal SFTP surface the app layer consumes: the subset
// of *sftp.Client the SFTP service uses. It is defined here (not in the sftp
// package) so a session can hand one out without leaking either the raw SSH
// client or the concrete pkg/sftp client to the app layer.
type SFTPClient interface {
	ReadDir(path string) ([]os.FileInfo, error)
	Stat(path string) (os.FileInfo, error)
	Lstat(path string) (os.FileInfo, error)
	RealPath(path string) (string, error)
	Open(path string) (io.ReadCloser, error)
	Create(path string) (io.WriteCloser, error)
	Mkdir(path string) error
	Remove(path string) error
	RemoveDirectory(path string) error
	Rename(oldpath, newpath string) error
	PosixRename(oldpath, newpath string) error
	Chmod(path string, mode os.FileMode) error
	HasExtension(name string) (string, bool)
	Close() error
}

// sftpClientAdapter adapts *sftp.Client to the SFTPClient interface. Only
// Open and Create differ (pkg/sftp returns *sftp.File); everything else
// passes through verbatim.
type sftpClientAdapter struct {
	c         *sftp.Client
	transport *sftpChannel
	closeOnce sync.Once
	closeErr  error
}

func (a *sftpClientAdapter) ReadDir(path string) ([]os.FileInfo, error) { return a.c.ReadDir(path) }
func (a *sftpClientAdapter) Stat(path string) (os.FileInfo, error)      { return a.c.Stat(path) }
func (a *sftpClientAdapter) Lstat(path string) (os.FileInfo, error)     { return a.c.Lstat(path) }
func (a *sftpClientAdapter) RealPath(path string) (string, error)       { return a.c.RealPath(path) }
func (a *sftpClientAdapter) Open(path string) (io.ReadCloser, error)    { return a.c.Open(path) }
func (a *sftpClientAdapter) Create(path string) (io.WriteCloser, error) { return a.c.Create(path) }
func (a *sftpClientAdapter) OpenFile(path string, f int) (io.WriteCloser, error) {
	return a.c.OpenFile(path, f)
}
func (a *sftpClientAdapter) Mkdir(path string) error  { return a.c.Mkdir(path) }
func (a *sftpClientAdapter) Remove(path string) error { return a.c.Remove(path) }
func (a *sftpClientAdapter) RemoveDirectory(path string) error {
	return a.c.RemoveDirectory(path)
}
func (a *sftpClientAdapter) Rename(oldpath, newpath string) error {
	return a.c.Rename(oldpath, newpath)
}
func (a *sftpClientAdapter) PosixRename(oldpath, newpath string) error {
	return a.c.PosixRename(oldpath, newpath)
}
func (a *sftpClientAdapter) Chmod(path string, mode os.FileMode) error {
	return a.c.Chmod(path, mode)
}
func (a *sftpClientAdapter) HasExtension(name string) (string, bool) {
	return a.c.HasExtension(name)
}

const sftpCloseTimeout = 250 * time.Millisecond

func (a *sftpClientAdapter) Close() error {
	a.closeOnce.Do(func() {
		_ = a.transport.Close()
		done := make(chan error, 1)
		go func() { done <- a.c.Close() }()
		select {
		case a.closeErr = <-done:
		case <-time.After(sftpCloseTimeout):
			a.closeErr = context.DeadlineExceeded
		}
	})
	return a.closeErr
}

// ssh.Channel.Close sends an SSH packet, but does not close its local read
// buffer or write window until the peer acknowledges. Give pkg/sftp locally
// interruptible pipes so protocol initialization and its receive loop always
// stop even when the peer does not send EOF or acknowledge CHANNEL_CLOSE.
type sftpChannel struct {
	raw       ssh.Channel
	in        *io.PipeReader
	out       *io.PipeWriter
	closeOnce sync.Once
	done      chan struct{}
}

func (c *sftpChannel) Read(p []byte) (int, error)  { return c.in.Read(p) }
func (c *sftpChannel) Write(p []byte) (int, error) { return c.out.Write(p) }
func (c *sftpChannel) Close() error {
	c.closeOnce.Do(func() {
		_ = c.in.CloseWithError(io.EOF)
		_ = c.out.CloseWithError(io.ErrClosedPipe)
		go func() {
			defer close(c.done)
			_ = c.raw.Close()
		}()
	})
	return nil
}

// newSFTPClient keeps the context-free factory seam for existing callers.
var newSFTPClient = func(client *ssh.Client) (SFTPClient, error) {
	return openSFTP(context.Background(), client, func() {})
}

func openSFTP(ctx context.Context, client *ssh.Client, release func()) (SFTPClient, error) {
	type result struct {
		client SFTPClient
		err    error
	}
	ready := make(chan result)
	go func() {
		defer release()
		report := func(res result) {
			select {
			case ready <- res:
			case <-ctx.Done():
				if res.client != nil {
					_ = res.client.Close()
				}
			}
		}
		// There is no channel handle to close before OpenChannel returns.
		// A late open is closed here; the session bounds pending channels.
		raw, reqs, err := client.OpenChannel("session", nil)
		if err != nil {
			report(result{err: err})
			return
		}
		go ssh.DiscardRequests(reqs)
		in, readPipe := io.Pipe()
		writePipe, out := io.Pipe()
		ch := &sftpChannel{raw: raw, in: in, out: out, done: make(chan struct{})}
		stop := context.AfterFunc(ctx, func() { _ = ch.Close() })
		defer stop()
		defer func() { <-ch.done }()
		var relay sync.WaitGroup
		relay.Add(2)
		defer relay.Wait()
		go func() {
			defer relay.Done()
			_, err := io.Copy(readPipe, raw)
			_ = readPipe.CloseWithError(err)
		}()
		go func() {
			defer relay.Done()
			defer writePipe.Close()
			if _, err := io.Copy(raw, writePipe); err != nil {
				_ = ch.Close()
			}
		}()
		if ctx.Err() != nil {
			_ = ch.Close()
			return
		}
		ok, err := raw.SendRequest("subsystem", true, ssh.Marshal(struct{ Name string }{"sftp"}))
		if err == nil && !ok {
			err = errors.New("SSH server rejected SFTP subsystem")
		}
		var c *sftp.Client
		if err == nil {
			c, err = sftp.NewClientPipe(ch, ch, sftp.UseConcurrentReads(true), sftp.UseConcurrentWrites(true), sftp.MaxConcurrentRequestsPerFile(64), sftp.MaxPacket(32768))
		}
		if err != nil {
			_ = ch.Close()
			report(result{err: err})
			return
		}
		adapter := &sftpClientAdapter{c: c, transport: ch}
		if !stop() && ctx.Err() != nil {
			_ = adapter.Close()
			return
		}
		report(result{client: adapter})
	}()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ready:
		if ctx.Err() != nil {
			if res.client != nil {
				_ = res.client.Close()
			}
			return nil, ctx.Err()
		}
		return res.client, res.err
	}
}

// NewSFTPClient opens an SFTP client; the caller owns Close.
func (s *Session) NewSFTPClient() (SFTPClient, error) {
	return s.NewSFTPClientContext(context.Background())
}

func (s *Session) NewSFTPClientContext(ctx context.Context) (SFTPClient, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, &Error{Code: apperror.Unknown, Message: "Session is closed"}
	}
	if s.sftpSlots == nil {
		s.sftpSlots = make(chan struct{}, 64)
	}
	slots := s.sftpSlots
	s.mu.Unlock()
	if ctx.Done() == nil {
		return newSFTPClient(s.client)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case slots <- struct{}{}:
		return openSFTP(ctx, s.client, func() { <-slots })
	default:
		return nil, &Error{Code: apperror.Unknown, Message: "Too many pending SFTP channels"}
	}
}
