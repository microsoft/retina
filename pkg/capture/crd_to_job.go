// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package capture

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"

	"go.uber.org/zap"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/kubernetes"

	retinav1alpha1 "github.com/microsoft/retina/crd/api/v1alpha1"
	captureConstants "github.com/microsoft/retina/pkg/capture/constants"
	"github.com/microsoft/retina/pkg/capture/file"
	"github.com/microsoft/retina/pkg/capture/outputlocation"
	captureUtils "github.com/microsoft/retina/pkg/capture/utils"
	"github.com/microsoft/retina/pkg/config"
	"github.com/microsoft/retina/pkg/label"
	"github.com/microsoft/retina/pkg/log"
	"github.com/microsoft/retina/pkg/telemetry"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

const anyIPOrPort = ""

// netshSourceDestFilterHandoffKey is an internal jobEnv key used to pass the netsh source/destination IP filter
// clause from obtainCaptureJobPodEnv to renderJob. It is never emitted as a container environment variable.
const netshSourceDestFilterHandoffKey = "__netsh_source_dest_filter__"

var (
	errNoTargetsSelected        = errors.New("no targets are selected by node selector, pod selector, or pod names")
	errNoValidSelector          = errors.New("neither NodeSelector, NamespaceSelector&PodSelector, nor PodNames is set")
	errNodeSelectorIncompat     = errors.New("NodeSelector is not compatible with NamespaceSelector&PodSelector or PodNames, please use one or the other")
	errPodNamesIncompat         = errors.New("PodNames is not compatible with NamespaceSelector or PodSelector, please use one or the other")
	errFileCountRequiresMaxSize = errors.New("fileCount requires maxCaptureSize to be set as per-file size limit")
	errInvalidIPAddress         = errors.New("is not a valid IP address")
	errEmptyCaptureNamespace    = errors.New("capture namespace must not be empty when resolving pod selector or pod names targets")
	// errHostNetworkPodTargets is returned when podSelector/podNames select only hostNetwork Pods. Their IP is the
	// node's IP, so capturing them would capture the node's own traffic; that requires nodeSelector instead.
	errHostNetworkPodTargets = errors.New("hostNetwork Pods share the node's IP and can't be targeted by podSelector or podNames; use nodeSelector to capture node traffic")
	// errPodTargetsNotRunning is returned when podSelector/podNames select only Pods that are not scheduled, have no
	// IP address yet, or have completed. Without a current Pod IP, the capture filter can't be restricted to the Pod.
	errPodTargetsNotRunning = errors.New("the selected Pods are not running or have no IP address (not scheduled, not started, or completed); target running Pods")
	// errPodTargetWithoutIPs guards renderJob: a Pod target must always carry the Pod IPs that restrict its filter.
	errPodTargetWithoutIPs             = errors.New("refusing to render a Pod capture target without Pod IP addresses")
	errNoNamespacesMatch               = errors.New("no namespaces match the namespace selector")
	errCaptureScopeNamespaceNotAllowed = errors.New("nodeSelector and namespaceSelector Captures are only allowed from configured namespaces")
	// errTcpdumpFilterIncompatibleWithSourceDestIPs: obtainAndValidateUserFilter gives the generated pcapFilter
	// precedence over the deprecated tcpdumpFilter, so combining them would silently drop the tcpdumpFilter.
	errTcpdumpFilterIncompatibleWithSourceDestIPs = errors.New("tcpdumpFilter (deprecated) cannot be combined with sourceIPs/destinationIPs; use pcapFilter instead")
)

// tcpdumpFlagMapping defines the mapping between CaptureOption boolean fields and their corresponding tcpdump flags.
var tcpdumpFlagMappings = []struct {
	getBool func(*retinav1alpha1.CaptureOption) *bool
	flag    string
}{
	{func(o *retinav1alpha1.CaptureOption) *bool { return o.NoPromiscuous }, "-p"},
	{func(o *retinav1alpha1.CaptureOption) *bool { return o.PacketBuffered }, "-U"},
	{func(o *retinav1alpha1.CaptureOption) *bool { return o.ImmediateMode }, "--immediate-mode"},
	{func(o *retinav1alpha1.CaptureOption) *bool { return o.NoResolveDNS }, "-n"},
	{func(o *retinav1alpha1.CaptureOption) *bool { return o.NoResolvePort }, "-nn"},
	{func(o *retinav1alpha1.CaptureOption) *bool { return o.PrintLinkHeader }, "-e"},
	{func(o *retinav1alpha1.CaptureOption) *bool { return o.QuietOutput }, "-q"},
	{func(o *retinav1alpha1.CaptureOption) *bool { return o.AbsoluteSeq }, "-S"},
	{func(o *retinav1alpha1.CaptureOption) *bool { return o.DontVerifyChecksum }, "-K"},
}

// CaptureTarget indicates on which the network capture will be performed on a given node.
type CaptureTarget struct {
	// PodIpAddresses indicates the capture is performed on the Pods per their IP addresses.
	PodIpAddresses []string
	// CaptureNodeInterface indicates the capture is performed on the host node interface.
	CaptureNodeInterface bool

	// OS indicates the operating system of the node hosting the target.
	OS string
}

// CaptureTargetsOnNode maps nodes to the targets network capture will be performed.
// On each node, the network capture can be done on either Pod hosted in the node, or the node interface itself.
// When multiple nodes are selected per capture configuration, there'll be multiple jobs created per node.
type CaptureTargetsOnNode map[string]CaptureTarget

func (cton CaptureTargetsOnNode) AddPod(hostname string, ipAddresses []string) {
	if captureTarget, ok := cton[hostname]; !ok {
		cton[hostname] = CaptureTarget{
			PodIpAddresses: ipAddresses,
		}
	} else {
		captureTarget.PodIpAddresses = append(captureTarget.PodIpAddresses, ipAddresses...)
		cton[hostname] = captureTarget
	}
}

func (cton CaptureTargetsOnNode) AddNodeInterface(hostname string) {
	cton[hostname] = CaptureTarget{
		CaptureNodeInterface: true,
	}
}

func (cton CaptureTargetsOnNode) UpdateNodeOS(hostname string, os string) {
	if captureTarget, ok := cton[hostname]; ok {
		captureTarget.OS = os
		cton[hostname] = captureTarget
	}
}

// CaptureToPodTranslator translate the Capture object to a Job.
type CaptureToPodTranslator struct {
	kubeClient           kubernetes.Interface
	jobTemplate          *batchv1.Job
	captureWorkloadImage string

	config config.CaptureConfig

	// Apiserver is unique identifier to identify the cluster in the trace capture.
	Apiserver string

	l *log.ZapLogger
}

// NewCaptureToPodTranslator initializes a CaptureToPodTranslator.
func NewCaptureToPodTranslator(kubeClient kubernetes.Interface, logger *log.ZapLogger, config config.CaptureConfig) *CaptureToPodTranslator {
	captureWorkloadImage := captureUtils.CaptureWorkloadImage(logger, config.CaptureImageVersion, config.CaptureDebug, config.CaptureImageVersionSource)

	captureToPodTranslator := &CaptureToPodTranslator{
		kubeClient:           kubeClient,
		captureWorkloadImage: captureWorkloadImage,
		config:               config,
		l:                    logger,
	}

	apierverURL, err := telemetry.GetK8SApiserverURLFromKubeConfig()
	if err != nil {
		captureToPodTranslator.l.Error("Failed to get apiserver URL", zap.Error(err))
		// TODO(mainred): should we return error here?
		captureToPodTranslator.Apiserver = ""
	} else {
		captureToPodTranslator.Apiserver = apierverURL
	}

	return captureToPodTranslator
}

