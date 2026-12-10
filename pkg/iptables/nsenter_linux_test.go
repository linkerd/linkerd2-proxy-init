//go:build linux

package iptables

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// newNetns starts a process in a new network namespace and returns the path to
// the namespace. If userns is true, the process also gets a new user namespace
// that owns its network namespace and maps UIDs and GIDs 0-65535, like a Pod
// with `hostUsers: false`.
func newNetns(t *testing.T, userns bool) string {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: syscall.CLONE_NEWNET}
	if userns {
		cmd.SysProcAttr.Cloneflags |= syscall.CLONE_NEWUSER
		hostUID, hostGID, size := 100000, 100000, 65536
		if os.Geteuid() != 0 {
			// Unprivileged users can only map themselves.
			hostUID, hostGID, size = os.Geteuid(), os.Getegid(), 1
		}
		cmd.SysProcAttr.UidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: hostUID, Size: size}}
		cmd.SysProcAttr.GidMappings = []syscall.SysProcIDMap{{ContainerID: 0, HostID: hostGID, Size: size}}
	}
	if err := cmd.Start(); err != nil {
		t.Skipf("can't create a network namespace: %s", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return filepath.Join("/proc", strconv.Itoa(cmd.Process.Pid), "ns", "net")
}

// sameNamespace reports whether f is the namespace at path.
func sameNamespace(t *testing.T, f *os.File, path string) bool {
	t.Helper()
	got, err := f.Stat()
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return os.SameFile(got, want)
}

// useLockfile makes the xtables lockfile a new file, and returns its path.
func useLockfile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "xtables.lock")
	t.Setenv(xtablesLockFileEnvVar, path)
	return path
}

// holdLock locks the lockfile at path until the returned function is called.
func holdLock(t *testing.T, path string) func() {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	return func() { _ = f.Close() }
}

// isLocked reports whether the lockfile at path is locked.
func isLocked(t *testing.T, path string) bool {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil
}

// openFiles returns the number of files open in this process.
func openFiles(t *testing.T) int {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatal(err)
	}
	return len(fds)
}

func closeExtraFiles(cmd *exec.Cmd) {
	for _, f := range cmd.ExtraFiles {
		_ = f.Close()
	}
}

func TestOpenUserns(t *testing.T) {
	t.Run("own user namespace", func(t *testing.T) {
		userns, err := openUserns("/proc/self/ns/net")
		if err != nil || userns != nil {
			t.Fatalf("got %v, %v; want nil, nil", userns, err)
		}
	})

	t.Run("network namespace owned by the own user namespace", func(t *testing.T) {
		netns := newNetns(t, false)
		userns, err := openUserns(netns)
		if err != nil || userns != nil {
			t.Fatalf("got %v, %v; want nil, nil", userns, err)
		}
	})

	t.Run("network namespace owned by another user namespace", func(t *testing.T) {
		netns := newNetns(t, true)
		userns, err := openUserns(netns)
		if err != nil {
			t.Fatal(err)
		}
		if userns == nil {
			t.Fatal("got no user namespace")
		}
		defer userns.Close()
		if !sameNamespace(t, userns, filepath.Join(filepath.Dir(netns), "user")) {
			t.Error("got another user namespace than the one that owns the network namespace")
		}
	})

	t.Run("no such file", func(t *testing.T) {
		if _, err := openUserns(filepath.Join(t.TempDir(), "netns")); err == nil {
			t.Error("got no error")
		}
	})

	t.Run("not a namespace", func(t *testing.T) {
		if _, err := openUserns(os.DevNull); err == nil {
			t.Error("got no error")
		}
	})
}

