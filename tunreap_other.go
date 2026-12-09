//go:build !windows

package main

// reapOwnTunAdapters and reapStaleWintun have nothing to do off Windows: the
// tunnel is a kernel interface that disappears with its file descriptor, so no
// device is ever left behind.
func reapOwnTunAdapters() {}

func reapStaleWintun() {}
