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

// Package buildns prepares the user namespace for the build sandbox when
// stplr runs as root.
//
// The sandbox runs as the builder user with no_new_privs set, so it can't use
// the setuid newuidmap/newgidmap to map its subordinate ids. Instead, it joins
// a namespace created and kept alive by a builder-owned holder.
//
// The owner must write the namespace's id maps when stplr lacks CAP_SYS_ADMIN
// over the parent namespace, as in non-privileged rootless podman. Root drops
// the holder to the builder while temporarily keeping the capabilities needed
// for full mappings; the holder re-executes without them before waiting.
package buildns

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/leonelquinteros/gotext"
	"golang.org/x/sys/unix"

	"go.stplr.dev/stplr/internal/app/output"
	"go.stplr.dev/stplr/internal/subid"
)

// HolderSubcommand must be handled before the CLI starts, see [RunHolder].
const HolderSubcommand = "_builder_userns_holder"

const (
	holderWaitArg = "wait"
	holderReapArg = "reap"
	envPath       = "STPLR_BUILDER_USERNS"

	envHolderUID    = "STPLR_HOLDER_UID"
	envHolderGID    = "STPLR_HOLDER_GID"
	envHolderUIDMap = "STPLR_HOLDER_UID_MAP"
	envHolderGIDMap = "STPLR_HOLDER_GID_MAP"

	statusOK       = "ok"
	statusDegraded = "degraded"
	statusFailed   = "failed"
)

// Namespace is a user namespace kept alive by a holder process.
type Namespace struct {
	// Path is /proc/<pid>/ns/user of the holder. runc reads the mappings
	// from /proc/<pid>/*id_map only for paths of exactly this form.
	Path string

	stdin io.Closer
	cmd   *exec.Cmd
}

type holderStatus struct {
	pid      int
	degraded bool
	reason   string
}

// Close stops the holder; the namespace is gone once nothing uses it.
func (n *Namespace) Close() error {
	_ = n.stdin.Close()
	return n.cmd.Wait()
}

// Create returns a user namespace owned by the builder, with the builder
// mapped to root and its subordinate ranges mapped after it. If the ranges
// can't be mapped, the builder is mapped alone and the sandbox can't change
// file ownership.
func Create(username string, out output.Output) (*Namespace, error) {
	u, err := user.Lookup(username)
	if err != nil {
		return nil, err
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("parsing uid %q: %w", u.Uid, err)
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("parsing gid %q: %w", u.Gid, err)
	}

	// Owners in /etc/subgid are users too, so both files are matched by uid.
	subUIDs, err := subid.Owned(subid.UIDFile, u.Username, u.Uid)
	if err != nil {
		return nil, err
	}
	subGIDs, err := subid.Owned(subid.GIDFile, u.Username, u.Uid)
	if err != nil {
		return nil, err
	}
	validUIDs, err := subid.ValidRanges("/proc/self/uid_map")
	if err != nil {
		return nil, err
	}
	validGIDs, err := subid.ValidRanges("/proc/self/gid_map")
	if err != nil {
		return nil, err
	}

	uidRanges, uidSynthesized := subid.Subordinate(uint32(uid), subUIDs, validUIDs, true)
	gidRanges, gidSynthesized := subid.Subordinate(uint32(gid), subGIDs, validGIDs, true)
	if len(uidRanges) == 0 || len(gidRanges) == 0 {
		out.Warn("%s", gotext.Get("The build user has no subordinate ids, so the build sandbox can't change file ownership. Run as root: stplr setup"))
	}
	if uidSynthesized || gidSynthesized {
		out.Warn("%s", gotext.Get("The build user's subordinate IDs are unavailable in this user namespace, so the build sandbox will use the IDs available here"))
	}
	uidMap := subid.Format(subid.Mappings(uint32(uid), uidRanges))
	gidMap := subid.Format(subid.Mappings(uint32(gid), gidRanges))

	ns, status, err := startHolder(uid, gid, uidMap, gidMap)
	if err != nil {
		return nil, err
	}
	if status.degraded {
		out.Warn("%s", gotext.Get("Failed to map the build user's subordinate IDs (%s), so the build sandbox cannot change file ownership", status.reason))
	}

	return ns, nil
}

