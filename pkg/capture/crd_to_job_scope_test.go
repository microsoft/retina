// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.

package capture

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	fakeclientset "k8s.io/client-go/kubernetes/fake"

	retinav1alpha1 "github.com/microsoft/retina/crd/api/v1alpha1"
	captureUtils "github.com/microsoft/retina/pkg/capture/utils"
	"github.com/microsoft/retina/pkg/config"
	"github.com/microsoft/retina/pkg/log"
)

const (
	scopeTestCaptureName          = "capture-test"
	scopeTestHostPath             = "capture"
	scopeTestAllowedNamespace     = "netops"
	scopeTestDeniedNamespace      = "app-team"
	scopeTestDeniedNamespaceError = `namespace "app-team" is not allowed`
	scopeTestNodeOSLabel          = "kubernetes.io/os"
	scopeTestNodeOSLinux          = "linux"
	scopeTestTeamLabel            = "team"
	scopeTestTeamValue            = "payments"
	scopeTestAppLabel             = "app"
	scopeTestAppValue             = "api"
)

func TestValidateCaptureScopeNamespaceAllowlist(t *testing.T) {
	_, _ = log.SetupZapLogger(log.GetDefaultLogOpts())

	makeCapture := func(namespace string, target retinav1alpha1.CaptureTarget) *retinav1alpha1.Capture {
		hostPath := scopeTestHostPath
		return &retinav1alpha1.Capture{
			ObjectMeta: metav1.ObjectMeta{
				Name:      scopeTestCaptureName,
				Namespace: namespace,
			},
			Spec: retinav1alpha1.CaptureSpec{
				CaptureConfiguration: retinav1alpha1.CaptureConfiguration{
					CaptureTarget: target,
					CaptureOption: retinav1alpha1.CaptureOption{
						Duration: &metav1.Duration{Duration: time.Minute},
					},
				},
				OutputConfiguration: retinav1alpha1.OutputConfiguration{
					HostPath: &hostPath,
				},
			},
		}
	}

	nodeTarget := retinav1alpha1.CaptureTarget{
		NodeSelector: &metav1.LabelSelector{MatchLabels: map[string]string{scopeTestNodeOSLabel: scopeTestNodeOSLinux}},
	}
	crossNamespaceTarget := retinav1alpha1.CaptureTarget{
		NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{scopeTestTeamLabel: scopeTestTeamValue}},
		PodSelector:       &metav1.LabelSelector{MatchLabels: map[string]string{scopeTestAppLabel: scopeTestAppValue}},
	}
	podTarget := retinav1alpha1.CaptureTarget{
		PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{scopeTestAppLabel: scopeTestAppValue}},
	}

	tests := []struct {
		name        string
		namespace   string
		target      retinav1alpha1.CaptureTarget
		enabled     bool
		allowlist   []string
		wantErrText string
	}{
		{
			name:      "allows node-wide capture from listed namespace",
			namespace: scopeTestAllowedNamespace,
			target:    nodeTarget,
			enabled:   true,
			allowlist: []string{"kube-system", scopeTestAllowedNamespace},
		},
		{
			name:        "rejects node-wide capture from unlisted namespace",
			namespace:   scopeTestDeniedNamespace,
			target:      nodeTarget,
			enabled:     true,
			allowlist:   []string{"kube-system", scopeTestAllowedNamespace},
			wantErrText: scopeTestDeniedNamespaceError,
		},
		{
			name:      "allows cross-namespace capture from listed namespace",
			namespace: scopeTestAllowedNamespace,
			target:    crossNamespaceTarget,
			enabled:   true,
			allowlist: []string{scopeTestAllowedNamespace},
		},
		{
			name:        "rejects cross-namespace capture from unlisted namespace",
			namespace:   scopeTestDeniedNamespace,
			target:      crossNamespaceTarget,
			enabled:     true,
			allowlist:   []string{scopeTestAllowedNamespace},
			wantErrText: scopeTestDeniedNamespaceError,
		},
		{
			name:      "does not restrict pod captures within their namespace",
			namespace: scopeTestDeniedNamespace,
			target:    podTarget,
			enabled:   true,
			allowlist: []string{scopeTestAllowedNamespace},
		},
		{
			name:      "does not apply operator policy to CLI translator",
			namespace: scopeTestDeniedNamespace,
			target:    nodeTarget,
			enabled:   false,
		},
		{
			name:        "empty allowlist rejects scoped captures",
			namespace:   scopeTestDeniedNamespace,
			target:      nodeTarget,
			enabled:     true,
			wantErrText: scopeTestDeniedNamespaceError,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			translator := NewCaptureToPodTranslator(
				fakeclientset.NewSimpleClientset(),
				log.Logger().Named("scope-test"),
				config.CaptureConfig{
					CaptureDebug:                          true,
					CaptureImageVersion:                   "v0.0.1-pre",
					CaptureImageVersionSource:             captureUtils.VersionSourceOperatorImageVersion,
					CaptureHostPathBaseDir:                "/tmp",
					CaptureNodeScopeAllowedNamespaces:     tt.allowlist,
					EnforceCaptureScopeNamespaceAllowlist: tt.enabled,
				},
			)

			err := translator.validateCapture(makeCapture(tt.namespace, tt.target))
			if tt.wantErrText == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErrText)
		})
	}
}
