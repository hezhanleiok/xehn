//go:build !android

package main

// stripLoaderArg is a no-op on every platform except Android, where the
// gomobile loader injects a leading argument that must be dropped before
// subcommand dispatch. argv_android.go owns the real implementation.
func stripLoaderArg() {}
