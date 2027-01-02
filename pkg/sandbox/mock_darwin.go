//go:build !linux && !(darwin && arm64 && cgo)
// +build !linux,!darwin !linux,!arm64 !linux,!cgo

package sandbox

import "github.com/sirupsen/logrus"

// NewHypervisor creates the platform-specific hypervisor with a pre-warmed worker pool.
func NewHypervisor(logger *logrus.Logger) Hypervisor {
	return NewMockHypervisor(logger)
}
