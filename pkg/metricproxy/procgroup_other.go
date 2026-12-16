//go:build !unix

package metricproxy

import "os/exec"

// setProcessGroup is a no-op where process groups aren't available: cancelling
// the context kills only the script itself.
func setProcessGroup(_ *exec.Cmd) {}

// killProcessGroup is a no-op where process groups aren't available.
func killProcessGroup(_ *exec.Cmd) {}
