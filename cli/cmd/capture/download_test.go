// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package capture

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/storage"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	pkgcapture "github.com/microsoft/retina/pkg/capture"
	captureConstants "github.com/microsoft/retina/pkg/capture/constants"
	captureUtils "github.com/microsoft/retina/pkg/capture/utils"
	"github.com/microsoft/retina/pkg/label"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	clienttesting "k8s.io/client-go/testing"
)

const (
	testCapture  = "test-capture"
	testFile     = "test-file"
	cmdCommand   = "cmd"
	shellCommand = "sh"
	// testHostPathBaseDir is the base directory of the "/tmp/captures" host path used by the tests.
	testHostPathBaseDir = "/tmp"
	// testCustomBaseDir is a non-default host path base directory.
	testCustomBaseDir = "/mnt/captures"
)

func NewLinuxNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				"kubernetes.io/hostname": name,
			},
		},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{
				OperatingSystem: "linux",
				OSImage:         "Ubuntu 20.04 LTS",
			},
		},
	}
}

func NewWindowsNode(name string) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
			Labels: map[string]string{
				"kubernetes.io/hostname": name,
				"kubernetes.io/os":       "windows",
			},
		},
		Status: corev1.NodeStatus{
			NodeInfo: corev1.NodeSystemInfo{
				OperatingSystem: "windows",
				OSImage:         "Windows Server 2022 Datacenter",
			},
		},
	}
}

func NewDownloadNamespace(name string) *corev1.Namespace {
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: name,
		},
	}
}

func NewCapturePodsWithStatus(captureName, namespace, nodeName string, status corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      captureName + "-" + nodeName,
			Namespace: namespace,
			Labels: map[string]string{
				label.CaptureNameLabel: captureName,
			},
			Annotations: map[string]string{
				captureConstants.CaptureHostPathAnnotationKey: "/tmp/captures",
				captureConstants.CaptureFilenameAnnotationKey: "capture-" + nodeName,
			},
		},
		Spec: corev1.PodSpec{
			NodeName: nodeName,
		},
		Status: corev1.PodStatus{
			Phase: status,
		},
	}
}

// newDownloadPod returns a download pod of the capture captureName in the given phase.
func newDownloadPod(captureName, namespace string, phase corev1.PodPhase) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      captureName + "-download-" + strings.ToLower(string(phase)),
			Namespace: namespace,
			Labels:    captureUtils.GetDownloadLabelsFromCaptureName(captureName),
		},
		Status: corev1.PodStatus{Phase: phase},
	}
}

func newDownloadKubeClient(objects []runtime.Object) *fake.Clientset {
	if objects == nil {
		objects = []runtime.Object{
			NewLinuxNode("linux-node-1"),
			NewWindowsNode("windows-node-1"),
			NewDownloadNamespace("default"),
			NewDownloadNamespace("capture-test"),
		}
	}

	kubeClient := fake.NewClientset(objects...)

	// Mock pod creation for download pods
	kubeClient.PrependReactor("create", "pods", func(action clienttesting.Action) (handled bool, ret runtime.Object, err error) {
		createAction, ok := action.(clienttesting.CreateAction)
		if !ok {
			return false, nil, fmt.Errorf("%w: expected CreateAction", ErrCreateDownloadPod)
		}
		pod := createAction.GetObject().(*corev1.Pod)

		// Simulate pod running after creation
		pod.Status.Phase = corev1.PodRunning
		return false, pod, nil
	})

	return kubeClient
}

func TestDownloadFromCluster(t *testing.T) {
	tempDir := t.TempDir()

	// Set global variables for testing
	originalCaptureName := captureName
	originalOutputPath := outputPath
	captureName = testCapture
	outputPath = tempDir
	defer func() {
		captureName = originalCaptureName
		outputPath = originalOutputPath
	}()

	testCases := []struct {
		name          string
		namespace     string
		setupObjects  func() []runtime.Object
		wantErr       bool
		expectedError string
	}{
		{
			name:      "successful capture pods found",
			namespace: "default",
			setupObjects: func() []runtime.Object {
				return []runtime.Object{
					NewLinuxNode("linux-node-1"),
					NewWindowsNode("windows-node-1"),
					NewDownloadNamespace("default"),
					NewCapturePodsWithStatus(testCapture, "default", "linux-node-1", corev1.PodSucceeded),
					NewCapturePodsWithStatus(testCapture, "default", "windows-node-1", corev1.PodSucceeded),
				}
			},
			wantErr:       false,
			expectedError: "",
		},
		{
			name:      "no capture pods found",
			namespace: "default",
			setupObjects: func() []runtime.Object {
				return []runtime.Object{
					NewLinuxNode("linux-node-1"),
					NewDownloadNamespace("default"),
				}
			},
			wantErr:       true,
			expectedError: "no pod found for job",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objects := tc.setupObjects()
			kubeClient := newDownloadKubeClient(objects)

			ctx := context.Background()

			// We can't easily test the full downloadFromCluster function due to
			// its dependency on creating actual Kubernetes clients, so we'll focus
			// on testing the service methods and individual functions
			pods, err := getCapturePods(ctx, kubeClient, captureName, tc.namespace)

			if tc.wantErr && err == nil {
				t.Errorf("Expected error for test case %s, but got none", tc.name)
			}
			if tc.wantErr && err != nil && tc.expectedError != "" && !strings.Contains(err.Error(), tc.expectedError) {
				t.Errorf("Expected error message to contain %q, but got %q", tc.expectedError, err.Error())
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Unexpected error for test case %s: %v", tc.name, err)
			}
			if !tc.wantErr && (pods == nil || len(pods.Items) == 0) {
				t.Errorf("Expected to find capture pods for %s, but got none", tc.name)
			}

			// Validate pod properties
			for _, pod := range pods.Items {
				if pod.Status.Phase != corev1.PodSucceeded {
					t.Errorf("Expected pod phase to be Succeeded, got %s", pod.Status.Phase)
				}

				if pod.Labels[label.CaptureNameLabel] != captureName {
					t.Errorf("Expected pod to have capture name label %s, got %s",
						captureName, pod.Labels[label.CaptureNameLabel])
				}

				// Validate required annotations exist
				if _, ok := pod.Annotations[captureConstants.CaptureHostPathAnnotationKey]; !ok {
					t.Errorf("Expected pod to have host path annotation")
				}

				if _, ok := pod.Annotations[captureConstants.CaptureFilenameAnnotationKey]; !ok {
					t.Errorf("Expected pod to have filename annotation")
				}
			}

			t.Logf("Successfully found %d capture pods for %s", len(pods.Items), tc.name)
		})
	}
}

// requireNoPartialFiles fails if a .partial file was left in dir.
func requireNoPartialFiles(t *testing.T, dir string) {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, "*"+partialFileSuffix))
	require.NoError(t, err)
	require.Empty(t, matches, "no .partial file may be left")
}

// countDownloadPodCreates returns how many pods were created through kubeClient.
func countDownloadPodCreates(kubeClient *fake.Clientset) int {
	var n int
	for _, action := range kubeClient.Actions() {
		if _, ok := action.(clienttesting.CreateAction); ok && action.GetResource().Resource == "pods" {
			n++
		}
	}
	return n
}

// useKubeClient makes the cluster downloads use kubeClient instead of a client of a real cluster.
func useKubeClient(t *testing.T, kubeClient kubernetes.Interface) {
	t.Helper()
	original := newKubeClient
	newKubeClient = func(*rest.Config) (kubernetes.Interface, error) { return kubeClient, nil }
	t.Cleanup(func() { newKubeClient = original })
}

// If no client can be built from the kubeconfig (here, its CA file is missing), the cluster downloads fail before
// they start.
func TestClusterDownloadsFailWithAnUnusableKubeconfig(t *testing.T) {
	originalOutputPath := outputPath
	outputPath = t.TempDir()
	t.Cleanup(func() { outputPath = originalOutputPath })
	config := &rest.Config{
		Host:            "https://127.0.0.1:1",
		TLSClientConfig: rest.TLSClientConfig{CAFile: filepath.Join(t.TempDir(), "missing-ca.crt")},
	}

	require.ErrorContains(t, downloadFromCluster(context.Background(), config, "ns"), "failed to initialize k8s client")
	require.ErrorContains(t, downloadAllCaptures(context.Background(), config, "ns"), "failed to initialize k8s client")
	entries, err := os.ReadDir(outputPath)
	require.NoError(t, err)
	require.Empty(t, entries)

	// Without the missing CA file, the client is built (without contacting the cluster).
	config.TLSClientConfig = rest.TLSClientConfig{Insecure: true}
	kubeClient, err := newKubeClient(config)
	require.NoError(t, err)
	require.NotNil(t, kubeClient)
}

// "download --name" replaces existing files with complete ones only. After an interrupt, it fails without downloading
// another file and keeps the complete files it has written, even when the interrupt comes after the last file was read.
func TestDownloadByName(t *testing.T) {
	originalBaseDir, originalCaptureName, originalOutputPath := opts.hostPathBaseDir, captureName, outputPath
	t.Cleanup(func() {
		opts.hostPathBaseDir, captureName, outputPath = originalBaseDir, originalCaptureName, originalOutputPath
	})
	opts.hostPathBaseDir, captureName = testHostPathBaseDir, testCaptureName

	nodes := []string{"node-a", "node-b"}
	// setup returns a client with a capture pod per node, and the capture's output directory, where each node's file
	// already exists with "old" in it.
	setup := func(t *testing.T) (*fake.Clientset, string) {
		outputPath = t.TempDir()
		dir := filepath.Join(outputPath, testCaptureName)
		require.NoError(t, os.MkdirAll(dir, 0o700))
		objects := make([]runtime.Object, 0, 2*len(nodes))
		for _, node := range nodes {
			objects = append(objects, NewLinuxNode(node), NewCapturePodsWithStatus(testCaptureName, "ns", node, corev1.PodSucceeded))
			require.NoError(t, os.WriteFile(filepath.Join(dir, "capture-"+node+".tar.gz"), []byte("old"), 0o600))
		}
		kubeClient := fake.NewClientset(objects...)
		useKubeClient(t, kubeClient)
		return kubeClient, dir
	}
	requireFiles := func(t *testing.T, dir string, want func(node string) string) {
		t.Helper()
		for _, node := range nodes {
			got, err := os.ReadFile(filepath.Join(dir, "capture-"+node+".tar.gz"))
			require.NoError(t, err)
			require.Equal(t, want(node), string(got), node)
		}
		requireNoPartialFiles(t, dir)
	}
	newContent := func(node string) string { return "new-" + node }

	t.Run("not interrupted", func(t *testing.T) {
		kubeClient, dir := setup(t)
		fakeDownloadsWith(t, kubeClient, func(_ context.Context, pod *corev1.Pod) (string, error) {
			return newContent(pod.Spec.NodeName), nil
		})

		require.NoError(t, downloadFromCluster(context.Background(), &rest.Config{}, "ns"))
		requireFiles(t, dir, newContent)
	})

	t.Run("interrupted while a file is read", func(t *testing.T) {
		kubeClient, dir := setup(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fakeDownloadsWith(t, kubeClient, func(ctx context.Context, _ *corev1.Pod) (string, error) {
			cancel()
			return "", ctx.Err()
		})

		err := downloadFromCluster(ctx, &rest.Config{}, "ns")
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, countDownloadPodCreates(kubeClient), "no other file may be downloaded")
		requireFiles(t, dir, func(string) string { return "old" })
	})

	t.Run("interrupted after the last file was read", func(t *testing.T) {
		kubeClient, dir := setup(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		fakeDownloadsWith(t, kubeClient, func(_ context.Context, pod *corev1.Pod) (string, error) {
			return newContent(pod.Spec.NodeName), nil
		})
		// Ctrl+C while the last download pod is deleted, once every file was read.
		var deletes int
		kubeClient.PrependReactor(deleteVerb, "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
			deletes++
			if deletes == len(nodes) {
				cancel()
			}
			return false, nil, nil
		})

		err := downloadFromCluster(ctx, &rest.Config{}, "ns")
		require.ErrorIs(t, err, context.Canceled, "an interrupt must not be reported as success")
		require.ErrorContains(t, err, "download interrupted")
		requireFiles(t, dir, newContent)
	})
}

// If a file can't be written, flushed to disk or put in place, replaceFile fails, says which, keeps the previous file and
// leaves no .partial file behind. A file is flushed to disk before it gets its name.
func TestReplaceFile(t *testing.T) {
	t.Run("the temporary file can't be created", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "missing")

		err := replaceFile(filepath.Join(missing, "capture.tar.gz"), []byte("capture-bytes"))
		require.ErrorIs(t, err, fs.ErrNotExist)
		require.ErrorContains(t, err, "creating a temporary file for")
		require.NoDirExists(t, missing)
	})

	t.Run("the file can't be put in place", func(t *testing.T) {
		dir := t.TempDir()
		// The rename fails: a directory has the file's name.
		taken := filepath.Join(dir, "capture.tar.gz")
		require.NoError(t, os.Mkdir(taken, 0o700))

		err := replaceFile(taken, []byte("capture-bytes"))
		require.ErrorContains(t, err, "saving "+taken)
		require.DirExists(t, taken)
		requireNoPartialFiles(t, dir)
	})

	t.Run("the file is flushed to disk before it gets its name", func(t *testing.T) {
		name := filepath.Join(t.TempDir(), "capture.tar.gz")
		require.NoError(t, os.WriteFile(name, []byte("old"), 0o600))
		original := syncFile
		var syncs int
		syncFile = func(f *os.File) error {
			syncs++
			got, err := os.ReadFile(name)
			require.NoError(t, err)
			require.Equal(t, "old", string(got), "the file must be flushed before it gets its name")
			return original(f)
		}
		t.Cleanup(func() { syncFile = original })

		require.NoError(t, replaceFile(name, []byte("capture-bytes")))
		require.Equal(t, 1, syncs)
		got, err := os.ReadFile(name)
		require.NoError(t, err)
		require.Equal(t, "capture-bytes", string(got))
	})

	t.Run("the file can't be flushed to disk", func(t *testing.T) {
		dir := t.TempDir()
		name := filepath.Join(dir, "capture.tar.gz")
		require.NoError(t, os.WriteFile(name, []byte("old"), 0o600))
		original := syncFile
		syncFile = func(*os.File) error { return errDiskFull }
		t.Cleanup(func() { syncFile = original })

		err := replaceFile(name, []byte("capture-bytes"))
		require.ErrorIs(t, err, errDiskFull)
		require.ErrorContains(t, err, "saving "+name)
		got, readErr := os.ReadFile(name)
		require.NoError(t, readErr)
		require.Equal(t, "old", string(got), "the previous file is kept")
		requireNoPartialFiles(t, dir)
	})
}

