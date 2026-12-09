//go:build !windows

package main

// successorPID exists on every platform so the startup diagnostics line can
// report it unconditionally. Only Windows has an elevation relaunch, so it is
// permanently zero everywhere else.
var successorPID int

func setSuccessorPID(pid int) { successorPID = pid }
