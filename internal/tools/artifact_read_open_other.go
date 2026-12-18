//go:build windows || wasip1

package tools

import "os"

const artifactReadOpenFlags = os.O_RDONLY

func artifactReadRootSupported() bool { return true }
