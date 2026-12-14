//go:build !unix

package ginkgo

func withStdoutToStderr(fn func()) {
	fn()
}