// resolveHostPath validates the user-supplied HostPath subpath against the
// operator-configured base directory and returns the resolved on-node path.
// Returns ("", nil) when no HostPath is configured (HostPath is nil). An
// explicit empty-string HostPath is rejected via validateHostPath so user
// misconfiguration surfaces with a clear error instead of being silently
// ignored.
func (translator *CaptureToPodTranslator) resolveHostPath(oc retinav1alpha1.OutputConfiguration) (string, error) {
	if oc.HostPath == nil {
		return "", nil
	}
	resolved, err := validateHostPath(*oc.HostPath, translator.config.CaptureHostPathBaseDir)
	if err != nil {
		return "", fmt.Errorf("invalid OutputConfiguration.HostPath: %w", err)
	}
	return resolved, nil
}

func (translator *CaptureToPodTranslator) initJobTemplate(ctx context.Context, capture *retinav1alpha1.Capture, resolvedHostPath string) error {
	backoffLimit := int32(0)
	// NOTE(mainred): We allow the capture pod to run for at most 30 minutes before being deleted to ensure the output is
	// uploaded, and this happens when the user want to stop a capture on demand by deleting the capture.
	captureTerminationGracePeriodSeconds := int64(1800)

	translator.jobTemplate = &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: fmt.Sprintf("%s-", capture.Name),
			Namespace:    capture.Namespace,
			Labels:       captureUtils.GetJobLabelsFromCaptureName(capture.Name),
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: &backoffLimit,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels:      captureUtils.GetContainerLabelsFromCaptureName(capture.Name),
					Namespace:   capture.Namespace,
					Annotations: captureUtils.GetPodAnnotationsFromCapture(capture, resolvedHostPath),
				},
				Spec: corev1.PodSpec{
					HostNetwork:                   true,
					HostIPC:                       true,
					TerminationGracePeriodSeconds: &captureTerminationGracePeriodSeconds,
					Containers: []corev1.Container{
						{
							Name:            captureConstants.CaptureContainername,
							Image:           translator.captureWorkloadImage,
							ImagePullPolicy: corev1.PullIfNotPresent,
							SecurityContext: &corev1.SecurityContext{
								Capabilities: &corev1.Capabilities{
									Add: []corev1.Capability{
										"NET_ADMIN", "SYS_ADMIN",
									},
								},
							},
							Env: []corev1.EnvVar{
								{
									Name: telemetry.EnvPodName,
									ValueFrom: &corev1.EnvVarSource{
										FieldRef: &corev1.ObjectFieldSelector{
											FieldPath: "metadata.name",
										},
									},
								},
								{
									Name:  captureConstants.ApiserverEnvKey,
									Value: translator.Apiserver,
								},
							},
							// Usually, the Capture Pod takes no more than 10m CPU
							// and 10Mi memory. And considering the Capture Pod
							// does not consumes much resources as required by
							// the workload, it's safe to hard-code the resource
							// requests and limits.
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("10m"),
									corev1.ResourceMemory: resource.MustParse("64Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU: resource.MustParse("100m"),
									// Initial test 128Mi does not always work on Capture on Windows node
									// for OutOfMemoryException.
									corev1.ResourceMemory: resource.MustParse("300Mi"),
								},
							},
						},
					},

					RestartPolicy: corev1.RestartPolicyNever,

					Tolerations: []corev1.Toleration{
						{
							Key:      "CriticalAddonsOnly",
							Operator: "Exists",
						},
						{
							Effect:   "NoExecute",
							Operator: "Exists",
						},
						{
							Effect:   "NoSchedule",
							Operator: "Exists",
						},
					},
				},
			},
		},
	}

	if resolvedHostPath != "" {
		translator.l.Info("HostPath is not empty", zap.String("HostPath", *capture.Spec.OutputConfiguration.HostPath), zap.String("ResolvedHostPath", resolvedHostPath))

		captureFolderHostPathType := corev1.HostPathDirectoryOrCreate
		hostPathVolume := corev1.Volume{
			Name: captureConstants.CaptureHostPathVolumeName,
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: resolvedHostPath,
					Type: &captureFolderHostPathType,
				},
			},
		}
		translator.jobTemplate.Spec.Template.Spec.Volumes = append(translator.jobTemplate.Spec.Template.Spec.Volumes, hostPathVolume)

		hostPathVolumeMount := corev1.VolumeMount{
			Name:      captureConstants.CaptureHostPathVolumeName,
			MountPath: resolvedHostPath,
		}
		translator.jobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts = append(translator.jobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts, hostPathVolumeMount)
	}

	if capture.Spec.OutputConfiguration.BlobUpload != nil && *capture.Spec.OutputConfiguration.BlobUpload != "" {
		translator.l.Info("BlobUpload is not empty")
		secret, err := translator.kubeClient.CoreV1().Secrets(capture.Namespace).Get(ctx, *capture.Spec.OutputConfiguration.BlobUpload, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			err := SecretNotFoundError{SecretName: *capture.Spec.OutputConfiguration.BlobUpload, Namespace: capture.Namespace}
			translator.l.Error(err.Error())
			return err
		}
		if err != nil {
			translator.l.Error("Failed to get secrets for Capture", zap.Error(err), zap.String("CaptureName", capture.Name), zap.String("secretName", *capture.Spec.OutputConfiguration.BlobUpload))
			return err
		}
		blobURL, ok := secret.Data[captureConstants.CaptureOutputLocationBlobUploadSecretKey]
		if !ok {
			return fmt.Errorf("blob upload secret %s/%s: %w: missing key %q", capture.Namespace, secret.Name,
				outputlocation.ErrInvalidUploadDestination, captureConstants.CaptureOutputLocationBlobUploadSecretKey)
		}
		if validateErr := outputlocation.ValidateBlobUploadURL(string(blobURL)); validateErr != nil {
			return fmt.Errorf("blob upload secret %s/%s: %w", capture.Namespace, secret.Name, validateErr)
		}

		secretVolume := corev1.Volume{
			Name: *capture.Spec.OutputConfiguration.BlobUpload,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: secret.Name,
				},
			},
		}
		translator.jobTemplate.Spec.Template.Spec.Volumes = append(translator.jobTemplate.Spec.Template.Spec.Volumes, secretVolume)

		secretVolumeMount := corev1.VolumeMount{
			Name:      *capture.Spec.OutputConfiguration.BlobUpload,
			ReadOnly:  true,
			MountPath: captureConstants.CaptureOutputLocationBlobUploadSecretPath,
		}

		translator.jobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts = append(translator.jobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts, secretVolumeMount)
	}

	if capture.Spec.OutputConfiguration.S3Upload != nil && capture.Spec.OutputConfiguration.S3Upload.SecretName != "" {
		translator.l.Info("S3Upload is not empty")
		secret, err := translator.kubeClient.CoreV1().Secrets(capture.Namespace).Get(ctx, capture.Spec.OutputConfiguration.S3Upload.SecretName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			err := SecretNotFoundError{SecretName: capture.Spec.OutputConfiguration.S3Upload.SecretName, Namespace: capture.Namespace}
			translator.l.Error(err.Error())
			return err
		}
		if err != nil {
			translator.l.Error("Failed to get secrets for Capture", zap.Error(err), zap.String("CaptureName", capture.Name), zap.String("secretName", capture.Spec.OutputConfiguration.S3Upload.SecretName))
			return fmt.Errorf("failed to get secrets for Capture: %w", err)
		}

		secretVolume := corev1.Volume{
			Name: capture.Spec.OutputConfiguration.S3Upload.SecretName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName: secret.Name,
				},
			},
		}
		translator.jobTemplate.Spec.Template.Spec.Volumes = append(translator.jobTemplate.Spec.Template.Spec.Volumes, secretVolume)

		secretVolumeMount := corev1.VolumeMount{
			Name:      capture.Spec.OutputConfiguration.S3Upload.SecretName,
			ReadOnly:  true,
			MountPath: captureConstants.CaptureOutputLocationS3UploadSecretPath,
		}

		translator.jobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts = append(translator.jobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts, secretVolumeMount)
	}

	if capture.Spec.OutputConfiguration.PersistentVolumeClaim != nil && *capture.Spec.OutputConfiguration.PersistentVolumeClaim != "" {
		translator.l.Info("PersistentVolumeClaim is not empty", zap.String("PersistentVolumeClaim", *capture.Spec.OutputConfiguration.PersistentVolumeClaim))

		_, err := translator.kubeClient.CoreV1().PersistentVolumeClaims(capture.Namespace).Get(ctx, *capture.Spec.OutputConfiguration.PersistentVolumeClaim, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("failed to get pvc %s/%s", capture.Namespace, *capture.Spec.OutputConfiguration.PersistentVolumeClaim)
		}
		pvcVolume := corev1.Volume{
			Name: captureConstants.CapturePVCVolumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: *capture.Spec.OutputConfiguration.PersistentVolumeClaim,
				},
			},
		}
		translator.jobTemplate.Spec.Template.Spec.Volumes = append(translator.jobTemplate.Spec.Template.Spec.Volumes, pvcVolume)

		pvcVolumeMountPath := captureConstants.PersistentVolumeClaimVolumeMountPathLinux
		pvcVolumeMount := corev1.VolumeMount{
			Name:      captureConstants.CapturePVCVolumeName,
			MountPath: pvcVolumeMountPath,
		}
		translator.jobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts = append(translator.jobTemplate.Spec.Template.Spec.Containers[0].VolumeMounts, pvcVolumeMount)
	}
	return nil
}