func TestLockXtables(t *testing.T) {
	t.Run("free", func(t *testing.T) {
		lockPath := useLockfile(t)
		lockfile, err := lockXtables(false)
		if err != nil {
			t.Fatal(err)
		}
		if !isLocked(t, lockPath) {
			t.Error("the lock isn't held")
		}
		_ = lockfile.Close()
		if isLocked(t, lockPath) {
			t.Error("the lock is still held once the lockfile is closed")
		}
	})

	t.Run("missing", func(t *testing.T) {
		// iptables-legacy creates the lockfile if it doesn't exist (e.g. /run
		// was emptied on boot and nothing took the lock since).
		lockPath := useLockfile(t)
		if _, err := os.Stat(lockPath); !os.IsNotExist(err) {
			t.Fatalf("the lockfile already exists: %v", err)
		}
		lockfile, err := lockXtables(false)
		if err != nil {
			t.Fatal(err)
		}
		defer lockfile.Close()
		fi, err := os.Stat(lockPath)
		if err != nil {
			t.Fatal(err)
		}
		if mode := fi.Mode().Perm(); mode&^0o600 != 0 {
			t.Errorf("created the lockfile with mode %o, want at most 600", mode)
		}
		if !isLocked(t, lockPath) {
			t.Error("the lock isn't held")
		}
	})

	t.Run("can't open", func(t *testing.T) {
		t.Setenv(xtablesLockFileEnvVar, filepath.Join(t.TempDir(), "no-such-dir", "xtables.lock"))
		before := openFiles(t)
		if lockfile, err := lockXtables(false); err == nil {
			_ = lockfile.Close()
			t.Fatal("got no error")
		}
		if after := openFiles(t); after != before {
			t.Errorf("%d files left open", after-before)
		}
	})

	t.Run("busy without waiting", func(t *testing.T) {
		release := holdLock(t, useLockfile(t))
		defer release()
		before := openFiles(t)
		if lockfile, err := lockXtables(false); err == nil {
			_ = lockfile.Close()
			t.Fatal("took a busy lock")
		}
		if after := openFiles(t); after != before {
			t.Errorf("%d files left open", after-before)
		}
	})

	t.Run("busy with waiting", func(t *testing.T) {
		release := holdLock(t, useLockfile(t))
		go func() {
			time.Sleep(100 * time.Millisecond)
			release()
		}()
		start := time.Now()
		lockfile, err := lockXtables(true)
		if err != nil {
			t.Fatal(err)
		}
		_ = lockfile.Close()
		if time.Since(start) < 100*time.Millisecond {
			t.Error("didn't wait for the lock")
		}
	})
}

func TestWithNsenter(t *testing.T) {
	lockPath := useLockfile(t)
	podNetns := newNetns(t, true)
	podUserns := filepath.Join(filepath.Dir(podNetns), "user")

	for _, tc := range []struct {
		name, netns, iptables string
		simulate              bool
		wantNsenter           bool
		wantUserns, wantLock  bool
	}{
		{name: "no netns", iptables: "iptables-legacy"},
		{name: "own user namespace", netns: "/proc/self/ns/net", iptables: "iptables-legacy", wantNsenter: true},
		{name: "legacy", netns: podNetns, iptables: "iptables-legacy", wantNsenter: true, wantUserns: true, wantLock: true},
		{name: "plain", netns: podNetns, iptables: "iptables", wantNsenter: true, wantUserns: true, wantLock: true},
		{name: "nft", netns: podNetns, iptables: "iptables-nft", wantNsenter: true, wantUserns: true},
		{name: "legacy save", netns: podNetns, iptables: "iptables-legacy-save", wantNsenter: true, wantUserns: true},
		{name: "nft save", netns: podNetns, iptables: "iptables-nft-save", wantNsenter: true, wantUserns: true},
		{name: "simulate", netns: podNetns, iptables: "iptables-legacy", simulate: true, wantNsenter: true, wantUserns: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := FirewallConfiguration{NetNs: tc.netns, SimulateOnly: tc.simulate}
			cmd, err := withNsenter(fc, exec.Command(tc.iptables, "-t", "nat", "-L"))
			if err != nil {
				t.Fatal(err)
			}
			defer closeExtraFiles(cmd)

			if got := filepath.Base(cmd.Args[0]) == "nsenter"; got != tc.wantNsenter {
				t.Fatalf("running nsenter: got %t, want %t (%v)", got, tc.wantNsenter, cmd.Args)
			}
			if tc.wantNsenter {
				want := []string{"--", tc.iptables, "-t", "nat", "-L"}
				if !slices.Contains(cmd.Args, "--net="+tc.netns) || !slices.Equal(cmd.Args[len(cmd.Args)-len(want):], want) {
					t.Errorf("got args %v, want --net=%s and %v last", cmd.Args, tc.netns, want)
				}
			}

			userArg := slices.IndexFunc(cmd.Args, func(arg string) bool { return strings.HasPrefix(arg, "--user=") })
			if got := userArg >= 0; got != tc.wantUserns {
				t.Errorf("entering the user namespace: got %t, want %t (%v)", got, tc.wantUserns, cmd.Args)
			}
			if userArg >= 0 {
				// The --user argument must refer to the inherited file that
				// is the Pod's user namespace.
				fd, err := strconv.Atoi(strings.TrimPrefix(cmd.Args[userArg], "--user=/proc/self/fd/"))
				if err != nil || fd < 3 || fd-3 >= len(cmd.ExtraFiles) {
					t.Fatalf("got %s with %d inherited files", cmd.Args[userArg], len(cmd.ExtraFiles))
				}
				if !sameNamespace(t, cmd.ExtraFiles[fd-3], podUserns) {
					t.Errorf("%s isn't the Pod's user namespace", cmd.Args[userArg])
				}
			}

			if got := isLocked(t, lockPath); got != tc.wantLock {
				t.Errorf("holding the host's lock: got %t, want %t", got, tc.wantLock)
			}
			if got := slices.Contains(cmd.Env, xtablesLockFileEnvVar+"="+os.DevNull); got != tc.wantLock {
				t.Errorf("%s=%s: got %t, want %t", xtablesLockFileEnvVar, os.DevNull, got, tc.wantLock)
			}
		})
	}
}

