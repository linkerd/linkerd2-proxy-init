//go:build !linux

package iptables

import (
	"os/exec"
)

func withNsenter(firewallConfiguration FirewallConfiguration, cmd *exec.Cmd) (_ *exec.Cmd, err error) {
	return cmd, nil
}
