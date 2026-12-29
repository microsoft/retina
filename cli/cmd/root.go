// Copyright (c) Microsoft Corporation.
// Licensed under the MIT license.
package cmd

import (
	"encoding/json"
	"os"

	"github.com/microsoft/retina/pkg/client"
	"github.com/microsoft/retina/pkg/log"
	"github.com/spf13/cobra"
)

// NewLogger returns a scoped logger for retina-cli commands.
func NewLogger() *log.ZapLogger {
	return log.Logger().Named("retina-cli")
}

// RetinaClient for customer consume
var RetinaClient *client.Retina

// ClientConfigPath used
var ClientConfigPath = ".retinactl.json"

type Config struct {
	RetinaEndpoint string `json:"retina_endpoint"`
}

var Retina = &cobra.Command{
	Use: "kubectl-retina",
	Short: "A kubectl plugin for Retina",
	Long: "A kubectl plugin for Retina\nRetina is an eBPF distributed networking observability tool for Kubernetes.",
	PersistentPreRun: func(*cobra.Command, []string) {
		var config Config
		file, _ := os.ReadFile(ClientConfigPath)
		_ = json.Unmarshal([]byte(file), &config)
		RetinaClient = client.NewRetinaClient(config.RetinaEndpoint)
	},
}

func init() {
	log.SetupZapLogger(log.GetDefaultLogOpts())
}
