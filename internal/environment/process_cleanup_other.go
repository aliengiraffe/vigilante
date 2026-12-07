//go:build !unix

package environment

import "os/exec"

func configureProcessGroupCleanup(_ *exec.Cmd) func() { return func() {} }