// validateNoRunningWindowsCapture checks if there's any running capture jobs on the Windows to deploy capture.
// Windows node allows only one capture job running for only one tracing session is allowed at one time.
func (translator *CaptureToPodTranslator) validateNoRunningWindowsCapture(ctx context.Context, captureTargetOnNode *CaptureTargetsOnNode) error {
	// map is easy for removing duplication.
	windowsNodesRunningCapture := map[string]struct{}{}
	capturePodSelector := &metav1.LabelSelector{
		MatchLabels: map[string]string{label.AppLabel: captureConstants.CaptureAppname},
	}
	labelSelector, _ := labels.Parse(metav1.FormatLabelSelector(capturePodSelector))
	podListOpt := metav1.ListOptions{
		LabelSelector: labelSelector.String(),
	}
	podList, err := translator.kubeClient.CoreV1().Pods("").List(ctx, podListOpt)
	if err != nil {
		translator.l.Error("Failed to list capture Pods", zap.String("podSelector", capturePodSelector.String()), zap.Error(err))
		return err
	}

	for _, pod := range podList.Items {
		if pod.Status.Phase != corev1.PodPending && pod.Status.Phase != corev1.PodRunning {
			continue
		}
		if (*captureTargetOnNode)[pod.Spec.NodeName].OS == "windows" {
			windowsNodesRunningCapture[pod.Spec.NodeName] = struct{}{}
		}
	}

	if len(windowsNodesRunningCapture) != 0 {
		windowsNodeToPrint := []string{}
		for windowsNode := range windowsNodesRunningCapture {
			windowsNodeToPrint = append(windowsNodeToPrint, windowsNode)
		}
		return fmt.Errorf("Windows node allows only one capture job running at one time, but there is already in-progress capture job on Windows nodes %s", windowsNodeToPrint)
	}
	return nil
}

func (translator *CaptureToPodTranslator) TranslateCaptureToJobs(ctx context.Context, capture *retinav1alpha1.Capture) ([]*batchv1.Job, error) {
	if err := translator.validateCapture(capture); err != nil {
		return nil, err
	}

	// Resolve the HostPath once and reuse it for both the job template (pod
	// annotation + volume mount) and the capture workload env.
	resolvedHostPath, hpErr := translator.resolveHostPath(capture.Spec.OutputConfiguration)
	if hpErr != nil {
		translator.l.Error("Rejected HostPath in Capture", zap.Error(hpErr), zap.String("HostPath", *capture.Spec.OutputConfiguration.HostPath))
		return nil, hpErr
	}

	if err := translator.initJobTemplate(ctx, capture, resolvedHostPath); err != nil {
		return nil, err
	}
	captureTargetOnNode, err := translator.CalculateCaptureTargetsOnNode(ctx, capture.Spec.CaptureConfiguration.CaptureTarget, capture.Namespace)
	if err != nil {
		return nil, err
	}

	jobPodEnv, err := translator.obtainCaptureJobPodEnv(*capture, resolvedHostPath)
	if err != nil {
		return nil, err
	}

	jobs, err := translator.renderJob(captureTargetOnNode, jobPodEnv)
	if err != nil {
		return nil, err
	}

	if translator.config.CaptureJobNumLimit != 0 && len(jobs) > translator.config.CaptureJobNumLimit {
		return nil, CaptureJobNumExceedLimitError{CurrentNum: len(jobs), Limit: translator.config.CaptureJobNumLimit}
	}

	return jobs, nil
}

func (translator *CaptureToPodTranslator) renderJob(captureTargetOnNode *CaptureTargetsOnNode, envCommon map[string]string) ([]*batchv1.Job, error) {
	if len(*captureTargetOnNode) == 0 {
		return nil, fmt.Errorf("no nodes are selected")
	}
	// Without Pod IPs, a Pod target's filter would not be restricted to the Pods and would capture the whole node.
	podTargets := false
	for nodeName, target := range *captureTargetOnNode {
		if !target.CaptureNodeInterface && len(target.PodIpAddresses) == 0 {
			return nil, fmt.Errorf("%w: node %q", errPodTargetWithoutIPs, nodeName)
		}
		podTargets = podTargets || !target.CaptureNodeInterface
	}
	if podTargets && envCommon[captureConstants.IncludeMetadataEnvKey] == strconv.FormatBool(true) {
		translator.l.Info("Network metadata is node-wide and is only collected for node captures; skipping it for Pod targets. Use nodeSelector to collect it.")
	}

	stringTimestamp := translator.jobTemplate.Spec.Template.ObjectMeta.Annotations[captureConstants.CaptureTimestampAnnotationKey]
	captureTimestamp, err := file.StringToTime(stringTimestamp)
	if err != nil {
		return nil, fmt.Errorf("failed to parse capture start timestamp: %w", err)
	}

	fmt.Println("#########################")
	fmt.Println("Expected Capture Files")
	fmt.Println("#########################")

	jobs := make([]*batchv1.Job, 0, len(*captureTargetOnNode))
	for nodeName, target := range *captureTargetOnNode {
		jobEnv := make(map[string]string, len(envCommon))
		for k, v := range envCommon {
			jobEnv[k] = v
		}
		// Network metadata (routes, iptables, sockets, /proc/net on Linux; the collectlogs.ps1 bundle on Windows)
		// describes the whole node, not just the target Pods, so it's only collected for node targets.
		if !target.CaptureNodeInterface {
			jobEnv[captureConstants.IncludeMetadataEnvKey] = strconv.FormatBool(false)
		}
		job := translator.jobTemplate.DeepCopy()
		captureFilename := &file.CaptureFilename{
			CaptureName:    envCommon[captureConstants.CaptureNameEnvKey],
			NodeHostname:   nodeName,
			StartTimestamp: captureTimestamp,
		}
		job.Spec.Template.ObjectMeta.Annotations[captureConstants.CaptureFilenameAnnotationKey] = captureFilename.String()

		fmt.Printf("%s.tar.gz\n", captureFilename.String())

		job.Spec.Template.Spec.Affinity = &corev1.Affinity{
			NodeAffinity: &corev1.NodeAffinity{
				RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
					NodeSelectorTerms: []corev1.NodeSelectorTerm{
						{
							MatchExpressions: []corev1.NodeSelectorRequirement{
								{
									Key:      corev1.LabelHostname,
									Operator: corev1.NodeSelectorOpIn,
									Values:   []string{nodeName},
								},
							},
						},
					},
				},
			},
		}

		if target.OS == "linux" {
			// tcpdump requires run as a root for Linux, while for pods deployed on Windows node, there's an ongoing
			// issue that causes pods to not start on Windows.
			// ref: https://github.com/kubernetes/kubernetes/issues/102849
			rootUser := int64(0)
			job.Spec.Template.Spec.Containers[0].SecurityContext.RunAsUser = &rootUser
			job.Spec.Template.Spec.Containers[0].Command = []string{captureConstants.CaptureContainerEntrypoint}

			delete(jobEnv, captureConstants.NetshFilterEnvKey)
			delete(jobEnv, netshSourceDestFilterHandoffKey)
			// Update tcpdumpfilter to include target POD IP address.
			if updatedTcpdumpFilter := updateTcpdumpFilterWithPodIPAddress(target.PodIpAddresses, jobEnv[captureConstants.TcpdumpFilterEnvKey]); len(updatedTcpdumpFilter) != 0 {
				jobEnv[captureConstants.TcpdumpFilterEnvKey] = updatedTcpdumpFilter
			}
		} else {
			containerAdministrator := "NT AUTHORITY\\SYSTEM"
			useHostProcess := true
			job.Spec.Template.Spec.Containers[0].SecurityContext.WindowsOptions = &corev1.WindowsSecurityContextOptions{
				HostProcess:   &useHostProcess,
				RunAsUserName: &containerAdministrator,
			}
			job.Spec.Template.Spec.Containers[0].Command = []string{captureConstants.CaptureContainerEntrypointWin}

			// Update to pvc mount path for Windows pods.
			for i, volumeMount := range job.Spec.Template.Spec.Containers[0].VolumeMounts {
				if volumeMount.MountPath == captureConstants.PersistentVolumeClaimVolumeMountPathLinux {
					job.Spec.Template.Spec.Containers[0].VolumeMounts[i].MountPath = captureConstants.PersistentVolumeClaimVolumeMountPathWin
					break
				}
			}

			delete(jobEnv, captureConstants.TcpdumpFilterEnvKey)
			netshFilterGroups := make([]string, 0, 2)
			if podIPFilter := getNetshFilterWithPodIPAddress(target.PodIpAddresses); podIPFilter != "" {
				netshFilterGroups = append(netshFilterGroups, podIPFilter)
			}
			if sourceDestFilter := jobEnv[netshSourceDestFilterHandoffKey]; sourceDestFilter != "" {
				netshFilterGroups = append(netshFilterGroups, sourceDestFilter)
			}
			delete(jobEnv, netshSourceDestFilterHandoffKey)
			if netshFilter := strings.Join(netshFilterGroups, " "); netshFilter != "" {
				jobEnv[captureConstants.NetshFilterEnvKey] = netshFilter
			}
		}

		for k, v := range jobEnv {
			job.Spec.Template.Spec.Containers[0].Env = append(job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: k, Value: v})
		}
		job.Spec.Template.Spec.Containers[0].Env = append(job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: captureConstants.NodeHostNameEnvKey, Value: nodeName})
		job.Spec.Template.Spec.Containers[0].Env = append(job.Spec.Template.Spec.Containers[0].Env, corev1.EnvVar{Name: captureConstants.CaptureStartTimestampEnvKey, Value: stringTimestamp})

		jobs = append(jobs, job)
	}

	fmt.Println("\nNote: The file(s) may not be created if the capture job(s) fail prematurely.")
	fmt.Println("#########################")

	return jobs, nil
}