func TestGetNodeOS(t *testing.T) {
	testCases := []struct {
		name     string
		node     *corev1.Node
		expected NodeOS
		wantErr  bool
	}{
		{
			name:     "Linux node",
			node:     NewLinuxNode("linux-test"),
			expected: Linux,
			wantErr:  false,
		},
		{
			name:     "Windows node",
			node:     NewWindowsNode("windows-test"),
			expected: Windows,
			wantErr:  false,
		},
		{
			name: "Unknown OS node",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "unknown-test"},
				Status: corev1.NodeStatus{
					NodeInfo: corev1.NodeSystemInfo{
						OperatingSystem: "darwin",
					},
				},
			},
			expected: nil, // nil for unknown OS
			wantErr:  true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := getNodeOS(tc.node)

			if tc.wantErr && err == nil {
				t.Errorf("Expected error for %s, but got none", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Unexpected error for %s: %v", tc.name, err)
			}
			if result != tc.expected {
				t.Errorf("Expected %v, got %v for %s", tc.expected, result, tc.name)
			}
		})
	}
}

func TestGetDownloadCmd(t *testing.T) {
	testCases := []struct {
		name     string
		node     *corev1.Node
		hostPath string
		fileName string
		wantErr  bool
		validate func(*testing.T, *DownloadCmd, error)
	}{
		{
			name:     "Linux node download cmd",
			node:     NewLinuxNode("linux-test"),
			hostPath: "/tmp/captures",
			fileName: testCapture,
			wantErr:  false,
			validate: func(t *testing.T, cmd *DownloadCmd, err error) {
				if err != nil {
					t.Fatalf("Expected no error, got: %v", err)
				}
				if cmd == nil {
					t.Fatal("Expected DownloadCmd, got nil")
				}
				if !strings.Contains(cmd.ContainerImage, "busybox") {
					t.Errorf("Expected Linux container image to contain 'busybox', got %s", cmd.ContainerImage)
				}
				if !strings.Contains(cmd.SrcFilePath, "/host/tmp/captures/"+testCapture+".tar.gz") {
					t.Errorf("Expected Linux source file path to match pattern, got %s", cmd.SrcFilePath)
				}
				if cmd.MountPath != "/host/tmp" {
					t.Errorf("Expected Linux mount path '/host/tmp', got %s", cmd.MountPath)
				}
				if len(cmd.KeepAliveCommand) == 0 || cmd.KeepAliveCommand[0] != shellCommand {
					t.Errorf("Expected Linux keep alive command to start with 'sh', got %v", cmd.KeepAliveCommand)
				}
				wantCheckCmd := []string{"sh", "-c", linuxFileCheckScript, "sh", cmd.SrcFilePath}
				if !slices.Equal(cmd.FileCheckCommand, wantCheckCmd) {
					t.Errorf("Expected Linux file check command %v, got %v", wantCheckCmd, cmd.FileCheckCommand)
				}
				if len(cmd.FileReadCommand) == 0 || cmd.FileReadCommand[0] != "cat" {
					t.Errorf("Expected Linux file read command to start with 'cat', got %v", cmd.FileReadCommand)
				}
			},
		},
		{
			name:     "Windows node download cmd",
			node:     NewWindowsNode("windows-test"),
			hostPath: "/tmp/captures",
			fileName: testCapture,
			wantErr:  false,
			validate: func(t *testing.T, cmd *DownloadCmd, err error) {
				if err != nil {
					t.Fatalf("Expected no error, got: %v", err)
				}
				if cmd == nil {
					t.Fatal("Expected DownloadCmd, got nil")
				}
				if !strings.Contains(cmd.ContainerImage, "nanoserver") {
					t.Errorf("Expected Windows container image to contain 'nanoserver', got %s", cmd.ContainerImage)
				}
				if !strings.Contains(cmd.SrcFilePath, "C:\\host\\tmp\\captures\\"+testCapture+".tar.gz") {
					t.Errorf("Expected Windows source file path to match pattern, got %s", cmd.SrcFilePath)
				}
				if cmd.MountPath != "C:\\host\\tmp" {
					t.Errorf("Expected Windows mount path 'C:\\host\\tmp', got %s", cmd.MountPath)
				}
				if len(cmd.KeepAliveCommand) == 0 || cmd.KeepAliveCommand[0] != cmdCommand {
					t.Errorf("Expected Windows keep alive command to start with 'cmd', got %v", cmd.KeepAliveCommand)
				}
				wantCheckCmd := []string{"cmd", "/c", "if", "exist", cmd.SrcFilePath, "echo", fileExistsMarker}
				if !slices.Equal(cmd.FileCheckCommand, wantCheckCmd) {
					t.Errorf("Expected Windows file check command %v, got %v", wantCheckCmd, cmd.FileCheckCommand)
				}
				if len(cmd.FileReadCommand) == 0 || cmd.FileReadCommand[0] != cmdCommand {
					t.Errorf("Expected Windows file read command to start with 'cmd', got %v", cmd.FileReadCommand)
				}
			},
		},
		{
			name:     "hostPath with shell metacharacters is rejected",
			node:     NewLinuxNode("linux-test"),
			hostPath: "pwn$(id>proof.txt)",
			fileName: testCapture,
			wantErr:  true,
			validate: func(t *testing.T, cmd *DownloadCmd, err error) {
				if !errors.Is(err, ErrUnsafeDownloadPath) {
					t.Errorf("Expected ErrUnsafeDownloadPath, got: %v", err)
				}
				if cmd != nil {
					t.Errorf("Expected nil DownloadCmd, got %v", cmd)
				}
			},
		},
		{
			name:     "hostPath with cmd.exe operators is rejected regardless of node OS",
			node:     NewWindowsNode("windows-test"),
			hostPath: "pwn&whoami>proof.txt",
			fileName: testCapture,
			wantErr:  true,
			validate: func(t *testing.T, cmd *DownloadCmd, err error) {
				if !errors.Is(err, ErrUnsafeDownloadPath) {
					t.Errorf("Expected ErrUnsafeDownloadPath, got: %v", err)
				}
				if cmd != nil {
					t.Errorf("Expected nil DownloadCmd, got %v", cmd)
				}
			},
		},
		{
			name:     "fileName with shell metacharacters is rejected",
			node:     NewWindowsNode("windows-test"),
			hostPath: "/tmp/captures",
			fileName: "pwn&whoami",
			wantErr:  true,
			validate: func(t *testing.T, cmd *DownloadCmd, err error) {
				if !errors.Is(err, ErrUnsafeDownloadPath) {
					t.Errorf("Expected ErrUnsafeDownloadPath, got: %v", err)
				}
				if cmd != nil {
					t.Errorf("Expected nil DownloadCmd, got %v", cmd)
				}
			},
		},
		{
			name:     "fileName with path traversal is rejected",
			node:     NewLinuxNode("linux-test"),
			hostPath: "/tmp/captures",
			fileName: "../../escape",
			wantErr:  true,
			validate: func(t *testing.T, cmd *DownloadCmd, err error) {
				if !errors.Is(err, ErrUnsafeDownloadPath) {
					t.Errorf("Expected ErrUnsafeDownloadPath, got: %v", err)
				}
				if cmd != nil {
					t.Errorf("Expected nil DownloadCmd, got %v", cmd)
				}
			},
		},
		{
			name:     "fileName with backslash path traversal is rejected on Windows node",
			node:     NewWindowsNode("windows-test"),
			hostPath: "/tmp/captures",
			fileName: `..\..\escape`,
			wantErr:  true,
			validate: func(t *testing.T, cmd *DownloadCmd, err error) {
				if !errors.Is(err, ErrUnsafeDownloadPath) {
					t.Errorf("Expected ErrUnsafeDownloadPath, got: %v", err)
				}
				if cmd != nil {
					t.Errorf("Expected nil DownloadCmd, got %v", cmd)
				}
			},
		},
		{
			name:     "hostPath outside the base directory is rejected",
			node:     NewLinuxNode("linux-test"),
			hostPath: "/",
			fileName: testCapture,
			wantErr:  true,
			validate: func(t *testing.T, cmd *DownloadCmd, err error) {
				require.ErrorIs(t, err, ErrUnsafeDownloadPath)
				require.ErrorIs(t, err, pkgcapture.ErrHostPathEscapesBase)
				require.Nil(t, cmd)
			},
		},
		{
			name:     "hostPath with backslash traversal is rejected on Windows node",
			node:     NewWindowsNode("windows-test"),
			hostPath: `/tmp/captures\..\..\Windows`,
			fileName: testCapture,
			wantErr:  true,
			validate: func(t *testing.T, cmd *DownloadCmd, err error) {
				require.ErrorIs(t, err, ErrUnsafeDownloadPath)
				require.ErrorIs(t, err, pkgcapture.ErrHostPathTraversal)
				require.Nil(t, cmd)
			},
		},
		{
			name:     "hostPath is cleaned before use",
			node:     NewWindowsNode("windows-test"),
			hostPath: "/tmp//captures/",
			fileName: testCapture,
			validate: func(t *testing.T, cmd *DownloadCmd, err error) {
				require.NoError(t, err)
				require.Equal(t, testHostPathBaseDir, cmd.HostPath)
				require.Equal(t, `C:\host\tmp`, cmd.MountPath)
				require.Equal(t, `C:\host\tmp\captures\`+testCapture+".tar.gz", cmd.SrcFilePath)
			},
		},
		{
			name: "Unsupported node OS",
			node: &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "unsupported-test"},
				Status: corev1.NodeStatus{
					NodeInfo: corev1.NodeSystemInfo{
						OperatingSystem: "darwin",
					},
				},
			},
			hostPath: "/tmp/captures",
			fileName: testCapture,
			wantErr:  true,
			validate: func(t *testing.T, cmd *DownloadCmd, err error) {
				if err == nil {
					t.Fatal("Expected error for unsupported OS, got nil")
				}
				if cmd != nil {
					t.Errorf("Expected nil DownloadCmd for unsupported OS, got %v", cmd)
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := getDownloadCmd(tc.node, tc.hostPath, tc.fileName, testHostPathBaseDir)
			tc.validate(t, result, err)
		})
	}
}

// The download pod mounts only the host path base directory and reads the capture file through its path relative to
// it, so a symlink planted under the base directory can't make the kubelet mount another node directory.
func TestGetDownloadCmdMountsOnlyTheBaseDir(t *testing.T) {
	const fileName = "cap-node-1"
	cases := []struct {
		name          string
		node          *corev1.Node
		hostPath      string
		baseDir       string
		wantMountPath string
		wantSrcPath   string
	}{
		{
			name:          "linux, default base",
			node:          NewLinuxNode("linux-test"),
			hostPath:      pkgcapture.DefaultHostPathBaseDir + "/retina",
			baseDir:       "",
			wantMountPath: "/host/var/log/retina/captures",
			wantSrcPath:   "/host/var/log/retina/captures/retina/" + fileName + ".tar.gz",
		},
		{
			name:          "linux, the base directory itself",
			node:          NewLinuxNode("linux-test"),
			hostPath:      testCustomBaseDir,
			baseDir:       testCustomBaseDir,
			wantMountPath: "/host/mnt/captures",
			wantSrcPath:   "/host/mnt/captures/" + fileName + ".tar.gz",
		},
		{
			name:          "linux, root base",
			node:          NewLinuxNode("linux-test"),
			hostPath:      "/a/b",
			baseDir:       "/",
			wantMountPath: "/host",
			wantSrcPath:   "/host/a/b/" + fileName + ".tar.gz",
		},
		{
			name:          "windows, custom base",
			node:          NewWindowsNode("windows-test"),
			hostPath:      "/mnt/captures/retina",
			baseDir:       "/mnt/captures/",
			wantMountPath: `C:\host\mnt\captures`,
			wantSrcPath:   `C:\host\mnt\captures\retina\` + fileName + ".tar.gz",
		},
		{
			name:          "windows, root base",
			node:          NewWindowsNode("windows-test"),
			hostPath:      "/a/b",
			baseDir:       "/",
			wantMountPath: `C:\host`,
			wantSrcPath:   `C:\host\a\b\` + fileName + ".tar.gz",
		},
	}

	for i := range cases {
		tt := &cases[i]
		t.Run(tt.name, func(t *testing.T) {
			wantHostPath, err := pkgcapture.ValidateHostPathBaseDir(tt.baseDir)
			require.NoError(t, err)

			cmd, err := getDownloadCmd(tt.node, tt.hostPath, fileName, tt.baseDir)
			require.NoError(t, err)
			require.Equal(t, wantHostPath, cmd.HostPath)
			require.Equal(t, tt.wantMountPath, cmd.MountPath)
			require.Equal(t, tt.wantSrcPath, cmd.SrcFilePath)
		})
	}
}

// A capture created with a custom base directory downloads when the same --host-path-base-dir is passed: its path
// passes the check and the download pod mounts that base directory, read-only.
func TestDownloadWithCustomHostPathBaseDir(t *testing.T) {
	ctx := context.Background()
	kubeClient := newDownloadKubeClient([]runtime.Object{NewLinuxNode("test-node"), NewDownloadNamespace("test-namespace")})

	cmd := NewDownloadSubCommand()
	originalBaseDir := opts.hostPathBaseDir
	t.Cleanup(func() { opts.hostPathBaseDir = originalBaseDir })
	require.NoError(t, cmd.ParseFlags([]string{"--host-path-base-dir", testCustomBaseDir}))

	// downloadFromCluster and downloadAllCaptures build their DownloadService the same way.
	service := NewDownloadService(kubeClient, &rest.Config{}, "test-namespace", opts.hostPathBaseDir)
	node, err := kubeClient.CoreV1().Nodes().Get(ctx, "test-node", metav1.GetOptions{})
	require.NoError(t, err)

	downloadCmd, err := getDownloadCmd(node, testCustomBaseDir+"/retina", testCapture, service.hostPathBaseDir)
	require.NoError(t, err)
	require.Equal(t, "/host/mnt/captures/retina/"+testCapture+".tar.gz", downloadCmd.SrcFilePath)

	pod, err := service.createDownloadPod(ctx, "test-node", testCapture, downloadCmd)
	require.NoError(t, err)
	require.Equal(t, testCustomBaseDir, pod.Spec.Volumes[0].HostPath.Path)
	require.True(t, pod.Spec.Containers[0].VolumeMounts[0].ReadOnly)

	// Without the flag, the same capture is refused before any pod is created, with a hint to pass it.
	_, err = getDownloadCmd(node, testCustomBaseDir+"/retina", testCapture, DefaultHostPathBaseDir)
	require.ErrorIs(t, err, ErrUnsafeDownloadPath)
	require.ErrorContains(t, err, "--host-path-base-dir")
}

// TestLinuxFileCheckScriptResistsInjection runs the actual linuxFileCheckScript
// via sh -c against real files, verifying the $1 positional-parameter pattern
// (RETINA-002) is immune to shell injection at runtime, not just that its
// argv shape looks right.
func TestLinuxFileCheckScriptResistsInjection(t *testing.T) {
	shPath, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not available on this system")
	}

	dir := t.TempDir()
	existingFile := filepath.Join(dir, "exists.txt")
	if err := os.WriteFile(existingFile, []byte("data"), 0o600); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}
	spaceFile := filepath.Join(dir, "job name.txt")
	if err := os.WriteFile(spaceFile, []byte("data"), 0o600); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}
	unicodeFile := filepath.Join(dir, "captüre.txt")
	if err := os.WriteFile(unicodeFile, []byte("data"), 0o600); err != nil {
		t.Fatalf("failed to create test file: %v", err)
	}
	proofFile := filepath.Join(dir, "pwned")

	testCases := []struct {
		name       string
		srcPath    string
		wantMarker bool
	}{
		{
			name:       "existing readable file reports found",
			srcPath:    existingFile,
			wantMarker: true,
		},
		{
			name:       "missing file reports not found",
			srcPath:    filepath.Join(dir, "missing.txt"),
			wantMarker: false,
		},
		{
			name:       "path with embedded space is found",
			srcPath:    spaceFile,
			wantMarker: true,
		},
		{
			name:       "path with unicode is found",
			srcPath:    unicodeFile,
			wantMarker: true,
		},
		{
			name:       "shell metacharacter payload is treated as a literal filename",
			srcPath:    filepath.Join(dir, "pwn$(touch "+proofFile+")"),
			wantMarker: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// tc.srcPath is a fixed, test-controlled value (never user input); the
			// point of this test is to exec it and prove it can't inject shell syntax.
			cmd := exec.CommandContext(t.Context(), shPath, "-c", linuxFileCheckScript, "sh", tc.srcPath) // #nosec G204
			output, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("script execution failed: %v (output: %s)", err, output)
			}

			gotMarker := strings.Contains(string(output), fileExistsMarker)
			if gotMarker != tc.wantMarker {
				t.Errorf("expected marker=%v, got output %q", tc.wantMarker, output)
			}
		})
	}

	if _, err := os.Stat(proofFile); err == nil {
		t.Fatal("payload was executed: proof file was created, injection succeeded")
	}
}

func TestGetWindowsContainerImage(t *testing.T) {
	testCases := []struct {
		name           string
		osImage        string
		expectedSuffix string
	}{
		{
			name:           "Windows Server 2022",
			osImage:        "Windows Server 2022 Datacenter",
			expectedSuffix: "ltsc2022",
		},
		{
			name:           "Windows Server 2025",
			osImage:        "Windows Server 2025 Datacenter",
			expectedSuffix: "ltsc2025",
		},
		{
			name:           "Unknown Windows version",
			osImage:        "Windows Server Unknown",
			expectedSuffix: "ltsc2022", // Default
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			node := &corev1.Node{
				ObjectMeta: metav1.ObjectMeta{Name: "test-node"},
				Status: corev1.NodeStatus{
					NodeInfo: corev1.NodeSystemInfo{
						OSImage: tc.osImage,
					},
				},
			}

			result := getWindowsContainerImage(node)
			expectedImage := "mcr.microsoft.com/windows/nanoserver:" + tc.expectedSuffix

			if result != expectedImage {
				t.Errorf("Expected %s, got %s", expectedImage, result)
			}
		})
	}
}

func TestDownloadService(t *testing.T) {
	kubeClient := newDownloadKubeClient(nil)
	config := &rest.Config{}
	namespace := "test-namespace"

	service := NewDownloadService(kubeClient, config, namespace, testHostPathBaseDir)

	// Test service creation
	if service == nil {
		t.Fatal("Expected service to be created, got nil")
	}

	if service.config != config {
		t.Error("Expected config to match")
	}
	if service.namespace != namespace {
		t.Error("Expected namespace to match")
	}
}

func TestGetCapturePods(t *testing.T) {
	testCases := []struct {
		name          string
		captureName   string
		namespace     string
		setupPods     func() []runtime.Object
		expectedCount int
		wantErr       bool
	}{
		{
			name:        "find capture pods successfully",
			captureName: testCapture,
			namespace:   "default",
			setupPods: func() []runtime.Object {
				return []runtime.Object{
					NewCapturePodsWithStatus(testCapture, "default", "node1", corev1.PodSucceeded),
					NewCapturePodsWithStatus(testCapture, "default", "node2", corev1.PodSucceeded),
				}
			},
			expectedCount: 2,
			wantErr:       false,
		},
		{
			name:        "no capture pods found",
			captureName: "nonexistent-capture",
			namespace:   "default",
			setupPods: func() []runtime.Object {
				return []runtime.Object{}
			},
			expectedCount: 0,
			wantErr:       true,
		},
		{
			// Download pods have the capture-name label too; one can be left over, e.g. after the CLI was killed.
			name:        "download pods aren't capture pods",
			captureName: testCapture,
			namespace:   "default",
			setupPods: func() []runtime.Object {
				labelled := NewCapturePodsWithStatus(testCapture, "default", "node1", corev1.PodSucceeded)
				labelled.Labels = captureUtils.GetContainerLabelsFromCaptureName(testCapture)
				return []runtime.Object{
					labelled,
					NewCapturePodsWithStatus(testCapture, "default", "node2", corev1.PodSucceeded), // no app label
					newDownloadPod(testCapture, "default", corev1.PodFailed),
					newDownloadPod(testCapture, "default", corev1.PodRunning),
				}
			},
			expectedCount: 2,
		},
		{
			name:        "only a download pod",
			captureName: testCapture,
			namespace:   "default",
			setupPods: func() []runtime.Object {
				return []runtime.Object{newDownloadPod(testCapture, "default", corev1.PodFailed)}
			},
			wantErr: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			objects := tc.setupPods()
			kubeClient := newDownloadKubeClient(objects)

			ctx := context.Background()
			pods, err := getCapturePods(ctx, kubeClient, tc.captureName, tc.namespace)

			if tc.wantErr && err == nil {
				t.Errorf("Expected error for %s, but got none", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Unexpected error for %s: %v", tc.name, err)
			}
			if !tc.wantErr && len(pods.Items) != tc.expectedCount {
				t.Errorf("Expected %d pods, got %d", tc.expectedCount, len(pods.Items))
			}
		})
	}
}

var (
	errNoSuchHost      = errors.New("dial tcp: no such host")
	errConnectionReset = errors.New("read: connection reset by peer")
)

// failingSender fails every request the way http.Client does when no response is received (DNS, connection, TLS,
// timeout): with a *url.Error that carries the full request URL, SAS token included.
type failingSender struct{}

func (failingSender) Send(_ *storage.Client, req *http.Request) (*http.Response, error) {
	return nil, &url.Error{Op: req.Method, URL: req.URL.String(), Err: errNoSuchHost}
}

// blobPrefix is the --name used for the blob listing; the listed blob below starts with it.
const blobPrefix = "capture"

const listBlobsResponse = `<?xml version="1.0" encoding="utf-8"?>
<EnumerationResults ServiceEndpoint="https://retinatest.blob.core.invalid/" ContainerName="captures">
<Prefix>capture</Prefix>
<Blobs><Blob><Name>capture-node-1.tar.gz</Name><Properties><Content-Length>4</Content-Length><BlobType>BlockBlob</BlobType></Properties></Blob></Blobs>
<NextMarker />
</EnumerationResults>`

// listingSender lists one blob (or names, if set) and passes every other request to getBlob.
type listingSender struct {
	names   []string
	getBlob func(*http.Request) (*http.Response, error)
}

// listComp is the comp query value of a List Blobs request.
const listComp = "list"

func (s listingSender) Send(_ *storage.Client, req *http.Request) (*http.Response, error) {
	if req.URL.Query().Get("comp") == listComp {
		list := listBlobsResponse
		if s.names != nil {
			var blobs strings.Builder
			for _, name := range s.names {
				blobs.WriteString("<Blob><Name>" + name + "</Name><Properties><BlobType>BlockBlob</BlobType></Properties></Blob>")
			}
			list = `<?xml version="1.0" encoding="utf-8"?><EnumerationResults ContainerName="captures"><Blobs>` + blobs.String() +
				`</Blobs><NextMarker /></EnumerationResults>`
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/xml"}},
			Body:       io.NopCloser(strings.NewReader(list)),
			Request:    req,
		}, nil
	}
	return s.getBlob(req)
}

// failingBody fails reads the way a connection reset mid-body does, with the request URL in the error.
type failingBody struct {
	url string
}

func (b failingBody) Read([]byte) (int, error) {
	return 0, &url.Error{Op: http.MethodGet, URL: b.url, Err: errConnectionReset}
}

func (failingBody) Close() error { return nil }

// rejectingSender answers every request the way the storage service rejects an invalid query value: it echoes the
// value back.
type rejectingSender struct{}

func (rejectingSender) Send(_ *storage.Client, req *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusBadRequest,
		Header:     http.Header{"Content-Type": []string{"application/xml"}},
		Body: io.NopCloser(strings.NewReader(`<Error><Code>InvalidQueryParameterValue</Code><Message>invalid</Message>` +
			`<QueryParameterName>sig</QueryParameterName><QueryParameterValue>SECRETSIGNATURE</QueryParameterValue></Error>`)),
		Request: req,
	}, nil
}

// The --blob-url SAS token is a credential: it must not appear in errors or logs when the download fails.
func TestDownloadFromBlobErrorsDoNotContainSASToken(t *testing.T) {
	const sasURL = "https://retinatest.blob.core.invalid/captures?sv=2022-11-02&sig=SECRETSIGNATURE"

	cases := []struct {
		name    string
		blobURL string
		sender  storage.Sender
		wantMsg string
		// The legacy SDK's service errors don't include the request URL.
		noHostInError bool
	}{
		{
			// No response from a server (e.g. the host doesn't resolve): the error contains the request URL.
			name:    "listing fails before a response",
			blobURL: sasURL,
			sender:  failingSender{},
			wantMsg: "failed to list blobstore",
		},
		{
			name:    "URL fails to parse",
			blobURL: "https://retinatest.blob.core.invalid/captures/%zz?sv=2022-11-02&sig=SECRETSIGNATURE",
			sender:  failingSender{},
			wantMsg: "failed to parse SAS URL",
		},
		{
			name:          "listing is rejected for a query value",
			blobURL:       sasURL,
			sender:        rejectingSender{},
			wantMsg:       "QueryParameterValue=REDACTED",
			noHostInError: true,
		},
		{
			name:    "reading the blob fails before a response",
			blobURL: sasURL,
			sender: listingSender{getBlob: func(req *http.Request) (*http.Response, error) {
				return failingSender{}.Send(nil, req)
			}},
			wantMsg: "failed to read from blobstore",
		},
		{
			name:    "reading the blob body fails",
			blobURL: sasURL,
			sender: listingSender{getBlob: func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{},
					Body:       failingBody{url: req.URL.String()},
					Request:    req,
				}, nil
			}},
			wantMsg: "failed to obtain blob from blobstore",
		},
	}

	for i := range cases {
		tt := &cases[i]
		t.Run(tt.name, func(t *testing.T) {
			logs := observeLogs(t)
			originalBlobURL, originalName := blobURL, opts.Name
			name := blobPrefix
			blobURL, opts.Name = tt.blobURL, &name
			t.Cleanup(func() { blobURL, opts.Name = originalBlobURL, originalName })
			originalOutputPath := outputPath
			outputPath = t.TempDir()
			t.Cleanup(func() { outputPath = originalOutputPath })
			blobStorageSender = tt.sender
			t.Cleanup(func() { blobStorageSender = nil })

			err := downloadFromBlob(context.Background())
			require.ErrorContains(t, err, tt.wantMsg)
			require.NotContains(t, err.Error(), "SECRETSIGNATURE")
			if !tt.noHostInError {
				require.Contains(t, err.Error(), "retinatest.blob.core.invalid", "the error should still name the host")
			}

			require.NotZero(t, logs.Len(), "the failure must still be logged")
			for _, entry := range logs.All() {
				require.NotContains(t, fmt.Sprint(entry.Message, entry.ContextMap()), "SECRETSIGNATURE")
			}
		})
	}
}

// Mock test for blob download functionality
func TestDownloadFromBlobValidation(t *testing.T) {
	// Test URL parsing validation
	testCases := []struct {
		name    string
		blobURL string
		wantErr bool
	}{
		{
			name:    "invalid URL",
			blobURL: "not-a-valid-url",
			wantErr: true,
		},
		{
			name:    "valid https URL but no authentication",
			blobURL: "https://storageaccount.blob.core.windows.net/container/blob",
			wantErr: true, // Expect error due to missing authentication in test environment
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Set the global variable for the test
			originalBlobURL := blobURL
			blobURL = tc.blobURL
			defer func() { blobURL = originalBlobURL }()

			err := downloadFromBlob(context.Background())

			if tc.wantErr && err == nil {
				t.Errorf("Expected error for %s, but got none", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Errorf("Unexpected error for %s: %v", tc.name, err)
			}
			if tc.wantErr && err != nil {
				t.Logf("Expected error occurred for %s: %v", tc.name, err)
			}
			if !tc.wantErr && err == nil {
				t.Logf("Successfully completed %s", tc.name)
			}
		})
	}
}

// setupBlobDownload points --blob-url at a blob service answered by sender, and -o at a temporary directory, which it
// returns. The listed blob is blobFileName.
func setupBlobDownload(t *testing.T, sender storage.Sender) string {
	t.Helper()
	originalBlobURL, originalName, originalOutputPath := blobURL, opts.Name, outputPath
	t.Cleanup(func() {
		blobURL, opts.Name, outputPath, blobStorageSender = originalBlobURL, originalName, originalOutputPath, nil
	})
	name := blobPrefix
	blobURL, opts.Name = "https://retinatest.blob.core.invalid/captures?sv=2022-11-02&sig=SECRETSIGNATURE", &name
	outputPath = t.TempDir()
	blobStorageSender = sender
	return outputPath
}

// blobFileName is the name of the blob listed by listingSender.
const blobFileName = "capture-node-1.tar.gz"

func blobResponse(req *http.Request, body io.ReadCloser) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: body, Request: req}
}

// A --blob-url download replaces an existing file with the complete blob.
func TestDownloadFromBlobReplacesFiles(t *testing.T) {
	dir := setupBlobDownload(t, listingSender{getBlob: func(req *http.Request) (*http.Response, error) {
		return blobResponse(req, io.NopCloser(strings.NewReader("new"))), nil
	}})
	file := filepath.Join(dir, blobFileName)
	require.NoError(t, os.WriteFile(file, []byte("old"), 0o600))

	require.NoError(t, downloadFromBlob(context.Background()))
	got, err := os.ReadFile(file)
	require.NoError(t, err)
	require.Equal(t, "new", string(got))
	requireNoPartialFiles(t, dir)
}

// recordingBody is a blob body that records whether it was closed.
type recordingBody struct {
	io.Reader
	closed atomic.Bool
}

func (b *recordingBody) Close() error {
	b.closed.Store(true)
	return nil
}

// slowBody is a blob body like a slow download: a read calls onRead, then waits for release.
type slowBody struct {
	recordingBody
	onRead  func()
	release <-chan struct{}
}

func (b *slowBody) Read(p []byte) (int, error) {
	b.onRead()
	<-b.release
	return b.recordingBody.Read(p) //nolint:wrapcheck // test
}

// An interrupt while a blob is read ends the download right away. The CLI exits without waiting for the read, so the
// read must never write the file, even once it finishes: an existing file is kept as it was. The response body is
// still closed.
func TestDownloadFromBlobInterruptedWhileReading(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release := make(chan struct{})
	releaseBody := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseBody)
	// Ctrl+C while the blob's content is downloaded.
	body := &slowBody{recordingBody: recordingBody{Reader: strings.NewReader("new")}, onRead: cancel, release: release}
	dir := setupBlobDownload(t, listingSender{getBlob: func(req *http.Request) (*http.Response, error) {
		return blobResponse(req, body), nil
	}})
	file := filepath.Join(dir, blobFileName)
	require.NoError(t, os.WriteFile(file, []byte("old"), 0o600))

	err := downloadFromBlob(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.EqualError(t, err, "download interrupted: context canceled", "an interrupt isn't reported as a failed request")

	releaseBody() // the abandoned read finishes
	require.Eventually(t, body.closed.Load, time.Second, 10*time.Millisecond, "the abandoned read must close the body")
	require.Never(t, func() bool {
		got, readErr := os.ReadFile(file)
		matches, globErr := filepath.Glob(filepath.Join(dir, "*"+partialFileSuffix))
		return readErr != nil || string(got) != "old" || globErr != nil || len(matches) > 0
	}, 200*time.Millisecond, 10*time.Millisecond, "the abandoned read wrote a file")
}

// The blob client can return a response body together with an error (here, for a malformed header): it's closed too.
func TestDownloadFromBlobClosesABodyReturnedWithAnError(t *testing.T) {
	body := &recordingBody{Reader: strings.NewReader("new")}
	dir := setupBlobDownload(t, listingSender{getBlob: func(req *http.Request) (*http.Response, error) {
		resp := blobResponse(req, body)
		resp.Header.Set("x-ms-blob-sequence-number", "not-a-number")
		return resp, nil
	}})

	err := downloadFromBlob(context.Background())
	require.ErrorContains(t, err, "failed to read from blobstore")
	require.True(t, body.closed.Load(), "the body must be closed")
	entries, readErr := os.ReadDir(dir)
	require.NoError(t, readErr)
	require.Empty(t, entries)
}

// An interrupt while the last blob is written doesn't cut the write short, but the download still fails.
func TestDownloadFromBlobInterruptedWhileWriting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	dir := setupBlobDownload(t, listingSender{getBlob: func(req *http.Request) (*http.Response, error) {
		return blobResponse(req, io.NopCloser(strings.NewReader("new"))), nil
	}})
	original := saveFile
	saveFile = func(name string, data []byte) error {
		cancel() // Ctrl+C while the file is written
		return original(name, data)
	}
	t.Cleanup(func() { saveFile = original })

	err := downloadFromBlob(ctx)
	require.EqualError(t, err, "download interrupted: context canceled")
	got, readErr := os.ReadFile(filepath.Join(dir, blobFileName))
	require.NoError(t, readErr)
	require.Equal(t, "new", string(got), "the file is written completely")
	requireNoPartialFiles(t, dir)
}

// Each blob is written to <output>/<blob name>, so a listed name that isn't a single path segment could write outside
// the output directory: the download fails before any blob is downloaded.
func TestDownloadFromBlobRejectsUnsafeNames(t *testing.T) {
	for _, tt := range []struct{ name, blobName string }{
		{name: "parent directory", blobName: "../" + blobFileName},
		{name: "Windows parent directory", blobName: `..\` + blobFileName},
		{name: "subdirectory", blobName: "nested/" + blobFileName},
		{name: "dot-dot", blobName: ".."},
		{name: "dot", blobName: "."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := observeLogs(t)
			var requests int
			dir := setupBlobDownload(t, listingSender{
				names: []string{blobFileName, tt.blobName},
				getBlob: func(req *http.Request) (*http.Response, error) {
					requests++
					return blobResponse(req, io.NopCloser(strings.NewReader("data"))), nil
				},
			})

			err := downloadFromBlob(context.Background())
			require.ErrorIs(t, err, errUnsafeBlobName)
			require.Zero(t, requests, "no blob may be downloaded")
			entries, readErr := os.ReadDir(dir)
			require.NoError(t, readErr)
			require.Empty(t, entries)
			warnings := logs.FilterMessage("Rejected unsafe blob name").All()
			require.Len(t, warnings, 1, "a rejected name is logged, like a rejected pod annotation path")
			require.Equal(t, tt.blobName, warnings[0].ContextMap()["name"])
		})
	}
}

func TestDownloadServiceMethods(t *testing.T) {
	ctx := context.Background()

	// Setup test objects
	objects := []runtime.Object{
		NewLinuxNode("test-node"),
		NewDownloadNamespace("test-namespace"),
	}

	kubeClient := newDownloadKubeClient(objects)
	config := &rest.Config{}
	service := NewDownloadService(kubeClient, config, "test-namespace", testHostPathBaseDir)

	t.Run("createDownloadPod creates pod correctly", func(t *testing.T) {
		downloadCmd := &DownloadCmd{
			HostPath:         testHostPathBaseDir,
			ContainerImage:   "mcr.microsoft.com/azurelinux/busybox:1.36",
			MountPath:        "/host/tmp",
			KeepAliveCommand: []string{"sh", "-c", "echo 'Download pod ready'; sleep 3600"},
		}

		pod, err := service.createDownloadPod(ctx, "test-node", testCapture, downloadCmd)
		if err != nil {
			t.Fatalf("Expected no error, got: %v", err)
		}

		if pod == nil {
			t.Fatal("Expected pod to be created, got nil")
		}
		require.Len(t, pod.Spec.Volumes, 1)
		require.Equal(t, testHostPathBaseDir, pod.Spec.Volumes[0].HostPath.Path)
		require.True(t, pod.Spec.Containers[0].VolumeMounts[0].ReadOnly, "the node directory must be mounted read-only")

		if pod.Spec.NodeName != "test-node" {
			t.Errorf("Expected NodeName to be 'test-node', got: %s", pod.Spec.NodeName)
		}

		if len(pod.Spec.Containers) != 1 {
			t.Errorf("Expected 1 container, got: %d", len(pod.Spec.Containers))
		}

		container := pod.Spec.Containers[0]
		if container.Image != downloadCmd.ContainerImage {
			t.Errorf("Expected container image %s, got: %s", downloadCmd.ContainerImage, container.Image)
		}
	})

	t.Run("waitForPodReady handles pod states correctly", func(t *testing.T) {
		// This test is limited due to the fake client behavior
		// In a real scenario, we would test timeout and different pod phases
		podName := "test-pod-ready"

		// Create a pod that should be running
		pod := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      podName,
				Namespace: service.namespace,
			},
			Status: corev1.PodStatus{
				Phase: corev1.PodRunning,
			},
		}

		// Add pod to client
		_, err := service.kubeClient.CoreV1().Pods(service.namespace).Create(ctx, pod, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("Failed to create test pod: %v", err)
		}

		readyPod, err := service.waitForPodReady(ctx, podName)
		if err != nil {
			t.Fatalf("Expected no error waiting for pod, got: %v", err)
		}

		if readyPod.Status.Phase != corev1.PodRunning {
			t.Errorf("Expected pod phase Running, got: %s", readyPod.Status.Phase)
		}
	})
}

// verifyFileExists retries the file check, but doesn't wait after the last attempt, and reports why it gave up.
func TestVerifyFileExistsRetries(t *testing.T) {
	tests := []struct {
		name            string
		exec            func(attempt int) (string, error)
		securityContext *corev1.SecurityContext
		wantFound       bool
		wantAttempts    int
		wantErr         error
		wantErrContains string
	}{
		{
			name:         "found on a retry",
			exec:         func(attempt int) (string, error) { return map[bool]string{true: fileExistsMarker}[attempt == 2], nil },
			wantFound:    true,
			wantAttempts: 2,
		},
		{
			name:            "the check keeps failing",
			exec:            func(int) (string, error) { return "", errExecFailed },
			wantAttempts:    3,
			wantErr:         errExecFailed,
			wantErrContains: "failed to check file existence after 3 attempts",
		},
		{
			name:            "not found, no user to report",
			exec:            func(int) (string, error) { return "", nil },
			wantAttempts:    3,
			wantErr:         ErrFileNotFound,
			wantErrContains: "/host/tmp/capture.tar.gz: file not found",
		},
		{
			// Its permissions won't change, so it isn't checked again.
			name:            "not readable, no user to report",
			exec:            func(int) (string, error) { return fileNotReadableMarker + "\n", nil },
			wantAttempts:    1,
			wantErr:         ErrFileNotReadable,
			wantErrContains: "/host/tmp/capture.tar.gz: file is not readable",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			ds := NewDownloadService(fake.NewClientset(), &rest.Config{}, "ns", testHostPathBaseDir)
			attempts := 0
			ds.execInPod = func(context.Context, *corev1.Pod, []string) (string, error) {
				attempts++
				return tt.exec(attempts)
			}
			downloadCmd := &DownloadCmd{SrcFilePath: "/host/tmp/capture.tar.gz", FileCheckCommand: []string{"check"}, SecurityContext: tt.securityContext}

			start := time.Now()
			found, err := ds.verifyFileExists(context.Background(), &corev1.Pod{}, downloadCmd)
			elapsed := time.Since(start)

			require.Equal(t, tt.wantFound, found)
			require.Equal(t, tt.wantAttempts, attempts)
			if tt.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, tt.wantErr)
			require.ErrorContains(t, err, tt.wantErrContains)
			require.NotContains(t, err.Error(), "runs as user")
			if slices.Contains([]error{ErrFileNotFound, ErrFileNotReadable}, tt.wantErr) {
				require.ErrorIs(t, err, ErrFileNotAccessible, "either reason is still ErrFileNotAccessible")
			}
			// The waits between attempts are 2s and 4s; another 6s would mean it also waited after the last one.
			require.Less(t, elapsed, 10*time.Second)
		})
	}
}

// If the download pod can't be read while waiting for it, the wait stops with the error.
func TestWaitForPodReadyFailsWhenThePodCannotBeRead(t *testing.T) {
	kubeClient := fake.NewClientset()
	kubeClient.PrependReactor("get", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errDeleteForbidden
	})
	ds := NewDownloadService(kubeClient, &rest.Config{}, "ns", testHostPathBaseDir)

	pod, err := ds.waitForPodReady(context.Background(), "download-pod")
	require.Nil(t, pod)
	require.ErrorIs(t, err, ErrGetDownloadPod)
	require.ErrorIs(t, err, errDeleteForbidden)
}

// The download pod can only read the host mount, and is bounded in time even if the CLI never deletes it.
func TestDownloadPodIsRestricted(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name          string
		node          *corev1.Node
		wantKeepAlive string
		wantLinuxSC   bool
	}{
		{name: "linux", node: NewLinuxNode("node"), wantKeepAlive: "sleep 1800", wantLinuxSC: true},
		// The Linux security settings don't apply to Windows containers.
		{name: "windows", node: NewWindowsNode("node"), wantKeepAlive: "ping -n 1801 "},
	}

	for i := range cases {
		tt := &cases[i]
		t.Run(tt.name, func(t *testing.T) {
			service := NewDownloadService(newDownloadKubeClient([]runtime.Object{tt.node}), &rest.Config{}, "test-namespace", testHostPathBaseDir)
			downloadCmd, err := getDownloadCmd(tt.node, testHostPathBaseDir, testCapture, testHostPathBaseDir)
			require.NoError(t, err)

			pod, err := service.createDownloadPod(ctx, "node", testCapture, downloadCmd)
			require.NoError(t, err)

			require.Equal(t, int64(downloadPodMaxLifetimeSeconds), *pod.Spec.ActiveDeadlineSeconds)
			require.Equal(t, int64(0), *pod.Spec.TerminationGracePeriodSeconds)
			require.False(t, *pod.Spec.AutomountServiceAccountToken)
			require.Equal(t, corev1.HostPathDirectory, *pod.Spec.Volumes[0].HostPath.Type, "nothing may be created on the node")

			container := pod.Spec.Containers[0]
			require.True(t, container.VolumeMounts[0].ReadOnly)
			require.Contains(t, strings.Join(container.Command, " "), tt.wantKeepAlive)

			if !tt.wantLinuxSC {
				require.Nil(t, container.SecurityContext)
				return
			}
			sc := container.SecurityContext
			require.NotNil(t, sc)
			require.True(t, *sc.RunAsNonRoot)
			require.Equal(t, int64(downloadPodNonRootUser), *sc.RunAsUser)
			require.False(t, *sc.AllowPrivilegeEscalation)
			require.False(t, *sc.Privileged)
			require.True(t, *sc.ReadOnlyRootFilesystem)
			require.Equal(t, []corev1.Capability{"ALL"}, sc.Capabilities.Drop)
			require.Empty(t, sc.Capabilities.Add)
			require.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, sc.SeccompProfile.Type)
		})
	}
}

// deleteCtxRecorder records whether the context passed to each pod Delete was already done. The fake clientset ignores
// contexts, so this is how the tests see that the download pod is deleted with a live context after a cancellation.
type deleteCtxRecorder struct {
	kubernetes.Interface
	deleteCtxErrs []error
}

func (r *deleteCtxRecorder) CoreV1() typedcorev1.CoreV1Interface {
	return &coreV1DeleteRecorder{CoreV1Interface: r.Interface.CoreV1(), r: r}
}

type coreV1DeleteRecorder struct {
	typedcorev1.CoreV1Interface
	r *deleteCtxRecorder
}

func (c *coreV1DeleteRecorder) Pods(namespace string) typedcorev1.PodInterface {
	return &podDeleteRecorder{PodInterface: c.CoreV1Interface.Pods(namespace), r: c.r}
}

type podDeleteRecorder struct {
	typedcorev1.PodInterface
	r *deleteCtxRecorder
}

func (p *podDeleteRecorder) Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error {
	p.r.deleteCtxErrs = append(p.r.deleteCtxErrs, ctx.Err())
	return p.PodInterface.Delete(ctx, name, opts) //nolint:wrapcheck // test passthrough
}

var errExecFailed = errors.New("exec failed")

// The download pod is deleted whatever happens after it's created, with a context that isn't cancelled.
func TestDownloadFileContentAlwaysDeletesDownloadPod(t *testing.T) {
	const content = "capture-bytes"
	// execWith answers the file check with the "exists" marker and hands the file read to read.
	execWith := func(read func(ctx context.Context, cancel context.CancelFunc) (string, error)) func(context.CancelFunc) func(context.Context, *corev1.Pod, []string) (string, error) {
		return func(cancel context.CancelFunc) func(context.Context, *corev1.Pod, []string) (string, error) {
			return func(ctx context.Context, _ *corev1.Pod, command []string) (string, error) {
				if command[0] != "cat" {
					return fileExistsMarker, nil
				}
				return read(ctx, cancel)
			}
		}
	}

	cases := []struct {
		name        string
		podPhase    corev1.PodPhase
		cancelFirst bool
		exec        func(context.CancelFunc) func(context.Context, *corev1.Pod, []string) (string, error)
		wantErr     error
		wantMsg     string
		wantContent string
		// wantWithin, when set, is how quickly DownloadFileContent must return.
		wantWithin time.Duration
	}{
		{name: "pod fails to start", podPhase: corev1.PodFailed, wantErr: ErrFailedToCreateDownloadPod},
		{name: "context cancelled while waiting", podPhase: corev1.PodPending, cancelFirst: true, wantErr: context.Canceled},
		{
			name:     "reading the file fails",
			podPhase: corev1.PodRunning,
			exec: execWith(func(context.Context, context.CancelFunc) (string, error) {
				return "", errExecFailed
			}),
			wantErr: ErrExecFileDownload,
		},
		{
			name:     "context cancelled while reading the file",
			podPhase: corev1.PodRunning,
			exec: execWith(func(ctx context.Context, cancel context.CancelFunc) (string, error) {
				cancel()
				return "", ctx.Err()
			}),
			wantErr: context.Canceled,
		},
		{
			// e.g. it was deleted from the node, or a directory above it isn't searchable by the non-root download user
			name:     "file check never finds the file",
			podPhase: corev1.PodRunning,
			exec: func(context.CancelFunc) func(context.Context, *corev1.Pod, []string) (string, error) {
				return func(context.Context, *corev1.Pod, []string) (string, error) { return "", nil }
			},
			wantErr: ErrFileNotFound,
			wantMsg: "file not found; if it's there, a directory above it isn't searchable by other users (o+x), " +
				"which the download pod needs since it runs as user 65534",
		},
		{
			// The file is there, but the non-root download user can't read it: no point retrying.
			name:     "the file isn't readable",
			podPhase: corev1.PodRunning,
			exec: func(context.CancelFunc) func(context.Context, *corev1.Pod, []string) (string, error) {
				return func(context.Context, *corev1.Pod, []string) (string, error) { return fileNotReadableMarker + "\n", nil }
			},
			wantErr:    ErrFileNotReadable,
			wantMsg:    "file is not readable by the download pod, which runs as user 65534: the file must be readable by other users (o+r)",
			wantWithin: 1900 * time.Millisecond,
		},
		{
			// On the last attempt no retry wait follows, so the interrupt must be noticed right after the check, not
			// reported as a missing file.
			name:     "context cancelled during the last file check",
			podPhase: corev1.PodRunning,
			exec: func(cancel context.CancelFunc) func(context.Context, *corev1.Pod, []string) (string, error) {
				var checks int
				return func(context.Context, *corev1.Pod, []string) (string, error) {
					checks++
					if checks == 3 {
						cancel()
					}
					return "", nil
				}
			},
			wantErr: context.Canceled,
			wantMsg: "checking ",
		},
		{
			// The file check retries after 2 s and 4 s; an interrupt must not wait for them.
			name:     "context cancelled while waiting to retry the file check",
			podPhase: corev1.PodRunning,
			exec: func(cancel context.CancelFunc) func(context.Context, *corev1.Pod, []string) (string, error) {
				return func(context.Context, *corev1.Pod, []string) (string, error) {
					time.AfterFunc(100*time.Millisecond, cancel)
					return "", nil
				}
			},
			wantErr:    context.Canceled,
			wantMsg:    "checking ",
			wantWithin: 1900 * time.Millisecond,
		},
		{
			name:     "download succeeds",
			podPhase: corev1.PodRunning,
			exec: execWith(func(context.Context, context.CancelFunc) (string, error) {
				return content, nil
			}),
			wantContent: content,
		},
	}

	for i := range cases {
		tt := &cases[i]
		t.Run(tt.name, func(t *testing.T) {
			kubeClient := fake.NewClientset(NewLinuxNode("node"))
			kubeClient.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				pod := action.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
				pod.Status.Phase = tt.podPhase
				return false, pod, nil
			})
			recorder := &deleteCtxRecorder{Interface: kubeClient}
			service := NewDownloadService(recorder, &rest.Config{}, "test-namespace", testHostPathBaseDir)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancelFirst {
				cancel()
			}
			if tt.exec != nil {
				service.execInPod = tt.exec(cancel)
			}

			start := time.Now()
			got, err := service.DownloadFileContent(ctx, "node", testHostPathBaseDir, testFile, testCapture)
			if tt.wantWithin > 0 {
				// Measured from the pod being ready (about 1 s into the readiness poll).
				require.Less(t, time.Since(start), time.Second+tt.wantWithin)
			}
			if tt.wantErr != nil {
				require.ErrorIs(t, err, tt.wantErr)
				if tt.wantMsg != "" {
					require.ErrorContains(t, err, tt.wantMsg)
				}
			} else {
				require.NoError(t, err)
				require.Equal(t, tt.wantContent, string(got))
			}

			pods, listErr := kubeClient.CoreV1().Pods("test-namespace").List(context.Background(), metav1.ListOptions{})
			require.NoError(t, listErr)
			require.Empty(t, pods.Items, "the download pod must be deleted")

			require.Equal(t, []error{nil}, recorder.deleteCtxErrs, "exactly one delete, with a context that isn't cancelled")
			for _, action := range kubeClient.Actions() {
				if del, ok := action.(clienttesting.DeleteAction); ok && action.GetResource().Resource == "pods" {
					require.Equal(t, int64(1), *del.GetDeleteOptions().GracePeriodSeconds)
				}
			}
		})
	}
}

var errDeleteForbidden = errors.New("forbidden")

var errBadRequest = errors.New("bad request")

// deleteVerb is the fake clientset action verb for deletes.
const deleteVerb = "delete"

// If creating the download pod is interrupted, the pod may exist anyway: it's deleted. A create that was rejected leaves
// nothing to delete, and a pod that only has the same name isn't deleted.
func TestCreateDownloadPodCleansUpAfterAnInterruptedCreate(t *testing.T) {
	originalWindow, originalInterval := unknownCreateRetryWindow, unknownCreateRetryInterval
	unknownCreateRetryWindow, unknownCreateRetryInterval = 200*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { unknownCreateRetryWindow, unknownCreateRetryInterval = originalWindow, originalInterval })
	alreadyExists := apierrors.NewAlreadyExists(corev1.Resource("pods"), "p")

	cases := []struct {
		name string
		// stored: the API server created the pod before the error. storedLate: it creates it only after the first
		// cleanup attempt, which then finds nothing. storedByOther: another pod already had the name.
		stored        bool
		storedLate    bool
		storedByOther bool
		cancel        bool
		createErr     error
		wantDelete    bool
	}{
		{name: "interrupted after the pod was stored", stored: true, cancel: true, createErr: context.Canceled, wantDelete: true},
		{name: "timed out after the pod was stored", stored: true, createErr: apierrors.NewTimeoutError("slow", 1), wantDelete: true},
		{name: "connection lost after the pod was stored", stored: true, createErr: io.ErrUnexpectedEOF, wantDelete: true},
		{name: "proxy unavailable after the pod was stored", stored: true, createErr: apierrors.NewServiceUnavailable("unavailable"), wantDelete: true},
		{name: "throttled after the pod was stored", stored: true, createErr: apierrors.NewTooManyRequests("throttled", 1), wantDelete: true},
		{
			name: "bad gateway after the pod was stored", stored: true, wantDelete: true,
			createErr: apierrors.NewGenericServerResponse(http.StatusBadGateway, "POST", corev1.Resource("pods"), "p", "", 0, true),
		},
		{name: "interrupted, pod stored after the first cleanup attempt", storedLate: true, cancel: true, createErr: context.Canceled, wantDelete: true},
		{name: "interrupted, pod never stored", cancel: true, createErr: context.Canceled},
		{name: "rejected", createErr: apierrors.NewBadRequest(errBadRequest.Error())},
		// client-go resent the create after a 5xx with Retry-After; the first attempt had stored the pod.
		{name: "retried after the pod was stored", stored: true, createErr: alreadyExists, wantDelete: true},
		{name: "name taken by another pod", storedByOther: true, createErr: alreadyExists},
		{name: "interrupted, name taken by another pod", storedByOther: true, cancel: true, createErr: alreadyExists},
	}

	for i := range cases {
		tt := &cases[i]
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			kubeClient := fake.NewClientset(NewLinuxNode("node"))
			podsGVR := corev1.SchemeGroupVersion.WithResource("pods")
			var created *corev1.Pod
			store := func(namespace string) {
				require.NoError(t, kubeClient.Tracker().Create(podsGVR, created, namespace))
			}
			kubeClient.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				created = action.(clienttesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
				created.UID = "stored-uid"
				if tt.storedByOther {
					created.UID = "other-uid"
					created.Annotations = map[string]string{downloadCreateIDAnnotationKey: "another-create"}
				}
				if tt.stored || tt.storedByOther {
					store(action.GetNamespace())
				}
				if tt.cancel {
					cancel()
				}
				return true, nil, tt.createErr
			})
			var gets int
			kubeClient.PrependReactor("get", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				gets++
				if tt.storedLate && gets == 1 {
					// This attempt finds nothing; the in-flight create is stored right after.
					store(action.GetNamespace())
					return true, nil, apierrors.NewNotFound(corev1.Resource("pods"), created.Name)
				}
				return false, nil, nil
			})
			var deletes int
			kubeClient.PrependReactor(deleteVerb, "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				deletes++
				preconditions := action.(clienttesting.DeleteActionImpl).GetDeleteOptions().Preconditions
				require.NotNil(t, preconditions, "only the pod that was checked may be deleted")
				require.Equal(t, types.UID("stored-uid"), *preconditions.UID)
				return false, nil, nil
			})
			service := NewDownloadService(kubeClient, &rest.Config{}, "test-namespace", testHostPathBaseDir)
			downloadCmd, err := getDownloadCmd(NewLinuxNode("node"), testHostPathBaseDir, testCapture, testHostPathBaseDir)
			require.NoError(t, err)

			_, err = service.createDownloadPod(ctx, "node", testCapture, downloadCmd)
			require.ErrorIs(t, err, ErrCreateDownloadPod)

			pods, listErr := kubeClient.CoreV1().Pods(metav1.NamespaceAll).List(context.Background(), metav1.ListOptions{})
			require.NoError(t, listErr)
			if tt.wantDelete {
				require.Equal(t, 1, deletes)
				require.Empty(t, pods.Items, "a pod created by an interrupted request must be deleted")
				return
			}
			require.Zero(t, deletes, "nothing of ours to delete")
			if tt.storedByOther {
				require.Len(t, pods.Items, 1, "a pod that only has the same name must not be deleted")
			}
		})
	}
}

// writeStatus writes a Kubernetes API error response, the way the API server does.
func writeStatus(t *testing.T, w http.ResponseWriter, status *apierrors.StatusError) {
	t.Helper()
	body := status.Status()
	body.Kind, body.APIVersion = "Status", "v1"
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(int(body.Code))
	if err := json.NewEncoder(w).Encode(body); err != nil {
		t.Errorf("writing the response: %v", err)
	}
}

// End to end through client-go. When the API server stores the pod but answers with a server timeout, client-go resends
// the create, which fails because the pod exists: that pod is ours, so it's deleted. When the name was already taken
// by another pod, the create fails the same way, but that pod is left alone.
func TestCreateDownloadPodCleansUpAfterAClientRetry(t *testing.T) {
	originalWindow, originalInterval := unknownCreateRetryWindow, unknownCreateRetryInterval
	unknownCreateRetryWindow, unknownCreateRetryInterval = 200*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { unknownCreateRetryWindow, unknownCreateRetryInterval = originalWindow, originalInterval })

	for _, tt := range []struct {
		name      string
		nameTaken bool
		// resendAnswer answers the create that client-go resends.
		resendAnswer func(podName string) *apierrors.StatusError
		wantErr      func(error) bool
		wantCreates  int
		wantDeleted  bool
	}{
		{
			name: "stored by the first attempt",
			resendAnswer: func(podName string) *apierrors.StatusError {
				return apierrors.NewAlreadyExists(corev1.Resource("pods"), podName)
			},
			wantErr: apierrors.IsAlreadyExists, wantCreates: 2, wantDeleted: true,
		},
		{
			name:         "stored by the first attempt, resend throttled",
			resendAnswer: func(string) *apierrors.StatusError { return apierrors.NewTooManyRequests("throttled", 0) },
			wantErr:      apierrors.IsTooManyRequests, wantCreates: 2, wantDeleted: true,
		},
		{name: "name taken by another pod", nameTaken: true, wantErr: apierrors.IsAlreadyExists, wantCreates: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var (
				mu      sync.Mutex
				creates int
				stored  *corev1.Pod
				deleted bool
			)
			podsPath := "/api/v1/namespaces/test-namespace/pods"
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == http.MethodPost && r.URL.Path == podsPath:
					creates++
					if creates == 1 {
						var pod corev1.Pod
						if err := json.NewDecoder(r.Body).Decode(&pod); err != nil {
							t.Errorf("reading the created pod: %v", err)
						}
						stored = &pod
						stored.UID = "stored-uid"
						if tt.nameTaken {
							stored.UID, stored.Annotations = "other-uid", nil
							writeStatus(t, w, apierrors.NewAlreadyExists(corev1.Resource("pods"), pod.Name))
							return
						}
						// Stored, but the answer is a timeout that client-go retries right away.
						w.Header().Set("Retry-After", "0")
						writeStatus(t, w, apierrors.NewServerTimeout(corev1.Resource("pods"), "create", 0))
						return
					}
					writeStatus(t, w, tt.resendAnswer(stored.Name))
				case stored != nil && r.URL.Path == podsPath+"/"+stored.Name && r.Method == http.MethodGet:
					stored.Kind, stored.APIVersion = "Pod", "v1"
					w.Header().Set("Content-Type", "application/json")
					if err := json.NewEncoder(w).Encode(stored); err != nil {
						t.Errorf("writing the pod: %v", err)
					}
				case stored != nil && r.URL.Path == podsPath+"/"+stored.Name && r.Method == http.MethodDelete:
					var opts metav1.DeleteOptions
					if err := json.NewDecoder(r.Body).Decode(&opts); err != nil {
						t.Errorf("reading the delete options: %v", err)
					}
					if opts.Preconditions == nil || opts.Preconditions.UID == nil || *opts.Preconditions.UID != stored.UID {
						writeStatus(t, w, apierrors.NewConflict(corev1.Resource("pods"), stored.Name, errBadRequest))
						return
					}
					deleted = true
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"kind":"Status","apiVersion":"v1","status":"Success"}`))
				default:
					writeStatus(t, w, apierrors.NewNotFound(corev1.Resource("pods"), r.URL.Path))
				}
			}))
			t.Cleanup(srv.Close)

			kubeClient, err := kubernetes.NewForConfig(&rest.Config{Host: srv.URL, ContentConfig: rest.ContentConfig{ContentType: "application/json"}})
			require.NoError(t, err)
			service := NewDownloadService(kubeClient, &rest.Config{}, "test-namespace", testHostPathBaseDir)
			downloadCmd, err := getDownloadCmd(NewLinuxNode("node"), testHostPathBaseDir, testCapture, testHostPathBaseDir)
			require.NoError(t, err)

			_, err = service.createDownloadPod(context.Background(), "node", testCapture, downloadCmd)
			require.ErrorIs(t, err, ErrCreateDownloadPod)
			require.True(t, tt.wantErr(err), "unexpected error: %v", err)

			mu.Lock()
			defer mu.Unlock()
			require.Equal(t, tt.wantCreates, creates)
			require.Equal(t, tt.wantDeleted, deleted)
		})
	}
}

