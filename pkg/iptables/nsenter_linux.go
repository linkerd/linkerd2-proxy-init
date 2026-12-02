//go:build linux

package iptables

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	xtablesLockFileEnvVar      = "XTABLES_LOCKFILE"
	xtablesLockFileDefaultPath = "/run/xtables.lock"
)

// withNsenter returns cmd wrapped in nsenter to run in the network namespace
// firewallConfiguration.NetNs, if set, and in the user namespace that owns it,
// unless that's the caller's own. The files in the returned command's
// ExtraFiles must be closed once it's done.
func withNsenter(firewallConfiguration FirewallConfiguration, cmd *exec.Cmd) (_ *exec.Cmd, err error) {
	netnsPath := firewallConfiguration.NetNs
	if netnsPath == "" {
		return cmd, nil
	}

	nsenter := exec.Command("nsenter", "--net="+netnsPath)
	defer func() {
		if err != nil {
			for _, extraFile := range nsenter.ExtraFiles {
				_ = extraFile.Close()
			}
		}
	}()

	// Pods with `.spec.hostUsers=false` may get a network namespace owned by
	// their user namespace (containerd v2 does this). The kernel only accepts
	// `-m owner --uid-owner` and `--gid-owner` rules written from the user
	// namespace that owns the network namespace and fails with EINVAL
	// otherwise. To address this problem, we enter the user namespace which
	// owns the network namespace.
	userns, err := openUserns(netnsPath)
	if err != nil {
		return nil, err
	}
	if userns != nil {
		nsenter.Args = append(nsenter.Args, "--user=/proc/self/fd/"+strconv.Itoa(len(nsenter.ExtraFiles)+3))
		nsenter.ExtraFiles = append(nsenter.ExtraFiles, userns)
	}

	nsenter.Args = append(nsenter.Args, "--")
	nsenter.Args = append(nsenter.Args, cmd.Args...)

	if iptables := filepath.Base(cmd.Path); strings.HasSuffix(iptables, "-save") || strings.HasSuffix(iptables, "-nft") || userns == nil || firewallConfiguration.SimulateOnly {
		return nsenter, nil
	}

	// iptables-legacy takes the Node's xtables lock before changing rules, but
	// it can't open the lockfile from the Pod's user namespace, as the file
	// belongs to the Node's root. To address this problem, we take the lock on
	// iptables's behalf and have it lock /dev/null instead (XTABLES_LOCKFILE is
	// honored since iptables v1.8.6). The command inherits the lock, so it
	// stays held until the command exits.
	lockfile, err := lockXtables(firewallConfiguration.UseWaitFlag)
	if err != nil {
		return nil, err
	}
	if lockfile != nil {
		nsenter.Env = append(os.Environ(), xtablesLockFileEnvVar+"="+os.DevNull)
		nsenter.ExtraFiles = append(nsenter.ExtraFiles, lockfile)
	}

	return nsenter, nil
}

// openUserns opens the user namespace which owns the network namespace at
// netnsPath, to be passed to nsenter. It returns nil if that namespace is
// the caller's own user namespace, which can't be reentered as the kernel
// returns EINVAL.
func openUserns(netnsPath string) (*os.File, error) {
	selfUsernsFI, err := os.Stat("/proc/self/ns/user")
	if err != nil {
		return nil, err
	}

	netns, err := os.Open(netnsPath) // #nosec G304 -- path provided by the container runtime (CNI_NETNS) or by --netns
	if err != nil {
		return nil, err
	}
	defer netns.Close()

	netnsFD := int(netns.Fd())

	netnsUsernsFD, err := unix.IoctlRetInt(netnsFD, unix.NS_GET_USERNS)
	if err != nil {
		return nil, err
	}

	netnsUserns := os.NewFile(uintptr(netnsUsernsFD), "userns")

	switch netnsUsernsFI, err := netnsUserns.Stat(); {
	case os.SameFile(netnsUsernsFI, selfUsernsFI):
		fallthrough

	case err != nil:
		_ = netnsUserns.Close()
		return nil, err

	default:
		return netnsUserns, nil
	}
}

// lockXtables takes the xtables lock that iptables-legacy itself would take
// (honoring XTABLES_LOCKFILE), and returns the locked file. The lock is
// released once every copy of the file descriptor is closed, so it can be
// handed down to the command it protects to keep it held until that command
// exits. If wait is false, it fails if the lock is held by someone else, like
// iptables-legacy without -w.
func lockXtables(wait bool) (*os.File, error) {
	lockfilePath := os.Getenv(xtablesLockFileEnvVar)
	if lockfilePath == "" {
		lockfilePath = xtablesLockFileDefaultPath
	}

	lockfile, err := os.OpenFile(lockfilePath, os.O_CREATE|os.O_RDONLY, 0o600) // #nosec G304 -- this is the lockfile iptables-legacy uses
	if err != nil {
		return nil, fmt.Errorf("xtables lockfile %q failed to open: %w", lockfilePath, err)
	}

	lockfileFD := int(lockfile.Fd())

	how := unix.LOCK_EX
	if !wait {
		how |= unix.LOCK_NB
	}

	for {
		switch err := unix.Flock(lockfileFD, how); {
		case errors.Is(err, unix.EINTR):
			continue // the call was interrupted by delivery of a signal caught by a handler and needs to be retried

		case err == nil:
			return lockfile, nil

		default:
			_ = lockfile.Close()
			return nil, fmt.Errorf("xtables lockfile %q failed to lock: %w", lockfilePath, err)
		}
	}
}
