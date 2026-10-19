package modelpack

import (
	"runtime"

	"golang.org/x/sys/windows"
)

var setThreadPriority = windows.NewLazySystemDLL("kernel32.dll").NewProc("SetThreadPriority")

const (
	threadModeBackgroundBegin = 0x00010000
	threadModeBackgroundEnd   = 0x00020000
)

// backgroundThread puts the calling goroutine's thread into Windows'
// background processing mode, which lowers its CPU, disk and memory
// priority, so a proof yields to the person's own work. The returned
// function leaves the mode and releases the thread.
func backgroundThread() func() {
	runtime.LockOSThread()
	thread, err := windows.GetCurrentThread()
	if err != nil {
		runtime.UnlockOSThread()
		return func() {}
	}
	if r, _, _ := setThreadPriority.Call(uintptr(thread), threadModeBackgroundBegin); r == 0 {
		runtime.UnlockOSThread()
		return func() {}
	}
	return func() {
		// A thread that cannot leave background mode stays locked, and the
		// runtime ends it with its goroutine rather than reuse it.
		if r, _, _ := setThreadPriority.Call(uintptr(thread), threadModeBackgroundEnd); r != 0 {
			runtime.UnlockOSThread()
		}
	}
}
