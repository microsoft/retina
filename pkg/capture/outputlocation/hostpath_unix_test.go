//go:build !windows

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package outputlocation

import (
	"context"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"

	captureConstants "github.com/microsoft/retina/pkg/capture/constants"
	"github.com/microsoft/retina/pkg/log"
)

// The CLI's download pod reads capture files as a non-root user, so they're written readable by other users, whatever
// the umask and whatever mode a file of the same name already had.
func TestHostPathOutputIsReadableByOtherUsers(t *testing.T) {
	_, err := log.SetupZapLogger(log.GetDefaultLogOpts())
	require.NoError(t, err)
	oldUmask := syscall.Umask(0o077)
	t.Cleanup(func() { syscall.Umask(oldUmask) })

	src := filepath.Join(t.TempDir(), "capture.tar.gz")
	require.NoError(t, os.WriteFile(src, []byte("capture"), 0o600))

	for _, tt := range []struct {
		name     string
		existing bool
	}{
		{name: "new file"},
		{name: "file already there with a restrictive mode", existing: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			hostPath := t.TempDir()
			t.Setenv(string(captureConstants.CaptureOutputLocationEnvKeyHostPath), hostPath)
			dst := filepath.Join(hostPath, "capture.tar.gz")
			if tt.existing {
				require.NoError(t, os.WriteFile(dst, []byte("older capture"), 0o600))
			}

			require.NoError(t, NewHostPath(log.Logger()).Output(context.Background(), src))
			info, err := os.Stat(dst)
			require.NoError(t, err)
			require.Equal(t, os.FileMode(0o644), info.Mode().Perm())
			got, err := os.ReadFile(dst)
			require.NoError(t, err)
			require.Equal(t, "capture", string(got))
		})
	}
}
