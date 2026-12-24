// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package capture

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakeclientset "k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	retinav1alpha1 "github.com/microsoft/retina/crd/api/v1alpha1"
	pkgcapture "github.com/microsoft/retina/pkg/capture"
	"github.com/microsoft/retina/pkg/capture/utils"
	"github.com/microsoft/retina/pkg/config"
)

const scopeCaptureNamespace = "netops"

var errCaptureStatusWrite = errors.New("simulated Capture status write failure")

type unexpectedManagedStorage struct{ t *testing.T }

func (s unexpectedManagedStorage) CreateContainerSASURL(context.Context, string, time.Duration) (string, error) {
	s.t.Fatal("managed storage must not be provisioned for a denied Capture")
	return "", nil
}

func newScopedCapture() *retinav1alpha1.Capture {
	return &retinav1alpha1.Capture{
		ObjectMeta: metav1.ObjectMeta{Name: "scope-check", Namespace: scopeCaptureNamespace},
		Spec: retinav1alpha1.CaptureSpec{
			CaptureConfiguration: retinav1alpha1.CaptureConfiguration{
				CaptureTarget: retinav1alpha1.CaptureTarget{
					NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{corev1.LabelOSStable: "linux"}},
				},
				CaptureOption: retinav1alpha1.CaptureOption{
					Duration: &metav1.Duration{Duration: time.Minute},
				},
			},
			OutputConfiguration: retinav1alpha1.OutputConfiguration{HostPath: ptr.To("scope-check")},
		},
	}
}

func TestScopeAllowlistDeniesBeforeManagedStorage(t *testing.T) {
	ctx := context.Background()
	capture := newScopedCapture()
	key := client.ObjectKeyFromObject(capture)
	reconciler := newTestReconciler(capture)
	reconciler.managedStorageAccountManager = unexpectedManagedStorage{t: t}
	reconciler.captureToPodTranslator = pkgcapture.NewCaptureToPodTranslator(
		fakeclientset.NewSimpleClientset(), reconciler.logger,
		config.CaptureConfig{EnforceCaptureScopeNamespaceAllowlist: true},
	)

	_, err := reconciler.Reconcile(ctx, ctrl.Request{NamespacedName: key})
	require.NoError(t, err)
	require.NoError(t, reconciler.Get(ctx, key, capture))
	condition := meta.FindStatusCondition(capture.Status.Conditions, string(retinav1alpha1.CaptureError))
	require.NotNil(t, condition)
	require.Equal(t, metav1.ConditionTrue, condition.Status)
	require.Equal(t, "NamespaceNotAllowed", condition.Reason)
	require.Contains(t, condition.Message, scopeCaptureNamespace)
	require.Nil(t, capture.Spec.OutputConfiguration.BlobUpload)

	var jobs batchv1.JobList
	require.NoError(t, reconciler.List(ctx, &jobs, client.InNamespace(key.Namespace)))
	require.Empty(t, jobs.Items)
}

func TestScopeAllowlistRecoveryClearsDenial(t *testing.T) {
	t.Run("status write succeeds", func(t *testing.T) {
		testScopeAllowlistRecovery(t, false)
	})
	t.Run("status write fails after Job creation", func(t *testing.T) {
		testScopeAllowlistRecovery(t, true)
	})
}