// buildSourceDestinationIPFilter constructs a BPF filter clause restricting captured packets to the
// given source and/or destination IP addresses. When both are provided, a packet must match at least
// one source IP AND at least one destination IP to be captured (Linux/tcpdump only).
func buildSourceDestinationIPFilter(sourceIPs, destinationIPs []string) string {
	sourceClause := bpfDirectionalHostClause("src", sourceIPs)
	destClause := bpfDirectionalHostClause("dst", destinationIPs)
	return combineBPFFilterExpressions(sourceClause, destClause)
}

// bpfDirectionalHostClause builds a BPF clause like "src host ip1 or src host ip2" for the given
// direction ("src" or "dst") and list of IP addresses. Entries that aren't valid IP addresses are
// skipped, mirroring netshAddressFilterGroup's handling on the Windows side. Multiple IPs are OR'd
// together unwrapped; combineBPFFilterExpressions is responsible for parenthesizing the clause when
// it's combined with another expression, so callers must not add their own parentheses here too.
func bpfDirectionalHostClause(direction string, ips []string) string {
	clauses := make([]string, 0, len(ips))
	for _, ip := range ips {
		if net.ParseIP(ip) == nil {
			continue
		}
		clauses = append(clauses, fmt.Sprintf("%s host %s", direction, ip))
	}
	return strings.Join(clauses, " or ")
}

// combineBPFFilterExpressions combines two optional BPF filter expressions using AND, wrapping each in
// parentheses when both are present to guarantee correct operator precedence.
func combineBPFFilterExpressions(a, b string) string {
	switch {
	case a != "" && b != "":
		return fmt.Sprintf("(%s) and (%s)", a, b)
	case a != "":
		return a
	case b != "":
		return b
	default:
		return ""
	}
}

func updateTcpdumpFilterWithPodIPAddress(podIPAddresses []string, tcpdumpFilter string) string {
	if len(podIPAddresses) == 0 {
		return tcpdumpFilter
	}
	podIPFilterArray := []string{}
	for _, podIPAddress := range podIPAddresses {
		podIPFilterArray = append(podIPFilterArray, fmt.Sprintf("host %s", podIPAddress))
	}

	// Use logic OR to capture network traffic when any of the Pod IP Address meets.
	filterGroup := fmt.Sprintf("(%s)", strings.Join(podIPFilterArray, " or "))

	if len(tcpdumpFilter) == 0 {
		return filterGroup
	}
	// The Pod IP restriction is mandatory: include/exclude filters can only narrow
	// the capture to a subset of the target Pods' traffic, never widen it.
	return fmt.Sprintf("(%s) and %s", tcpdumpFilter, filterGroup)
}

func getNetshFilterWithPodIPAddress(podIPAddresses []string) string {
	return netshAddressFilterGroup("Address", podIPAddresses)
}

// buildNetshSourceDestinationIPFilter constructs a netsh trace capture filter clause restricting captured packets
// to the given source and/or destination IP addresses. netsh ANDs together filter groups for distinct keywords, so
// specifying both a SourceAddress and a DestinationAddress group already requires a packet to match both.
func buildNetshSourceDestinationIPFilter(sourceIPs, destinationIPs []string) string {
	groups := make([]string, 0, 2)
	if sourceGroup := netshAddressFilterGroup("SourceAddress", sourceIPs); sourceGroup != "" {
		groups = append(groups, sourceGroup)
	}
	if destGroup := netshAddressFilterGroup("DestinationAddress", destinationIPs); destGroup != "" {
		groups = append(groups, destGroup)
	}
	return strings.Join(groups, " ")
}

// netshAddressFilterGroup builds a netsh trace capture filter clause like "IPv4.<keyword>=(ip1,ip2) IPv6.<keyword>=(ip3)"
// for the given base keyword (e.g. "Address", "SourceAddress", "DestinationAddress"), splitting the given IPs into
// their IPv4/IPv6 filter groups. Please check `netsh trace show capturefilterhelp` for the filter syntax.
func netshAddressFilterGroup(keyword string, ips []string) string {
	if len(ips) == 0 {
		return ""
	}

	ipv4Addresses := []string{}
	ipv6Addresses := []string{}
	for _, ip := range ips {
		parsedIP := net.ParseIP(ip)
		if parsedIP == nil {
			continue
		}
		if parsedIP.To4() != nil {
			ipv4Addresses = append(ipv4Addresses, ip)
		} else {
			ipv6Addresses = append(ipv6Addresses, ip)
		}
	}

	groups := make([]string, 0, 2)
	if len(ipv4Addresses) != 0 {
		groups = append(groups, fmt.Sprintf("IPv4.%s=(%s)", keyword, strings.Join(ipv4Addresses, ",")))
	}
	if len(ipv6Addresses) != 0 {
		groups = append(groups, fmt.Sprintf("IPv6.%s=(%s)", keyword, strings.Join(ipv6Addresses, ",")))
	}
	return strings.Join(groups, " ")
}

