// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package capture

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/storage"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	pkgcapture "github.com/microsoft/retina/pkg/capture"
	captureConstants "github.com/microsoft/retina/pkg/capture/constants"
	"github.com/microsoft/retina/pkg/label"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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

// listingSender lists one blob and passes every other request to getBlob.
type listingSender struct {
	getBlob func(*http.Request) (*http.Response, error)
}

// listComp is the comp query value of a List Blobs request.
const listComp = "list"

func (s listingSender) Send(_ *storage.Client, req *http.Request) (*http.Response, error) {
	if req.URL.Query().Get("comp") == listComp {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"application/xml"}},
			Body:       io.NopCloser(strings.NewReader(listBlobsResponse)),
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

			err := downloadFromBlob()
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

			err := downloadFromBlob()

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

// The download pod can only read the host mount, and is bounded in time even if the CLI never deletes it.
func TestDownloadPodIsRestricted(t *testing.T) {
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

			pod, err := service.createDownloadPod(context.Background(), "node", testCapture, downloadCmd)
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
			require.False(t, *sc.AllowPrivilegeEscalation)
			require.False(t, *sc.Privileged)
			require.True(t, *sc.ReadOnlyRootFilesystem)
			require.Equal(t, []corev1.Capability{"ALL"}, sc.Capabilities.Drop)
			require.Empty(t, sc.Capabilities.Add)
			require.Equal(t, corev1.SeccompProfileTypeRuntimeDefault, sc.SeccompProfile.Type)
		})
	}
}

// podCtxRecorder records the context passed to each pod Create and Delete. The fake clientset ignores contexts, so
// this is how the tests see which requests still run after a cancellation, and how long they may take. onCreate,
// when set, runs before a Create is recorded, e.g. to send a Ctrl+C while the request is in flight.
type podCtxRecorder struct {
	kubernetes.Interface
	onCreate func()
	creates  []requestCtx
	deletes  []requestCtx
}

// requestCtx describes a request's context when the request was made.
type requestCtx struct {
	err error
	// bounded is whether the request had to end within downloadPodRequestTimeout.
	bounded bool
}

func newRequestCtx(ctx context.Context) requestCtx {
	deadline, ok := ctx.Deadline()
	return requestCtx{err: ctx.Err(), bounded: ok && time.Until(deadline) <= downloadPodRequestTimeout}
}

func (r *podCtxRecorder) CoreV1() typedcorev1.CoreV1Interface {
	return &coreV1CtxRecorder{CoreV1Interface: r.Interface.CoreV1(), r: r}
}

type coreV1CtxRecorder struct {
	typedcorev1.CoreV1Interface
	r *podCtxRecorder
}

func (c *coreV1CtxRecorder) Pods(namespace string) typedcorev1.PodInterface {
	return &podsCtxRecorder{PodInterface: c.CoreV1Interface.Pods(namespace), r: c.r}
}

type podsCtxRecorder struct {
	typedcorev1.PodInterface
	r *podCtxRecorder
}

func (p *podsCtxRecorder) Create(ctx context.Context, pod *corev1.Pod, opts metav1.CreateOptions) (*corev1.Pod, error) {
	if p.r.onCreate != nil {
		p.r.onCreate()
	}
	p.r.creates = append(p.r.creates, newRequestCtx(ctx))
	created, err := p.PodInterface.Create(ctx, pod, opts)
	if err != nil {
		return nil, fmt.Errorf("creating pod: %w", err)
	}
	return created, nil
}

func (p *podsCtxRecorder) Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error {
	p.r.deletes = append(p.r.deletes, newRequestCtx(ctx))
	if err := p.PodInterface.Delete(ctx, name, opts); err != nil {
		return fmt.Errorf("deleting pod: %w", err)
	}
	return nil
}

var errExecFailed = errors.New("exec failed")

