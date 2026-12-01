//go:build !unix

package team

// KernelRelease is unknown here; the os fact then names platform and architecture.
func KernelRelease() string { return "" }
