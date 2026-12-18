//go:build windows

package tools

import (
	"errors"
	"os"
	"syscall"
)

func artifactSymlinkCreationSkippable(err error) bool {
	if errors.Is(err, os.ErrPermission) || errors.Is(err, errors.ErrUnsupported) {
		return true
	}
	errno, ok := errors.AsType[syscall.Errno](err)
	return ok && errno == syscall.ERROR_PRIVILEGE_NOT_HELD
}