// After a create with an unknown outcome, a cleanup that fails for another reason than "not found" is reported, not
// retried; if the pod can't be read, it isn't deleted.
func TestDeleteAfterUnknownCreateReportsFailures(t *testing.T) {
	for _, tt := range []struct {
		name        string
		failingVerb string
		wantDeletes int
	}{
		{name: "the pod can't be read", failingVerb: "get", wantDeletes: 0},
		{name: "the pod can't be deleted", failingVerb: deleteVerb, wantDeletes: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			logs := observeLogs(t)
			kubeClient := fake.NewClientset(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{
				Name: "p", Namespace: "test-namespace", UID: "uid",
				Annotations: map[string]string{downloadCreateIDAnnotationKey: "create-id"},
			}})
			kubeClient.PrependReactor(tt.failingVerb, "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, errDeleteForbidden
			})
			// Prepended last, so it runs first and counts every delete.
			var deletes int
			kubeClient.PrependReactor(deleteVerb, "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				deletes++
				return false, nil, nil
			})
			service := NewDownloadService(kubeClient, &rest.Config{}, "test-namespace", testHostPathBaseDir)

			service.deleteAfterUnknownCreate(context.Background(), "p", "create-id")

			require.Equal(t, tt.wantDeletes, deletes)
			warnings := logs.FilterMessage("Failed to delete download pod; it stops at its deadline but must then be deleted manually").All()
			require.Len(t, warnings, 1)
			require.Equal(t, "p", warnings[0].ContextMap()["name"])
		})
	}
}

