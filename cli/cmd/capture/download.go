// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package capture

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/Azure/azure-sdk-for-go/storage"
	retinacmd "github.com/microsoft/retina/cli/cmd"
	pkgcapture "github.com/microsoft/retina/pkg/capture"
	captureConstants "github.com/microsoft/retina/pkg/capture/constants"
	captureFile "github.com/microsoft/retina/pkg/capture/file"
	captureUtils "github.com/microsoft/retina/pkg/capture/utils"
	captureLabels "github.com/microsoft/retina/pkg/label"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"go.uber.org/zap"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"
	"k8s.io/kubectl/pkg/scheme"
	"k8s.io/kubectl/pkg/util/i18n"
	"k8s.io/kubectl/pkg/util/templates"
	"k8s.io/utils/ptr"
)

// NodeOS represents the operating system of a Kubernetes node
type NodeOS *int

const (
	LinuxOS   = 0
	WindowsOS = 1
)

var (
	Linux   NodeOS = &[]int{LinuxOS}[0]
	Windows NodeOS = &[]int{WindowsOS}[0]
)

const (
	DefaultOutputPath = "./"
)

const (
	// fileExistsMarker is the stdout sentinel FileCheckCommand prints when the
	// file check passes, shared by both the Linux and Windows commands.
	fileExistsMarker = "FILE_EXISTS"
	// linuxFileCheckScript is run via sh -c with the untrusted path bound to
	// $1 (a positional parameter), never spliced into the script text, so it
	// can't be re-parsed as shell syntax.
	linuxFileCheckScript = `if [ -r "$1" ]; then echo ` + fileExistsMarker + `; fi`
)

const (
	// downloadPodMaxLifetimeSeconds bounds how long a download pod runs if the CLI exits before deleting it: it's the
	// pod's activeDeadlineSeconds and the length of its keep-alive command. The CLI deletes the pod as soon as the
	// download ends, so this only needs to leave room for reading a large file.
	downloadPodMaxLifetimeSeconds = 1800
	// downloadPodRequestTimeout bounds creating and deleting a download pod. Both still run after Ctrl+C.
	downloadPodRequestTimeout = 30 * time.Second
	windowsShell              = "cmd"
)

// hostPath and fileName come from pod annotations, which are not guaranteed
// to have gone through Capture-creation-time validation (an attacker with
// pod-create permission can set them directly), so both are checked here
// before being used to build a download-helper command or a hostPath volume.
// hostPath must be an absolute path inside the host path base directory
// (see pkgcapture.ValidateResolvedHostPath). fileName is additionally used as
// a bare basename (e.g. joined with an output directory or written as a tar
// entry name), so it must not contain a path separator at all, or a value like
// "../../escape" would still traverse out of the intended directory.
var ErrUnsafeDownloadPath = errors.New("hostPath or file name in the capture pod annotations is not allowed")

var errUnsafeFileName = errors.New("file name must be a single path segment without unsafe characters")

// blobStorageSender replaces the storage client's sender when set (tests only, to disable retries).
var blobStorageSender storage.Sender

var (
	blobURL               string
	ErrCreateDirectory    = errors.New("failed to create directory")
	ErrGetNodeInfo        = errors.New("failed to get node information")
	ErrWriteFileToHost    = errors.New("failed to write file to host")
	ErrObtainPodList      = errors.New("failed to obtain list of pods")
	ErrExecFileDownload   = errors.New("failed to exec file download in container")
	ErrCreateDownloadPod  = errors.New("failed to create download pod")
	ErrGetDownloadPod     = errors.New("failed to get download pod")
	ErrCheckFileExistence = errors.New("failed to check file existence")
	ErrCreateExecutor     = errors.New("failed to create executor")
	ErrExecCommand        = errors.New("failed to exec command")
	ErrCreateOutputDir    = errors.New("failed to create output directory")
	ErrNoBlobsFound       = errors.New("no blobs found with prefix")
	captureName           string
	outputPath            string
	downloadAll           bool
	downloadAllNamespaces bool
)

var (
	ErrNoPodFound                = errors.New("no pod found for job")
	ErrManyPodsFound             = errors.New("more than one pod found for job; expected exactly one")
	ErrCaptureContainerNotFound  = errors.New("capture container not found in pod")
	ErrFileNotAccessible         = errors.New("file does not exist or is not readable")
	ErrEmptyDownloadOutput       = errors.New("download command produced no output")
	ErrFailedToCreateDownloadPod = errors.New("failed to create download pod")
	ErrUnsupportedNodeOS         = errors.New("unsupported node operating system")
	ErrMissingRequiredFlags      = errors.New("either --name, --blob-url, or --all must be specified")
	ErrAllNamespacesRequiresAll  = errors.New("--all-namespaces flag can only be used with --all flag")
)