// validateTargetSelector validate target selectors defined in the capture.
func (translator *CaptureToPodTranslator) validateTargetSelector(captureTarget retinav1alpha1.CaptureTarget) error {
	// When NamespaceSelector is nil while PodSelector is specified, the namespace will be determined by capture.Namespace.
	if captureTarget.NodeSelector == nil && captureTarget.PodSelector == nil && len(captureTarget.PodNames) == 0 {
		return errNoValidSelector
	}

	if captureTarget.NodeSelector != nil && (captureTarget.NamespaceSelector != nil || captureTarget.PodSelector != nil || len(captureTarget.PodNames) > 0) {
		return errNodeSelectorIncompat
	}

	if len(captureTarget.PodNames) > 0 && (captureTarget.NamespaceSelector != nil || captureTarget.PodSelector != nil) {
		return errPodNamesIncompat
	}

	return nil
}

// ValidateCaptureScopeNamespace checks the allowlist without resolving targets or outputs.
func (translator *CaptureToPodTranslator) ValidateCaptureScopeNamespace(capture *retinav1alpha1.Capture) error {
	target := capture.Spec.CaptureConfiguration.CaptureTarget
	if translator.config.EnforceCaptureScopeNamespaceAllowlist &&
		(target.NodeSelector != nil || target.NamespaceSelector != nil) &&
		!slices.Contains(translator.config.CaptureNodeScopeAllowedNamespaces, capture.Namespace) {
		return fmt.Errorf("%w: namespace %q is not allowed", errCaptureScopeNamespaceNotAllowed, capture.Namespace)
	}
	return nil
}

func (translator *CaptureToPodTranslator) validateCapture(capture *retinav1alpha1.Capture) error {
	if err := translator.validateTargetSelector(capture.Spec.CaptureConfiguration.CaptureTarget); err != nil {
		return err
	}
	if err := translator.ValidateCaptureScopeNamespace(capture); err != nil {
		return err
	}

	// TODO(mainred): do we need to set a limitation to the capture file size anyway?
	if capture.Spec.CaptureConfiguration.CaptureOption.Duration == nil && capture.Spec.CaptureConfiguration.CaptureOption.MaxCaptureSize == nil {
		return fmt.Errorf("Neither duration nor maxCaptureSize is set to stop the capture")
	}

	// FileCount requires MaxCaptureSize to define the per-file size limit.
	if capture.Spec.CaptureConfiguration.CaptureOption.FileCount != nil && capture.Spec.CaptureConfiguration.CaptureOption.MaxCaptureSize == nil {
		return errFileCountRequiresMaxSize
	}

	if capture.Spec.OutputConfiguration.BlobUpload == nil &&
		capture.Spec.OutputConfiguration.HostPath == nil &&
		capture.Spec.OutputConfiguration.PersistentVolumeClaim == nil &&
		capture.Spec.OutputConfiguration.S3Upload == nil {
		return fmt.Errorf("At least one output configuration should be set")
	}

	if _, err := translator.resolveHostPath(capture.Spec.OutputConfiguration); err != nil {
		return err
	}

	if s3Upload := capture.Spec.OutputConfiguration.S3Upload; s3Upload != nil {
		if err := outputlocation.ValidateS3Endpoint(s3Upload.Endpoint); err != nil {
			return fmt.Errorf("invalid OutputConfiguration.S3Upload.Endpoint: %w", err)
		}
	}

	if capture.Spec.CaptureConfiguration.TcpdumpFilter != nil && *capture.Spec.CaptureConfiguration.TcpdumpFilter != "" &&
		(len(capture.Spec.CaptureConfiguration.CaptureOption.SourceIPs) > 0 || len(capture.Spec.CaptureConfiguration.CaptureOption.DestinationIPs) > 0) {
		return errTcpdumpFilterIncompatibleWithSourceDestIPs
	}

	if err := validateIPAddresses(capture.Spec.CaptureConfiguration.CaptureOption.SourceIPs, "sourceIPs"); err != nil {
		return err
	}
	if err := validateIPAddresses(capture.Spec.CaptureConfiguration.CaptureOption.DestinationIPs, "destinationIPs"); err != nil {
		return err
	}

	return nil
}

// validateIPAddresses rejects the Capture outright if any entry isn't a well-formed IP address, rather than
// letting downstream filter-building silently drop malformed entries and broaden the capture's scope.
func validateIPAddresses(ips []string, fieldName string) error {
	for _, ip := range ips {
		if net.ParseIP(ip) == nil {
			return fmt.Errorf("%s: %q %w", fieldName, ip, errInvalidIPAddress)
		}
	}
	return nil
}

func (translator *CaptureToPodTranslator) getCaptureTargetsOnNode(ctx context.Context, captureTarget retinav1alpha1.CaptureTarget, namespace string) (*CaptureTargetsOnNode, error) {
	var err error
	captureTargetsOnNode := &CaptureTargetsOnNode{}
	if captureTarget.NodeSelector != nil {
		if captureTargetsOnNode, err = translator.calculateCaptureTargetsByNodeSelector(ctx, captureTarget); err != nil {
			return nil, err
		}
	}
	if captureTarget.PodSelector != nil {
		if captureTargetsOnNode, err = translator.calculateCaptureTargetsByPodSelector(ctx, captureTarget, namespace); err != nil {
			return nil, err
		}
	}
	if len(captureTarget.PodNames) > 0 {
		if captureTargetsOnNode, err = translator.calculateCaptureTargetsByPodNames(ctx, captureTarget, namespace); err != nil {
			return nil, err
		}
	}

	if len(*captureTargetsOnNode) == 0 {
		return nil, errNoTargetsSelected
	}
	return captureTargetsOnNode, nil
}

func (translator *CaptureToPodTranslator) updateCaptureTargetsOSOnNode(ctx context.Context, captureTargetsOnNode *CaptureTargetsOnNode) error {
	nodeNames := []string{}
	for nodeName := range *captureTargetsOnNode {
		nodeNames = append(nodeNames, nodeName)
	}
	nodeLabelSelector := metav1.LabelSelector{
		MatchExpressions: []metav1.LabelSelectorRequirement{{
			Key:      corev1.LabelHostname,
			Operator: metav1.LabelSelectorOpIn,
			Values:   nodeNames,
		}},
	}
	labelSelector, _ := labels.Parse(metav1.FormatLabelSelector(&nodeLabelSelector))

	nodeListOpt := metav1.ListOptions{
		LabelSelector: labelSelector.String(),
	}
	nodeList, err := translator.kubeClient.CoreV1().Nodes().List(ctx, nodeListOpt)
	if err != nil {
		return err
	}
	for _, node := range nodeList.Items {
		captureTargetsOnNode.UpdateNodeOS(node.Name, node.Labels[corev1.LabelOSStable])
	}

	return nil
}

// CalculateCaptureTargetsOnNode returns capture target on each node.
func (translator *CaptureToPodTranslator) CalculateCaptureTargetsOnNode(ctx context.Context, captureTarget retinav1alpha1.CaptureTarget, namespace string) (*CaptureTargetsOnNode, error) {
	if err := translator.validateTargetSelector(captureTarget); err != nil {
		return nil, err
	}

	captureTargetsOnNode, err := translator.getCaptureTargetsOnNode(ctx, captureTarget, namespace)
	if err != nil {
		return nil, err
	}

	if err := translator.updateCaptureTargetsOSOnNode(ctx, captureTargetsOnNode); err != nil {
		return nil, err
	}

	if err := translator.validateNoRunningWindowsCapture(ctx, captureTargetsOnNode); err != nil {
		return nil, err
	}
	return captureTargetsOnNode, nil
}

