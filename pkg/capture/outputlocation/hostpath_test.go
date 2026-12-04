// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package outputlocation

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	captureConstants "github.com/microsoft/retina/pkg/capture/constants"
	"github.com/microsoft/retina/pkg/log"
)

var errChmodNotSupported = errors.New("operation not supported")

// If the capture file's mode can't be set (e.g. on a file system without Unix permissions), the capture is still
// written and the output succeeds. The failure is logged as a warning, since the CLI won't be able to download the file.
func TestHostPathOutputWhenTheModeCannotBeSet(t *testing.T) {
	original := chmodCaptureFile
	chmodCaptureFile = func(*os.File, os.FileMode) error { return errChmodNotSupported }
	t.Cleanup(func() { chmodCaptureFile = original })
	core, logs := observer.New(zap.WarnLevel)
	hostPath := t.TempDir()
	t.Setenv(string(captureConstants.CaptureOutputLocationEnvKeyHostPath), hostPath)
	src := filepath.Join(t.TempDir(), "capture.tar.gz")
	require.NoError(t, os.WriteFile(src, []byte("capture"), 0o600))

	require.NoError(t, NewHostPath(&log.ZapLogger{Logger: zap.New(core)}).Output(context.Background(), src))
	dst := filepath.Join(hostPath, "capture.tar.gz")
	got, err := os.ReadFile(dst)
	require.NoError(t, err)
	require.Equal(t, "capture", string(got))
	warnings := logs.FilterMessageSnippet("readable by other users").All()
	require.Len(t, warnings, 1)
	require.Equal(t, dst, warnings[0].ContextMap()["path"])
	require.Equal(t, errChmodNotSupported.Error(), warnings[0].ContextMap()["error"])
}
