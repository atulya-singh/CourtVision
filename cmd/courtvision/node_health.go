package main

import (
	"encoding/json"
	"os"
	"os/signal"
	"syscall"

	"github.com/atulya-singh/CourtVision/internal/metrics"
	"github.com/atulya-singh/CourtVision/internal/nodehealth"
	"github.com/spf13/cobra"
)

func nodeHealthCmd() *cobra.Command {
	var contextName string
	var watch bool
	cmd := &cobra.Command{
		Use:   "node-health",
		Short: "Report Kubernetes node conditions and dry-run repair eligibility as JSON",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			client, cluster, err := metrics.NewCoreClient(contextName)
			if err != nil {
				return err
			}
			encoder := json.NewEncoder(cmd.OutOrStdout())
			return nodehealth.Run(ctx, client, cluster, !watch, func(report nodehealth.Report) error {
				return encoder.Encode(report)
			})
		},
	}
	cmd.Flags().StringVar(&contextName, "context", "", "Kubeconfig context (defaults to the current context)")
	cmd.Flags().BoolVar(&watch, "watch", false, "Stream changed reports as newline-delimited JSON")
	return cmd
}
