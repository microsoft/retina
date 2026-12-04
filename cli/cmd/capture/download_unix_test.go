//go:build !windows

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package capture

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/storage"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

// A SIGTERM (or Ctrl+C) cancels the download's context instead of killing the CLI, so the download pod cleanup runs.
func TestInterruptibleContextIsCancelledBySignal(t *testing.T) {
	ctx, cancel := interruptibleContext(context.Background())
	defer cancel()

	require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))

	select {
	case <-ctx.Done():
		require.ErrorIs(t, ctx.Err(), context.Canceled)
	case <-time.After(5 * time.Second):
		t.Fatal("the context wasn't cancelled by SIGTERM")
	}
}

// interruptingSender stands in for the blob service: on the first request it sends SIGTERM to the test process (the
// command's signal handler is installed by then) and then blocks, like a download that never ends. It's never
// released: the abandoned download stays blocked until the test binary exits, so it can't touch shared state (e.g.
// the CLI logger) while other tests run.
type interruptingSender struct {
	// reached is closed once the download got here, i.e. after it read the settings the test restores.
	reached chan struct{}
}

func (s interruptingSender) Send(*storage.Client, *http.Request) (*http.Response, error) {
	close(s.reached)
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		return nil, err //nolint:wrapcheck // test
	}
	select {}
}

// End to end through the download command: an interrupt during a --blob-url download ends the command with an error
// instead of being ignored until the download finishes.
func TestDownloadCommandBlobDownloadIsInterruptible(t *testing.T) {
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, os.WriteFile(kubeconfig, []byte(`apiVersion: v1
kind: Config
clusters: [{name: c, cluster: {server: "https://127.0.0.1:1"}}]
users: [{name: u, user: {token: t}}]
contexts: [{name: x, context: {cluster: c, user: u}}]
current-context: x
`), 0o600))

	originalKubeconfig, originalName, originalNamespace, originalBlobURL := opts.KubeConfig, opts.Name, opts.Namespace, blobURL
	name, namespace := "retina-capture", "" // set by the parent capture command
	opts.KubeConfig, opts.Name, opts.Namespace = &kubeconfig, &name, &namespace
	sender := interruptingSender{reached: make(chan struct{})}
	blobStorageSender = sender
	// closed when the command returns, so cleanup doesn't wait for a storage request that will never come
	executed := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-sender.reached:
		case <-executed:
			// If the download reached the blob service, receive from reached too: that orders its reads of the
			// settings before they're restored below (the interrupt signal between them isn't seen as ordering).
			select {
			case <-sender.reached:
			default:
			}
		case <-time.After(5 * time.Second):
			t.Error("the download neither reached the blob service nor returned")
		}
		opts.KubeConfig, opts.Name, opts.Namespace = originalKubeconfig, originalName, originalNamespace
		blobURL, blobStorageSender = originalBlobURL, nil
	})

	cmd := NewDownloadSubCommand()
	cmd.SetArgs([]string{"--blob-url=https://retinatest.blob.core.invalid/captures?sv=2022-11-02&sig=SECRETSIGNATURE"})
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	errc := make(chan error, 1)
	go func() {
		defer close(executed)
		errc <- cmd.Execute()
	}()

	select {
	case err := <-errc:
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, "download interrupted")
	case <-time.After(10 * time.Second):
		t.Fatal("the interrupt was ignored")
	}
}

// If the incomplete archive can't be removed, that's reported. It's still only under its .partial name.
func TestCreateStreamingTarGzArchiveReportsFailedRemoval(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can remove files from a read-only directory")
	}
	logs := observeLogs(t)
	dir := t.TempDir()
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	archive := filepath.Join(dir, "all.tar.gz")

	kubeClient := newDownloadKubeClient(nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Interrupted while listing pods; meanwhile the directory becomes read-only, so the archive can't be removed.
	kubeClient.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		require.NoError(t, os.Chmod(dir, 0o500))
		cancel()
		return true, nil, context.Canceled
	})

	_, err := createStreamingTarGzArchive(ctx, archive, map[Key][]batchv1.Job{{Name: "c", Namespace: "ns"}: nil}, kubeClient, &rest.Config{})
	require.ErrorIs(t, err, context.Canceled)
	warnings := logs.FilterMessage("Failed to remove incomplete archive").All()
	require.Len(t, warnings, 1)
	require.Equal(t, archive+partialFileSuffix, warnings[0].ContextMap()["path"])
	require.FileExists(t, archive+partialFileSuffix)
	require.NoFileExists(t, archive)
}
