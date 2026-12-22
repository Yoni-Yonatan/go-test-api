//go:build windows

package main

import (
	"os"
	"syscall"
)

// attachParentProcess is the pseudo-handle AttachConsole uses to attach to the
// console of the process that launched us.
const attachParentProcess = ^uint32(0) // ATTACH_PARENT_PROCESS / -1

// attachToParentConsole reconnects this process's standard streams to the
// console of the terminal that started it.
//
// Windows only hands a console to console-subsystem executables, and an
// Application Control policy on this machine blocks those (see AGENT.md), so
// the server has to be linked with -H windowsgui. A GUI-subsystem process is
// given no console, which is why the logs used to vanish: every write to
// os.Stdout went into an invalid handle.
//
// Attaching to the parent console is what makes PowerShell/cmd show the logs
// again. It is a no-op when the output was redirected to a pipe or a file
// (those handles are already valid, and file logging covers the headless case
// anyway), and it fails harmlessly when there is no console to attach to, for
// example when the exe is double-clicked or started by Task Scheduler.
func attachToParentConsole() {
	if validHandle(syscall.Stdout) && validHandle(syscall.Stderr) {
		// Already wired to a real destination (piped, redirected, or a console
		// we inherited). Replacing these with CONOUT$ would send the logs to
		// the wrong place.
		return
	}

	kernel32 := syscall.NewLazyDLL("kernel32.dll")
	attachConsole := kernel32.NewProc("AttachConsole")

	if ret, _, _ := attachConsole.Call(uintptr(attachParentProcess)); ret == 0 {
		// No parent console to borrow - file logging is the only channel left.
		return
	}

	// AttachConsole gives the process a console but does not point the standard
	// handles at it, so the missing ones have to be reopened on the console
	// device explicitly.
	for _, stream := range []struct {
		handle syscall.Handle
		device string
		target **os.File
	}{
		{syscall.Stdout, "CONOUT$", &os.Stdout},
		{syscall.Stderr, "CONOUT$", &os.Stderr},
		{syscall.Stdin, "CONIN$", &os.Stdin},
	} {
		if validHandle(stream.handle) {
			continue
		}
		file, err := os.OpenFile(stream.device, os.O_RDWR, 0)
		if err != nil {
			continue
		}
		*stream.target = file
	}
}

func validHandle(h syscall.Handle) bool {
	return h != 0 && h != syscall.InvalidHandle
}