// startHolder runs the holder as the builder and returns the namespace it
// created together with its report.
func startHolder(uid, gid uint64, uidMap, gidMap string) (*Namespace, holderStatus, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, holderStatus{}, err
	}

	cmd := exec.Command(exe, HolderSubcommand)
	cmd.Env = []string{
		fmt.Sprintf("%s=%d", envHolderUID, uid),
		fmt.Sprintf("%s=%d", envHolderGID, gid),
		fmt.Sprintf("%s=%s", envHolderUIDMap, uidMap),
		fmt.Sprintf("%s=%s", envHolderGIDMap, gidMap),
	}
	cmd.Stderr = os.Stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Pdeathsig: syscall.SIGKILL,
	}

	// The holders live until stdin is closed.
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, holderStatus{}, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, holderStatus{}, err
	}
	if err := cmd.Start(); err != nil {
		return nil, holderStatus{}, fmt.Errorf("starting userns holder: %w", err)
	}
	ns := &Namespace{stdin: stdin, cmd: cmd}

	status, err := readStatus(stdout)
	if err != nil {
		_ = ns.Close()
		return nil, holderStatus{}, err
	}
	ns.Path = fmt.Sprintf("/proc/%d/ns/user", status.pid)

	return ns, status, nil
}

// readStatus reads the holder report. It is a single line of the form
// "<ok|degraded|failed> <pid> [<reason>]".
func readStatus(r io.Reader) (holderStatus, error) {
	line, err := bufio.NewReader(r).ReadString('\n')
	if err != nil {
		return holderStatus{}, fmt.Errorf("reading userns holder status: %w", err)
	}

	parts := strings.SplitN(strings.TrimSpace(line), " ", 3)
	if len(parts) < 2 {
		return holderStatus{}, fmt.Errorf("parsing userns holder status %q", line)
	}
	if parts[0] != statusOK && parts[0] != statusDegraded && parts[0] != statusFailed {
		return holderStatus{}, fmt.Errorf("parsing userns holder status %q", line)
	}

	pid, err := strconv.Atoi(parts[1])
	if err != nil {
		return holderStatus{}, fmt.Errorf("parsing userns holder pid %q: %w", parts[1], err)
	}

	status := holderStatus{pid: pid, degraded: parts[0] == statusDegraded}
	if len(parts) == 3 {
		status.reason = parts[2]
	}
	if parts[0] == statusFailed {
		return holderStatus{}, fmt.Errorf("preparing the user namespace: %s", status.reason)
	}
	return status, nil
}

// dropToBuilder switches to uid:gid, retaining CAP_SETUID, CAP_SETGID and
// CAP_SETFCAP where permitted so the holder can write full id maps. If the
// kernel refuses them, only the builder's own ids can be mapped.
func dropToBuilder(uid, gid uint32) error {
	const want = uint64(1)<<unix.CAP_SETUID | uint64(1)<<unix.CAP_SETGID | uint64(1)<<unix.CAP_SETFCAP

	// Only the capabilities already held can be kept.
	var kept uint64
	if held, err := permittedCaps(); err != nil {
		fmt.Fprintln(os.Stderr, "userns holder: reading capabilities:", err)
	} else if kept = held & want; kept != 0 {
		if err := setCaps(kept); err != nil {
			fmt.Fprintln(os.Stderr, "userns holder: keeping capabilities:", err)
			kept = 0
		} else if err := unix.Prctl(unix.PR_SET_KEEPCAPS, 1, 0, 0, 0); err != nil {
			fmt.Fprintln(os.Stderr, "userns holder: prctl:", err)
			kept = 0
		}
	}

	if err := syscall.Setgroups([]int{}); err != nil {
		return fmt.Errorf("setgroups: %w", err)
	}
	//gosec:disable G115 -- uid and gid are parsed with a 32-bit bound
	if err := syscall.Setgid(int(gid)); err != nil {
		return fmt.Errorf("setgid: %w", err)
	}
	//gosec:disable G115 -- uid and gid are parsed with a 32-bit bound
	if err := syscall.Setuid(int(uid)); err != nil {
		return fmt.Errorf("setuid: %w", err)
	}

	if kept != 0 {
		if err := setCaps(kept); err != nil {
			fmt.Fprintln(os.Stderr, "userns holder: keeping capabilities:", err)
		}
		_ = unix.Prctl(unix.PR_SET_KEEPCAPS, 0, 0, 0, 0)
	}
	return nil
}

// setCaps sets the permitted and effective capabilities of the calling thread.
func setCaps(mask uint64) error {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	data := [2]unix.CapUserData{
		//gosec:disable G115 -- the mask is 64-bit
		{Effective: uint32(mask), Permitted: uint32(mask)},
		//gosec:disable G115 -- the mask is 64-bit
		{Effective: uint32(mask >> 32), Permitted: uint32(mask >> 32)},
	}
	return unix.Capset(&header, &data[0])
}

