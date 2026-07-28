//go:build !unix

package main

import (
	"io"
	"os"
)

// siphonThirdPartyStdio is a no-op on non-unix platforms (the server is
// deployed on Linux). See the unix build for what this mitigates.
func siphonThirdPartyStdio() io.Writer { return os.Stderr }