// A failed delete is reported (the pod stops at its deadline, but its object stays); a pod that's already gone isn't an
// error.
func TestDeleteDownloadPodReportsFailures(t *testing.T) {
	cases := []struct {
		name      string
		deleteErr error
		wantWarn  bool
	}{
		{name: "deleted"},
		{name: "already gone", deleteErr: apierrors.NewNotFound(corev1.Resource("pods"), "p")},
		{name: "delete fails", deleteErr: errDeleteForbidden, wantWarn: true},
	}

	for i := range cases {
		tt := &cases[i]
		t.Run(tt.name, func(t *testing.T) {
			logs := observeLogs(t)
			kubeClient := fake.NewClientset()
			kubeClient.PrependReactor(deleteVerb, "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, tt.deleteErr
			})
			service := NewDownloadService(kubeClient, &rest.Config{}, "test-namespace", testHostPathBaseDir)

			service.deleteDownloadPod(context.Background(), "p")

			warnings := logs.FilterMessage("Failed to delete download pod; it stops at its deadline but must then be deleted manually").All()
			if !tt.wantWarn {
				require.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			require.Equal(t, "p", warnings[0].ContextMap()["name"])
		})
	}
}

// fakeDownloads makes the downloads succeed with content: the download pods are running and the pod exec answers the
// file check and returns content for the file read.
func fakeDownloads(t *testing.T, kubeClient *fake.Clientset, content string) {
	t.Helper()
	fakeDownloadsWith(t, kubeClient, func(context.Context, *corev1.Pod) (string, error) { return content, nil })
}

