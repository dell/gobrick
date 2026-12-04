/*
Copyright © 2026 Dell Inc. or its subsidiaries. All Rights Reserved.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package gobrick

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/dell/gonvme"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// connectorResolution inspects the resolution of the connector's internal gonvme client for testing.
func connectorResolution(c *NVMeConnector) gonvme.NVMeCLIResolution {
	if lib, ok := c.nvmeLib.(*gonvme.NVMe); ok {
		return lib.NVMeCLIResolution()
	}
	return gonvme.NVMeCLIResolution{}
}

// chrootWithBinary returns a temporary chroot containing an executable at rel.
func chrootWithBinary(t *testing.T, rel string) string {
	t.Helper()
	root := t.TempDir()
	full := filepath.Join(root, rel)
	require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
	require.NoError(t, os.WriteFile(full, []byte("#!/bin/sh\n"), 0o755)) // #nosec G306 -- test fixture must be executable
	return root
}

func TestNewNVMeConnectorPassesNVMeCLIPath(t *testing.T) {
	chroot := chrootWithBinary(t, "opt/nvme-cli/nvme")

	conn := NewNVMeConnector(NVMeConnectorParams{Chroot: chroot, NVMeCLIPath: "/opt/nvme-cli/nvme"})

	res := connectorResolution(conn)
	assert.Equal(t, "/opt/nvme-cli/nvme", res.ConfiguredPath)
	// Resolving under the temp chroot proves the chroot option was preserved alongside the path.
	assert.Equal(t, "/opt/nvme-cli/nvme", res.ResolvedPath)
	assert.Equal(t, "configured", res.Source)
	assert.NoError(t, res.Err)
}

func TestNewNVMeConnectorWithoutNVMeCLIPathUsesDefaults(t *testing.T) {
	for _, path := range []string{"", "   "} {
		t.Run("path="+path, func(t *testing.T) {
			chroot := chrootWithBinary(t, "usr/sbin/nvme")

			conn := NewNVMeConnector(NVMeConnectorParams{Chroot: chroot, NVMeCLIPath: path})

			res := connectorResolution(conn)
			assert.Empty(t, res.ConfiguredPath)
			assert.Equal(t, "/usr/sbin/nvme", res.ResolvedPath)
			assert.Equal(t, "default", res.Source)
			assert.Equal(t, []string{"/sbin/nvme", "/usr/sbin/nvme"}, res.PathsChecked)
		})
	}
}

func TestNewNVMeConnectorNVMeCLIPathFallsBackToDefaults(t *testing.T) {
	chroot := chrootWithBinary(t, "sbin/nvme")

	conn := NewNVMeConnector(NVMeConnectorParams{Chroot: chroot, NVMeCLIPath: "/opt/missing/nvme"})

	res := connectorResolution(conn)
	assert.Equal(t, "/opt/missing/nvme", res.ConfiguredPath)
	assert.Equal(t, "/sbin/nvme", res.ResolvedPath)
	assert.Equal(t, "default", res.Source)
	assert.Equal(t, []string{"/opt/missing/nvme", "/sbin/nvme"}, res.PathsChecked)
}

func TestNVMeConnectorNVMeCLIResolutionWithNonGoNVMeClient(t *testing.T) {
	conn := &NVMeConnector{}

	assert.Equal(t, "", connectorResolution(conn).ResolvedPath, "a connector without a gonvme client reports an empty resolution")
}
