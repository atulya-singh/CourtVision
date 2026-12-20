package main

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/atulya-singh/CourtVision/internal/diagnostics"
	"github.com/spf13/cobra"
)

func diagnoseCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "diagnose",
		Short: "Collect Kubernetes diagnostics",
	}
	var contextName, outputDir string
	var timeout time.Duration
	nodeCmd := &cobra.Command{
		Use:     "node NAME",
		Short:   "Collect an EKS node log bundle without SSH",
		Long:    "Collect an EKS node log bundle using kubectl and the installed AWS kubectl-ekslogs plugin.",
		Args:    cobra.ExactArgs(1),
		Example: "  courtvision diagnose node ip-10-0-1-42.ec2.internal --context my-eks-cluster",
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			bundle, err := diagnostics.CollectEKS(ctx, args[0], contextName, outputDir, timeout, cmd.OutOrStdout(), cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(cmd.OutOrStdout(), bundle)
			return err
		},
	}
	nodeCmd.Flags().StringVar(&contextName, "context", "", "Kubeconfig context (defaults to the current context)")
	nodeCmd.Flags().StringVarP(&outputDir, "output-dir", "o", ".", "Existing directory in which to store the bundle")
	nodeCmd.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "Node log collection timeout")
	cmd.AddCommand(nodeCmd)
	return cmd
}