// fakeDownloadsWith is fakeDownloads, with the file read in the download pod answered by read.
func fakeDownloadsWith(t *testing.T, kubeClient *fake.Clientset, read func(ctx context.Context, downloadPod *corev1.Pod) (string, error)) {
	t.Helper()
	kubeClient.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		action.(clienttesting.CreateAction).GetObject().(*corev1.Pod).Status.Phase = corev1.PodRunning
		return false, nil, nil
	})
	original := newDownloadService
	newDownloadService = func(kubeClient kubernetes.Interface, config *rest.Config, namespace, hostPathBaseDir string) *DownloadService {
		ds := original(kubeClient, config, namespace, hostPathBaseDir)
		ds.execInPod = func(ctx context.Context, pod *corev1.Pod, command []string) (string, error) {
			if command[0] == "cat" {
				return read(ctx, pod)
			}
			return fileExistsMarker, nil
		}
		return ds
	}
	t.Cleanup(func() { newDownloadService = original })
}

// A completed "download --all" keeps its archive, with the downloaded files. Until then, the archive only exists under
// its .partial name, so a CLI killed mid-download can't leave a partial archive that looks complete.
func TestCreateStreamingTarGzArchiveKeepsCompleteArchive(t *testing.T) {
	originalBaseDir := opts.hostPathBaseDir
	opts.hostPathBaseDir = testHostPathBaseDir
	t.Cleanup(func() { opts.hostPathBaseDir = originalBaseDir })
	kubeClient := fake.NewClientset(NewLinuxNode("node"), NewCapturePodsWithStatus(testCaptureName, "ns", "node", corev1.PodSucceeded))
	archive := filepath.Join(t.TempDir(), "all.tar.gz")
	const content = "capture-bytes"
	fakeDownloadsWith(t, kubeClient, func(context.Context, *corev1.Pod) (string, error) {
		require.NoFileExists(t, archive)
		require.FileExists(t, archive+partialFileSuffix)
		return content, nil
	})

	saved, err := createStreamingTarGzArchive(context.Background(), archive, map[Key][]batchv1.Job{{Name: testCaptureName, Namespace: "ns"}: nil}, kubeClient, &rest.Config{})
	require.NoError(t, err)
	require.True(t, saved)
	requireNoPartialFiles(t, filepath.Dir(archive))

	f, err := os.Open(archive)
	require.NoError(t, err)
	defer f.Close()
	gr, err := gzip.NewReader(f)
	require.NoError(t, err)
	tr := tar.NewReader(gr)
	hdr, err := tr.Next()
	require.NoError(t, err)
	require.Equal(t, "capture-a/capture-node.tar.gz", hdr.Name)
	got, err := io.ReadAll(tr)
	require.NoError(t, err)
	require.Equal(t, content, string(got))
}