func (translator *CaptureToPodTranslator) calculateCaptureTargetsByNodeSelector(ctx context.Context, captureTarget retinav1alpha1.CaptureTarget) (*CaptureTargetsOnNode, error) {
	captureTargetOnNode := &CaptureTargetsOnNode{}
	labelSelector, err := labels.Parse(metav1.FormatLabelSelector(captureTarget.NodeSelector))
	if err != nil {
		translator.l.Error("Failed to parse node selector to label", zap.String("nodeSelector", captureTarget.NodeSelector.String()), zap.Error(err))
		return nil, err
	}
	nodeListOpt := metav1.ListOptions{
		LabelSelector: labelSelector.String(),
	}
	nodeList, err := translator.kubeClient.CoreV1().Nodes().List(ctx, nodeListOpt)
	if err != nil {
		translator.l.Error("Failed to list node", zap.String("nodeSelector", fmt.Sprint(captureTarget.NodeSelector.String())), zap.Error(err))
		return nil, err
	}
	for _, node := range nodeList.Items {
		captureTargetOnNode.AddNodeInterface(node.Name)
	}
	return captureTargetOnNode, nil
}

func (translator *CaptureToPodTranslator) calculateCaptureTargetsByPodSelector(ctx context.Context, captureTarget retinav1alpha1.CaptureTarget, namespace string) (*CaptureTargetsOnNode, error) {
	captureTargetOnNode := &CaptureTargetsOnNode{}

	if captureTarget.NamespaceSelector == nil && namespace == "" {
		return nil, errEmptyCaptureNamespace
	}
	// Without an explicit NamespaceSelector, the lookup is scoped to the Capture's own namespace only.
	nsList := &corev1.NamespaceList{Items: []corev1.Namespace{
		{
			ObjectMeta: metav1.ObjectMeta{
				Name: namespace,
			},
		},
	}}

	if captureTarget.NamespaceSelector != nil {
		var err error
		labelSelector, err := labels.Parse(metav1.FormatLabelSelector(captureTarget.NamespaceSelector))
		if err != nil {
			translator.l.Error("Failed to parse namespace selector to label", zap.String("namespaceSelector", captureTarget.NamespaceSelector.String()), zap.Error(err))
			return nil, err
		}
		nsListOpt := metav1.ListOptions{
			LabelSelector: labelSelector.String(),
		}
		nsList, err = translator.kubeClient.CoreV1().Namespaces().List(ctx, nsListOpt)
		if err != nil {
			translator.l.Error("Failed to list Namespace", zap.String("namespaceSelector", captureTarget.NamespaceSelector.String()), zap.Error(err))
			return nil, err
		}
		if len(nsList.Items) == 0 {
			return nil, fmt.Errorf("%w %q", errNoNamespacesMatch, metav1.FormatLabelSelector(captureTarget.NamespaceSelector))
		}
	}

	targetNamespaces := make([]string, 0, len(nsList.Items))
	selectedPods := 0
	skipped := &skippedPodTargets{}
	for _, ns := range nsList.Items {
		targetNamespaces = append(targetNamespaces, ns.Name)
		labelSelector, _ := labels.Parse(metav1.FormatLabelSelector(captureTarget.PodSelector))
		podListOpt := metav1.ListOptions{
			LabelSelector: labelSelector.String(),
		}
		podList, err := translator.kubeClient.CoreV1().Pods(ns.Name).List(ctx, podListOpt)
		if err != nil {
			translator.l.Error("Failed to list Pod.", zap.String("podSelector", captureTarget.PodSelector.String()), zap.Error(err))
			return nil, err
		}
		selectedPods += len(podList.Items)
		for i := range podList.Items {
			skipped.addPod(captureTargetOnNode, &podList.Items[i])
		}
	}

	translator.l.Info("Resolved pod targets",
		zap.Strings("targetNamespaces", targetNamespaces),
		zap.Int("pods", selectedPods-len(skipped.hostNetwork)-len(skipped.notRunning)),
		zap.Int("nodes", len(*captureTargetOnNode)),
	)

	return translator.checkSkippedPodTargets(captureTargetOnNode, skipped)
}

func (translator *CaptureToPodTranslator) calculateCaptureTargetsByPodNames(ctx context.Context, captureTarget retinav1alpha1.CaptureTarget, namespace string) (*CaptureTargetsOnNode, error) {
	captureTargetOnNode := &CaptureTargetsOnNode{}

	if namespace == "" {
		return nil, errEmptyCaptureNamespace
	}

	// Get the pods by their names from the specified namespace
	skipped := &skippedPodTargets{}
	for _, podName := range captureTarget.PodNames {
		pod, err := translator.kubeClient.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			translator.l.Error("Failed to get Pod by name", zap.String("podName", podName), zap.String("namespace", namespace), zap.Error(err))
			return nil, fmt.Errorf("failed to get pod %s in namespace %s: %w", podName, namespace, err)
		}
		skipped.addPod(captureTargetOnNode, pod)
	}

	return translator.checkSkippedPodTargets(captureTargetOnNode, skipped)
}

// maxPodsInError caps the Pods listed in a targeting error, which ends up in the Capture's status condition message
// (limited to 32768 characters). The full lists are logged.
const maxPodsInError = 10

// skippedPodTargets records selected Pods that can't be Pod capture targets.
type skippedPodTargets struct {
	// hostNetwork Pods share the node's IP, so a filter on their IP would capture the node's own traffic.
	hostNetwork []string
	// notRunning are Pods that aren't scheduled, have no IP yet, or have completed. A completed Pod may still report
	// its last IP after the IP was released and reassigned to another Pod, possibly in another namespace.
	notRunning []string
}

// addPod adds pod as a capture target on its node, unless it can't be restricted to its own traffic.
func (s *skippedPodTargets) addPod(targets *CaptureTargetsOnNode, pod *corev1.Pod) {
	podRef := pod.Namespace + "/" + pod.Name
	if pod.Spec.HostNetwork {
		s.hostNetwork = append(s.hostNetwork, podRef)
		return
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		s.notRunning = append(s.notRunning, podRef)
		return
	}
	// Include all the ip addresses assigned to the Pod, e.g. both IPv4 and IPv6 on dual-stack clusters.
	// Pod.Status.PodIPs must include pod.Status.PodIP.
	podIPs := make([]string, 0, len(pod.Status.PodIPs))
	for _, podIP := range pod.Status.PodIPs {
		podIPs = append(podIPs, podIP.IP)
	}
	if pod.Spec.NodeName == "" || len(podIPs) == 0 {
		s.notRunning = append(s.notRunning, podRef)
		return
	}
	targets.AddPod(pod.Spec.NodeName, podIPs)
}

// checkSkippedPodTargets reports the Pods that were excluded from Pod targets, and fails when they were the only
// Pods selected, so the user gets an actionable error instead of a generic "no targets selected".
func (translator *CaptureToPodTranslator) checkSkippedPodTargets(targets *CaptureTargetsOnNode, skipped *skippedPodTargets) (*CaptureTargetsOnNode, error) {
	if len(skipped.hostNetwork) > 0 {
		translator.l.Warn("Excluded hostNetwork Pods from capture targets", zap.Strings("pods", skipped.hostNetwork))
	}
	if len(skipped.notRunning) > 0 {
		translator.l.Warn("Excluded Pods that are not running or have no IP address from capture targets", zap.Strings("pods", skipped.notRunning))
	}
	if len(*targets) > 0 {
		return targets, nil
	}
	if len(skipped.hostNetwork) > 0 {
		return nil, fmt.Errorf("%w: %s", errHostNetworkPodTargets, summarizePods(skipped.hostNetwork))
	}
	if len(skipped.notRunning) > 0 {
		return nil, fmt.Errorf("%w: %s", errPodTargetsNotRunning, summarizePods(skipped.notRunning))
	}
	return targets, nil
}

// summarizePods lists at most maxPodsInError Pods, followed by how many were omitted.
func summarizePods(pods []string) string {
	if len(pods) <= maxPodsInError {
		return strings.Join(pods, ", ")
	}
	return fmt.Sprintf("%s, and %d more", strings.Join(pods[:maxPodsInError], ", "), len(pods)-maxPodsInError)
}

