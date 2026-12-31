package config

import (
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/microsoft/retina/pkg/capture"
	"github.com/microsoft/retina/pkg/config"
	"github.com/spf13/viper"
)

const MinTelemetryInterval time.Duration = 2 * time.Minute

var (
	DefaultTelemetryInterval         = 5 * time.Minute
	ErrorTelemetryIntervalTooSmall   = fmt.Errorf("telemetryInterval smaller than %v is not allowed", MinTelemetryInterval)
	ErrCaptureHostPathBaseDirInvalid = errors.New("captureHostPathBaseDir must be an absolute path free of NTFS-reserved characters, control characters, and cmd.exe operators")

	// Overridable in tests.
	podNamespaceEnvVar          = "POD_NAMESPACE"
	serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"
)

const captureNodeScopeAllowedNamespacesKey = "captureNodeScopeAllowedNamespaces"

type OperatorConfig struct {
	config.CaptureConfig `mapstructure:",squash"`

	InstallCRDs     bool   `yaml:"installCRDs"`
	EnableTelemetry bool   `yaml:"enableTelemetry"`
	LogLevel        string `yaml:"logLevel"`
	// EnableRetinaEndpoint indicates whether to enable RetinaEndpoint
	EnableRetinaEndpoint bool          `yaml:"enableRetinaEndpoint"`
	RemoteContext        bool          `yaml:"remoteContext"`
	TelemetryInterval    time.Duration `yaml:"telemetryInterval"`
}

func GetConfig(cfgFileName string) (*OperatorConfig, error) {
	viper.SetConfigType("yaml")
	viper.SetConfigFile(cfgFileName)
	err := viper.ReadInConfig()
	if err != nil {
		return nil, fmt.Errorf("error reading config file: %w", err)
	}

	viper.AutomaticEnv()

	var cfg OperatorConfig
	viper.SetDefault("EnableRetinaEndpoint", true)
	err = viper.Unmarshal(&cfg)
	if err != nil {
		return nil, fmt.Errorf("error unmarshalling config: %w", err)
	}
	cfg.EnforceCaptureScopeNamespaceAllowlist = true

	// If omitted, default the scoped-Capture allowlist to the operator's own
	// namespace. An explicit list, including an explicit [], is kept as written.
	if !viper.InConfig(captureNodeScopeAllowedNamespacesKey) || !viper.IsSet(captureNodeScopeAllowedNamespacesKey) {
		if ns := operatorNamespace(); ns != "" {
			log.Printf("%s is not set, defaulting to the operator namespace %q", captureNodeScopeAllowedNamespacesKey, ns)
			cfg.CaptureNodeScopeAllowedNamespaces = []string{ns}
		} else {
			log.Printf("WARNING: %s is not set and the operator namespace could not be determined; "+
				"node-wide and cross-namespace Captures will be rejected until %s is set",
				captureNodeScopeAllowedNamespacesKey, captureNodeScopeAllowedNamespacesKey)
		}
	}

	// If unset, default telemetry interval to 5 minutes.
	if cfg.TelemetryInterval == 0 {
		log.Printf("telemetryInterval is not set, defaulting to %v", DefaultTelemetryInterval)
		cfg.TelemetryInterval = DefaultTelemetryInterval
	} else if cfg.TelemetryInterval < MinTelemetryInterval {
		return nil, ErrorTelemetryIntervalTooSmall
	}

	// If unset, default the HostPath base directory so that Capture CRs cannot
	// place artifacts arbitrarily on the node filesystem. The CR's HostPath is
	// always joined under this directory.
	if cfg.CaptureHostPathBaseDir == "" {
		log.Printf("captureHostPathBaseDir is not set, defaulting to %s", capture.DefaultHostPathBaseDir)
		cfg.CaptureHostPathBaseDir = capture.DefaultHostPathBaseDir
	}
	cleanedBaseDir, err := capture.ValidateHostPathBaseDir(cfg.CaptureHostPathBaseDir)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCaptureHostPathBaseDirInvalid, err)
	}
	cfg.CaptureHostPathBaseDir = cleanedBaseDir

	return &cfg, nil
}

// operatorNamespace returns the namespace the operator runs in, from the
// POD_NAMESPACE env var or the Pod's service account namespace file, or "" if
// neither is available.
func operatorNamespace() string {
	if ns := strings.TrimSpace(os.Getenv(podNamespaceEnvVar)); ns != "" {
		return ns
	}
	data, err := os.ReadFile(serviceAccountNamespaceFile)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
