//go:build !windows

package main

// stripSuccessorArg is a no-op outside Windows: the elevation relaunch that
// produces -successor-pid does not exist there.
func stripSuccessorArg() {}
