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

package handlers

import (
	"errors"
	"os"
	"os/user"
	"path/filepath"
	"testing"

	"github.com/opencontainers/runtime-spec/specs-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.stplr.dev/stplr/internal/subid"
	"go.stplr.dev/stplr/pkg/types"
)

func TestBuildMounts(t *testing.T) {
	tests := []struct {
		name         string
		homeDir      string
		srcDir       string
		pkgDir       string
		isolatedProc bool
		wantProcType string
		wantProcSrc  string
	}{
		{
			name:         "isolated proc mount",
			homeDir:      "/home/user",
			srcDir:       "/tmp/src",
			pkgDir:       "/tmp/pkg",
			isolatedProc: true,
			wantProcType: "proc",
			wantProcSrc:  "proc",
		},
		{
			name:         "bind mount proc fallback",
			homeDir:      "/home/user",
			srcDir:       "/tmp/src",
			pkgDir:       "/tmp/pkg",
			isolatedProc: false,
			wantProcType: "bind",
			wantProcSrc:  "/proc",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mounts := buildMounts(tt.homeDir, types.Directories{SrcDir: tt.srcDir, PkgDir: tt.pkgDir}, tt.isolatedProc)

			require.NotEmpty(t, mounts, "buildMounts should return non-empty slice")

			procMount := findMount(mounts, "/proc")
			require.NotNil(t, procMount, "no /proc mount found in mounts")

			assert.Equal(t, tt.wantProcType, procMount.Type, "proc mount type mismatch")

			assert.Equal(t, tt.wantProcSrc, procMount.Source, "proc mount source mismatch")

			if !tt.isolatedProc {
				assert.Contains(t, procMount.Options, "rbind", "bind proc mount should have 'rbind' option")
				assert.Contains(t, procMount.Options, "ro", "bind proc mount should have 'ro' option")
			}

			devMount := findMount(mounts, "/dev")
			require.NotNil(t, devMount, "no /dev mount found in mounts")
			assert.Equal(t, "tmpfs", devMount.Type, "dev mount should be tmpfs")
		})
	}
}

func TestIsMountError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{
			name: "nil error",
			err:  nil,
			want: false,
		},
		{
			name: "operation not permitted",
			err:  errors.New("operation not permitted"),
			want: true,
		},
		{
			name: "OPERATION NOT PERMITTED (uppercase)",
			err:  errors.New("OPERATION NOT PERMITTED"),
			want: true,
		},
		{
			name: "permission denied",
			err:  errors.New("permission denied"),
			want: true,
		},
		{
			name: "Permission Denied (mixed case)",
			err:  errors.New("Permission Denied"),
			want: true,
		},
		{
			name: "mount proc error",
			err:  errors.New("error mounting proc to /proc"),
			want: true,
		},
		{
			name: "mount error without proc",
			err:  errors.New("error mounting tmpfs"),
			want: false,
		},
		{
			name: "proc error without mount",
			err:  errors.New("proc filesystem error"),
			want: false,
		},
		{
			name: "unrelated error",
			err:  errors.New("some other error"),
			want: false,
		},
		{
			name: "nested container error",
			err:  errors.New("unable to start container process: error during container init: error mounting \"proc\" to rootfs at \"/proc\": mount src=proc, dst=/proc, dstFd=/proc/thread-self/fd/11: operation not permitted"),
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isMountError(tt.err)
			assert.Equal(t, tt.want, got, "isMountError() result mismatch")
		})
	}
}

func TestBuildMountsStructure(t *testing.T) {
	realHomeDir := "/home/testuser"
	srcDir := "/tmp/test-src"
	pkgDir := "/tmp/test-pkg"
	homeDir := "/tmp/test-home"
	dirs := types.Directories{SrcDir: srcDir, PkgDir: pkgDir, HomeDir: homeDir}

	t.Run("check essential mounts present", func(t *testing.T) {
		mounts := buildMounts(realHomeDir, dirs, true)

		essentialMounts := []string{"/proc", "/dev", realHomeDir, srcDir, pkgDir, homeDir}

		for _, essential := range essentialMounts {
			assert.NotNil(t, findMount(mounts, essential),
				"essential mount %q should be present", essential)
		}
	})

	t.Run("isolated proc has no options", func(t *testing.T) {
		mounts := buildMounts(realHomeDir, dirs, true)

		procMount := findMount(mounts, "/proc")
		require.NotNil(t, procMount)

		if procMount.Type == "proc" {
			assert.Empty(t, procMount.Options,
				"isolated proc mount should have no options")
		}
	})

	t.Run("bind proc is readonly", func(t *testing.T) {
		mounts := buildMounts(realHomeDir, dirs, false)

		procMount := findMount(mounts, "/proc")
		require.NotNil(t, procMount)

		if procMount.Type == "bind" {
			assert.Contains(t, procMount.Options, "ro",
				"bind proc mount should be readonly")
		}
	})

	t.Run("dev mount has correct options", func(t *testing.T) {
		mounts := buildMounts(realHomeDir, dirs, true)

		devMount := findMount(mounts, "/dev")
		require.NotNil(t, devMount)

		assert.Equal(t, "tmpfs", devMount.Type)
		assert.Contains(t, devMount.Options, "nosuid")
		assert.Contains(t, devMount.Options, "strictatime")
		assert.Contains(t, devMount.Options, "mode=755")
		assert.Contains(t, devMount.Options, "size=65536k")
	})
}

