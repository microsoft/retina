package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/microsoft/retina/operator/config"
)

func TestGetConfig(t *testing.T) {
	c, err := config.GetConfig("./testwith/config.yaml")
	if err != nil {
		t.Fatalf("Expected no error, instead got %+v", err)
	}

	if !c.InstallCRDs ||
		!c.EnableTelemetry ||
		c.LogLevel != "info" ||
		!c.EnableRetinaEndpoint ||
		!c.RemoteContext ||
		!c.EnforceCaptureScopeNamespaceAllowlist ||
		len(c.CaptureNodeScopeAllowedNamespaces) != 2 ||
		c.CaptureNodeScopeAllowedNamespaces[0] != "kube-system" ||
		c.CaptureNodeScopeAllowedNamespaces[1] != "netops" ||
		c.TelemetryInterval != 15*time.Minute {
		t.Errorf("Expeted config should be same as ./testwith/config.yaml; instead got %+v", c)
	}
}

// isolateOperatorNamespace makes operator namespace discovery independent of
// the host: POD_NAMESPACE is empty and the service account file does not exist.
func isolateOperatorNamespace(t *testing.T) {
	t.Helper()
	t.Setenv("POD_NAMESPACE", "")
	config.SetServiceAccountNamespaceFileForTest(t, filepath.Join(t.TempDir(), "missing"))
}

func TestGetConfig_DefaultTelemetryInterval(t *testing.T) {
	isolateOperatorNamespace(t)
	c, err := config.GetConfig("./testwith/config-without-telemetry-interval.yaml")
	if err != nil {
		t.Fatalf("Expected no error, instead got %+v", err)
	}

	if c.TelemetryInterval != config.DefaultTelemetryInterval ||
		!c.EnforceCaptureScopeNamespaceAllowlist ||
		len(c.CaptureNodeScopeAllowedNamespaces) != 0 {
		t.Errorf("Expected default telemetry interval and an enforced empty scope allowlist, instead got %+v", c)
	}
}

func TestGetConfig_SmallTelemetryInterval(t *testing.T) {
	_, err := config.GetConfig("./testwith/config-small-telemetry-interval.yaml")
	if !errors.Is(err, config.ErrorTelemetryIntervalTooSmall) {
		t.Errorf("Expected error %s, instead got %s", config.ErrorTelemetryIntervalTooSmall, err)
	}
}

func TestGetConfig_InvalidHostPathBaseDirChars(t *testing.T) {
	_, err := config.GetConfig("./testwith/config-invalid-hostpath-basedir.yaml")
	if !errors.Is(err, config.ErrCaptureHostPathBaseDirInvalid) {
		t.Errorf("Expected error %s, instead got %s", config.ErrCaptureHostPathBaseDirInvalid, err)
	}
}

func TestGetConfig_InvalidHostPathBaseDirControlChar(t *testing.T) {
	_, err := config.GetConfig("./testwith/config-invalid-hostpath-basedir-control-char.yaml")
	if !errors.Is(err, config.ErrCaptureHostPathBaseDirInvalid) {
		t.Errorf("Expected error %s, instead got %s", config.ErrCaptureHostPathBaseDirInvalid, err)
	}
}

func TestGetConfig_ScopeAllowlist(t *testing.T) {
	const (
		omittedAllowlistConfig = "./testwith/config-without-telemetry-interval.yaml"
		podNS                  = "retina-ns"
	)
	tests := []struct {
		name         string
		file         string
		allowlistEnv string
		podNamespace string
		nsFile       string // contents of the service account namespace file; "" means missing
		want         []string
	}{
		{
			name:         "omitted uses POD_NAMESPACE",
			file:         omittedAllowlistConfig,
			podNamespace: " " + podNS + " ",
			nsFile:       "file-ns",
			want:         []string{podNS},
		},
		{
			name:   "omitted falls back to service account namespace file",
			file:   omittedAllowlistConfig,
			nsFile: " file-ns\n",
			want:   []string{"file-ns"},
		},
		{
			name:         "omitted still defaults with undocumented allowlist env var",
			file:         omittedAllowlistConfig,
			allowlistEnv: "other-namespace",
			podNamespace: podNS,
			want:         []string{podNS},
		},
		{
			name:         "null uses POD_NAMESPACE",
			file:         "./testwith/config-null-scope-allowlist.yaml",
			podNamespace: podNS,
			want:         []string{podNS},
		},
		{
			name: "omitted without namespace source is empty",
			file: omittedAllowlistConfig,
			want: nil,
		},
		{
			name:         "explicit list is kept",
			file:         "./testwith/config.yaml",
			podNamespace: podNS,
			want:         []string{"kube-system", "netops"},
		},
		{
			name:         "explicit empty list is kept",
			file:         "./testwith/config-empty-scope-allowlist.yaml",
			podNamespace: podNS,
			want:         nil,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("CAPTURENODESCOPEALLOWEDNAMESPACES", tt.allowlistEnv)
			t.Setenv("POD_NAMESPACE", tt.podNamespace)
			nsPath := filepath.Join(t.TempDir(), "namespace")
			if tt.nsFile != "" {
				if err := os.WriteFile(nsPath, []byte(tt.nsFile), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			config.SetServiceAccountNamespaceFileForTest(t, nsPath)

			c, err := config.GetConfig(tt.file)
			if err != nil {
				t.Fatalf("Expected no error, instead got %+v", err)
			}
			if !c.EnforceCaptureScopeNamespaceAllowlist {
				t.Errorf("Expected scope allowlist enforcement to be enabled")
			}
			if !slices.Equal(c.CaptureNodeScopeAllowedNamespaces, tt.want) {
				t.Errorf("Expected scope allowlist %v, instead got %v", tt.want, c.CaptureNodeScopeAllowedNamespaces)
			}
		})
	}
}