const testCaptureName = "capture-a"

var errDiskFull = errors.New("no space left on device")

// closeFailingFile accepts writes but fails when it's closed, like a file whose last buffered data can't be written.
type closeFailingFile struct{ bytes.Buffer }

func (*closeFailingFile) Close() error { return errDiskFull }

// If the end of the archive can't be written, "download --all" fails instead of reporting a corrupt archive as created.
func TestCreateStreamingTarGzArchiveFailsWhenFinalizingFails(t *testing.T) {
	originalBaseDir, originalCreate := opts.hostPathBaseDir, createArchiveFile
	opts.hostPathBaseDir = testHostPathBaseDir
	createArchiveFile = func(string) (io.WriteCloser, error) { return &closeFailingFile{}, nil }
	t.Cleanup(func() { opts.hostPathBaseDir, createArchiveFile = originalBaseDir, originalCreate })
	kubeClient := fake.NewClientset(NewLinuxNode("node"), NewCapturePodsWithStatus(testCaptureName, "ns", "node", corev1.PodSucceeded))
	fakeDownloads(t, kubeClient, "capture-bytes")

	saved, err := createStreamingTarGzArchive(context.Background(), filepath.Join(t.TempDir(), "all.tar.gz"),
		map[Key][]batchv1.Job{{Name: testCaptureName, Namespace: "ns"}: nil}, kubeClient, &rest.Config{})
	require.ErrorIs(t, err, errDiskFull)
	require.ErrorContains(t, err, "failed to finalize archive")
	require.False(t, saved)
}

// "download --all" skips the files it can't download and keeps the others; with --all-namespaces, the files are
// grouped by namespace in the archive.
func TestCreateStreamingTarGzArchiveSkipsWhatItCannotDownload(t *testing.T) {
	originalBaseDir, originalAllNamespaces := opts.hostPathBaseDir, downloadAllNamespaces
	opts.hostPathBaseDir = testHostPathBaseDir
	t.Cleanup(func() { opts.hostPathBaseDir, downloadAllNamespaces = originalBaseDir, originalAllNamespaces })

	newClient := func(t *testing.T) *fake.Clientset {
		running := NewCapturePodsWithStatus(testCaptureName, "ns", "running-node", corev1.PodRunning)
		noHostPath := NewCapturePodsWithStatus(testCaptureName, "ns", "no-host-path-node", corev1.PodSucceeded)
		delete(noHostPath.Annotations, captureConstants.CaptureHostPathAnnotationKey)
		noFileName := NewCapturePodsWithStatus(testCaptureName, "ns", "no-file-name-node", corev1.PodSucceeded)
		delete(noFileName.Annotations, captureConstants.CaptureFilenameAnnotationKey)
		kubeClient := fake.NewClientset(
			NewLinuxNode("node"), NewLinuxNode("failing-node"), NewLinuxNode("empty-node"),
			NewLinuxNode("running-node"), NewLinuxNode("no-host-path-node"), NewLinuxNode("no-file-name-node"),
			NewCapturePodsWithStatus(testCaptureName, "ns", "node", corev1.PodSucceeded),
			running, noHostPath, noFileName,
			NewCapturePodsWithStatus(testCaptureName, "ns", "failing-node", corev1.PodSucceeded),
			NewCapturePodsWithStatus(testCaptureName, "ns", "empty-node", corev1.PodSucceeded),
		)
		kubeClient.PrependReactor("list", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			if action.GetNamespace() == "unreadable" {
				return true, nil, errDeleteForbidden
			}
			return false, nil, nil
		})
		kubeClient.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
			action.(clienttesting.CreateAction).GetObject().(*corev1.Pod).Status.Phase = corev1.PodRunning
			return false, nil, nil
		})
		original := newDownloadService
		newDownloadService = func(kubeClient kubernetes.Interface, config *rest.Config, namespace, hostPathBaseDir string) *DownloadService {
			ds := original(kubeClient, config, namespace, hostPathBaseDir)
			ds.execInPod = func(_ context.Context, pod *corev1.Pod, command []string) (string, error) {
				if command[0] != "cat" {
					return fileExistsMarker, nil
				}
				switch pod.Spec.NodeName {
				case "failing-node":
					return "", errExecFailed
				case "empty-node":
					return "", nil
				}
				return "capture-bytes", nil
			}
			return ds
		}
		t.Cleanup(func() { newDownloadService = original })
		return kubeClient
	}

	for _, tt := range []struct {
		allNamespaces bool
		wantEntry     string
	}{
		{allNamespaces: false, wantEntry: "capture-a/capture-node.tar.gz"},
		{allNamespaces: true, wantEntry: "ns/capture-a/capture-node.tar.gz"},
	} {
		t.Run(fmt.Sprintf("all namespaces %t", tt.allNamespaces), func(t *testing.T) {
			downloadAllNamespaces = tt.allNamespaces
			kubeClient := newClient(t)
			archive := filepath.Join(t.TempDir(), "all.tar.gz")
			captures := map[Key][]batchv1.Job{{Name: testCaptureName, Namespace: "ns"}: nil, {Name: "capture-b", Namespace: "unreadable"}: nil}

			saved, err := createStreamingTarGzArchive(context.Background(), archive, captures, kubeClient, &rest.Config{})
			require.NoError(t, err)
			require.True(t, saved)

			f, err := os.Open(archive)
			require.NoError(t, err)
			defer f.Close()
			gr, err := gzip.NewReader(f)
			require.NoError(t, err)
			tr := tar.NewReader(gr)
			hdr, err := tr.Next()
			require.NoError(t, err)
			require.Equal(t, tt.wantEntry, hdr.Name)
			_, err = tr.Next()
			require.ErrorIs(t, err, io.EOF, "only the downloadable file is in the archive")
		})
	}
}

// "download --all" doesn't take over a file that has the archive's name, or another run's .partial file (e.g. a run
// started in the same second): it fails and leaves that file as it is.
func TestCreateStreamingTarGzArchiveLeavesAnExistingArchive(t *testing.T) {
	originalBaseDir := opts.hostPathBaseDir
	opts.hostPathBaseDir = testHostPathBaseDir
	t.Cleanup(func() { opts.hostPathBaseDir = originalBaseDir })
	const otherRunsArchive = "another run's archive"

	for _, tt := range []struct {
		name string
		// otherFile is the other run's file: the archive, or its .partial file.
		otherFile string
		// whileDownloading is set if the other file only appears once this run is downloading.
		whileDownloading bool
	}{
		{name: "the archive exists", otherFile: "all.tar.gz"},
		{name: "another run is writing the archive", otherFile: "all.tar.gz" + partialFileSuffix},
		{name: "the archive appears while downloading", otherFile: "all.tar.gz", whileDownloading: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			otherFile := filepath.Join(dir, tt.otherFile)
			writeOtherFile := func() { require.NoError(t, os.WriteFile(otherFile, []byte(otherRunsArchive), 0o600)) }
			kubeClient := fake.NewClientset(NewLinuxNode("node"), NewCapturePodsWithStatus(testCaptureName, "ns", "node", corev1.PodSucceeded))
			fakeDownloadsWith(t, kubeClient, func(context.Context, *corev1.Pod) (string, error) {
				if tt.whileDownloading {
					writeOtherFile()
				}
				return "capture-bytes", nil
			})
			if !tt.whileDownloading {
				writeOtherFile()
			}

			_, err := createStreamingTarGzArchive(context.Background(), filepath.Join(dir, "all.tar.gz"),
				map[Key][]batchv1.Job{{Name: testCaptureName, Namespace: "ns"}: nil}, kubeClient, &rest.Config{})
			require.ErrorIs(t, err, fs.ErrExist)
			content, readErr := os.ReadFile(otherFile)
			require.NoError(t, readErr)
			require.Equal(t, otherRunsArchive, string(content))
			entries, readDirErr := os.ReadDir(dir)
			require.NoError(t, readDirErr)
			require.Len(t, entries, 1, "only the other run's file may be left")
		})
	}
}

