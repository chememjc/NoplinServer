//go:build unix

package main

import (
	"io"
	"os"
	"syscall"
)

// siphonThirdPartyStdio redirects the process's stdout and stderr (fds 1 and 2)
// to /dev/null and returns a writer connected to the ORIGINAL stderr, for the
// server's own structured logs.
//
// This exists because a dependency writes attacker-influenced text to the
// process's standard streams from inside a request handler: treeblood, the
// LaTeX->MathML renderer, prints recovered parse panics and the offending TeX
// to stdout (via fmt.Println, resolving the os.Stdout var) AND to stderr (via a
// package-level *log.Logger it binds to os.Stderr at init). On a docker/systemd
// deployment both streams are collected into the same log, so a note author who
// writes malformed math can forge log lines or flood the log on every render —
// including unauthenticated public-share GETs.
//
// Reassigning the os.Stdout/os.Stderr Go variables is not enough: the treeblood
// logger already captured the *os.File for fd 2 at init, so only redirecting the
// underlying file descriptor silences it. We duplicate fd 2 first so the
// server's logs keep reaching the real sink, then repoint fds 1 and 2 at
// /dev/null. On any failure we return os.Stderr unchanged, so logging never
// breaks — the mitigation is best-effort defense in depth.
//
// The redirect uses close-then-open rather than dup2/dup3 so it needs no
// per-architecture syscall (dup2 is absent on linux/arm64). It runs once at
// startup, before any goroutine or request handler, so the lowest-free-fd
// allocation is deterministic: with fd 0 (stdin) left open, closing fds 1 and 2
// makes the next two opens land on exactly 1 and 2.
func siphonThirdPartyStdio() io.Writer {
	logFd, err := syscall.Dup(2)
	if err != nil {
		return os.Stderr
	}
	logWriter := os.NewFile(uintptr(logFd), "log")
	if logWriter == nil {
		return os.Stderr
	}

	if err := syscall.Close(1); err != nil {
		return logWriter
	}
	if err := syscall.Close(2); err != nil {
		return logWriter
	}
	// Reopen /dev/null into the two freed descriptors. Order matters: the first
	// open takes fd 1, the second fd 2.
	if fd, e := syscall.Open(os.DevNull, syscall.O_WRONLY, 0); e == nil && fd != 1 {
		// Landed somewhere unexpected; move it out of the way rather than leave
		// fd 1 dangling. (Not reached in practice at startup.)
		syscall.Close(fd)
	}
	if fd, e := syscall.Open(os.DevNull, syscall.O_WRONLY, 0); e == nil && fd != 2 {
		syscall.Close(fd)
	}
	return logWriter
}
