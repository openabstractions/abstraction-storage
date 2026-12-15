//go:build !windows

package modelpack

// BackgroundThread is a no-op outside Windows, where no section is filled
// or proved (INF-MS6).
func BackgroundThread() func() { return func() {} }
