//go:build !amd64 || noasm || h265_noasm

package hevc

func wideKernels() bool { return false }

func setWideKernels(bool) {}