// captureStdout returns what fn prints to os.Stdout.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	require.NoError(t, err)
	printed := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		printed <- string(b)
	}()
	original := os.Stdout
	os.Stdout = w
	func() {
		defer func() {
			os.Stdout = original
			_ = w.Close()
		}()
		fn()
	}()
	return <-printed
}

// "download --all" reports the archive it saved, and doesn't report one when no file could be downloaded.
func TestDownloadAllCapturesReportsTheArchive(t *testing.T) {
	originalBaseDir, originalOutputPath, originalAllNamespaces := opts.hostPathBaseDir, outputPath, downloadAllNamespaces
	t.Cleanup(func() {
		opts.hostPathBaseDir, outputPath, downloadAllNamespaces = originalBaseDir, originalOutputPath, originalAllNamespaces
	})
	opts.hostPathBaseDir, downloadAllNamespaces = testHostPathBaseDir, false

	for _, tt := range []struct {
		name        string
		read        func(context.Context, *corev1.Pod) (string, error)
		wantArchive bool
	}{
		{
			name:        "a file is downloaded",
			read:        func(context.Context, *corev1.Pod) (string, error) { return "pcap", nil },
			wantArchive: true,
		},
		{
			name: "no file can be downloaded",
			read: func(context.Context, *corev1.Pod) (string, error) { return "", errExecFailed },
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			outputPath = t.TempDir()
			job := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
				Name: testCaptureName, Namespace: "ns", Labels: captureUtils.GetJobLabelsFromCaptureName(testCaptureName),
			}}
			kubeClient := fake.NewClientset(NewLinuxNode("node"), job, NewCapturePodsWithStatus(testCaptureName, "ns", "node", corev1.PodSucceeded))
			fakeDownloadsWith(t, kubeClient, tt.read)
			useKubeClient(t, kubeClient)

			var err error
			printed := captureStdout(t, func() { err = downloadAllCaptures(context.Background(), &rest.Config{}, "ns") })
			require.NoError(t, err)

			archives, globErr := filepath.Glob(filepath.Join(outputPath, "all-captures-*.tar.gz"))
			require.NoError(t, globErr)
			if tt.wantArchive {
				require.Len(t, archives, 1)
				require.Contains(t, printed, "Successfully created archive: "+archives[0])
			} else {
				require.Empty(t, archives)
				require.Contains(t, printed, "No capture files were successfully downloaded")
				require.NotContains(t, printed, "Successfully created archive", "no archive may be reported as created")
			}
			requireNoPartialFiles(t, outputPath)
		})
	}
}

// writeFailingFile accepts okWrites writes, then fails every write, like a disk that fills up.
type writeFailingFile struct{ okWrites int }

func (w *writeFailingFile) Write(p []byte) (int, error) {
	if w.okWrites == 0 {
		return 0, errDiskFull
	}
	w.okWrites--
	return len(p), nil
}

func (*writeFailingFile) Close() error { return nil }

// "download --all" fails if the archive can't be created or written.
func TestCreateStreamingTarGzArchiveFailsWhenWritingFails(t *testing.T) {
	originalBaseDir, originalCreate := opts.hostPathBaseDir, createArchiveFile
	opts.hostPathBaseDir = testHostPathBaseDir
	t.Cleanup(func() { opts.hostPathBaseDir, createArchiveFile = originalBaseDir, originalCreate })
	// Random bytes don't compress, so writing them reaches the file right away, unlike the small, buffered tar header.
	content := make([]byte, 1<<20)
	_, err := rand.Read(content)
	require.NoError(t, err)

	tests := []struct {
		name            string
		create          func(string) (io.WriteCloser, error)
		wantErrContains string
	}{
		{
			name:            "the archive can't be created",
			create:          func(string) (io.WriteCloser, error) { return nil, errDiskFull },
			wantErrContains: "failed to create archive file",
		},
		{
			name:            "a file header can't be written",
			create:          func(string) (io.WriteCloser, error) { return &writeFailingFile{}, nil },
			wantErrContains: "failed to write header for capture-a/capture-node.tar.gz",
		},
		{
			name:            "a file's content can't be written",
			create:          func(string) (io.WriteCloser, error) { return &writeFailingFile{okWrites: 1}, nil },
			wantErrContains: "failed to write content for capture-a/capture-node.tar.gz",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			createArchiveFile = tt.create
			kubeClient := fake.NewClientset(NewLinuxNode("node"), NewCapturePodsWithStatus(testCaptureName, "ns", "node", corev1.PodSucceeded))
			fakeDownloads(t, kubeClient, string(content))

			_, err := createStreamingTarGzArchive(context.Background(), filepath.Join(t.TempDir(), "all.tar.gz"),
				map[Key][]batchv1.Job{{Name: testCaptureName, Namespace: "ns"}: nil}, kubeClient, &rest.Config{})
			require.ErrorIs(t, err, errDiskFull)
			require.ErrorContains(t, err, tt.wantErrContains)
		})
	}
}

// finalizeArchive writes the end of the archive in the right order, then flushes the file to disk and closes it; if any
// of that fails, the error is returned, so the command doesn't report a corrupt archive as created.
func TestFinalizeArchive(t *testing.T) {
	newArchive := func(t *testing.T) (*os.File, *gzip.Writer, *tar.Writer) {
		f, err := os.Create(filepath.Join(t.TempDir(), "all.tar.gz"))
		require.NoError(t, err)
		gz := gzip.NewWriter(f)
		tw := tar.NewWriter(gz)
		require.NoError(t, tw.WriteHeader(&tar.Header{Name: "c/file.tar.gz", Mode: 0o600, Size: 5}))
		_, err = tw.Write([]byte("bytes"))
		require.NoError(t, err)
		return f, gz, tw
	}

	t.Run("complete archive", func(t *testing.T) {
		f, gz, tw := newArchive(t)
		require.NoError(t, finalizeArchive(tw, gz, f))

		r, err := os.Open(f.Name())
		require.NoError(t, err)
		defer r.Close()
		gr, err := gzip.NewReader(r)
		require.NoError(t, err)
		tr := tar.NewReader(gr)
		hdr, err := tr.Next()
		require.NoError(t, err)
		require.Equal(t, "c/file.tar.gz", hdr.Name)
		_, err = tr.Next()
		require.ErrorIs(t, err, io.EOF, "the archive ends properly")
	})

	t.Run("writing the end of the archive fails", func(t *testing.T) {
		f, gz, tw := newArchive(t)
		require.NoError(t, f.Close()) // e.g. the disk filled up: the remaining data can't be written
		require.Error(t, finalizeArchive(tw, gz, f))
	})

	t.Run("the archive is flushed to disk once it's complete", func(t *testing.T) {
		f, gz, tw := newArchive(t)
		original := syncFile
		var syncs int
		syncFile = func(synced *os.File) error {
			syncs++
			require.Same(t, f, synced)
			// The end of the archive must be written before the flush: the gzip stream is complete.
			r, err := os.Open(f.Name())
			require.NoError(t, err)
			defer r.Close()
			gr, err := gzip.NewReader(r)
			require.NoError(t, err)
			_, err = io.ReadAll(gr)
			require.NoError(t, err, "the archive must be flushed after its end is written")
			return original(synced)
		}
		t.Cleanup(func() { syncFile = original })

		require.NoError(t, finalizeArchive(tw, gz, f))
		require.Equal(t, 1, syncs)
	})

	t.Run("the archive can't be flushed to disk", func(t *testing.T) {
		f, gz, tw := newArchive(t)
		original := syncFile
		syncFile = func(*os.File) error { return errDiskFull }
		t.Cleanup(func() { syncFile = original })

		require.ErrorIs(t, finalizeArchive(tw, gz, f), errDiskFull)
		require.ErrorIs(t, f.Close(), os.ErrClosed, "the file is still closed")
	})
}

var errBlobDownload = errors.New("blob download failed")

// Blob downloads can't take a context: an interrupt must still end the command right away instead of being ignored
// until the download finishes.
func TestRunUntilInterrupted(t *testing.T) {
	t.Run("returns fn's result", func(t *testing.T) {
		got, err := runUntilInterrupted(context.Background(), func() (string, error) { return "blob", nil })
		require.NoError(t, err)
		require.Equal(t, "blob", got)
		_, err = runUntilInterrupted(context.Background(), func() (string, error) { return "", errBlobDownload })
		require.ErrorIs(t, err, errBlobDownload)
	})

	t.Run("returns as soon as it's interrupted", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		ctx, cancel := context.WithCancel(context.Background())
		time.AfterFunc(50*time.Millisecond, cancel)

		errc := make(chan error, 1)
		go func() {
			_, err := runUntilInterrupted(ctx, func() (struct{}, error) {
				<-release // a download that would otherwise go on until the test ends
				return struct{}{}, nil
			})
			errc <- err
		}()
		select {
		case err := <-errc:
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorContains(t, err, "download interrupted")
		case <-time.After(5 * time.Second):
			t.Fatal("the interrupt was ignored")
		}
	})

	t.Run("starts nothing after an interrupt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		started := make(chan struct{})

		_, err := runUntilInterrupted(ctx, func() (string, error) {
			close(started)
			return "listing", nil
		})
		require.ErrorIs(t, err, context.Canceled)
		select {
		case <-started:
			t.Fatal("a request was started after the interrupt")
		case <-time.After(100 * time.Millisecond):
		}
	})

	t.Run("drops a result that comes with an interrupt", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		_, err := runUntilInterrupted(ctx, func() (string, error) {
			cancel() // the request completes as Ctrl+C is pressed
			return "listing", nil
		})
		require.ErrorIs(t, err, context.Canceled)
	})
}

// Without hard links (e.g. on FAT), the complete archive is renamed into place, still only if its name isn't taken.
func TestPublishArchiveWithoutHardLinks(t *testing.T) {
	original := linkFile
	linkFile = func(oldname, newname string) error {
		return &os.LinkError{Op: "link", Old: oldname, New: newname, Err: errors.ErrUnsupported}
	}
	t.Cleanup(func() { linkFile = original })
	newArchive := func(t *testing.T) (partial, archive string) {
		dir := t.TempDir()
		partial, archive = filepath.Join(dir, "all.tar.gz"+partialFileSuffix), filepath.Join(dir, "all.tar.gz")
		require.NoError(t, os.WriteFile(partial, []byte("archive"), 0o600))
		return partial, archive
	}

	t.Run("the name is free", func(t *testing.T) {
		partial, archive := newArchive(t)
		require.NoError(t, publishArchive(partial, archive))
		got, err := os.ReadFile(archive)
		require.NoError(t, err)
		require.Equal(t, "archive", string(got))
		require.NoFileExists(t, partial)
	})

	t.Run("the name is taken", func(t *testing.T) {
		partial, archive := newArchive(t)
		require.NoError(t, os.WriteFile(archive, []byte("another run's archive"), 0o600))
		require.ErrorIs(t, publishArchive(partial, archive), fs.ErrExist)
		got, err := os.ReadFile(archive)
		require.NoError(t, err)
		require.Equal(t, "another run's archive", string(got))
	})
}

// After an interrupt, "download --all" stops instead of trying (and warning about) every remaining capture.
func TestCreateStreamingTarGzArchiveStopsWhenInterrupted(t *testing.T) {
	originalBaseDir := opts.hostPathBaseDir
	opts.hostPathBaseDir = testHostPathBaseDir
	t.Cleanup(func() { opts.hostPathBaseDir = originalBaseDir })

	const captureA = testCaptureName
	captures := map[Key][]batchv1.Job{
		{Name: captureA, Namespace: "ns"}:    nil,
		{Name: "capture-b", Namespace: "ns"}: nil,
	}
	newClient := func() *fake.Clientset {
		return fake.NewClientset(NewLinuxNode("node"),
			NewCapturePodsWithStatus(captureA, "ns", "node", corev1.PodSucceeded),
			NewCapturePodsWithStatus("capture-b", "ns", "node", corev1.PodSucceeded))
	}
	t.Run("interrupted before starting", func(t *testing.T) {
		kubeClient := newClient()
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		archive := filepath.Join(t.TempDir(), "all.tar.gz")
		_, err := createStreamingTarGzArchive(ctx, archive, captures, kubeClient, &rest.Config{})
		require.ErrorIs(t, err, context.Canceled)
		require.Zero(t, countDownloadPodCreates(kubeClient))
		require.NoFileExists(t, archive, "an interrupted download must not leave an archive")
		requireNoPartialFiles(t, filepath.Dir(archive))
	})

	t.Run("interrupted during the first download", func(t *testing.T) {
		kubeClient := newClient()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// Ctrl+C right after the first download pod is created.
		kubeClient.PrependReactor("create", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
			cancel()
			return false, nil, nil
		})

		// One capture, so that skipping the failed file and finishing would return no error (and a partial archive).
		oneCapture := map[Key][]batchv1.Job{{Name: captureA, Namespace: "ns"}: nil}
		archive := filepath.Join(t.TempDir(), "all.tar.gz")
		var err error
		printed := captureStdout(t, func() { _, err = createStreamingTarGzArchive(ctx, archive, oneCapture, kubeClient, &rest.Config{}) })
		require.ErrorIs(t, err, context.Canceled)
		require.NotContains(t, printed, "Warning", "the interrupted download isn't a failure to warn about")
		require.Equal(t, 1, countDownloadPodCreates(kubeClient))
		require.NoFileExists(t, archive, "an interrupted download must not leave an archive")
		requireNoPartialFiles(t, filepath.Dir(archive))
	})

	t.Run("interrupted while listing the last capture's pods", func(t *testing.T) {
		kubeClient := newClient()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// Ctrl+C while the pods of the only capture are being listed.
		kubeClient.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
			cancel()
			return true, nil, context.Canceled
		})

		oneCapture := map[Key][]batchv1.Job{{Name: captureA, Namespace: "ns"}: nil}
		archive := filepath.Join(t.TempDir(), "all.tar.gz")
		var err error
		printed := captureStdout(t, func() { _, err = createStreamingTarGzArchive(ctx, archive, oneCapture, kubeClient, &rest.Config{}) })
		require.ErrorIs(t, err, context.Canceled, "an interrupt must not be reported as success")
		require.NotContains(t, printed, "Warning", "the interrupted listing isn't a failure to warn about")
		require.Zero(t, countDownloadPodCreates(kubeClient))
		require.NoFileExists(t, archive, "an interrupted download must not leave an archive")
		requireNoPartialFiles(t, filepath.Dir(archive))
	})

	t.Run("interrupted after the last check", func(t *testing.T) {
		// No capture left to process, so the loop's checks never run: the final step must still notice the interrupt.
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		archive := filepath.Join(t.TempDir(), "all.tar.gz")
		_, err := createStreamingTarGzArchive(ctx, archive, map[Key][]batchv1.Job{}, newClient(), &rest.Config{})
		require.ErrorIs(t, err, context.Canceled)
		require.NoFileExists(t, archive)
		requireNoPartialFiles(t, filepath.Dir(archive))
	})

	t.Run("not interrupted, nothing downloaded", func(t *testing.T) {
		archive := filepath.Join(t.TempDir(), "all.tar.gz")
		saved, err := createStreamingTarGzArchive(context.Background(), archive, map[Key][]batchv1.Job{}, newClient(), &rest.Config{})
		require.NoError(t, err)
		require.False(t, saved, "no archive may be reported as created")
		require.NoFileExists(t, archive, "an empty archive isn't kept")
		requireNoPartialFiles(t, filepath.Dir(archive))
	})
}

