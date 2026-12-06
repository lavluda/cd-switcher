//go:build !darwin

package profile

func tryCloneFile(_, _ string) bool {
	return false
}