func TestExistingJobsPreserveNonNamespaceCaptureError(t *testing.T) {
	ctx := context.Background()
	capture := newScopedCapture()
	capture.Status.Conditions = []metav1.Condition{{
		Type:               string(retinav1alpha1.CaptureError),
		Status:             metav1.ConditionTrue,
		Reason:             captureErrorReasonRunJobFailed,
		Message:            "Capture job failed",
		LastTransitionTime: metav1.Now(),
	}}
	reconciler := newTestReconciler(capture)
	require.NoError(t, reconciler.Status().Update(ctx, capture))

	_, err := reconciler.updateCaptureStatusFromJobs(ctx, capture, []batchv1.Job{{
		ObjectMeta: metav1.ObjectMeta{Name: "scope-check-job", Namespace: scopeCaptureNamespace},
	}})
	require.NoError(t, err)

	require.NoError(t, reconciler.Get(ctx, client.ObjectKeyFromObject(capture), capture))
	errorCondition := meta.FindStatusCondition(capture.Status.Conditions, string(retinav1alpha1.CaptureError))
	require.NotNil(t, errorCondition)
	require.Equal(t, metav1.ConditionTrue, errorCondition.Status)
	require.Equal(t, captureErrorReasonRunJobFailed, errorCondition.Reason)
}

func testScopeAllowlistRecovery(t *testing.T, failStatusUpdate bool) {
	ctx := context.Background()
	capture := newScopedCapture()
	key := client.ObjectKeyFromObject(capture)
	req := ctrl.Request{NamespacedName: key}
	reconciler := newTestReconciler(capture)
	kubeClient := fakeclientset.NewSimpleClientset(&corev1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   "capture-node",
			Labels: map[string]string{corev1.LabelOSStable: "linux"},
		},
	})
	cfg := config.CaptureConfig{
		EnforceCaptureScopeNamespaceAllowlist: true,
		CaptureHostPathBaseDir:                pkgcapture.DefaultHostPathBaseDir,
		CaptureImageVersion:                   "v0.0.1",
		CaptureImageVersionSource:             utils.VersionSourceOperatorImageVersion,
	}
	reconciler.captureToPodTranslator = pkgcapture.NewCaptureToPodTranslator(kubeClient, reconciler.logger, cfg)

	_, err := reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, reconciler.Get(ctx, key, capture))
	errorType := string(retinav1alpha1.CaptureError)
	completeType := string(retinav1alpha1.CaptureComplete)
	require.True(t, meta.IsStatusConditionTrue(capture.Status.Conditions, errorType))

	originalClient := reconciler.Client
	if failStatusUpdate {
		watchClient, ok := originalClient.(client.WithWatch)
		require.True(t, ok, "fake client must support interception")
		reconciler.Client = interceptor.NewClient(watchClient, interceptor.Funcs{
			SubResourceUpdate: func(ctx context.Context, c client.Client, name string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
				if updated, ok := obj.(*retinav1alpha1.Capture); ok && name == "status" &&
					meta.IsStatusConditionFalse(updated.Status.Conditions, completeType) {
					return errCaptureStatusWrite
				}
				return c.SubResource(name).Update(ctx, obj, opts...)
			},
		})
	}

	cfg.CaptureNodeScopeAllowedNamespaces = []string{key.Namespace}
	reconciler.captureToPodTranslator = pkgcapture.NewCaptureToPodTranslator(kubeClient, reconciler.logger, cfg)
	_, err = reconciler.Reconcile(ctx, req)
	if failStatusUpdate {
		require.ErrorIs(t, err, errCaptureStatusWrite)
		reconciler.Client = originalClient
		require.NoError(t, reconciler.Get(ctx, key, capture))
		require.True(t, meta.IsStatusConditionTrue(capture.Status.Conditions, errorType), "the denial must still be stored before retrying")
	} else {
		require.NoError(t, err)
	}

	var jobs batchv1.JobList
	require.NoError(t, reconciler.List(ctx, &jobs, client.InNamespace(key.Namespace)))
	require.Len(t, jobs.Items, 1)
	job := &jobs.Items[0]
	job.Status.Conditions = []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}
	require.NoError(t, reconciler.Status().Update(ctx, job))

	_, err = reconciler.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, reconciler.Get(ctx, key, capture))
	require.True(t, meta.IsStatusConditionTrue(capture.Status.Conditions, completeType))
	require.False(t, meta.IsStatusConditionTrue(capture.Status.Conditions, errorType), "completed Capture must not still report a denial")
}