func TestDownloadServiceErrorHandling(t *testing.T) {
	ctx := context.Background()
	kubeClient := newDownloadKubeClient(nil)
	config := &rest.Config{}
	service := NewDownloadService(kubeClient, config, "test-namespace", testHostPathBaseDir)

	t.Run("DownloadFile rejects a hostPath outside the base directory before creating a pod", func(t *testing.T) {
		_, err := service.kubeClient.CoreV1().Nodes().Create(ctx, NewLinuxNode("linux-node"), metav1.CreateOptions{})
		require.NoError(t, err)

		err = service.DownloadFile(ctx, "linux-node", "/", testFile, testCapture)
		require.ErrorIs(t, err, ErrUnsafeDownloadPath)

		pods, err := service.kubeClient.CoreV1().Pods("test-namespace").List(ctx, metav1.ListOptions{})
		require.NoError(t, err)
		require.Empty(t, pods.Items, "no download pod may be created for a rejected hostPath")
	})

	t.Run("DownloadFile handles unsupported node OS", func(t *testing.T) {
		// Create a node with unsupported OS
		unsupportedNode := &corev1.Node{
			ObjectMeta: metav1.ObjectMeta{Name: "unsupported-node"},
			Status: corev1.NodeStatus{
				NodeInfo: corev1.NodeSystemInfo{
					OperatingSystem: "darwin", // Unsupported OS
				},
			},
		}

		// Add the node to the client
		_, err := service.kubeClient.CoreV1().Nodes().Create(ctx, unsupportedNode, metav1.CreateOptions{})
		if err != nil {
			t.Fatalf("Failed to create test node: %v", err)
		}

		err = service.DownloadFile(ctx, "unsupported-node", "/tmp", testFile, testCapture)
		if err == nil {
			t.Error("Expected error for unsupported node OS, got nil")
		}

		if !errors.Is(err, ErrUnsupportedNodeOS) {
			t.Errorf("Expected ErrUnsupportedNodeOS, got: %v", err)
		}
	})

	t.Run("DownloadFile handles missing node", func(t *testing.T) {
		err := service.DownloadFile(ctx, "nonexistent-node", "/tmp", testFile, testCapture)
		if err == nil {
			t.Error("Expected error for missing node, got nil")
		}

		if !strings.Contains(err.Error(), "failed to get node information") {
			t.Errorf("Expected error about missing node, got: %v", err)
		}
	})
}

func TestDownloadCommandFlags(t *testing.T) {
	testCases := []struct {
		name     string
		args     []string
		validate func(*testing.T, *cobra.Command)
	}{
		{
			name: "valid name flag provided",
			args: []string{"--name", testCapture},
			validate: func(t *testing.T, cmd *cobra.Command) {
				nameFlag := cmd.Flag("name")
				if nameFlag == nil {
					t.Error("Expected name flag to exist")
					return
				}

				if nameFlag.Value.String() != testCapture {
					t.Errorf("Expected name flag value '%s', got '%s'", testCapture, nameFlag.Value.String())
				}
			},
		},
		{
			name: "valid blob-url flag provided",
			args: []string{"--blob-url", "https://storageaccount.blob.core.windows.net/container/blob?sastoken"},
			validate: func(t *testing.T, cmd *cobra.Command) {
				blobURLFlag := cmd.Flag("blob-url")
				if blobURLFlag == nil {
					t.Error("Expected blob-url flag to exist")
					return
				}

				expectedURL := "https://storageaccount.blob.core.windows.net/container/blob?sastoken"
				if blobURLFlag.Value.String() != expectedURL {
					t.Errorf("Expected blob-url flag value '%s', got '%s'", expectedURL, blobURLFlag.Value.String())
				}
			},
		},
		{
			name: "name with custom output path",
			args: []string{"--name", testCapture, "--output", "/tmp/downloads"},
			validate: func(t *testing.T, cmd *cobra.Command) {
				nameFlag := cmd.Flag("name")
				outputFlag := cmd.Flag("output")

				if nameFlag == nil {
					t.Error("Expected name flag to exist")
					return
				}
				if outputFlag == nil {
					t.Error("Expected output flag to exist")
					return
				}

				if nameFlag.Value.String() != testCapture {
					t.Errorf("Expected name flag value '%s', got '%s'", testCapture, nameFlag.Value.String())
				}

				if outputFlag.Value.String() != "/tmp/downloads" {
					t.Errorf("Expected output flag value '/tmp/downloads', got '%s'", outputFlag.Value.String())
				}
			},
		},
		{
			name: "both name and blob-url flags",
			args: []string{"--name", testCapture, "--blob-url", "https://example.com/blob"},
			validate: func(t *testing.T, cmd *cobra.Command) {
				nameFlag := cmd.Flag("name")
				blobURLFlag := cmd.Flag("blob-url")

				if nameFlag == nil {
					t.Error("Expected name flag to exist")
					return
				}
				if blobURLFlag == nil {
					t.Error("Expected blob-url flag to exist")
					return
				}

				if nameFlag.Value.String() != testCapture {
					t.Errorf("Expected name flag value '%s', got '%s'", testCapture, nameFlag.Value.String())
				}

				if blobURLFlag.Value.String() != "https://example.com/blob" {
					t.Errorf("Expected blob-url flag value 'https://example.com/blob', got '%s'", blobURLFlag.Value.String())
				}
			},
		},
		{
			name: "missing required flags",
			args: []string{},
			validate: func(t *testing.T, cmd *cobra.Command) {
				// Test the validation logic directly by checking global variables
				// Save original values
				originalCaptureName := captureName
				originalBlobURL := blobURL
				originalDownloadAll := downloadAll
				captureName = ""
				blobURL = ""
				downloadAll = false
				defer func() {
					captureName = originalCaptureName
					blobURL = originalBlobURL
					downloadAll = originalDownloadAll
				}()

				// Test the validation condition directly
				if captureName == "" && blobURL == "" && !downloadAll {
					t.Log("Correctly identified missing required flags")
				} else {
					t.Error("Should have identified missing required flags")
				}

				// Verify the command has the expected flags defined
				nameFlag := cmd.Flag("name")
				blobURLFlag := cmd.Flag("blob-url")
				allFlag := cmd.Flag("all")
				outputFlag := cmd.Flag("output")

				if nameFlag == nil {
					t.Error("Expected name flag to be defined")
				}
				if blobURLFlag == nil {
					t.Error("Expected blob-url flag to be defined")
				}
				if allFlag == nil {
					t.Error("Expected all flag to be defined")
				}
				if outputFlag == nil {
					t.Error("Expected output flag to be defined")
				}

				// Test that flags have expected default values
				if nameFlag != nil && nameFlag.DefValue != "" {
					t.Errorf("Expected name flag default to be empty, got '%s'", nameFlag.DefValue)
				}
				if blobURLFlag != nil && blobURLFlag.DefValue != "" {
					t.Errorf("Expected blob-url flag default to be empty, got '%s'", blobURLFlag.DefValue)
				}
				if allFlag != nil && allFlag.DefValue != "false" {
					t.Errorf("Expected all flag default to be false, got '%s'", allFlag.DefValue)
				}
			},
		},
		{
			name: "valid all flag provided",
			args: []string{"--all"},
			validate: func(t *testing.T, cmd *cobra.Command) {
				allFlag := cmd.Flag("all")
				if allFlag == nil {
					t.Error("Expected all flag to be defined")
					return
				}

				if allFlag.Value.String() != "true" {
					t.Errorf("Expected all flag value 'true', got '%s'", allFlag.Value.String())
				}
			},
		},
		{
			name: "all flag with custom output path",
			args: []string{"--all", "-o", "/custom/path"},
			validate: func(t *testing.T, cmd *cobra.Command) {
				allFlag := cmd.Flag("all")
				outputFlag := cmd.Flag("output")

				if allFlag == nil {
					t.Error("Expected all flag to be defined")
					return
				}
				if outputFlag == nil {
					t.Error("Expected output flag to be defined")
					return
				}

				if allFlag.Value.String() != "true" {
					t.Errorf("Expected all flag value 'true', got '%s'", allFlag.Value.String())
				}

				if outputFlag.Value.String() != "/custom/path" {
					t.Errorf("Expected output flag value '/custom/path', got '%s'", outputFlag.Value.String())
				}
			},
		},
		{
			name: "all-namespaces flag with all flag",
			args: []string{"--all", "--all-namespaces"},
			validate: func(t *testing.T, _ *cobra.Command) {
				if !downloadAll {
					t.Error("Expected downloadAll to be true")
				}
				if !downloadAllNamespaces {
					t.Error("Expected downloadAllNamespaces to be true")
				}
				if captureName != "" {
					t.Error("Expected captureName to be empty")
				}
				if blobURL != "" {
					t.Error("Expected blobURL to be empty")
				}
			},
		},
		{
			name: "all-namespaces flag without all flag (should fail validation)",
			args: []string{"--all-namespaces"},
			validate: func(t *testing.T, _ *cobra.Command) {
				if downloadAll {
					t.Error("Expected downloadAll to be false")
				}
				if !downloadAllNamespaces {
					t.Error("Expected downloadAllNamespaces to be true")
				}
				// This should fail validation in the actual command execution
				// but we can't test that here since we're only parsing flags
			},
		},
		{
			name: "all-namespaces with name flag (should fail validation)",
			args: []string{"--name", "test", "--all-namespaces"},
			validate: func(t *testing.T, _ *cobra.Command) {
				if downloadAll {
					t.Error("Expected downloadAll to be false")
				}
				if !downloadAllNamespaces {
					t.Error("Expected downloadAllNamespaces to be true")
				}
				if captureName != "test" {
					t.Error("Expected captureName to be 'test'")
				}
				// This should fail validation in the actual command execution
			},
		},
	}

	// Test all cases with unified approach
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			resetDownloadGlobals(t)

			cmd := NewDownloadSubCommand()

			// Parse flags without executing the command
			err := cmd.ParseFlags(tc.args)
			if err != nil {
				t.Fatalf("Failed to parse flags: %v", err)
			}

			tc.validate(t, cmd)
		})
	}
}

// resetDownloadGlobals zeros the package-level globals bound to the download
// command's flags and restores them on test cleanup. Cobra binds flag values
// to these globals, so without resetting between subtests one subtest's flag
// values leak into the next, making tests order-dependent.
func resetDownloadGlobals(t *testing.T) {
	t.Helper()
	origCaptureName := captureName
	origBlobURL := blobURL
	origDownloadAll := downloadAll
	origDownloadAllNamespaces := downloadAllNamespaces
	origOutputPath := outputPath

	captureName = ""
	blobURL = ""
	downloadAll = false
	downloadAllNamespaces = false
	outputPath = ""

	t.Cleanup(func() {
		captureName = origCaptureName
		blobURL = origBlobURL
		downloadAll = origDownloadAll
		downloadAllNamespaces = origDownloadAllNamespaces
		outputPath = origOutputPath
	})
}

func TestDownloadAllCapturesGracefulErrorHandling(t *testing.T) {
	resetDownloadGlobals(t)

	// Test the graceful error handling by testing individual components
	// that are used in downloadAllCaptures

	testCases := []struct {
		name        string
		pod         *corev1.Pod
		expectSkip  bool
		description string
	}{
		{
			name:        "successful pod",
			pod:         NewCapturePodsWithStatus("test-capture", "default", "node1", corev1.PodSucceeded),
			expectSkip:  false,
			description: "Pod with Succeeded status should be processed",
		},
		{
			name:        "failed pod",
			pod:         NewCapturePodsWithStatus("test-capture", "default", "node1", corev1.PodFailed),
			expectSkip:  true,
			description: "Pod with Failed status should be skipped with warning",
		},
		{
			name:        "running pod",
			pod:         NewCapturePodsWithStatus("test-capture", "default", "node1", corev1.PodRunning),
			expectSkip:  true,
			description: "Pod with Running status should be skipped with warning",
		},
		{
			name: "pod missing host path annotation",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Labels: map[string]string{
						label.CaptureNameLabel: "test-capture",
					},
					Annotations: map[string]string{
						// Missing CaptureHostPathAnnotationKey
						captureConstants.CaptureFilenameAnnotationKey: "test-file",
					},
				},
				Spec:   corev1.PodSpec{NodeName: "node1"},
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			},
			expectSkip:  true,
			description: "Pod missing host path annotation should be skipped with warning",
		},
		{
			name: "pod missing filename annotation",
			pod: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      "test-pod",
					Namespace: "default",
					Labels: map[string]string{
						label.CaptureNameLabel: "test-capture",
					},
					Annotations: map[string]string{
						captureConstants.CaptureHostPathAnnotationKey: "/tmp/captures",
						// Missing CaptureFilenameAnnotationKey
					},
				},
				Spec:   corev1.PodSpec{NodeName: "node1"},
				Status: corev1.PodStatus{Phase: corev1.PodSucceeded},
			},
			expectSkip:  true,
			description: "Pod missing filename annotation should be skipped with warning",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Test the logic that would be used in downloadAllCaptures
			shouldSkip := false

			// Check pod status
			if tc.pod.Status.Phase != corev1.PodSucceeded {
				shouldSkip = true
				t.Logf("Pod %s would be skipped due to status: %s", tc.pod.Name, tc.pod.Status.Phase)
			}

			// Check annotations if pod status is good
			if !shouldSkip {
				if _, ok := tc.pod.Annotations[captureConstants.CaptureHostPathAnnotationKey]; !ok {
					shouldSkip = true
					t.Logf("Pod %s would be skipped due to missing host path annotation", tc.pod.Name)
				}
				if _, ok := tc.pod.Annotations[captureConstants.CaptureFilenameAnnotationKey]; !ok {
					shouldSkip = true
					t.Logf("Pod %s would be skipped due to missing filename annotation", tc.pod.Name)
				}
			}

			if shouldSkip != tc.expectSkip {
				t.Errorf("Expected skip=%v, got skip=%v for %s", tc.expectSkip, shouldSkip, tc.description)
			}

			t.Logf("Test case '%s' completed: %s", tc.name, tc.description)
		})
	}
}
