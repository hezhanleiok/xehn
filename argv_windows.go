//go:build windows

package main

import (
	"os"
	"strconv"
	"strings"
)

// successorPIDArg is the flag an elevated relaunch passes to its successor.
// Kept as a literal rather than a flag.FlagSet entry because it is consumed
// before subcommand dispatch (see cli.go) and must never reach a command's own
// flag set.
const successorPIDArg = "-successor-pid="

// stripSuccessorArg consumes -successor-pid=<pid> from the command line and
// records it. An elevated relaunch has no subcommand, so this flag would
// otherwise be dispatched as a command name and the copy would exit with
// "unknown command".
func stripSuccessorArg() {
	if len(os.Args) < 2 {
		return
	}
	for i := 1; i < len(os.Args); i++ {
		arg := os.Args[i]
		if !strings.HasPrefix(arg, successorPIDArg) {
			continue
		}
		if pid, err := strconv.Atoi(strings.TrimPrefix(arg, successorPIDArg)); err == nil && pid > 0 {
			setSuccessorPID(pid)
		}
		os.Args = append(os.Args[:i], os.Args[i+1:]...)
		return
	}
}