// permittedCaps returns the capability mask permitted to the calling Linux thread.
func permittedCaps() (uint64, error) {
	header := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&header, &data[0]); err != nil {
		return 0, err
	}
	return uint64(data[1].Permitted)<<32 | uint64(data[0].Permitted), nil
}

// restartUnprivilegedHolder replaces the holder with an unprivileged process
// that reaps child after stdin is closed. It doesn't return on success.
func restartUnprivilegedHolder(childPid int, reason error) error {
	if err := setCaps(0); err != nil {
		return fmt.Errorf("dropping userns holder capabilities: %w", err)
	}
	if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
		return fmt.Errorf("setting no_new_privs on userns holder: %w", err)
	}

	// Exec de-threads the process, making the thread-local capset and prctl
	// process-wide. New runtime threads inherit no_new_privs, which also
	// prevents exec itself from restoring capabilities.
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	argv := []string{exe, HolderSubcommand, holderReapArg, strconv.Itoa(childPid), statusOK}
	if reason != nil {
		argv[len(argv)-1] = statusDegraded
		argv = append(argv, oneLine(reason))
	}
	if err := syscall.Exec(exe, argv, []string{}); err != nil {
		return fmt.Errorf("re-executing userns holder: %w", err)
	}
	return nil
}

// holderConfig reads the holder configuration passed by [startHolder].
func holderConfig() (uid, gid uint32, uidMap, gidMap string, err error) {
	uid, err = parseHolderID(envHolderUID)
	if err != nil {
		return 0, 0, "", "", err
	}
	gid, err = parseHolderID(envHolderGID)
	if err != nil {
		return 0, 0, "", "", err
	}
	return uid, gid, os.Getenv(envHolderUIDMap), os.Getenv(envHolderGIDMap), nil
}

// parseHolderID reads a 32-bit id from the named environment variable.
func parseHolderID(name string) (uint32, error) {
	raw := os.Getenv(name)
	parsed, err := strconv.ParseUint(raw, 10, 32)
	if err != nil {
		return 0, fmt.Errorf("parsing %s %q: %w", name, raw, err)
	}
	//gosec:disable G115 -- parsed with a 32-bit bound
	return uint32(parsed), nil
}

// writeIDMap writes an id map file, which the kernel permits only once.
func writeIDMap(pid int, name, data string) error {
	return os.WriteFile(fmt.Sprintf("/proc/%d/%s", pid, name), []byte(data), 0)
}

// writeSingleIDMaps maps only the builder's uid and gid in a new namespace.
func writeSingleIDMaps(pid int, uid, gid uint32) error {
	if err := writeIDMap(pid, "uid_map", singleMap(uid)); err != nil {
		return fmt.Errorf("writing uid_map: %w", err)
	}
	return writeSingleGIDMap(pid, gid)
}

// writeIDMaps falls back to single-ID mappings when the full uid map fails.
// restartSingle asks the caller for a new namespace when the gid map fails
// after committing the immutable uid map.
func writeIDMaps(pid int, uid, gid uint32, uidMap, gidMap string) (reason error, restartSingle bool, err error) {
	if err := writeIDMap(pid, "uid_map", uidMap); err != nil {
		fullErr := fmt.Errorf("writing uid_map: %w", err)

		if err := writeSingleIDMaps(pid, uid, gid); err != nil {
			return nil, false, err
		}
		return fullErr, false, nil
	}

	if err := writeIDMap(pid, "gid_map", gidMap); err != nil {
		return fmt.Errorf("writing gid_map: %w", err), true, nil
	}
	return nil, false, nil
}

// writeSingleGIDMap maps the builder's gid alone. Mapping one's own gid
// requires setgroups to be disabled first, unless the writer may map ids
// freely, in which case setgroups is kept working.
func writeSingleGIDMap(pid int, gid uint32) error {
	data := singleMap(gid)
	if err := writeIDMap(pid, "gid_map", data); err == nil {
		return nil
	}

	if err := writeIDMap(pid, "setgroups", "deny"); err != nil {
		return fmt.Errorf("writing setgroups: %w", err)
	}
	if err := writeIDMap(pid, "gid_map", data); err != nil {
		return fmt.Errorf("writing gid_map: %w", err)
	}
	return nil
}

