// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package outputlocation

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"go.uber.org/zap"

	captureConstants "github.com/microsoft/retina/pkg/capture/constants"
	"github.com/microsoft/retina/pkg/log"
)

type HostPath struct {
	l *log.ZapLogger
}

// captureFileMode is the mode of the capture files written to the host path. The CLI's download pod reads them as a
// non-root user, so they must be readable by other users.
const captureFileMode os.FileMode = 0o644

// chmodCaptureFile is (*os.File).Chmod; a variable so tests can make it fail.
var chmodCaptureFile = (*os.File).Chmod

var _ Location = &HostPath{}

func NewHostPath(logger *log.ZapLogger) Location {
	return &HostPath{l: logger}
}

func (hp *HostPath) Name() string {
	return "HostPath"
}

func (hp *HostPath) Enabled() bool {
	hostPath := os.Getenv(string(captureConstants.CaptureOutputLocationEnvKeyHostPath))
	if len(hostPath) == 0 {
		hp.l.Debug("Output location is not enabled", zap.String("location", hp.Name()))
		return false
	}
	return true
}

func (hp *HostPath) Output(_ context.Context, srcFilePath string) error {
	hostPath := os.Getenv(string(captureConstants.CaptureOutputLocationEnvKeyHostPath))
	hp.l.Info("Copy file",
		zap.String("location", hp.Name()),
		zap.String("source file path", srcFilePath),
		zap.String("destination file path", hostPath),
	)

	srcFile, err := os.Open(srcFilePath)
	if err != nil {
		return err
	}
	defer srcFile.Close()

	fileName := filepath.Base(srcFilePath)
	fileHostPath := filepath.Join(hostPath, fileName)
	destFile, err := os.Create(fileHostPath)
	if err != nil {
		return err
	}
	defer destFile.Close()
	// Set explicitly: the mode os.Create uses is reduced by the umask, and an existing file keeps its own mode. If that
	// fails, the capture is still copied and only a warning is logged: a file that only root can read is better than
	// none, and the CLI's download error then says the file isn't readable.
	if chmodErr := chmodCaptureFile(destFile, captureFileMode); chmodErr != nil {
		hp.l.Warn("Failed to make the capture file readable by other users: the CLI's download pod won't be able to read it",
			zap.String("path", fileHostPath), zap.Error(chmodErr))
	}

	_, err = io.Copy(destFile, srcFile)
	return err
}
