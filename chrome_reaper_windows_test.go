//go:build windows

package main

// reapWhenTestProcessDies is a no-op on Windows: the browser tests have no
// Windows browser candidate, and the orphan it guards against is a macOS
// application-identity problem.
func reapWhenTestProcessDies(pid int) (func(), error) {
	return func() {}, nil
}
