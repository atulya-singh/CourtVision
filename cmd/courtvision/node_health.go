package main

import (
	"encoding/json"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/atulya-singh/CourtVision/internal/metrics"
	"github.com/atulya-singh/CourtVision/internal/nodehealth"
	"github.com/spf13/cobra"
)

func nodeHealthCmd() *cobra.Command {
	var contextName string
	var watch, timeline bool
	cmd := &cobra.Command{
		Use:   "node-health",
		Short: "Report Kubernetes node conditions and dry-run repair eligibility as JSON",
		Long:  "Report Kubernetes node conditions and dry-run repair eligibility. Timeline mode streams observed incident changes for the lifetime of the command.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			client, cluster, err := metrics.NewCoreClient(contextName)
			if err != nil {
				return err
			}
			encoder := json.NewEncoder(cmd.OutOrStdout())
			var incidents nodehealth.Timeline
			return nodehealth.Run(ctx, client, cluster, !watch && !timeline, func(report nodehealth.Report) error {
				if !timeline {
					return encoder.Encode(report)
				}
				for _, event := range incidents.Observe(report, time.Now().UTC()) {
					if err := encoder.Encode(event); err != nil {
						return err
					}
				}
				return nil
			})
		},
	}
	cmd.Flags().StringVar(&contextName, "context", "", "Kubeconfig context (defaults to the current context)")
	cmd.Flags().BoolVar(&watch, "watch", false, "Stream changed reports as newline-delimited JSON")
	cmd.Flags().BoolVar(&timeline, "timeline", false, "Watch and stream incident transitions as newline-delimited JSON")
	cmd.MarkFlagsMutuallyExclusive("watch", "timeline")
	return cmd
}
