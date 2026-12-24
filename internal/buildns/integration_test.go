// SPDX-License-Identifier: GPL-3.0-or-later
//
// Stapler
// Copyright (C) 2026 The Stapler Authors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// This program is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE.  See the
// GNU General Public License for more details.
//
// You should have received a copy of the GNU General Public License
// along with this program.  If not, see <http://www.gnu.org/licenses/>.

package buildns

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.stplr.dev/stplr/internal/app/output"
	"go.stplr.dev/stplr/internal/constants"
)

// The tests create real user namespaces and processes and run only when
// STPLR_BUILDNS_INTEGRATION=1 is set.
func skipUnlessIntegration(t *testing.T) {
	t.Helper()
	if os.Getenv("STPLR_BUILDNS_INTEGRATION") == "" {
		t.Skip("set STPLR_BUILDNS_INTEGRATION=1 to run the buildns integration tests")
	}
}

// TestMain dispatches the holder subcommand the way cmd/stplr does: [Create]
// runs os.Executable, which is the test binary here, as its holder.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == HolderSubcommand {
		RunHolder(os.Args[2:])
		return
	}
	if os.Getenv("STPLR_BUILDNS_INTEGRATION") != "" && os.Getenv("STPLR_BUILDNS_INTEGRATION_SELF") == "" {
		if code, ok := rerunFromTemp(); ok {
			os.Exit(code)
		}
	}
	os.Exit(m.Run())
}

// rerunFromTemp copies the test binary somewhere the builder can execute it;
// it can't reach binaries under the go-build cache.
func rerunFromTemp() (int, bool) {
	self, err := os.Executable()
	if err != nil {
		return 0, false
	}
	src, err := os.Open(self)
	if err != nil {
		return 0, false
	}
	defer src.Close()

	dst, err := os.CreateTemp("/tmp", "buildns-test-*")
	if err != nil {
		return 0, false
	}
	defer os.Remove(dst.Name())
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return 0, false
	}
	if err := dst.Close(); err != nil {
		return 0, false
	}
	if err := os.Chmod(dst.Name(), 0o755); err != nil {
		return 0, false
	}

	cmd := exec.Command(dst.Name(), os.Args[1:]...)
	cmd.Env = append(os.Environ(), "STPLR_BUILDNS_INTEGRATION_SELF=1")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			return exit.ExitCode(), true
		}
		return 1, true
	}
	return 0, true
}

func TestHolderIsUnprivilegedAfterSetup(t *testing.T) {
	skipUnlessIntegration(t)
	if os.Geteuid() != 0 {
		t.Skip("Create prepares the namespace only when running as root")
	}
	builder, err := user.Lookup(constants.BuilderUser)
	if err != nil {
		t.Skipf("user %s: %v", constants.BuilderUser, err)
	}
	uid, err := strconv.Atoi(builder.Uid)
	require.NoError(t, err)
	gid, err := strconv.Atoi(builder.Gid)
	require.NoError(t, err)

	ns, err := Create(constants.BuilderUser, output.NewConsoleOutput())
	require.NoError(t, err)
	t.Cleanup(func() { _ = ns.Close() })

	holderPid := ns.cmd.Process.Pid
	assertUnprivilegedHolder(t, holderPid, builder.Uid)

	var childPid int
	_, err = fmt.Sscanf(ns.Path, "/proc/%d/ns/user", &childPid)
	require.NoError(t, err)
	require.NotEqual(t, holderPid, childPid)

	assertMappedToRoot(t, childPid, "uid_map", uid)
	assertMappedToRoot(t, childPid, "gid_map", gid)

	require.NoError(t, ns.Close())
	assertProcessGone(t, holderPid)
	assertProcessGone(t, childPid)
}