// Once the download pod is created, it's deleted whatever happens next, with a context that isn't cancelled.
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
		name     string
		podPhase corev1.PodPhase
		// cancelFirst cancels before the download starts; cancelOnCreate while the pod is being created.
		cancelFirst    bool
		cancelOnCreate bool
		exec           func(context.CancelFunc) func(context.Context, *corev1.Pod, []string) (string, error)
		wantErr        error
		wantMsg        string
		wantContent    string
		wantNoPod      bool
		// wantWithin, when set, is how quickly DownloadFileContent must return.
		wantWithin time.Duration
	}{
		{name: "pod fails to start", podPhase: corev1.PodFailed, wantErr: ErrFailedToCreateDownloadPod},
		{name: "context cancelled before the pod is created", cancelFirst: true, wantErr: context.Canceled, wantNoPod: true},
		{
			// The create request still completes, so the pod is known and deleted; the readiness wait stops right away.
			name:           "context cancelled while the pod is created",
			podPhase:       corev1.PodPending,
			cancelOnCreate: true,
			wantErr:        context.Canceled,
			wantMsg:        "waiting for download pod",
			wantWithin:     time.Second,
		},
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
			wantErr: context.Canceled,
			wantMsg: "checking ",
			// Measured from the pod being ready (about 1 s into the readiness poll).
			wantWithin: time.Second + 1900*time.Millisecond,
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
			recorder := &podCtxRecorder{Interface: kubeClient}
			service := NewDownloadService(recorder, &rest.Config{}, "test-namespace", testHostPathBaseDir)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tt.cancelFirst {
				cancel()
			}
			if tt.cancelOnCreate {
				recorder.onCreate = cancel
			}
			if tt.exec != nil {
				service.execInPod = tt.exec(cancel)
			}

			start := time.Now()
			got, err := service.DownloadFileContent(ctx, "node", testHostPathBaseDir, testFile, testCapture)
			if tt.wantWithin > 0 {
				require.Less(t, time.Since(start), tt.wantWithin)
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

			if tt.wantNoPod {
				require.Empty(t, recorder.creates, "no pod may be created after a cancellation")
				require.Empty(t, recorder.deletes)
				return
			}
			// Neither request is cut short by a cancellation, but each must end within downloadPodRequestTimeout.
			liveAndBounded := []requestCtx{{bounded: true}}
			require.Equal(t, liveAndBounded, recorder.creates, "exactly one create, with a live and bounded context")

			pods, listErr := kubeClient.CoreV1().Pods("test-namespace").List(context.Background(), metav1.ListOptions{})
			require.NoError(t, listErr)
			require.Empty(t, pods.Items, "the download pod must be deleted")

			require.Equal(t, liveAndBounded, recorder.deletes, "exactly one delete, with a live and bounded context")
			for _, action := range kubeClient.Actions() {
				if del, ok := action.(clienttesting.DeleteAction); ok && action.GetResource().Resource == "pods" {
					require.Equal(t, int64(1), *del.GetDeleteOptions().GracePeriodSeconds)
				}
			}
		})
	}
}

var errDeleteForbidden = errors.New("forbidden")

// A failed delete is reported (the pod stops at its deadline); a pod that's already gone isn't an error.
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
			kubeClient.PrependReactor("delete", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, tt.deleteErr
			})
			service := NewDownloadService(kubeClient, &rest.Config{}, "test-namespace", testHostPathBaseDir)

			service.deleteDownloadPod(context.Background(), "p")

			warnings := logs.FilterMessage("Failed to delete download pod; it stops at its deadline").All()
			if !tt.wantWarn {
				require.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			require.Equal(t, "p", warnings[0].ContextMap()["name"])
		})
	}
}

// After an interrupt, "download --all" stops instead of trying (and warning about) every remaining capture.
func TestCreateStreamingTarGzArchiveStopsWhenInterrupted(t *testing.T) {
	originalBaseDir := opts.hostPathBaseDir
	opts.hostPathBaseDir = testHostPathBaseDir
	t.Cleanup(func() { opts.hostPathBaseDir = originalBaseDir })

	newClient := func(captureNames ...string) *fake.Clientset {
		objects := make([]runtime.Object, 0, 1+len(captureNames))
		objects = append(objects, NewLinuxNode("node"))
		for _, name := range captureNames {
			objects = append(objects, NewCapturePodsWithStatus(name, "ns", "node", corev1.PodSucceeded))
		}
		return fake.NewClientset(objects...)
	}
	downloadPodCreates := func(kubeClient *fake.Clientset) int {
		var n int
		for _, action := range kubeClient.Actions() {
			if _, ok := action.(clienttesting.CreateAction); ok && action.GetResource().Resource == "pods" {
				n++
			}
		}
		return n
	}

	t.Run("interrupted while listing a capture's pods", func(t *testing.T) {
		kubeClient := newClient("capture-a", "capture-b")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		kubeClient.PrependReactor("list", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
			cancel()
			return true, nil, context.Canceled
		})
		captures := map[Key][]batchv1.Job{
			{Name: "capture-a", Namespace: "ns"}: nil,
			{Name: "capture-b", Namespace: "ns"}: nil,
		}

		archive := filepath.Join(t.TempDir(), "all.tar.gz")
		err := createStreamingTarGzArchive(ctx, archive, captures, kubeClient, &rest.Config{})
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, archive+" is incomplete")
		require.Zero(t, downloadPodCreates(kubeClient))
	})

	t.Run("interrupted during the first download", func(t *testing.T) {
		kubeClient := newClient("capture-a")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		// Ctrl+C right after the first download pod is created.
		kubeClient.PrependReactor("create", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
			cancel()
			return false, nil, nil
		})

		// One capture, so that skipping the failed file and finishing would return no error.
		captures := map[Key][]batchv1.Job{{Name: "capture-a", Namespace: "ns"}: nil}
		archive := filepath.Join(t.TempDir(), "all.tar.gz")
		err := createStreamingTarGzArchive(ctx, archive, captures, kubeClient, &rest.Config{})
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorContains(t, err, archive+" is incomplete")
		require.Equal(t, 1, downloadPodCreates(kubeClient))
	})
}

// A cluster download that isn't interrupted returns its own result.
func TestRunInterruptibleReturnsTheDownloadResult(t *testing.T) {
	require.NoError(t, runInterruptible(func(context.Context) error { return nil }))
	require.ErrorIs(t, runInterruptible(func(context.Context) error { return errExecFailed }), errExecFailed)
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