// TestWithNsenterErrors checks that withNsenter fails without leaving files
// open.
func TestWithNsenterErrors(t *testing.T) {
	lockPath := useLockfile(t)
	podNetns := newNetns(t, true)

	for _, tc := range []struct {
		name  string
		netns string
		setup func(t *testing.T)
	}{
		{name: "no such network namespace", netns: filepath.Join(t.TempDir(), "netns")},
		{name: "busy lock", netns: podNetns, setup: func(t *testing.T) { t.Cleanup(holdLock(t, lockPath)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup(t)
			}
			before := openFiles(t)
			cmd, err := withNsenter(FirewallConfiguration{NetNs: tc.netns}, exec.Command("iptables-legacy", "-t", "nat", "-L"))
			if err == nil {
				closeExtraFiles(cmd)
				t.Fatal("got no error")
			}
			if after := openFiles(t); after != before {
				t.Errorf("%d files left open", after-before)
			}
		})
	}
}

// TestExecuteCommandInNetns adds rules matching the proxy's UID, as linkerd-cni
// does, in the network namespace of a Pod with or without `hostUsers: false`.
func TestExecuteCommandInNetns(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	for _, bin := range []string{"iptables-legacy", "iptables-nft"} {
		for _, userns := range []bool{false, true} {
			t.Run(bin+"/userns="+strconv.FormatBool(userns), func(t *testing.T) {
				if _, err := exec.LookPath(bin); err != nil {
					t.Skip(err)
				}
				lockPath := useLockfile(t)
				fc := FirewallConfiguration{NetNs: newNetns(t, userns), UseWaitFlag: true}

				// Several commands in a row, like linkerd-cni runs for each Pod.
				for _, uid := range []string{"2102", "2103"} {
					rule := []string{"-t", "nat", "-A", "OUTPUT", "-m", "owner", "--uid-owner", uid, "-j", "RETURN", "-w"}
					if _, err := executeCommand(fc, exec.Command(bin, rule...)); err != nil {
						t.Fatal(err)
					}
				}
				out, err := executeCommand(fc, exec.Command(bin+"-save", "-t", "nat"))
				if err != nil {
					t.Fatal(err)
				}
				for _, uid := range []string{"2102", "2103"} {
					if !strings.Contains(string(out), "--uid-owner "+uid) {
						t.Errorf("rule for UID %s not found in:\n%s", uid, out)
					}
				}
				if isLocked(t, lockPath) {
					t.Error("the host's lock is still held")
				}
			})
		}
	}
}