// DownloadCmd holds all OS-specific commands and configurations
type DownloadCmd struct {
	// HostPath is the node directory to mount: the validated host path base directory.
	HostPath         string
	ContainerImage   string
	SrcFilePath      string
	MountPath        string
	KeepAliveCommand []string
	FileCheckCommand []string
	FileReadCommand  []string
	// SecurityContext is the download container's security context; nil on Windows, where the Linux settings
	// don't apply.
	SecurityContext *corev1.SecurityContext
}

// DownloadService encapsulates the download functionality and shared dependencies
type DownloadService struct {
	kubeClient kubernetes.Interface
	config     *rest.Config
	namespace  string
	// hostPathBaseDir is the node directory that capture files must be in.
	hostPathBaseDir string
	// execInPod runs a command in the download pod; createDownloadExec outside tests.
	execInPod func(ctx context.Context, pod *corev1.Pod, command []string) (string, error)
}

// Key represents a unique capture identifier
type Key struct {
	Name      string
	Namespace string
}

// NewDownloadService creates a new download service with shared dependencies. Only capture files under
// hostPathBaseDir (DefaultHostPathBaseDir when empty) are downloaded.
func NewDownloadService(kubeClient kubernetes.Interface, config *rest.Config, namespace, hostPathBaseDir string) *DownloadService {
	ds := &DownloadService{
		kubeClient:      kubeClient,
		config:          config,
		namespace:       namespace,
		hostPathBaseDir: hostPathBaseDir,
	}
	ds.execInPod = ds.createDownloadExec
	return ds
}

