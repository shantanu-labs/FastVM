//go:build !linux
// +build !linux

package main

import (
	"os/exec"

	"github.com/sirupsen/logrus"
)

func mountInitFilesystems(log *logrus.Logger) {}

func prepareWorkspaceDir(uid, gid uint32) {}

func startVsockServer(port int, log *logrus.Logger) {}

func applySandboxCredentials(cmd *exec.Cmd, uid, gid uint32) {}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
