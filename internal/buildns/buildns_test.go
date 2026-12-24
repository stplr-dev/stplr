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
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReadStatus(t *testing.T) {
	status, err := readStatus(strings.NewReader("ok 1234\n"))
	require.NoError(t, err)
	assert.Equal(t, 1234, status.pid)
	assert.False(t, status.degraded)
	assert.Empty(t, status.reason)

	status, err = readStatus(strings.NewReader("degraded 42 writing uid_map: operation not permitted\n"))
	require.NoError(t, err)
	assert.Equal(t, 42, status.pid)
	assert.True(t, status.degraded)
	assert.Equal(t, "writing uid_map: operation not permitted", status.reason)

	_, err = readStatus(strings.NewReader("failed 0 creating user namespace: operation not permitted\n"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "creating user namespace: operation not permitted")

	_, err = readStatus(strings.NewReader("oops\n"))
	require.Error(t, err)

	_, err = readStatus(strings.NewReader("ok oops\n"))
	require.Error(t, err)

	_, err = readStatus(strings.NewReader(""))
	require.Error(t, err)
}

func TestOneLine(t *testing.T) {
	assert.Equal(t, "a b c", oneLine(errors.New("a\nb\nc")))
}

func TestSingleMap(t *testing.T) {
	assert.Equal(t, "0 1000 1\n", singleMap(1000))
}

func TestPassAndInheritedPath(t *testing.T) {
	cmd := exec.Command("true")
	Pass(cmd, &Namespace{Path: "/proc/42/ns/user"})
	assert.Contains(t, cmd.Env, envPath+"=/proc/42/ns/user")

	t.Setenv(envPath, "/proc/42/ns/user")
	path, ok := InheritedPath()
	assert.True(t, ok)
	assert.Equal(t, "/proc/42/ns/user", path)

	t.Setenv(envPath, "")
	_, ok = InheritedPath()
	assert.False(t, ok)
}
