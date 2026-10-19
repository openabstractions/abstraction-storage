//go:build !windows

package modelpack

// backgroundThread is a no-op outside Windows, where no section is filled
// or proved (INF-MS6).
func backgroundThread() func() { return func() {} }