// For tcpdump, we put each filter(ip:port) into parentheses, and all include filters will be grouped in parentheses,
// same case for exclude filters, finally the filters overall will be like:
// ((include1) or (include2)) and not ((exclude1) or (exclude2))
func tcpdumpFiltersFromIncludeAndExcludeFilters(includeIPPortsFilters, excludeIPPortsFilters map[string][]string) string {
	getFilterGroupFunc := func(ipPortsFilters map[string][]string) string {
		if len(ipPortsFilters) == 0 {
			return ""
		}
		ips := make([]string, 0)

		for ip := range ipPortsFilters {
			ips = append(ips, ip)
		}
		sort.Strings(ips)
		var filterArray []string
		for _, ip := range ips {
			ports := ipPortsFilters[ip]
			sort.Strings(ports)
			var filter string
			if ip == anyIPOrPort {
				for _, port := range ports {
					filter = fmt.Sprintf("(port %s)", port)
					filterArray = append(filterArray, filter)
				}
				continue
			}
			if len(ports) == 1 && ports[0] == anyIPOrPort {
				filter = fmt.Sprintf("(host %s)", ip)
				filterArray = append(filterArray, filter)
				continue
			}
			for _, port := range ports {
				filter = fmt.Sprintf("(host %s and port %s)", ip, port)
				filterArray = append(filterArray, filter)
			}
		}
		if len(filterArray) == 0 {
			return ""
		}
		filterGroup := fmt.Sprintf("(%s)", strings.Join(filterArray, " or "))
		return filterGroup
	}

	includeFilterGroup := getFilterGroupFunc(includeIPPortsFilters)
	excludeFilterGroup := getFilterGroupFunc(excludeIPPortsFilters)

	if len(includeFilterGroup) == 0 && len(excludeFilterGroup) == 0 {
		return ""
	}
	if len(includeFilterGroup) != 0 && len(excludeFilterGroup) != 0 {
		return fmt.Sprintf("%s and not %s", includeFilterGroup, excludeFilterGroup)
	}
	if len(includeFilterGroup) != 0 && len(excludeFilterGroup) == 0 {
		return includeFilterGroup
	}
	if len(includeFilterGroup) == 0 && len(excludeFilterGroup) != 0 {
		return fmt.Sprintf("not %s", excludeFilterGroup)
	}
	return ""
}

// parseIncludeAndExcludeFilters returns organized include and exclude IP:Port filters.
func parseIncludeAndExcludeFilters(filters *retinav1alpha1.CaptureConfigurationFilters) (map[string][]string, map[string][]string, error) {
	if filters == nil {
		return nil, nil, nil
	}
	var includeIPPortFilters, excludeIPPortFilters map[string][]string
	var err error
	if len(filters.Include) != 0 {
		if includeIPPortFilters, err = filterToIPPortsMap(filters.Include); err != nil {
			return nil, nil, err
		}
	}
	if len(filters.Exclude) != 0 {
		if excludeIPPortFilters, err = filterToIPPortsMap(filters.Exclude); err != nil {
			return nil, nil, err
		}
	}
	return includeIPPortFilters, excludeIPPortFilters, nil
}

// filterToIPPortsMap maps ip address to a list of port sharing this ip address.
// If the key(ip address) is empty, ports, in combination with any ip address, in the list will be included/excluded.
// If the values(ports) contains only one empty string, all the ports together with that key(ip address) will be included/excluded.
func filterToIPPortsMap(filters []string) (map[string][]string, error) {
	// map[string]struct{}{} simplifies duplication removal and seek.
	filterIPPorts := map[string]map[string]struct{}{}
	for _, filter := range filters {
		if len(filter) == 0 {
			continue
		}
		var ipAddressFilter, portFilter string
		// The filter may include both ip and port with format ip:port with wildcard supported, or just port or
		// ip address.
		if strings.Contains(filter, ":") {
			ipPort := strings.Split(filter, ":")
			ipAddressFilter, portFilter = ipPort[0], ipPort[1]
			if ipPort[0] == "*" {
				ipAddressFilter = anyIPOrPort
			}
			if ipPort[1] == "*" {
				portFilter = anyIPOrPort
			}
		} else {
			// For simplicity, we treat string including "." as IP address, or port otherwise, which will finally go
			// against format validation.
			if strings.Contains(filter, ".") {
				ipAddressFilter = filter
			} else {
				portFilter = filter
			}
		}

		// Validate the format of ip address and port.
		if len(ipAddressFilter) != 0 {
			if addr := net.ParseIP(ipAddressFilter); len(addr) == 0 {
				return nil, fmt.Errorf("invalid filter %s", filter)
			}
		}
		if len(portFilter) != 0 {
			portInt, err := strconv.Atoi(portFilter)
			if err != nil || (portInt > 65535 || portInt < 0) {
				return nil, fmt.Errorf("invalid filter %s", filter)
			}
		}

		// If any(* or empty) ip address is specified together with a port, we should ignore the other ip:this_port
		// combinations and keep only *:this_port.
		if ipAddressFilter == anyIPOrPort {
			for _, port := range filterIPPorts {
				delete(port, portFilter)
			}
			if _, ok := filterIPPorts[anyIPOrPort]; ok {
				filterIPPorts[anyIPOrPort][portFilter] = struct{}{}
			} else {
				filterIPPorts[anyIPOrPort] = map[string]struct{}{portFilter: {}}
			}
			continue
		}
		// If any(* or empty) port is specified with an ip address, we should ignore the other ports with combination
		// with this ip address, and the final combination for this ip address will be this_ipaddress:*.
		if portFilter == anyIPOrPort {
			filterIPPorts[ipAddressFilter] = map[string]struct{}{
				anyIPOrPort: {},
			}
			continue
		}
		// Otherwise, we'll initialize the port list to this ip address or append the port to the list.
		_, ok := filterIPPorts[ipAddressFilter]
		if !ok {
			filterIPPorts[ipAddressFilter] = map[string]struct{}{portFilter: {}}
		} else {
			filterIPPorts[ipAddressFilter][portFilter] = struct{}{}
		}

	}

	filterIPPortsMap := map[string][]string{}
	for ip, portList := range filterIPPorts {
		filterIPPortsMap[ip] = []string{}
		for port := range portList {
			filterIPPortsMap[ip] = append(filterIPPortsMap[ip], port)
		}
	}

	return filterIPPortsMap, nil
}

func (translator *CaptureToPodTranslator) obtainTcpdumpFilters(captureConfig retinav1alpha1.CaptureConfiguration) (string, error) {
	if captureConfig.Filters == nil && captureConfig.TcpdumpFilter == nil && captureConfig.CaptureOption.PacketSize == nil {
		return "", nil
	}
	includeIPPortFilters, excludeIPPortFilters, err := parseIncludeAndExcludeFilters(captureConfig.Filters)
	if err != nil {
		return "", err
	}

	tcpdumpFilter := tcpdumpFiltersFromIncludeAndExcludeFilters(includeIPPortFilters, excludeIPPortFilters)
	if len(tcpdumpFilter) != 0 {
		translator.l.Info("Get the parsed filter from include and include filters",
			zap.String("parsed filter", tcpdumpFilter),
			zap.String("Include filters", strings.Join(captureConfig.Filters.Include, ",")),
			zap.String("Exclude filters", strings.Join(captureConfig.Filters.Exclude, ",")),
		)
	}

	translator.l.Info(fmt.Sprintf("The Parsed tcpdump filter is %q", tcpdumpFilter))
	return tcpdumpFilter, nil
}

