package atomicfile

import (
	"errors"
	"os"
	"time"
)

// Lock acquires an exclusive advisory lock on a sidecar file. The caller
// releases it by closing the returned handle. Do not remove the sidecar:
// processes waiting on the old inode would otherwise lock a different file.
func Lock(path string) (*os.File, error) {
	return lockFile(path, os.O_CREATE|os.O_RDWR)
}

// LockExisting acquires a sidecar lock without creating the sidecar. It
// returns os.ErrNotExist (wrapped) when no writer has created it yet.
func LockExisting(path string) (*os.File, error) {
	return lockFile(path, os.O_RDWR)
}

func lockFile(path string, flags int) (*os.File, error) {
	f, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		locked, err := tryLock(f)
		if locked {
			return f, nil
		}
		if err != nil || !time.Now().Before(deadline) {
			f.Close()
			if err == nil {
				err = errors.New("timed out waiting for file lock")
			}
			return nil, err
		}
		time.Sleep(10 * time.Millisecond)
	}
}