func TestBuildMountsConsistency(t *testing.T) {
	realHomeDir := "/home/testuser"
	srcDir := "/tmp/test-src"
	pkgDir := "/tmp/test-pkg"
	homeDir := "/tmp/test-home"
	dirs := types.Directories{SrcDir: srcDir, PkgDir: pkgDir, HomeDir: homeDir}

	t.Run("isolated and bind produce same number of mounts", func(t *testing.T) {
		isolatedMounts := buildMounts(realHomeDir, dirs, true)
		bindMounts := buildMounts(realHomeDir, dirs, false)

		assert.Equal(t, len(isolatedMounts), len(bindMounts),
			"both mount modes should produce same number of mounts")
	})

	t.Run("all mounts have destination", func(t *testing.T) {
		mounts := buildMounts(realHomeDir, dirs, true)

		for i, mount := range mounts {
			assert.NotEmpty(t, mount.Destination,
				"mount at index %d should have destination", i)
		}
	})

	t.Run("no duplicate destinations", func(t *testing.T) {
		mounts := buildMounts(realHomeDir, dirs, true)

		destinations := make(map[string]bool)
		for _, mount := range mounts {
			assert.False(t, destinations[mount.Destination],
				"duplicate mount destination: %s", mount.Destination)
			destinations[mount.Destination] = true
		}
	})
}

// Helper function
func findMount(mounts []specs.Mount, destination string) *specs.Mount {
	for i := range mounts {
		if mounts[i].Destination == destination {
			return &mounts[i]
		}
	}
	return nil
}

func TestOwnedSubIDs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "subuid")
	content := "alice:100000:65536\nstapler-builder:200000:1000\n923:300000:65536\n"
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))

	u := &user.User{Username: "stapler-builder", Uid: "923"}
	ranges, err := ownedSubIDs(path, u)
	require.NoError(t, err)
	assert.Equal(t, []specs.LinuxIDMapping{
		{ContainerID: 0, HostID: 923, Size: 1},
		{ContainerID: 1, HostID: 200000, Size: 1000},
		{ContainerID: 1001, HostID: 300000, Size: 65536},
	}, toSpecMappings(subid.Mappings(923, ranges)))

	ranges, err = ownedSubIDs(filepath.Join(t.TempDir(), "missing"), u)
	require.NoError(t, err)
	assert.Empty(t, ranges)
}

func TestSetNamespacePath(t *testing.T) {
	namespaces := buildNamespaces(false)
	setNamespacePath(namespaces, specs.UserNamespace, "/proc/1/fd/3")

	for _, ns := range namespaces {
		if ns.Type == specs.UserNamespace {
			assert.Equal(t, "/proc/1/fd/3", ns.Path)
		} else {
			assert.Empty(t, ns.Path)
		}
	}
}

func TestCheckIDMapHelper(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)

	require.Error(t, checkIDMapHelper("newuidmap"))

	path := filepath.Join(dir, "newuidmap")
	require.NoError(t, os.WriteFile(path, []byte("#!/bin/sh\n"), 0o755))
	err := checkIDMapHelper("newuidmap")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "neither the setuid bit nor file capabilities")
}

func TestIDMapError(t *testing.T) {
	for _, msg := range []string{
		"nsexec-0[218]: failed to use newuid map on 219",
		"nsexec-0[218]: failed to use newgid map on 219",
	} {
		assert.True(t, isIDMapError(errors.New(msg)))
	}
	assert.False(t, isIDMapError(errors.New("mount proc: operation not permitted")))
	assert.False(t, isIDMapError(errors.New("failed to start init process: EOF")))
}

func TestSingleIDRetryMappings(t *testing.T) {
	uids, gids, err := generateMappings(nil, true)
	require.NoError(t, err)
	assert.Equal(t, []specs.LinuxIDMapping{{HostID: uint32(os.Getuid()), Size: 1}}, uids)
	assert.Equal(t, []specs.LinuxIDMapping{{HostID: uint32(os.Getgid()), Size: 1}}, gids)
}
