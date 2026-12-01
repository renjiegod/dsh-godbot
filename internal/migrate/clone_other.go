//go:build !darwin

package migrate

func cloneFile(src, dst string) bool { return false }
