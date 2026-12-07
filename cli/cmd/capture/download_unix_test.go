//go:build !windows

// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package capture

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	captureConstants "github.com/microsoft/retina/pkg/capture/constants"
	"github.com/microsoft/retina/pkg/label"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/client-go/kubernetes/fake"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// keepTestBinaryAlive stops sig from ending the test binary until the test ends, so that code that doesn't handle sig
// fails the test instead of killing the whole run.
func keepTestBinaryAlive(t *testing.T, sig os.Signal) {
	t.Helper()
	backstop := make(chan os.Signal, 1)
	signal.Notify(backstop, sig)
	t.Cleanup(func() { signal.Stop(backstop) })
}

// Ctrl+C (SIGINT) and SIGTERM cancel a cluster download instead of killing the CLI, so the download pod is still
// deleted, and the command fails even if the download then finishes.
func TestRunInterruptibleIsCancelledBySignal(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			keepTestBinaryAlive(t, sig)
			err := runInterruptible(func(ctx context.Context) error {
				require.NoError(t, syscall.Kill(os.Getpid(), sig))
				select {
				case <-ctx.Done():
				case <-time.After(5 * time.Second):
				}
				return nil
			})
			require.ErrorIs(t, err, context.Canceled)
			require.ErrorContains(t, err, "download interrupted")
		})
	}
}

// runInterruptibleChildEnv names the TestRunInterruptibleRestoresTheDefaultCtrlC case that a child process runs.
const runInterruptibleChildEnv = "RETINA_TEST_RUN_INTERRUPTIBLE_CHILD"

// nextCtrlCEndsTheCLI is printed by a child process from the point where the next Ctrl+C must end it.
const nextCtrlCEndsTheCLI = "the next Ctrl+C must end the CLI"

// Ctrl+C ends the CLI right away again once a first Ctrl+C has cancelled a cluster download, and after a cluster
// download that wasn't interrupted (e.g. during a --blob-url download in the same command). Each case runs in a
// child process, since the Ctrl+C kills it.
func TestRunInterruptibleRestoresTheDefaultCtrlC(t *testing.T) {
	cases := map[string]func(t *testing.T){
		"second Ctrl+C": func(t *testing.T) {
			_ = runInterruptible(func(ctx context.Context) error {
				require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
				<-ctx.Done()
				fmt.Println(nextCtrlCEndsTheCLI)
				// The default handling is restored just after the context is cancelled, so keep sending Ctrl+C until
				// it ends the process.
				for range 50 {
					require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
					time.Sleep(100 * time.Millisecond)
				}
				return nil
			})
		},
		"Ctrl+C after a download that wasn't interrupted": func(t *testing.T) {
			_ = runInterruptible(func(context.Context) error { return nil })
			fmt.Println(nextCtrlCEndsTheCLI)
			// A single Ctrl+C: the default handling must already be back when runInterruptible returns.
			require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
			time.Sleep(5 * time.Second)
		},
	}

	if name, ok := os.LookupEnv(runInterruptibleChildEnv); ok {
		cases[name](t)
		return // only reached if the Ctrl+C is ignored
	}

	self, err := os.Executable()
	require.NoError(t, err)
	for name := range cases {
		t.Run(name, func(t *testing.T) {
			cmd := exec.CommandContext(t.Context(), self, "-test.run=^TestRunInterruptibleRestoresTheDefaultCtrlC$", "-test.v") // #nosec G204
			cmd.Env = append(os.Environ(), runInterruptibleChildEnv+"="+name)
			out, err := cmd.CombinedOutput()
			require.Contains(t, string(out), nextCtrlCEndsTheCLI)
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, "Ctrl+C must end the process")
			status, ok := exitErr.Sys().(syscall.WaitStatus)
			require.True(t, ok)
			require.True(t, status.Signaled(), "Ctrl+C must end the process")
			require.Equal(t, syscall.SIGINT, status.Signal())
		})
	}
}

// The download command handles Ctrl+C for --name and --all: the download stops, the command fails, and the download
// pod is deleted.
func TestDownloadCommandDeletesTheDownloadPodOnCtrlC(t *testing.T) {
	cases := []struct {
		name    string
		args    []string
		wantMsg string
	}{
		{name: "one capture", args: []string{"--name=" + testCapture}},
		{name: "all captures", args: []string{"--all=true"}, wantMsg: "is incomplete"},
	}

	for i := range cases {
		tt := &cases[i]
		t.Run(tt.name, func(t *testing.T) {
			resetDownloadGlobals(t)
			originalBaseDir := opts.hostPathBaseDir
			t.Cleanup(func() {
				opts.hostPathBaseDir = originalBaseDir
				// NewCommand points the shared kubeconfig flags at the fake server; don't leave them to later tests.
				opts.ConfigFlags = *genericclioptions.NewConfigFlags(true)
			})
			keepTestBinaryAlive(t, os.Interrupt)

			server := newFakeAPIServer(t, func() {
				if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
					t.Errorf("sending Ctrl+C: %v", err)
				}
			})
			cmd := NewCommand(fake.NewClientset())
			cmd.SetArgs(append([]string{
				"download", "--kubeconfig=" + server.kubeconfig, "--namespace=ns",
				"--host-path-base-dir=" + testHostPathBaseDir, "--output=" + t.TempDir(),
			}, tt.args...))
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)

			err := cmd.Execute()
			require.ErrorIs(t, err, context.Canceled)
			if tt.wantMsg != "" {
				require.ErrorContains(t, err, tt.wantMsg)
			}
			created, deleted := server.downloadPods()
			require.Len(t, created, 1)
			require.Equal(t, created, deleted, "the download pod must be deleted")
		})
	}
}

