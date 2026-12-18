//go:build unix

package tools

import (
	"os"

	"golang.org/x/sys/unix"
)

const artifactReadOpenFlags = os.O_RDONLY | unix.O_NONBLOCK

func artifactReadRootSupported() bool { return true }
