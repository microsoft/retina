package windows

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"unicode/utf16"

	"github.com/microsoft/retina/test/e2e/common"
	k8s "github.com/microsoft/retina/test/e2e/framework/kubernetes"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const retinaLabelSelector = "k8s-app=retina"

var errWindowsImageUnverified = errors.New("windows image verification failed")

type ValidateImage struct {
	KubeConfigFilePath string
	Years              []string
}

func (v *ValidateImage) Prevalidate() error {
	if len(v.Years) == 0 {
		return fmt.Errorf("%w: no Windows versions selected", common.ErrUnsupportedWindowsYear)
	}
	for _, year := range v.Years {
		if _, err := windowsBuild(year); err != nil {
			return err
		}
	}
	return nil
}

func (v *ValidateImage) Stop() error {
	return nil
}

func windowsBuild(year string) (string, error) {
	switch year {
	case "2022":
		return "10.0.20348", nil
	case "2025":
		return "10.0.26100", nil
	default:
		return "", fmt.Errorf("%w %q: use 2022 or 2025", common.ErrUnsupportedWindowsYear, year)
	}
}

func (v *ValidateImage) Run() error {
	config, err := clientcmd.BuildConfigFromFlags("", v.KubeConfigFilePath)
	if err != nil {
		return fmt.Errorf("building kubeconfig: %w", err)
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return fmt.Errorf("creating Kubernetes client: %w", err)
	}
	ctx := context.TODO()

	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{LabelSelector: "kubernetes.io/os=windows"})
	if err != nil {
		return fmt.Errorf("listing Windows nodes: %w", err)
	}
	pods, err := client.CoreV1().Pods("kube-system").List(ctx, metav1.ListOptions{LabelSelector: retinaLabelSelector})
	if err != nil {
		return fmt.Errorf("listing Retina pods: %w", err)
	}

	seen := map[string]bool{}
	for i := range nodes.Items {
		node := &nodes.Items[i]
		build := node.Labels["node.kubernetes.io/windows-build"]
		if err := v.verifyNode(ctx, client, config, node.Name, build, pods.Items); err != nil {
			return err
		}
		seen[build] = true
	}
	for _, year := range v.Years {
		build, _ := windowsBuild(year)
		if !seen[build] {
			return fmt.Errorf("%w: no Windows %s node (build %s)", errWindowsImageUnverified, year, build)
		}
	}
	return nil
}

// verifyNode checks that the Retina agent on the node runs the image variant built for the node's Windows build.
func (v *ValidateImage) verifyNode(ctx context.Context, client *kubernetes.Clientset, config *rest.Config, nodeName, build string, pods []v1.Pod) error {
	if !slices.ContainsFunc(v.Years, func(year string) bool { b, _ := windowsBuild(year); return b == build }) {
		return fmt.Errorf("%w: node %s has unexpected Windows build %q", errWindowsImageUnverified, nodeName, build)
	}
	for i := range pods {
		pod := &pods[i]
		if pod.Spec.NodeName != nodeName || len(pod.Status.ContainerStatuses) == 0 {
			continue
		}
		id := strings.TrimPrefix(pod.Status.ContainerStatuses[0].ContainerID, "containerd://")
		output, err := k8s.ExecPod(ctx, client, config, pod.Namespace, pod.Name, imageVersionCommand(id))
		if err != nil {
			return fmt.Errorf("checking Windows image on %s: %w: %s", nodeName, err, output)
		}
		version := strings.TrimSpace(string(output))
		if !strings.HasPrefix(version, build+".") {
			return fmt.Errorf("%w: node %s runs an image with os.version %q, expected %s.*", errWindowsImageUnverified, nodeName, version, build)
		}
		log.Printf("Windows build %s image verified on %s: os.version %s", build, nodeName, version)
		return nil
	}
	return fmt.Errorf("%w: no Retina agent found on Windows node %s", errWindowsImageUnverified, nodeName)
}

// imageVersionCommand prints the os.version of the image the container actually runs,
// which differs per Windows build even though both nodes pull the same image index.
func imageVersionCommand(containerID string) string {
	script := fmt.Sprintf(`$cri='C:\Program Files\containerd\crictl.exe';
$ep='npipe:////./pipe/containerd-containerd';
$c=& $cri --runtime-endpoint $ep inspect '%s' | ConvertFrom-Json;
(& $cri --runtime-endpoint $ep inspecti $c.status.imageRef | ConvertFrom-Json).info.imageSpec.'os.version'`, containerID)
	return powerShellCommand(script)
}

func powerShellCommand(script string) string {
	encoded := utf16.Encode([]rune(script))
	data := make([]byte, len(encoded)*2)
	for i, value := range encoded {
		binary.LittleEndian.PutUint16(data[i*2:], value)
	}
	return "powershell.exe -NoProfile -NonInteractive -EncodedCommand " + base64.StdEncoding.EncodeToString(data)
}
