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
	"io/fs"
	"net/http"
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
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/rand"
	"k8s.io/apimachinery/pkg/util/uuid"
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
	// fileNotReadableMarker is what the Linux file check prints when the file
	// exists but the download pod's user can't read it.
	fileNotReadableMarker = "FILE_NOT_READABLE"
	// linuxFileCheckScript is run via sh -c with the untrusted path bound to
	// $1 (a positional parameter), never spliced into the script text, so it
	// can't be re-parsed as shell syntax. A file in a directory the user can't
	// search can't be seen at all, so it's reported like a missing one.
	linuxFileCheckScript = `if [ -r "$1" ]; then echo ` + fileExistsMarker +
		`; elif [ -e "$1" ]; then echo ` + fileNotReadableMarker + `; fi`
)

const (
	// downloadPodMaxLifetimeSeconds bounds how long a download pod can run, even if the CLI is killed before it
	// deletes the pod: it's the pod's activeDeadlineSeconds and the length of its keep-alive command. At the deadline
	// the container is stopped, but the pod object stays (Failed) until it's deleted. The CLI deletes the pod as soon
	// as the download ends, so this only needs to leave room for reading a large file.
	downloadPodMaxLifetimeSeconds = 1800
	// downloadPodNonRootUser is the user the Linux download container runs as. Capture files and directories are
	// world-readable (0644 / 0755), so root isn't needed to read them.
	downloadPodNonRootUser   = 65534
	downloadPodDeleteTimeout = 30 * time.Second
	// downloadCreateIDAnnotationKey holds an ID unique to each download pod create.
	downloadCreateIDAnnotationKey = captureLabels.LabelPrefix + "/download-create-id"
	windowsShell                  = "cmd"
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

var errUnsafeBlobName = errors.New(`blob name must be a file name: no "/" or "\", and not "." or ".."`)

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
	ErrNoPodFound               = errors.New("no pod found for job")
	ErrManyPodsFound            = errors.New("more than one pod found for job; expected exactly one")
	ErrCaptureContainerNotFound = errors.New("capture container not found in pod")
	ErrFileNotAccessible        = errors.New("file does not exist or is not readable")
	// ErrFileNotFound and ErrFileNotReadable say why a capture file is not accessible; both match ErrFileNotAccessible.
	ErrFileNotFound              error = &fileAccessError{"file not found"}
	ErrFileNotReadable           error = &fileAccessError{"file is not readable"}
	ErrEmptyDownloadOutput             = errors.New("download command produced no output")
	ErrFailedToCreateDownloadPod       = errors.New("failed to create download pod")
	ErrUnsupportedNodeOS               = errors.New("unsupported node operating system")
	ErrMissingRequiredFlags            = errors.New("either --name, --blob-url, or --all must be specified")
	ErrAllNamespacesRequiresAll        = errors.New("--all-namespaces flag can only be used with --all flag")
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
func linuxDownloadSecurityContext() *corev1.SecurityContext {
	return &corev1.SecurityContext{
		RunAsNonRoot:             ptr.To(true),
		RunAsUser:                ptr.To[int64](downloadPodNonRootUser),
		RunAsGroup:               ptr.To[int64](downloadPodNonRootUser),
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
		kubectl retina capture download --name <capture-name>

		# Download the capture file(s) created using the capture name and define output location
		kubectl retina capture download --name <capture-name> -o <output-location>

		# Download all available captures
		kubectl retina capture download --all

		# Download all available captures from all namespaces
		kubectl retina capture download --all --all-namespaces

		# Download capture file(s) from Blob Storage via Blob URL (Blob URL requires Read/List permissions)
		kubectl retina capture download --blob-url "<blob-url>"
`))

// downloadFromCluster downloads the files of the capture captureName into outputPath/captureName. After an interrupt,
// it fails without downloading another file; the files it has already written are complete, so they're kept.
func downloadFromCluster(ctx context.Context, config *rest.Config, namespace string) error {
	fmt.Println("Downloading capture: ", captureName)
	kubeClient, err := newKubeClient(config)
	if err != nil {
		return err
	}

	downloadService := newDownloadService(kubeClient, config, namespace, opts.hostPathBaseDir)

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
		// Checked after each file, so an interrupt after the last one was read (e.g. while its pod is deleted) still
		// fails the command.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("download interrupted: %w", ctxErr)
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

	err = saveFile(outputFile, content)
	if err != nil {
		return errors.Join(ErrWriteFileToHost, err)
	}

	fmt.Printf("File written to: %s\n", outputFile)
	return nil
}

// partialFileSuffix ends the name of a file that's still being written: a file only gets its final name once it's
// complete. If the CLI is killed while writing (e.g. by a second Ctrl+C), the .partial file is left behind.
const partialFileSuffix = ".partial"

// replaceFile writes data to a .partial file in name's directory, then renames it to name, replacing any file there.
// name never holds a truncated file: it keeps its previous content until data is completely written and flushed to
// disk. The .partial file has a short name of its own, not one derived from name, so a name close to the file system's
// length limit still works.
func replaceFile(name string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(name), "retina-download-*"+partialFileSuffix)
	if err != nil {
		return fmt.Errorf("creating a temporary file for %s: %w", name, err)
	}
	_, err = tmp.Write(data)
	if err == nil {
		// Flushed to disk before the rename, so that after a crash or power loss, name holds either its previous
		// content or all of data, never an empty or partial file.
		err = syncFile(tmp)
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp.Name(), name)
	}
	if err != nil {
		removePartialFile(tmp.Name())
		return fmt.Errorf("saving %s: %w", name, err)
	}
	return nil
}

// removePartialFile removes a .partial file. If that fails, the user is told where it was left.
func removePartialFile(name string) {
	if err := os.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		retinacmd.Logger.Warn("Failed to remove a .partial file; it can be deleted", zap.String("path", name), zap.Error(err))
	}
}

// errIfExists returns an fs.ErrExist error if a file named name exists.
func errIfExists(name string) error {
	_, err := os.Lstat(name)
	if err == nil {
		return &fs.PathError{Op: "create", Path: name, Err: fs.ErrExist}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return fmt.Errorf("checking whether %s exists: %w", name, err)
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
		// Download pods have the capture-name label too, and one can be left over (e.g. after the CLI was killed):
		// they're excluded. "!=" also matches capture pods without the app label.
		LabelSelector: captureLabels.CaptureNameLabel + "=" + captureName + "," + captureLabels.AppLabel + "!=" + captureConstants.DownloadAppname,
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
	// Identifies this create, so a cleanup after an unknown outcome only deletes the pod it created.
	createID := string(uuid.NewUUID())

	podSpec := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        podName,
			Namespace:   ds.namespace,
			Labels:      captureUtils.GetDownloadLabelsFromCaptureName(captureName),
			Annotations: map[string]string{downloadCreateIDAnnotationKey: createID},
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
							// The kubelet mounts the path only if it already exists and is a directory; otherwise the
							// pod fails to start (FailedMount) and the download times out. With no type, nothing is
							// checked and the container runtime creates a missing path, so a read-only download would
							// leave a new root-owned directory on the node.
							Type: ptr.To(corev1.HostPathDirectory),
						},
					},
				},
			},
		},
	}

	fmt.Printf("Creating download pod: %s\n", podName)
	pod, err := ds.kubeClient.CoreV1().Pods(ds.namespace).Create(ctx, podSpec, metav1.CreateOptions{})
	if err != nil {
		if createOutcomeUnknown(ctx, err) {
			// The API server may have created the pod, or may still create it.
			ds.deleteAfterUnknownCreate(ctx, podName, createID)
		}
		return nil, errors.Join(ErrCreateDownloadPod, err)
	}
	return pod, nil
}

// createOutcomeUnknown reports whether a failed create may still have created the object: the request was interrupted,
// timed out or failed with a server error, rather than rejected. A name conflict is included: client-go resends a
// create after a 429 or 5xx with Retry-After, so an earlier attempt of the same create may have stored the pod.
func createOutcomeUnknown(ctx context.Context, err error) bool {
	if ctx.Err() != nil || apierrors.IsAlreadyExists(err) {
		return true
	}
	var status apierrors.APIStatus
	if errors.As(err, &status) {
		// Timeouts and 5xx responses (which may come from a proxy after the API server stored the pod) leave the outcome
		// open, as does a 429: it may answer a resend of a create that was stored. Other answers are rejections.
		return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) || apierrors.IsTooManyRequests(err) ||
			status.Status().Code >= http.StatusInternalServerError
	}
	// No answer from the API server (EOF, connection reset, client timeout, ...).
	return true
}

var (
	// unknownCreateRetryWindow and unknownCreateRetryInterval bound how long a delete is retried after a create whose
	// outcome is unknown: the API server can still store the pod after the first delete found nothing. A pod that
	// appears later still stops at its deadline. Variables so tests can shorten them.
	unknownCreateRetryWindow   = 5 * time.Second
	unknownCreateRetryInterval = 500 * time.Millisecond
)

// deleteAfterUnknownCreate deletes the pod a create may or may not have stored, retrying while it isn't found in case
// the create is still being processed. A pod with the same name but another create ID isn't ours: it's left alone.
func (ds *DownloadService) deleteAfterUnknownCreate(ctx context.Context, podName, createID string) {
	deadline := time.Now().Add(unknownCreateRetryWindow)
	for {
		uid, err := ds.podUIDIfCreatedBy(ctx, podName, createID)
		if err == nil && uid == "" {
			return
		}
		if err == nil {
			// The UID precondition ensures the pod that's deleted is the one that was checked.
			err = ds.deletePod(ctx, podName, uid)
		}
		if !apierrors.IsNotFound(err) {
			if err != nil {
				ds.warnDeleteFailed(podName, err)
			}
			return
		}
		if time.Now().Add(unknownCreateRetryInterval).After(deadline) {
			return
		}
		time.Sleep(unknownCreateRetryInterval)
	}
}

// podUIDIfCreatedBy returns the UID of the pod if it has the given create ID, or "" if it has another.
func (ds *DownloadService) podUIDIfCreatedBy(ctx context.Context, podName, createID string) (types.UID, error) {
	getCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), downloadPodDeleteTimeout)
	defer cancel()
	pod, err := ds.kubeClient.CoreV1().Pods(ds.namespace).Get(getCtx, podName, metav1.GetOptions{})
	if err != nil {
		// Wrapped with %w, so callers can still check apierrors.IsNotFound.
		return "", fmt.Errorf("getting download pod %s/%s: %w", ds.namespace, podName, err)
	}
	if pod.Annotations[downloadCreateIDAnnotationKey] != createID {
		return "", nil
	}
	return pod.UID, nil
}

// deleteDownloadPod deletes a download pod. It uses its own context, detached from ctx, so the pod is still deleted
// when ctx was cancelled (e.g. Ctrl+C) or its deadline passed. The grace period is 1 s, not 0: 0 removes the pod
// from the API right away while its container may still be running on the node.
func (ds *DownloadService) deleteDownloadPod(ctx context.Context, podName string) {
	if err := ds.deletePod(ctx, podName, ""); err != nil && !apierrors.IsNotFound(err) {
		ds.warnDeleteFailed(podName, err)
	}
}

// deletePod deletes a download pod with a context detached from ctx and a bounded timeout. If uid isn't empty, only
// the pod with that UID is deleted.
func (ds *DownloadService) deletePod(ctx context.Context, podName string, uid types.UID) error {
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), downloadPodDeleteTimeout)
	defer cancel()
	deleteOpts := metav1.DeleteOptions{GracePeriodSeconds: ptr.To[int64](1)}
	if uid != "" {
		deleteOpts.Preconditions = metav1.NewUIDPreconditions(string(uid))
	}
	if err := ds.kubeClient.CoreV1().Pods(ds.namespace).Delete(deleteCtx, podName, deleteOpts); err != nil {
		// Wrapped with %w, so callers can still check apierrors.IsNotFound.
		return fmt.Errorf("deleting download pod %s/%s: %w", ds.namespace, podName, err)
	}
	return nil
}

func (ds *DownloadService) warnDeleteFailed(podName string, err error) {
	retinacmd.Logger.Warn("Failed to delete download pod; it stops at its deadline but must then be deleted manually",
		zap.String("namespace", ds.namespace), zap.String("name", podName), zap.Error(err))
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

// fileAccessError is an ErrFileNotAccessible that says why.
type fileAccessError struct{ msg string }

func (e *fileAccessError) Error() string { return e.msg }

func (*fileAccessError) Is(target error) bool { return target == ErrFileNotAccessible }

// verifyFileExists checks if the target file exists and is accessible
func (ds *DownloadService) verifyFileExists(ctx context.Context, pod *corev1.Pod, downloadCmd *DownloadCmd) (bool, error) {
	maxAttempts := 3

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		checkOutput, err := ds.execInPod(ctx, pod, downloadCmd.FileCheckCommand)
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, fmt.Errorf("checking %s: %w", downloadCmd.SrcFilePath, ctxErr)
		}
		switch {
		case err != nil:
			if attempt == maxAttempts {
				return false, fmt.Errorf("failed to check file existence after %d attempts: %w", attempt, err)
			}
		case strings.Contains(checkOutput, fileExistsMarker):
			return true, nil
		case strings.Contains(checkOutput, fileNotReadableMarker):
			// The file is there: retrying won't change its permissions.
			return false, fileNotAccessibleError(downloadCmd, ErrFileNotReadable)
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

	return false, fileNotAccessibleError(downloadCmd, ErrFileNotFound)
}

// fileNotAccessibleError reports a capture file the download pod can't find (ErrFileNotFound) or read
// (ErrFileNotReadable). On Linux, the download pod runs as a non-root user: the error says which permissions it needs.
func fileNotAccessibleError(downloadCmd *DownloadCmd, reason error) error {
	if downloadCmd.SecurityContext == nil || downloadCmd.SecurityContext.RunAsUser == nil {
		return fmt.Errorf("%s: %w", downloadCmd.SrcFilePath, reason)
	}
	uid := *downloadCmd.SecurityContext.RunAsUser
	if errors.Is(reason, ErrFileNotReadable) {
		return fmt.Errorf("%s: %w by the download pod, which runs as user %d: the file must be readable by other users (o+r)",
			downloadCmd.SrcFilePath, reason, uid)
	}
	return fmt.Errorf("%s: %w; if it's there, a directory above it isn't searchable by other users (o+x), "+
		"which the download pod needs since it runs as user %d", downloadCmd.SrcFilePath, reason, uid)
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

// downloadFromBlob downloads the blobs whose names start with the capture name. The blob storage client can't take a
// context, so its requests run with runUntilInterrupted. After an interrupt, it fails without downloading another
// blob; the files it has already written are complete, so they're kept.
func downloadFromBlob(ctx context.Context) error {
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

	containerPath := strings.TrimLeft(u.Path, "/")
	splitPath := strings.SplitN(containerPath, "/", 2)
	containerName := splitPath[0]
	blobService := b.GetBlobService()
	container := blobService.GetContainerReference(containerName)

	// failed reports a failed request, whose error has its SAS URL redacted (requestError). After an interrupt, the
	// interrupt is reported instead.
	failed := func(err error) error {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("download interrupted: %w", ctxErr)
		}
		retinacmd.Logger.Error("err: ", zap.Error(err))
		return err
	}

	params := storage.ListBlobsParameters{Prefix: *opts.Name}
	blobList, err := runUntilInterrupted(ctx, func() (storage.BlobListResponse, error) {
		list, listErr := container.ListBlobs(params)
		if listErr != nil {
			return list, requestError("failed to list blobstore", listErr)
		}
		return list, nil
	})
	if err != nil {
		return failed(err)
	}

	if len(blobList.Blobs) == 0 {
		retinacmd.Logger.Error("err: ", zap.Error(err))
		return fmt.Errorf("%w: %s", ErrNoBlobsFound, *opts.Name)
	}

	// Each blob is written to <output>/<blob name>, so a name such as "../x" would write outside the output directory,
	// and "." (which filepath.IsLocal accepts) would be the output directory itself. Retina uploads captures under plain
	// file names; any other name is rejected before anything is downloaded.
	for i := range blobList.Blobs {
		if name := blobList.Blobs[i].Name; name == "." || !filepath.IsLocal(name) || strings.ContainsAny(name, `/\`) {
			// Logged as a warning, like a rejected pod annotation path: Retina never uploads such a name.
			retinacmd.Logger.Warn("Rejected unsafe blob name", zap.String("name", name))
			return fmt.Errorf("%w: %q", errUnsafeBlobName, name)
		}
	}

	err = os.MkdirAll(outputPath, 0o775)
	if err != nil {
		return errors.Join(ErrCreateOutputDir, err)
	}

	for i := range blobList.Blobs {
		blobName := blobList.Blobs[i].Name
		blobRef := container.GetBlobReference(blobName)
		blobData, err := runUntilInterrupted(ctx, func() ([]byte, error) { return readBlob(blobRef) })
		if err != nil {
			return failed(err)
		}

		// Written here rather than by the request above: after an interrupt, the CLI exits without waiting for it,
		// which must not cut a write short.
		outputFile := filepath.Join(outputPath, blobName)
		err = saveFile(outputFile, blobData)
		if err != nil {
			retinacmd.Logger.Error("err: ", zap.Error(err))
			return fmt.Errorf("failed to write file: %w", err)
		}

		fmt.Println("Downloaded: ", outputFile)

		// Checked after each file, so an interrupt while the last blob is written still fails the command.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fmt.Errorf("download interrupted: %w", ctxErr)
		}
	}
	return nil
}

// readBlob downloads a blob. It closes the response body itself, so the body is closed even when an interrupt makes
// runUntilInterrupted drop the result.
func readBlob(blobRef *storage.Blob) ([]byte, error) {
	readCloser, err := blobRef.Get(&storage.GetBlobOptions{})
	if readCloser != nil {
		// Get can return the body with an error.
		defer readCloser.Close()
	}
	if err != nil {
		return nil, requestError("failed to read from blobstore", err)
	}
	data, err := io.ReadAll(readCloser)
	if err != nil {
		return nil, requestError("failed to obtain blob from blobstore", err)
	}
	return data, nil
}

// requestError adds msg to the error of a failed blob storage request. That error may contain the request URL, SAS
// token included, so its query is redacted.
func requestError(msg string, err error) error {
	return fmt.Errorf("%s: %w", msg, captureUtils.RedactURLQueriesInError(err))
}

func downloadAllCaptures(ctx context.Context, config *rest.Config, namespace string) error {
	if downloadAllNamespaces {
		fmt.Println("Downloading all captures from all namespaces...")
	} else {
		fmt.Printf("Downloading all captures for namespace %s...\n", namespace)
	}
	kubeClient, err := newKubeClient(config)
	if err != nil {
		return err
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
	saved, err := createStreamingTarGzArchive(ctx, finalArchivePath, captureToJobs, kubeClient, config)
	if err != nil {
		return fmt.Errorf("failed to create final archive: %w", err)
	}

	if saved {
		fmt.Printf("Successfully created archive: %s\n", finalArchivePath)
	}
	return nil
}

// createStreamingTarGzArchive creates a tar.gz archive by streaming files one at a time to avoid memory issues, and
// reports whether it saved one: it doesn't when no file could be downloaded. The archive is written to outputPath +
// ".partial" and only renamed to outputPath once it's complete, so a partial archive can't be mistaken for a complete
// one, even if the CLI is killed. On error (including an interrupt), the .partial file is removed.
func createStreamingTarGzArchive(ctx context.Context, outputPath string, captureToJobs map[Key][]batchv1.Job, kubeClient kubernetes.Interface, config *rest.Config) (saved bool, retErr error) {
	// Checked first so nothing is downloaded for an archive that can't be saved; checked again before the rename.
	if err := errIfExists(outputPath); err != nil {
		return false, fmt.Errorf("failed to create archive file: %w", err)
	}
	partialPath := outputPath + partialFileSuffix
	outFile, err := createArchiveFile(partialPath)
	if err != nil {
		return false, fmt.Errorf("failed to create archive file: %w", err)
	}
	// discard is set when there's nothing to keep (no file was added).
	discard := false
	// Registered first, so it runs last: after the archive is finalized and closed below.
	defer func() {
		// An interrupt after the last check in the loop (e.g. while the last file is written) still fails the command.
		if ctxErr := ctx.Err(); retErr == nil && ctxErr != nil {
			retErr = fmt.Errorf("download interrupted: %w", ctxErr)
		}
		if retErr == nil && !discard {
			retErr = publishArchive(partialPath, outputPath)
		}
		if saved = retErr == nil && !discard; saved {
			return
		}
		removePartialFile(partialPath)
	}()

	gzipWriter := gzip.NewWriter(outFile)
	tarWriter := tar.NewWriter(gzipWriter)
	defer func() {
		// Closing writes the end of the archive; if that fails (e.g. disk full), the archive is incomplete.
		if closeErr := finalizeArchive(tarWriter, gzipWriter, outFile); closeErr != nil && retErr == nil && !discard {
			retErr = fmt.Errorf("failed to finalize archive %s: %w", outputPath, closeErr)
		}
	}()

	// We'll create download services per namespace as needed
	downloadServices := make(map[string]*DownloadService)
	fileCount := 0

	// Process each capture and stream files directly to archive
	for captureKey := range captureToJobs {
		if err := ctx.Err(); err != nil {
			return false, fmt.Errorf("download interrupted: %w", err)
		}
		currentCaptureName := captureKey.Name
		currentNamespace := captureKey.Namespace
		fmt.Printf("Processing capture: %s in namespace: %s\n", currentCaptureName, currentNamespace)

		// Get or create download service for this namespace
		downloadService, exists := downloadServices[currentNamespace]
		if !exists {
			downloadService = newDownloadService(kubeClient, config, currentNamespace, opts.hostPathBaseDir)
			downloadServices[currentNamespace] = downloadService
		}

		// Get pods for this capture and download files
		pods, podsErr := getCapturePods(ctx, kubeClient, currentCaptureName, currentNamespace)
		if podsErr != nil {
			// Checked here too: for the last capture, no next iteration would notice the interrupt.
			if ctxErr := ctx.Err(); ctxErr != nil {
				return false, fmt.Errorf("download interrupted: %w", ctxErr)
			}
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
				return false, fmt.Errorf("download interrupted: %w", ctxErr)
			}
			if err != nil {
				fmt.Printf("Warning: Failed to download file from pod %s: %v\n", pod.Name, err)
				continue
			}

			// Determine archive path based on whether we're using all namespaces. Tar entry names always use "/", so
			// path.Join, not filepath.Join (which uses a backslash on Windows).
			var archivePath string
			if downloadAllNamespaces {
				// Include namespace in path: namespace/captureName/fileName.tar.gz
				archivePath = path.Join(currentNamespace, currentCaptureName, fileName+".tar.gz")
			} else {
				// Original path: captureName/fileName.tar.gz
				archivePath = path.Join(currentCaptureName, fileName+".tar.gz")
			}

			// Stream file directly to archive
			header := &tar.Header{
				Name: archivePath,
				Mode: 0o600,
				Size: int64(len(content)),
			}

			// Write header
			if err := tarWriter.WriteHeader(header); err != nil {
				return false, fmt.Errorf("failed to write header for %s: %w", archivePath, err)
			}

			// Write content
			if _, err := tarWriter.Write(content); err != nil {
				return false, fmt.Errorf("failed to write content for %s: %w", archivePath, err)
			}

			fileCount++
			fmt.Printf("Added %s (%d bytes) to archive\n", archivePath, len(content))
		}
	}

	if fileCount == 0 {
		// The empty archive is removed once it's closed.
		discard = true
		fmt.Println("No capture files were successfully downloaded")
		return false, nil
	}

	fmt.Printf("Successfully added %d files to archive\n", fileCount)
	// Only saved if the archive is finalized and renamed: the deferred functions above set the final result.
	return true, nil
}

var (
	// newDownloadService is NewDownloadService; a variable so tests can give the downloads a fake pod exec.
	newDownloadService = NewDownloadService
	// newKubeClient creates the client of the cluster to download from; a variable so tests can use a fake one.
	newKubeClient = func(config *rest.Config) (kubernetes.Interface, error) {
		clientset, err := kubernetes.NewForConfig(config)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize k8s client: %w", err)
		}
		return clientset, nil
	}
	// createArchiveFile creates the "download --all" archive's .partial file; a variable so tests can make writing it
	// fail. It fails if the file exists (e.g. another run in the same second), so a run only ever removes its own file.
	createArchiveFile = func(path string) (io.WriteCloser, error) {
		return os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	}
	// linkFile is os.Link; a variable so tests can make hard links unsupported.
	linkFile = os.Link
	// saveFile writes a downloaded file (replaceFile); a variable so tests can interrupt a download while a file is
	// written.
	saveFile = replaceFile
	// syncFile is (*os.File).Sync; a variable so tests can check that a file is flushed to disk before it gets its
	// name, and make flushing fail.
	syncFile = (*os.File).Sync
)

// publishArchive gives the complete archive at partialPath the name archivePath, unless a file already has that name.
// A hard link fails if the name is taken, so no other file can get it in between and be replaced. Some file systems
// (e.g. FAT) don't support hard links: there, the name is checked and then the archive renamed, which another program
// could only beat by creating that exact name in between; another "download --all" run can't, since only the run that
// created partialPath (exclusively) renames it.
func publishArchive(partialPath, archivePath string) error {
	err := linkFile(partialPath, archivePath)
	if err == nil {
		removePartialFile(partialPath)
		return nil
	}
	if !errors.Is(err, fs.ErrExist) {
		err = errIfExists(archivePath)
		if err == nil {
			err = os.Rename(partialPath, archivePath)
		}
	}
	if err != nil {
		return fmt.Errorf("failed to save archive %s: %w", archivePath, err)
	}
	return nil
}

// finalizeArchive closes the tar writer and the gzip writer, in that order (each flushes into the next), flushes the
// file to disk and closes it, and returns every error. The archive is flushed before it gets its final name, so that
// after a crash or power loss that name never holds an empty or partial archive.
func finalizeArchive(tarWriter, gzipWriter, file io.Closer) error {
	err := errors.Join(tarWriter.Close(), gzipWriter.Close())
	if f, ok := file.(*os.File); ok && err == nil {
		err = syncFile(f)
	}
	return errors.Join(err, file.Close())
}

// runUntilInterrupted runs fn and returns its result, or returns as soon as ctx is cancelled. It's for work that can't
// take a context, such as the legacy blob storage client's requests: after an interrupt, fn keeps running in the
// background until the CLI exits right after, and its result is dropped. So fn must not write files; the caller does
// that once fn has returned. Nothing is started after an interrupt, and a result that comes with one is dropped too.
func runUntilInterrupted[T any](ctx context.Context, fn func() (T, error)) (T, error) {
	type result struct {
		value T
		err   error
	}
	var r result
	if ctx.Err() == nil {
		done := make(chan result, 1)
		go func() {
			value, err := fn()
			done <- result{value: value, err: err}
		}()
		select {
		case r = <-done:
		case <-ctx.Done():
		}
	}
	// Checked whichever came first, since both can be ready at once.
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, fmt.Errorf("download interrupted: %w", err)
	}
	return r.value, r.err
}

// interruptibleContext returns a context cancelled by Ctrl+C (SIGINT) or SIGTERM, so the deferred download pod
// cleanup still runs. After the first signal, the default handling is restored so a second Ctrl+C exits right away.
func interruptibleContext(parent context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, cancel)
	return ctx, cancel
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

			ctx, cancel := interruptibleContext(context.Background())
			defer cancel()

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
				err = downloadFromCluster(ctx, kubeConfig, captureNamespace)
				if err != nil {
					return err
				}
			}

			if blobURL != "" {
				err = downloadFromBlob(ctx)
				if err != nil {
					return err
				}
			}

			if downloadAll {
				err = downloadAllCaptures(ctx, kubeConfig, captureNamespace)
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