// fakeAPIServer is a minimal Kubernetes API server for running the download command. It serves one capture in
// namespace "ns" (its Job, and its Succeeded pod on a Linux node) and records the download pods the command creates
// and deletes. Download pods never become ready; the first readiness check runs onReadinessCheck.
type fakeAPIServer struct {
	kubeconfig string

	mu      sync.Mutex
	created []string
	deleted []string
}

func newFakeAPIServer(t *testing.T, onReadinessCheck func()) *fakeAPIServer {
	t.Helper()
	s := &fakeAPIServer{}
	var readinessChecked sync.Once
	capturePod := NewCapturePodsWithStatus(testCapture, "ns", "node", corev1.PodSucceeded)
	captureJob := &batchv1.Job{ObjectMeta: metav1.ObjectMeta{
		Name:      testCapture + "-job",
		Namespace: "ns",
		Labels:    map[string]string{label.AppLabel: captureConstants.CaptureAppname, label.CaptureNameLabel: testCapture},
	}}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /apis/batch/v1/namespaces/ns/jobs", func(w http.ResponseWriter, _ *http.Request) {
		writeObject(t, w, http.StatusOK, &batchv1.JobList{Items: []batchv1.Job{*captureJob}})
	})
	mux.HandleFunc("GET /api/v1/namespaces/ns/pods", func(w http.ResponseWriter, _ *http.Request) {
		writeObject(t, w, http.StatusOK, &corev1.PodList{Items: []corev1.Pod{*capturePod}})
	})
	mux.HandleFunc("GET /api/v1/nodes/node", func(w http.ResponseWriter, _ *http.Request) {
		writeObject(t, w, http.StatusOK, NewLinuxNode("node"))
	})
	mux.HandleFunc("POST /api/v1/namespaces/ns/pods", func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("reading the pod to create: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		obj, _, err := clientgoscheme.Codecs.UniversalDeserializer().Decode(body, nil, nil)
		pod, ok := obj.(*corev1.Pod)
		if err != nil || !ok {
			t.Errorf("decoding the pod to create (%T): %v", obj, err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		s.mu.Lock()
		s.created = append(s.created, pod.Name)
		s.mu.Unlock()
		pod.Status.Phase = corev1.PodPending
		writeObject(t, w, http.StatusCreated, pod)
	})
	mux.HandleFunc("GET /api/v1/namespaces/ns/pods/{name}", func(w http.ResponseWriter, r *http.Request) {
		readinessChecked.Do(onReadinessCheck)
		writeObject(t, w, http.StatusOK, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: r.PathValue("name"), Namespace: "ns"},
			Status:     corev1.PodStatus{Phase: corev1.PodPending},
		})
	})
	mux.HandleFunc("DELETE /api/v1/namespaces/ns/pods/{name}", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.deleted = append(s.deleted, r.PathValue("name"))
		s.mu.Unlock()
		writeObject(t, w, http.StatusOK, &metav1.Status{Status: metav1.StatusSuccess})
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	config := clientcmdapi.NewConfig()
	config.Clusters["fake-cluster"] = &clientcmdapi.Cluster{Server: server.URL}
	config.AuthInfos["fake-user"] = &clientcmdapi.AuthInfo{}
	config.Contexts["fake-context"] = &clientcmdapi.Context{Cluster: "fake-cluster", AuthInfo: "fake-user"}
	config.CurrentContext = "fake-context"
	s.kubeconfig = filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(*config, s.kubeconfig))
	return s
}

// downloadPods returns the names of the download pods created and deleted so far.
func (s *fakeAPIServer) downloadPods() (created, deleted []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.created...), append([]string(nil), s.deleted...)
}

func writeObject(t *testing.T, w http.ResponseWriter, status int, obj runtime.Object) {
	t.Helper()
	body, err := runtime.Encode(clientgoscheme.Codecs.LegacyCodec(corev1.SchemeGroupVersion, batchv1.SchemeGroupVersion), obj)
	if err != nil {
		t.Errorf("encoding %T: %v", obj, err)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