// singleMap maps the id alone, as root of the namespace.
func singleMap(id uint32) string {
	return subid.Format(subid.Mappings(id, nil))
}

// startNamespaceChild starts the child that keeps the user namespace alive.
func startNamespaceChild(exe string) (*exec.Cmd, error) {
	child := exec.Command(exe, HolderSubcommand, holderWaitArg)
	child.Env = []string{}
	child.Stdin = os.Stdin
	child.Stderr = os.Stderr
	child.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: syscall.CLONE_NEWUSER,
		Pdeathsig:  syscall.SIGKILL,
	}
	if err := child.Start(); err != nil {
		return nil, err
	}
	return child, nil
}

// RunHolder implements [HolderSubcommand]. It drops to the builder and starts
// a child in a new user namespace (the namespace has to be created by the
// builder to be owned by it), reports the child pid and mapping status, then
// re-execs without privileges to wait for stdin and reap the child.
func RunHolder(args []string) {
	fail := func(err error) {
		fmt.Println(statusFailed, 0, oneLine(err))
		os.Exit(1)
	}

	if len(args) > 0 && args[0] == holderWaitArg {
		_, _ = io.Copy(io.Discard, os.Stdin)
		os.Exit(0)
	}
	if len(args) > 0 && args[0] == holderReapArg {
		if len(args) < 3 {
			fail(errors.New("the reaping userns holder requires a child pid and status"))
		}
		pid, err := strconv.Atoi(args[1])
		if err != nil || pid <= 0 {
			fail(fmt.Errorf("parsing the userns holder child pid %q", args[1]))
		}

		// Report only after de-threading and dropping privileges.
		switch {
		case args[2] == statusOK && len(args) == 3:
			fmt.Println(statusOK, pid)
		case args[2] == statusDegraded && len(args) == 4:
			fmt.Println(statusDegraded, pid, args[3])
		default:
			fail(errors.New("invalid reaping userns holder status"))
		}

		_, _ = io.Copy(io.Discard, os.Stdin)
		child, _ := os.FindProcess(pid)
		_, _ = child.Wait()
		os.Exit(0)
	}

	// Keep the whole privileged setup on one Linux thread. PR_SET_KEEPCAPS
	// and capset are thread-local, and moving between setuid, capset and map
	// writes could otherwise silently lose the capabilities needed for a full
	// mapping. The thread remains locked until the holder re-execs or exits.
	runtime.LockOSThread()

	uid, gid, uidMap, gidMap, err := holderConfig()
	if err != nil {
		fail(err)
	}

	switch {
	case os.Geteuid() == 0:
		if err := dropToBuilder(uid, gid); err != nil {
			fail(err)
		}
	default:
		//gosec:disable G115 -- uid is parsed with a 32-bit bound
		if os.Geteuid() != int(uid) {
			fail(errors.New("the userns holder must run as root or as the builder user"))
		}
	}

	exe, err := os.Executable()
	if err != nil {
		fail(err)
	}

	child, err := startNamespaceChild(exe)
	if err != nil {
		fail(fmt.Errorf("creating user namespace: %w", err))
	}

	reason, restartSingle, err := writeIDMaps(child.Process.Pid, uid, gid, uidMap, gidMap)
	if restartSingle {
		_ = child.Process.Kill()
		_ = child.Wait()

		child, err = startNamespaceChild(exe)
		if err != nil {
			fail(fmt.Errorf("creating the fallback user namespace: %w", err))
		}
		if err := writeSingleIDMaps(child.Process.Pid, uid, gid); err != nil {
			_ = child.Process.Kill()
			_ = child.Wait()
			fail(err)
		}
	}
	if err != nil {
		_ = child.Process.Kill()
		_ = child.Wait()
		fail(err)
	}

	if err := restartUnprivilegedHolder(child.Process.Pid, reason); err != nil {
		_ = child.Process.Kill()
		_ = child.Wait()
		fail(err)
	}
}

// oneLine renders the error for the single-line holder report.
func oneLine(err error) string {
	return strings.ReplaceAll(err.Error(), "\n", " ")
}

// Pass tells cmd to run its sandboxes in ns.
func Pass(cmd *exec.Cmd, ns *Namespace) {
	cmd.Env = append(cmd.Env, fmt.Sprintf("%s=%s", envPath, ns.Path))
}

// InheritedPath returns the namespace path passed with [Pass], if any.
func InheritedPath() (string, bool) {
	path := os.Getenv(envPath)
	return path, path != ""
}
