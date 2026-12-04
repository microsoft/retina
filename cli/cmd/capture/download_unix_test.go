//go:build !windows

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package capture

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

// interruptibleContextChildEnv makes TestInterruptibleContextSecondSignalEndsTheCLI run as its own child process.
const interruptibleContextChildEnv = "RETINA_TEST_INTERRUPTIBLE_CONTEXT_CHILD"

// firstSignalHandled is printed by the child once the first SIGTERM has cancelled its context.
const firstSignalHandled = "first signal handled"

// The first SIGTERM (or Ctrl+C) only cancels the download, so its cleanup can run; a second one ends the CLI right
// away. Checked in a child process, since the second signal kills it.
func TestInterruptibleContextSecondSignalEndsTheCLI(t *testing.T) {
	if os.Getenv(interruptibleContextChildEnv) == "1" {
		ctx, cancel := interruptibleContext(context.Background())
		defer cancel()
		require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
		<-ctx.Done()
		fmt.Println(firstSignalHandled)
		// The default handling is restored just after the context is cancelled, so keep signalling until it ends the
		// process.
		for range 50 {
			require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
			time.Sleep(100 * time.Millisecond)
		}
		return // only reached if the second signal is ignored
	}

	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestInterruptibleContextSecondSignalEndsTheCLI$", "-test.v") //nolint:gosec // runs this test binary itself
	cmd.Env = append(os.Environ(), interruptibleContextChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	require.Contains(t, string(out), firstSignalHandled, "the first signal must only cancel the context")
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr, "the second signal must end the process")
	status, ok := exitErr.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.True(t, status.Signaled(), "the second signal must end the process")
	require.Equal(t, syscall.SIGTERM, status.Signal())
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
	warnings := logs.FilterMessage("Failed to remove a .partial file; it can be deleted").All()
	require.Len(t, warnings, 1)
	require.Equal(t, archive+partialFileSuffix, warnings[0].ContextMap()["path"])
	require.FileExists(t, archive+partialFileSuffix)
	require.NoFileExists(t, archive)
}

// The .partial file's name doesn't grow with the file's, so a name at the usual 255-byte limit can still be written.
func TestReplaceFileWithALongName(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, strings.Repeat("c", 255-len(".tar.gz"))+".tar.gz")

	require.NoError(t, replaceFile(name, []byte("capture-bytes")))
	got, err := os.ReadFile(name)
	require.NoError(t, err)
	require.Equal(t, "capture-bytes", string(got))
	requireNoPartialFiles(t, dir)
}

// The Linux file check tells a file the download user can't read from a missing one. A file in a directory the user
// can't search can't be seen at all, so it's reported like a missing one (whose error mentions directory permissions).
func TestLinuxFileCheckScriptTellsMissingFromUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any file")
	}
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available on this system")
	}
	dir := t.TempDir()
	readable := filepath.Join(dir, "readable.tar.gz")
	require.NoError(t, os.WriteFile(readable, []byte("capture"), 0o600))
	unreadable := filepath.Join(dir, "unreadable.tar.gz")
	require.NoError(t, os.WriteFile(unreadable, []byte("capture"), 0o000))
	unsearchable := filepath.Join(dir, "unsearchable")
	require.NoError(t, os.Mkdir(unsearchable, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(unsearchable, "hidden.tar.gz"), []byte("capture"), 0o600))
	require.NoError(t, os.Chmod(unsearchable, 0o600)) // readable, but not searchable
	t.Cleanup(func() { _ = os.Chmod(unsearchable, 0o700) })

	for _, tt := range []struct {
		name, path, want string
	}{
		{name: "readable", path: readable, want: fileExistsMarker},
		{name: "not readable", path: unreadable, want: fileNotReadableMarker},
		{name: "missing", path: filepath.Join(dir, "missing.tar.gz"), want: ""},
		{name: "in a directory that can't be searched", path: filepath.Join(unsearchable, "hidden.tar.gz"), want: ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			out, err := exec.CommandContext(t.Context(), shPath, "-c", linuxFileCheckScript, "sh", tt.path).CombinedOutput() //nolint:gosec // fixed test paths
			require.NoError(t, err, string(out))
			require.Equal(t, tt.want, strings.TrimSpace(string(out)))
		})
	}
}

// replaceFile replaces whatever has the file's name, so a symlink placed in the output directory is replaced instead of
// written through.
func TestReplaceFileDoesNotWriteThroughASymlink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	require.NoError(t, os.WriteFile(target, []byte("target"), 0o600))
	link := filepath.Join(dir, "capture.tar.gz")
	require.NoError(t, os.Symlink(target, link))

	require.NoError(t, replaceFile(link, []byte("capture-bytes")))
	info, err := os.Lstat(link)
	require.NoError(t, err)
	require.True(t, info.Mode().IsRegular(), "the symlink must be replaced by a regular file")
	got, err := os.ReadFile(target)
	require.NoError(t, err)
	require.Equal(t, "target", string(got), "the symlink's target must not be written")
}

// If the output location can't be used, e.g. because a path component is a file, "download --all" fails before
// downloading anything. (On Windows, such a path is reported as not found, and creating the archive fails instead.)
func TestCreateStreamingTarGzArchiveFailsForAnUnusableOutputPath(t *testing.T) {
	notADirectory := filepath.Join(t.TempDir(), "file")
	require.NoError(t, os.WriteFile(notADirectory, nil, 0o600))
	kubeClient := newDownloadKubeClient(nil)

	saved, err := createStreamingTarGzArchive(context.Background(), filepath.Join(notADirectory, "all.tar.gz"),
		map[Key][]batchv1.Job{{Name: "c", Namespace: "ns"}: nil}, kubeClient, &rest.Config{})
	require.ErrorIs(t, err, syscall.ENOTDIR)
	require.ErrorContains(t, err, "failed to create archive file: checking whether")
	require.False(t, saved)
	require.Zero(t, countDownloadPodCreates(kubeClient))
}