func getDownloadCmd(node *corev1.Node, hostPath, fileName, hostPathBaseDir string) (*DownloadCmd, error) {
	// Only reachable via a pod annotation that bypassed Capture-creation-time
	// validation (or a --host-path-base-dir that doesn't match the one used at
	// creation), so surface it as a warning for tampering detection.
	rejectPath := func(reason error) (*DownloadCmd, error) {
		retinacmd.Logger.Warn("Rejected unsafe download path from pod annotations",
			zap.String("node", node.Name), zap.String("hostPath", hostPath), zap.String("fileName", fileName),
			zap.String("hostPathBaseDir", hostPathBaseDir), zap.Error(reason))
		return nil, fmt.Errorf("%w: hostPath=%q fileName=%q: %w", ErrUnsafeDownloadPath, hostPath, fileName, reason)
	}

	if pkgcapture.UnsafePathChars.MatchString(fileName) || strings.ContainsAny(fileName, `/\`) {
		return rejectPath(errUnsafeFileName)
	}
	// Only the base directory is mounted, read-only, and the file is read through its path relative to it. A path
	// under the base directory can be a symlink (for example, one created through an earlier download pod), and the
	// kubelet follows symlinks when it mounts a hostPath; inside the container, a symlink resolves within the
	// container's own filesystem instead of the node's.
	baseDir, relPath, err := pkgcapture.ValidateResolvedHostPath(hostPath, hostPathBaseDir)
	if errors.Is(err, pkgcapture.ErrHostPathEscapesBase) {
		err = fmt.Errorf("%w (if the capture was created with a different base directory, pass it with --host-path-base-dir)", err)
	}
	if err != nil {
		return rejectPath(err)
	}

	nodeOS, err := getNodeOS(node)
	if err != nil {
		return nil, err
	}

	if nodeOS == nil {
		return nil, ErrUnsupportedNodeOS
	}

	switch *nodeOS {
	case WindowsOS:
		mountPath := "C:\\host" + strings.TrimSuffix(strings.ReplaceAll(baseDir, "/", "\\"), "\\")
		srcDir := mountPath
		if relPath != "" {
			srcDir += "\\" + strings.ReplaceAll(relPath, "/", "\\")
		}
		srcFilePath := srcDir + "\\" + fileName + ".tar.gz"
		return &DownloadCmd{
			HostPath:         baseDir,
			ContainerImage:   getWindowsContainerImage(node),
			SrcFilePath:      srcFilePath,
			MountPath:        mountPath,
			KeepAliveCommand: []string{windowsShell, "/c", fmt.Sprintf("echo Download pod ready & ping -n %d 127.0.0.1 > nul", downloadPodMaxLifetimeSeconds+1)},
			FileCheckCommand: []string{windowsShell, "/c", "if", "exist", srcFilePath, "echo", fileExistsMarker},
			FileReadCommand:  []string{windowsShell, "/c", "type", srcFilePath},
		}, nil
	case LinuxOS:
		mountPath := path.Join("/host", baseDir)
		srcFilePath := path.Join(mountPath, relPath, fileName) + ".tar.gz"
		return &DownloadCmd{
			HostPath:         baseDir,
			ContainerImage:   "mcr.microsoft.com/azurelinux/busybox:1.36",
			SrcFilePath:      srcFilePath,
			MountPath:        mountPath,
			KeepAliveCommand: []string{"sh", "-c", fmt.Sprintf("echo 'Download pod ready'; sleep %d", downloadPodMaxLifetimeSeconds)},
			FileCheckCommand: []string{"sh", "-c", linuxFileCheckScript, "sh", srcFilePath},
			FileReadCommand:  []string{"cat", srcFilePath},
			SecurityContext:  linuxDownloadSecurityContext(),
		}, nil
	default:
		return nil, ErrUnsupportedNodeOS
	}
}

// linuxDownloadSecurityContext only allows what the download needs: reading files from the read-only host mount.
// The container keeps the image's user, root: the capture Job writes capture files as root, and they may not be
// readable by other users. With every capability dropped, root can't bypass file permissions.
func linuxDownloadSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		AllowPrivilegeEscalation: ptr.To(false),
		Privileged:               ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
		SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
	}
}

func getNodeOS(node *corev1.Node) (NodeOS, error) {
	nodeOS := strings.ToLower(node.Status.NodeInfo.OperatingSystem)

	if strings.Contains(nodeOS, "windows") {
		retinacmd.Logger.Info("Detected node OS: Windows", zap.String("node", node.Name), zap.String("os", node.Status.NodeInfo.OperatingSystem))
		return Windows, nil
	}

	if strings.Contains(nodeOS, "linux") {
		retinacmd.Logger.Info("Detected node OS: Linux", zap.String("node", node.Name), zap.String("os", node.Status.NodeInfo.OperatingSystem))
		return Linux, nil
	}

	return nil, fmt.Errorf("unsupported operating system: %s: %w", node.Status.NodeInfo.OperatingSystem, ErrUnsupportedNodeOS)
}

// Detects the Windows LTSC version and returns the appropriate nanoserver image
func getWindowsContainerImage(node *corev1.Node) string {
	osImage := strings.ToLower(node.Status.NodeInfo.OSImage)

	var suffix string
	switch {
	case strings.Contains(osImage, "2025"):
		suffix = "ltsc2025"
	case strings.Contains(osImage, "2022"):
		suffix = "ltsc2022"
	case strings.Contains(osImage, "2016"):
		suffix = "ltsc2016"
	default:
		retinacmd.Logger.Warn("Could not determine Windows LTSC version, defaulting to ltsc2022",
			zap.String("node", node.Name),
			zap.String("osImage", osImage))
		suffix = "ltsc2022"
	}

	containerImage := "mcr.microsoft.com/windows/nanoserver:" + suffix
	retinacmd.Logger.Info("Selected Windows container image", zap.String("image", containerImage))

	return containerImage
}

var downloadExample = templates.Examples(i18n.T(`
		# List Retina capture jobs
		kubectl retina capture list

		# Download the capture file(s) created using the capture name
		kubectl retina capture download --name "<capture-name>"

		# Download the capture file(s) created using the capture name and define output location
		kubectl retina capture download --name "<capture-name>" -o "<output-location>"

		# Download all available captures
		kubectl retina capture download --all

		# Download all available captures from all namespaces
		kubectl retina capture download --all --all-namespaces

		# Download capture file(s) from Blob Storage via Blob URL (Blob URL requires Read/List permissions)
		kubectl retina capture download --blob-url "<blob-url>"
`))

func downloadFromCluster(ctx context.Context, config *rest.Config, namespace string) error {
	fmt.Println("Downloading capture: ", captureName)
	kubeClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("failed to initialize k8s client: %w", err)
	}

	downloadService := NewDownloadService(kubeClient, config, namespace, opts.hostPathBaseDir)

	pods, err := getCapturePods(ctx, kubeClient, captureName, namespace)
	if err != nil {
		return fmt.Errorf("failed to obtain capture pod: %w", err)
	}

	err = os.MkdirAll(filepath.Join(outputPath, captureName), 0o775)
	if err != nil {
		return errors.Join(ErrCreateDirectory, err)
	}

	for i := range pods.Items {
		pod := pods.Items[i]
		if pod.Status.Phase != corev1.PodSucceeded {
			return fmt.Errorf("%s: %w", captureName, ErrNoPodFound)
		}

		nodeName := pod.Spec.NodeName
		hostPath, ok := pod.Annotations[captureConstants.CaptureHostPathAnnotationKey]
		if !ok {
			return errors.New("cannot obtain host path from pod annotations")
		}
		fileName, ok := pod.Annotations[captureConstants.CaptureFilenameAnnotationKey]
		if !ok {
			return errors.New("cannot obtain capture file name from pod annotations")
		}

		err = downloadService.DownloadFile(ctx, nodeName, hostPath, fileName, captureName)
		if err != nil {
			return err
		}
	}

	return nil
}

// DownloadFile downloads a capture file from a specific node
func (ds *DownloadService) DownloadFile(ctx context.Context, nodeName, hostPath, fileName, captureName string) error {
	content, err := ds.DownloadFileContent(ctx, nodeName, hostPath, fileName, captureName)
	if err != nil {
		return err
	}

	outputFile := filepath.Join(outputPath, captureName, fileName+".tar.gz")
	fmt.Printf("Bytes retrieved: %d\n", len(content))

	err = os.WriteFile(outputFile, content, 0o600)
	if err != nil {
		return errors.Join(ErrWriteFileToHost, err)
	}

	fmt.Printf("File written to: %s\n", outputFile)
	return nil
}

// DownloadFileContent downloads a capture file from a specific node and returns the content
func (ds *DownloadService) DownloadFileContent(ctx context.Context, nodeName, hostPath, fileName, captureName string) ([]byte, error) {
	node, err := ds.kubeClient.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return nil, errors.Join(ErrGetNodeInfo, err)
	}

	downloadCmd, err := getDownloadCmd(node, hostPath, fileName, ds.hostPathBaseDir)
	if err != nil {
		return nil, err
	}

	fmt.Println("File to be downloaded: ", downloadCmd.SrcFilePath)
	downloadPod, err := ds.createDownloadPod(ctx, nodeName, captureName, downloadCmd)
	if err != nil {
		return nil, err
	}
	// Registered as soon as the pod exists, so it's deleted whatever fails next, including the readiness wait.
	defer ds.deleteDownloadPod(ctx, downloadPod.Name)

	downloadPod, err = ds.waitForPodReady(ctx, downloadPod.Name)
	if err != nil {
		return nil, err
	}

	fileExists, err := ds.verifyFileExists(ctx, downloadPod, downloadCmd)
	if err != nil || !fileExists {
		return nil, err
	}

	fmt.Println("Obtaining file...")
	fileContent, err := ds.executeFileDownload(ctx, downloadPod, downloadCmd)
	if err != nil {
		return nil, err
	}

	return fileContent, nil
}

func getCapturePods(ctx context.Context, kubeClient kubernetes.Interface, captureName, namespace string) (*corev1.PodList, error) {
	pods, err := kubeClient.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
		LabelSelector: captureLabels.CaptureNameLabel + "=" + captureName,
	})
	if err != nil {
		return &corev1.PodList{}, errors.Join(ErrObtainPodList, err)
	}
	if len(pods.Items) == 0 {
		return &corev1.PodList{}, fmt.Errorf("%s: %w", captureName, ErrNoPodFound)
	}

	return pods, nil
}

// executeFileDownload downloads the file content from the pod
func (ds *DownloadService) executeFileDownload(ctx context.Context, pod *corev1.Pod, downloadCmd *DownloadCmd) ([]byte, error) {
	content, err := ds.execInPod(ctx, pod, downloadCmd.FileReadCommand)
	if err != nil {
		return nil, errors.Join(ErrExecFileDownload, err)
	}

	if content == "" {
		return nil, ErrEmptyDownloadOutput
	}

	return []byte(content), nil
}

// createDownloadPod creates a pod for downloading files from the host
func (ds *DownloadService) createDownloadPod(ctx context.Context, nodeName, captureName string, downloadCmd *DownloadCmd) (*corev1.Pod, error) {
	podName := captureName + "-download-" + rand.String(5)

	podSpec := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: ds.namespace,
			Labels:    captureUtils.GetDownloadLabelsFromCaptureName(captureName),
		},
		Spec: corev1.PodSpec{
			NodeName:                      nodeName,
			ActiveDeadlineSeconds:         ptr.To[int64](downloadPodMaxLifetimeSeconds),
			TerminationGracePeriodSeconds: ptr.To[int64](0),
			AutomountServiceAccountToken:  ptr.To(false),
			Containers: []corev1.Container{
				{
					Name:            captureConstants.DownloadContainerName,
					Image:           downloadCmd.ContainerImage,
					Command:         downloadCmd.KeepAliveCommand,
					SecurityContext: downloadCmd.SecurityContext,
					VolumeMounts: []corev1.VolumeMount{
						{
							Name:      "host-mount",
							MountPath: downloadCmd.MountPath,
							ReadOnly:  true,
						},
					},
				},
			},
			RestartPolicy: corev1.RestartPolicyNever,
			Volumes: []corev1.Volume{
				{
					Name: "host-mount",
					VolumeSource: corev1.VolumeSource{
						HostPath: &corev1.HostPathVolumeSource{
							Path: downloadCmd.HostPath,
							// Must already exist: nothing is created on the node.
							Type: ptr.To(corev1.HostPathDirectory),
						},
					},
				},
			},
		},
	}

	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("download pod not created: %w", err)
	}
	fmt.Printf("Creating download pod: %s\n", podName)
	// Ctrl+C doesn't cut the request short: the pod could then exist without the CLI knowing it has to delete it.
	createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), downloadPodRequestTimeout)
	defer cancel()
	pod, err := ds.kubeClient.CoreV1().Pods(ds.namespace).Create(createCtx, podSpec, metav1.CreateOptions{})
	if err != nil {
		return nil, errors.Join(ErrCreateDownloadPod, err)
	}
	return pod, nil
}

// deleteDownloadPod deletes a download pod. It uses its own context, detached from ctx, so the pod is still deleted
// when ctx was cancelled (e.g. Ctrl+C) or its deadline passed. The grace period is 1 s, not 0: 0 removes the pod
// from the API right away while its container may still be running on the node.
func (ds *DownloadService) deleteDownloadPod(ctx context.Context, podName string) {
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), downloadPodRequestTimeout)
	defer cancel()
	err := ds.kubeClient.CoreV1().Pods(ds.namespace).Delete(deleteCtx, podName, metav1.DeleteOptions{GracePeriodSeconds: ptr.To[int64](1)})
	if err != nil && !apierrors.IsNotFound(err) {
		retinacmd.Logger.Warn("Failed to delete download pod; it stops at its deadline",
			zap.String("namespace", ds.namespace), zap.String("name", podName), zap.Error(err))
	}
}

// waitForPodReady waits for the pod to be in running state
func (ds *DownloadService) waitForPodReady(ctx context.Context, podName string) (*corev1.Pod, error) {
	timeout := time.After(30 * time.Second)
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for download pod to become ready: %w", ctx.Err())
		case <-timeout:
			return nil, fmt.Errorf("timeout waiting for download pod to become ready: %w", ErrFailedToCreateDownloadPod)
		case <-ticker.C:
			pod, err := ds.kubeClient.CoreV1().Pods(ds.namespace).Get(ctx, podName, metav1.GetOptions{})
			if err != nil {
				return nil, errors.Join(ErrGetDownloadPod, err)
			}
			if pod.Status.Phase == corev1.PodRunning {
				return pod, nil
			}
			if pod.Status.Phase == corev1.PodFailed {
				return nil, fmt.Errorf("download pod failed to spin up successfully: %w", ErrFailedToCreateDownloadPod)
			}
		}
	}
}

// verifyFileExists checks if the target file exists and is accessible
func (ds *DownloadService) verifyFileExists(ctx context.Context, pod *corev1.Pod, downloadCmd *DownloadCmd) (bool, error) {
	maxAttempts := 3

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		checkOutput, err := ds.execInPod(ctx, pod, downloadCmd.FileCheckCommand)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, fmt.Errorf("checking %s: %w", downloadCmd.SrcFilePath, ctxErr)
		}
		if err != nil {
			if attempt == maxAttempts {
				return false, fmt.Errorf("failed to check file existence after %d attempts: %w", attempt, err)
			}
		} else if strings.Contains(checkOutput, fileExistsMarker) {
			return true, nil
		}

		// no retry follows the final attempt, so don't wait before returning below
		if attempt < maxAttempts {
			select {
			case <-ctx.Done():
				return false, fmt.Errorf("checking %s: %w", downloadCmd.SrcFilePath, ctx.Err())
			case <-time.After(time.Duration(attempt*2) * time.Second):
			}
		}
	}

	return false, fmt.Errorf("%s: %w", downloadCmd.SrcFilePath, ErrFileNotAccessible)
}

// createDownloadExec executes a command in the pod and returns the output
func (ds *DownloadService) createDownloadExec(ctx context.Context, pod *corev1.Pod, command []string) (string, error) {
	req := ds.kubeClient.CoreV1().RESTClient().Post().
		Resource("pods").
		Name(pod.Name).
		Namespace(pod.Namespace).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: captureConstants.DownloadContainerName,
			Command:   command,
			Stdout:    true,
			Stderr:    true,
		}, scheme.ParameterCodec)

	exec, err := remotecommand.NewSPDYExecutor(ds.config, "POST", req.URL())
	if err != nil {
		return "", errors.Join(ErrCreateExecutor, err)
	}

	var outBuf, errBuf bytes.Buffer
	streamOpts := remotecommand.StreamOptions{
		Stdout: &outBuf,
		Stderr: &errBuf,
	}

	if err = exec.StreamWithContext(ctx, streamOpts); err != nil {
		return "", fmt.Errorf("failed to exec command (stderr: %s): %w", errBuf.String(), err)
	}

	return outBuf.String(), nil
}

func downloadFromBlob() error {
	// The SAS URL carries a credential, so it's never printed, and errors that may contain it are redacted.
	u, err := url.Parse(blobURL)
	if err != nil {
		err = captureUtils.RedactURLQueriesInError(err)
		retinacmd.Logger.Error("err: ", zap.Error(err))
		return fmt.Errorf("failed to parse SAS URL: %w", err)
	}

	b, err := storage.NewAccountSASClientFromEndpointToken(u.String(), u.Query().Encode())
	if err != nil {
		err = captureUtils.RedactURLQueriesInError(err)
		retinacmd.Logger.Error("err: ", zap.Error(err))
		return fmt.Errorf("failed to create storage account client: %w", err)
	}

	if blobStorageSender != nil {
		b.Sender = blobStorageSender
	}

	blobService := b.GetBlobService()
	containerPath := strings.TrimLeft(u.Path, "/")
	splitPath := strings.SplitN(containerPath, "/", 2)
	containerName := splitPath[0]

	params := storage.ListBlobsParameters{Prefix: *opts.Name}
	blobList, err := blobService.GetContainerReference(containerName).ListBlobs(params)
	if err != nil {
		err = captureUtils.RedactURLQueriesInError(err)
		retinacmd.Logger.Error("err: ", zap.Error(err))
		return fmt.Errorf("failed to list blobstore: %w", err)
	}

	if len(blobList.Blobs) == 0 {
		retinacmd.Logger.Error("err: ", zap.Error(err))
		return fmt.Errorf("%w: %s", ErrNoBlobsFound, *opts.Name)
	}

	err = os.MkdirAll(outputPath, 0o775)
	if err != nil {
		return errors.Join(ErrCreateOutputDir, err)
	}

	for i := range blobList.Blobs {
		blob := blobList.Blobs[i]
		blobRef := blobService.GetContainerReference(containerName).GetBlobReference(blob.Name)
		readCloser, err := blobRef.Get(&storage.GetBlobOptions{})
		if err != nil {
			err = captureUtils.RedactURLQueriesInError(err)
			retinacmd.Logger.Error("err: ", zap.Error(err))
			return fmt.Errorf("failed to read from blobstore: %w", err)
		}

		blobData, err := io.ReadAll(readCloser)
		readCloser.Close()
		if err != nil {
			err = captureUtils.RedactURLQueriesInError(err)
			retinacmd.Logger.Error("err: ", zap.Error(err))
			return fmt.Errorf("failed to obtain blob from blobstore: %w", err)
		}

		outputFile := filepath.Join(outputPath, blob.Name)
		err = os.WriteFile(outputFile, blobData, 0o600)
		if err != nil {
			retinacmd.Logger.Error("err: ", zap.Error(err))
			return fmt.Errorf("failed to write file: %w", err)
		}

		fmt.Println("Downloaded: ", outputFile)
	}
	return nil
}

func downloadAllCaptures(ctx context.Context, config *rest.Config, namespace string) error {
	if downloadAllNamespaces {
		fmt.Println("Downloading all captures from all namespaces...")
	} else {
		fmt.Printf("Downloading all captures for namespace %s...\n", namespace)
	}
	kubeClient, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("failed to initialize k8s client: %w", err)
	}

	// List all capture jobs with the capture app label
	captureJobSelector := &metav1.LabelSelector{
		MatchLabels: map[string]string{
			captureLabels.AppLabel: captureConstants.CaptureAppname,
		},
	}
	labelSelector, err := metav1.LabelSelectorAsSelector(captureJobSelector)
	if err != nil {
		return fmt.Errorf("failed to parse label selector: %w", err)
	}

	var jobList *batchv1.JobList
	if downloadAllNamespaces {
		// Search across all namespaces
		jobList, err = kubeClient.BatchV1().Jobs("").List(ctx, metav1.ListOptions{
			LabelSelector: labelSelector.String(),
		})
		if err != nil {
			return fmt.Errorf("failed to list capture jobs across all namespaces: %w", err)
		}
	} else {
		// Search in specified namespace only
		jobList, err = kubeClient.BatchV1().Jobs(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: labelSelector.String(),
		})
		if err != nil {
			return fmt.Errorf("failed to list capture jobs: %w", err)
		}
	}

	if len(jobList.Items) == 0 {
		if downloadAllNamespaces {
			fmt.Printf("No captures found across all namespaces\n")
		} else {
			fmt.Printf("No captures found in namespace %s\n", namespace)
		}
		return nil
	}

	// Group jobs by capture name and namespace
	captureToJobs := make(map[Key][]batchv1.Job)
	for i := range jobList.Items {
		job := &jobList.Items[i]
		captureNameFromLabel, ok := job.Labels[captureLabels.CaptureNameLabel]
		if !ok {
			continue
		}
		key := Key{Name: captureNameFromLabel, Namespace: job.Namespace}
		captureToJobs[key] = append(captureToJobs[key], *job)
	}

	fmt.Printf("Found %d capture(s) to download\n", len(captureToJobs))

	// Create the final archive using streaming approach to avoid memory issues
	timestamp := captureFile.TimeToString(captureFile.Now())
	finalArchivePath := filepath.Join(outputPath, fmt.Sprintf("all-captures-%s.tar.gz", timestamp))

	fmt.Printf("Creating final archive: %s\n", finalArchivePath)
	err = createStreamingTarGzArchive(ctx, finalArchivePath, captureToJobs, kubeClient, config)
	if err != nil {
		return fmt.Errorf("failed to create final archive: %w", err)
	}

	fmt.Printf("Successfully created archive: %s\n", finalArchivePath)
	return nil
}

// createStreamingTarGzArchive creates a tar.gz archive by streaming files one at a time to avoid memory issues
func createStreamingTarGzArchive(ctx context.Context, outputPath string, captureToJobs map[Key][]batchv1.Job, kubeClient kubernetes.Interface, config *rest.Config) error {
	// Create the output file
	outFile, err := os.Create(outputPath)
	if err != nil {
		return fmt.Errorf("failed to create archive file: %w", err)
	}
	defer outFile.Close()

	// Create gzip writer
	gzipWriter := gzip.NewWriter(outFile)
	defer gzipWriter.Close()

	// Create tar writer
	tarWriter := tar.NewWriter(gzipWriter)
	defer tarWriter.Close()

	// We'll create download services per namespace as needed
	downloadServices := make(map[string]*DownloadService)
	fileCount := 0

	// Process each capture and stream files directly to archive
	for captureKey := range captureToJobs {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("download interrupted, %s is incomplete: %w", outputPath, err)
		}
		currentCaptureName := captureKey.Name
		currentNamespace := captureKey.Namespace
		fmt.Printf("Processing capture: %s in namespace: %s\n", currentCaptureName, currentNamespace)

		// Get or create download service for this namespace
		downloadService, exists := downloadServices[currentNamespace]
		if !exists {
			downloadService = NewDownloadService(kubeClient, config, currentNamespace, opts.hostPathBaseDir)
			downloadServices[currentNamespace] = downloadService
		}

		// Get pods for this capture and download files
		pods, podsErr := getCapturePods(ctx, kubeClient, currentCaptureName, currentNamespace)
		if podsErr != nil {
			fmt.Printf("Warning: Failed to get pods for capture %s in namespace %s: %v\n", currentCaptureName, currentNamespace, podsErr)
			continue
		}

		for i := range pods.Items {
			pod := pods.Items[i]
			if pod.Status.Phase != corev1.PodSucceeded {
				fmt.Printf("Warning: Pod %s is not in Succeeded phase (status: %s), skipping\n", pod.Name, pod.Status.Phase)
				continue
			}

			nodeName := pod.Spec.NodeName
			hostPath, ok := pod.Annotations[captureConstants.CaptureHostPathAnnotationKey]
			if !ok {
				fmt.Printf("Warning: Cannot obtain host path from pod annotations for %s\n", pod.Name)
				continue
			}
			fileName, ok := pod.Annotations[captureConstants.CaptureFilenameAnnotationKey]
			if !ok {
				fmt.Printf("Warning: Cannot obtain capture file name from pod annotations for %s\n", pod.Name)
				continue
			}

			// Download file content (this is still done in memory per file, but not all files at once)
			content, err := downloadService.DownloadFileContent(ctx, nodeName, hostPath, fileName, currentCaptureName)
			// After an interrupt, stop instead of warning about and skipping every remaining file.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return fmt.Errorf("download interrupted, %s is incomplete: %w", outputPath, ctxErr)
			}
			if err != nil {
				fmt.Printf("Warning: Failed to download file from pod %s: %v\n", pod.Name, err)
				continue
			}

			// Determine archive path based on whether we're using all namespaces
			var archivePath string
			if downloadAllNamespaces {
				// Include namespace in path: namespace/captureName/fileName.tar.gz
				archivePath = filepath.Join(currentNamespace, currentCaptureName, fileName+".tar.gz")
			} else {
				// Original path: captureName/fileName.tar.gz
				archivePath = filepath.Join(currentCaptureName, fileName+".tar.gz")
			}

			// Stream file directly to archive
			header := &tar.Header{
				Name: archivePath,
				Mode: 0o600,
				Size: int64(len(content)),
			}

			// Write header
			if err := tarWriter.WriteHeader(header); err != nil {
				return fmt.Errorf("failed to write header for %s: %w", archivePath, err)
			}

			// Write content
			if _, err := tarWriter.Write(content); err != nil {
				return fmt.Errorf("failed to write content for %s: %w", archivePath, err)
			}

			fileCount++
			fmt.Printf("Added %s (%d bytes) to archive\n", archivePath, len(content))
		}
	}

	if fileCount == 0 {
		// Remove the empty archive file
		outFile.Close()
		os.Remove(outputPath)
		fmt.Println("No capture files were successfully downloaded")
		return nil
	}

	fmt.Printf("Successfully added %d files to archive\n", fileCount)
	return nil
}

// runInterruptible runs a cluster download whose context is cancelled by Ctrl+C or SIGTERM instead of the CLI being
// killed, so the download pod is still deleted. An interrupted download fails even if it finished. After the first
// signal, the default handling is restored, so a second Ctrl+C ends the CLI right away.
func runInterruptible(download func(ctx context.Context) error) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	if err := download(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("download interrupted: %w", err)
	}
	return nil
}

func NewDownloadSubCommand() *cobra.Command {
	downloadCapture := &cobra.Command{
		Use:     "download",
		Short:   "Download Retina Captures",
		Example: downloadExample,
		RunE: func(*cobra.Command, []string) error {
			viper.AutomaticEnv()

			kubeConfig, err := opts.ToRESTConfig()
			if err != nil {
				return fmt.Errorf("failed to compose k8s rest config: %w", err)
			}

			captureNamespace := *opts.Namespace
			if captureNamespace == "" {
				captureNamespace = "default"
			}

			if captureName == "" && blobURL == "" && !downloadAll {
				return ErrMissingRequiredFlags
			}

			// Validate all-namespaces flag usage
			if downloadAllNamespaces && !downloadAll {
				return ErrAllNamespacesRequiresAll
			}

			if captureName != "" {
				err = runInterruptible(func(ctx context.Context) error {
					return downloadFromCluster(ctx, kubeConfig, captureNamespace)
				})
				if err != nil {
					return err
				}
			}

			// Blob downloads create no pod, so they keep the default signal handling.
			if blobURL != "" {
				err = downloadFromBlob()
				if err != nil {
					return err
				}
			}

			if downloadAll {
				err = runInterruptible(func(ctx context.Context) error {
					return downloadAllCaptures(ctx, kubeConfig, captureNamespace)
				})
				if err != nil {
					return err
				}
			}

			return nil
		},
	}

	downloadCapture.Flags().StringVar(&blobURL, "blob-url", "", "Blob URL from which to download")
	downloadCapture.Flags().StringVar(&captureName, "name", "", "The name of a the capture")
	downloadCapture.Flags().BoolVar(&downloadAll, "all", false, "Download all available captures for the specified namespace (or all namespaces if --all-namespaces flag is set)")
	downloadCapture.Flags().BoolVar(&downloadAllNamespaces, "all-namespaces", false, "Download captures from all namespaces (only works with --all flag)")
	downloadCapture.Flags().StringVarP(&outputPath, "output", "o", DefaultOutputPath, "Path to save the downloaded capture")
	downloadCapture.Flags().StringVar(&opts.hostPathBaseDir, "host-path-base-dir", DefaultHostPathBaseDir,
		"Absolute base directory on the node that capture files are downloaded from. Must match the base directory the capture was created with")

	return downloadCapture
}