func (translator *CaptureToPodTranslator) obtainCaptureOutputEnv(
	outputConfiguration retinav1alpha1.OutputConfiguration,
	resolvedHostPath string,
) (map[captureConstants.CaptureOutputLocationEnvKey]string, error) {
	outputEnv := map[captureConstants.CaptureOutputLocationEnvKey]string{}
	if resolvedHostPath != "" {
		// Emit the resolved (joined, cleaned) path so the workload writes where
		// the HostPath volume is actually mounted in the capture pod.
		outputEnv[captureConstants.CaptureOutputLocationEnvKeyHostPath] = resolvedHostPath
	}
	if outputConfiguration.PersistentVolumeClaim != nil {
		outputEnv[captureConstants.CaptureOutputLocationEnvKeyPersistentVolumeClaim] = *outputConfiguration.PersistentVolumeClaim
	}
	if outputConfiguration.S3Upload != nil {
		outputEnv[captureConstants.CaptureOutputLocationEnvKeyS3Endpoint] = outputConfiguration.S3Upload.Endpoint
		outputEnv[captureConstants.CaptureOutputLocationEnvKeyS3Region] = outputConfiguration.S3Upload.Region
		outputEnv[captureConstants.CaptureOutputLocationEnvKeyS3Bucket] = outputConfiguration.S3Upload.Bucket
		outputEnv[captureConstants.CaptureOutputLocationEnvKeyS3Path] = outputConfiguration.S3Upload.Path
	}

	if len(outputEnv) == 0 && (outputConfiguration.BlobUpload == nil || *outputConfiguration.BlobUpload == "") {
		return nil, fmt.Errorf("need to specify at least one outputConfiguration.")
	}

	return outputEnv, nil
}

// obtainCaptureOptionEnv translates CaptureOption to Environment variables to capture job Pod.
func (translator *CaptureToPodTranslator) obtainCaptureOptionEnv(option retinav1alpha1.CaptureOption) (map[string]string, error) {
	outputEnv := map[string]string{}
	if option.Duration != nil {
		outputEnv[captureConstants.CaptureDurationEnvKey] = option.Duration.Duration.String()
	}
	if option.MaxCaptureSize != nil {
		outputEnv[captureConstants.CaptureMaxSizeEnvKey] = strconv.Itoa(*option.MaxCaptureSize)
	}
	if option.FileCount != nil {
		outputEnv[captureConstants.CaptureFileCountEnvKey] = strconv.Itoa(*option.FileCount)
	}
	if len(option.Interfaces) > 0 {
		outputEnv[captureConstants.CaptureInterfacesEnvKey] = strings.Join(option.Interfaces, ",")
	}
	return outputEnv, nil
}

// ObtainCaptureJobPodEnv translates Capture object to Environment variables to capture job Pod.
func (translator *CaptureToPodTranslator) ObtainCaptureJobPodEnv(capture retinav1alpha1.Capture) (map[string]string, error) {
	resolvedHostPath, err := translator.resolveHostPath(capture.Spec.OutputConfiguration)
	if err != nil {
		return nil, err
	}
	return translator.obtainCaptureJobPodEnv(capture, resolvedHostPath)
}

func (translator *CaptureToPodTranslator) obtainCaptureJobPodEnv(capture retinav1alpha1.Capture, resolvedHostPath string) (map[string]string, error) {
	jobPodEnv := map[string]string{}

	captureOutputEnv, err := translator.obtainCaptureOutputEnv(capture.Spec.OutputConfiguration, resolvedHostPath)
	if err != nil {
		return nil, err
	}
	for key, val := range captureOutputEnv {
		jobPodEnv[string(key)] = val
	}

	captureOptionEnv, err := translator.obtainCaptureOptionEnv(capture.Spec.CaptureConfiguration.CaptureOption)
	if err != nil {
		return nil, err
	}
	for key, val := range captureOptionEnv {
		jobPodEnv[string(key)] = val
	}

	tcpdumpFilter, err := translator.obtainTcpdumpFilters(capture.Spec.CaptureConfiguration)
	if err != nil {
		return nil, err
	}
	if len(tcpdumpFilter) != 0 {
		jobPodEnv[captureConstants.TcpdumpFilterEnvKey] = tcpdumpFilter
	}

	if capture.Spec.CaptureConfiguration.CaptureOption.PacketSize != nil {
		jobPodEnv[captureConstants.PacketSizeEnvKey] = strconv.Itoa(*capture.Spec.CaptureConfiguration.CaptureOption.PacketSize)
	}

	pcapFilter := ""
	if capture.Spec.CaptureConfiguration.CaptureOption.PcapFilter != nil {
		pcapFilter = *capture.Spec.CaptureConfiguration.CaptureOption.PcapFilter
	}
	sourceDestFilter := buildSourceDestinationIPFilter(
		capture.Spec.CaptureConfiguration.CaptureOption.SourceIPs,
		capture.Spec.CaptureConfiguration.CaptureOption.DestinationIPs,
	)
	if combinedPcapFilter := combineBPFFilterExpressions(pcapFilter, sourceDestFilter); combinedPcapFilter != "" {
		jobPodEnv[captureConstants.PcapFilterEnvKey] = combinedPcapFilter
	}

	// Windows equivalent of the BPF source/destination clause above, handed off to renderJob where the
	// per-node NETSH_FILTER value (combined with pod IP addresses) is finalized.
	if netshSourceDestFilter := buildNetshSourceDestinationIPFilter(
		capture.Spec.CaptureConfiguration.CaptureOption.SourceIPs,
		capture.Spec.CaptureConfiguration.CaptureOption.DestinationIPs,
	); netshSourceDestFilter != "" {
		jobPodEnv[netshSourceDestFilterHandoffKey] = netshSourceDestFilter
	}

	if capture.Spec.CaptureConfiguration.TcpdumpFilter != nil {
		jobPodEnv[captureConstants.TcpdumpRawFilterEnvKey] = *capture.Spec.CaptureConfiguration.TcpdumpFilter
	}

	// Build tcpdump flags from CaptureOption boolean fields using the mapping table
	var tcpdumpFlags []string
	opt := &capture.Spec.CaptureConfiguration.CaptureOption
	for _, mapping := range tcpdumpFlagMappings {
		if boolVal := mapping.getBool(opt); boolVal != nil && *boolVal {
			tcpdumpFlags = append(tcpdumpFlags, mapping.flag)
		}
	}

	// Handle enum fields for verbosity, print data format, and timestamp format
	if opt.Verbosity != nil && *opt.Verbosity != "" {
		switch *opt.Verbosity {
		case "verbose":
			tcpdumpFlags = append(tcpdumpFlags, "-v")
		case "extra":
			tcpdumpFlags = append(tcpdumpFlags, "-vv")
		case "max":
			tcpdumpFlags = append(tcpdumpFlags, "-vvv")
		}
	}

	if opt.PrintDataFormat != nil && *opt.PrintDataFormat != "" {
		switch *opt.PrintDataFormat {
		case "hex":
			tcpdumpFlags = append(tcpdumpFlags, "-x")
		case "hex-with-link":
			tcpdumpFlags = append(tcpdumpFlags, "-xx")
		case "ascii":
			tcpdumpFlags = append(tcpdumpFlags, "-A")
		case "ascii-with-link":
			tcpdumpFlags = append(tcpdumpFlags, "-AA")
		}
	}

	if opt.TimestampFormat != nil && *opt.TimestampFormat != "" {
		switch *opt.TimestampFormat {
		case "none":
			tcpdumpFlags = append(tcpdumpFlags, "-t")
		case "unformatted":
			tcpdumpFlags = append(tcpdumpFlags, "-tt")
		case "delta":
			tcpdumpFlags = append(tcpdumpFlags, "-ttt")
		case "date":
			tcpdumpFlags = append(tcpdumpFlags, "-tttt")
		case "delta-since-first":
			tcpdumpFlags = append(tcpdumpFlags, "-ttttt")
		}
	}

	if len(tcpdumpFlags) > 0 {
		jobPodEnv[captureConstants.TcpdumpFlagsEnvKey] = strings.Join(tcpdumpFlags, " ")
	}

	if len(capture.Name) != 0 {
		jobPodEnv[captureConstants.CaptureNameEnvKey] = capture.Name
	}
	jobPodEnv[captureConstants.IncludeMetadataEnvKey] = strconv.FormatBool(capture.Spec.CaptureConfiguration.IncludeMetadata)

	// TODO: more env to be added
	return jobPodEnv, nil
}