func TestGIDFailureRestartsWithSingleIDMaps(t *testing.T) {
	skipUnlessIntegration(t)
	if os.Geteuid() != 0 {
		t.Skip("the full uid map needs a privileged writer in this test")
	}
	builder, err := user.Lookup(constants.BuilderUser)
	require.NoError(t, err)
	uid, err := strconv.ParseUint(builder.Uid, 10, 32)
	require.NoError(t, err)
	gid, err := strconv.ParseUint(builder.Gid, 10, 32)
	require.NoError(t, err)

	// Two extents, so a leaked first child would fail the single-extent check.
	fullUIDMap := fmt.Sprintf("0 %d 1\n1 %d 1\n", uid, uid+1)
	ns, status, err := startHolder(uid, gid, fullUIDMap, "not a map")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ns.Close() })

	assert.True(t, status.degraded)
	assert.Contains(t, status.reason, "writing gid_map")
	var childPid int
	_, err = fmt.Sscanf(ns.Path, "/proc/%d/ns/user", &childPid)
	require.NoError(t, err)
	assertMappedToRoot(t, childPid, "uid_map", int(uid))
	assertMappedToRoot(t, childPid, "gid_map", int(gid))
	assert.NotContains(t, strings.TrimSpace(readProc(t, childPid, "uid_map")), "\n",
		"the single-ID fallback must contain only one extent")

	holderPid := ns.cmd.Process.Pid
	assertUnprivilegedHolder(t, holderPid, builder.Uid)
	require.NoError(t, ns.Close())
	assertProcessGone(t, holderPid)
	assertProcessGone(t, childPid)
}

func TestWriteIDMapsFallsBackToSingleID(t *testing.T) {
	skipUnlessIntegration(t)

	uid := uint32(os.Getuid())
	gid := uint32(os.Getgid())

	child := exec.Command("sleep", "5")
	child.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUSER,
		Pdeathsig:  syscall.SIGKILL,
	}
	require.NoError(t, child.Start())
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_ = child.Wait()
	})

	// A malformed map makes the kernel reject the full mapping outright.
	reason, restartSingle, err := writeIDMaps(child.Process.Pid, uid, gid, "0 0 1\nnot a map", "0 0 1\nnot a map")
	require.NoError(t, err)
	require.Error(t, reason)
	assert.False(t, restartSingle)
	assert.Contains(t, reason.Error(), "uid_map")

	assertMappedToRoot(t, child.Process.Pid, "uid_map", int(uid))
	assertMappedToRoot(t, child.Process.Pid, "gid_map", int(gid))
}

// assertUnprivilegedHolder checks every thread because capabilities and
// no_new_privs are thread-local attributes.
func assertUnprivilegedHolder(t *testing.T, pid int, uid string) {
	t.Helper()
	tasks, err := filepath.Glob(fmt.Sprintf("/proc/%d/task/*", pid))
	require.NoError(t, err)
	require.NotEmpty(t, tasks)
	for _, task := range tasks {
		tid, err := strconv.Atoi(filepath.Base(task))
		require.NoError(t, err)
		status := procStatus(t, tid)
		assert.Equal(t, uid, status["Uid"][0], "holder thread %d must wait as the builder", tid)
		for _, key := range []string{"CapPrm", "CapEff", "CapAmb"} {
			assert.Equal(t, []string{"0000000000000000"}, status[key],
				"holder thread %d must not keep %s", tid, key)
		}
		assert.Equal(t, []string{"1"}, status["NoNewPrivs"],
			"holder thread %d must have no_new_privs", tid)
	}
}

func procStatus(t *testing.T, pid int) map[string][]string {
	t.Helper()
	fields := make(map[string][]string)
	for _, line := range strings.Split(readProc(t, pid, "status"), "\n") {
		key, rest, ok := strings.Cut(line, ":")
		if ok {
			fields[key] = strings.Fields(rest)
		}
	}
	return fields
}

// assertMappedToRoot checks that the first extent maps id as root: "0 <id> 1".
func assertMappedToRoot(t *testing.T, pid int, name string, id int) {
	t.Helper()
	line, _, _ := strings.Cut(readProc(t, pid, name), "\n")
	var source, target, length int
	_, err := fmt.Sscanf(line, "%d %d %d", &source, &target, &length)
	require.NoError(t, err)
	assert.Equal(t, [3]int{0, id, 1}, [3]int{source, target, length},
		"unexpected first extent of %s", name)
}

func readProc(t *testing.T, pid int, name string) string {
	t.Helper()
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/%s", pid, name))
	require.NoError(t, err)
	return string(data)
}

func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	_, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	assert.ErrorIs(t, err, os.ErrNotExist, "process %d must be gone", pid)
}
