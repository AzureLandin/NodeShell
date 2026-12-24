//go:build !darwin && !dragonfly && !freebsd && !linux && !netbsd && !openbsd && !illumos && !windows

package atomicfile

import (
	"errors"
	"os"
)

func tryLock(*os.File) (bool, error) {
	return false, errors.New("file locking is not supported on this platform")
}
