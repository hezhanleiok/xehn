//go:build !windows

package engine

import "syscall"

// dupTunFD 用**裸 dup(2)**复制一份 tun fd，交给会自己 close 它的消费者。
//
// 为什么必须 dup、而且必须是裸 syscall（2026-11-25 真机 SIGABRT，tombstone 原文）：
//
//	Jcom.xiaohe.vpn  SIGABRT  fdsan: failed to exchange ownership of file
//	descriptor: fd 190 is owned by ParcelFileDescriptor 0xf07198a, was
//	expected to be unowned
//
// 订阅模式把 VpnService 的 tun fd 直接交给内嵌 mihomo，而 mihomo 的 sing-tun
// 把它当自己的 fd（`Stop()` 时 `listener.Close()` 直接 close）。那个 fd 号同时
// 归 Kotlin 的 ParcelFileDescriptor 所有并带 fdsan owner tag；内核把号回收复用
// 之后，下一次 ParcelFileDescriptor 操作就会撞上「这个号已经有主」→ abort。
//
// dup(2) 出来的新 fd 号**没有 owner tag**：内核关它不会留下脏标记，之后这个号
// 被复用也不会再触发 fdsan。所以必须走 syscall.Dup，而不是先包成
// ParcelFileDescriptor 再 detachFd（那条路会把 tag 留在号上 —— 0.2.7x 之前的
// 「detachFd + Go 关」就是这么把 fdsan 撞出来的）。
func dupTunFD(fd int) (int, error) {
	return syscall.Dup(fd)
}

// closeTunFD 关闭 dupTunFD 复制出来的副本（只在「内核没接管」时才由我们关）。
func closeTunFD(fd int) {
	if fd > 0 {
		_ = syscall.Close(fd)
	}
}
