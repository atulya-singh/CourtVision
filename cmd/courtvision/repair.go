package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/atulya-singh/CourtVision/internal/metrics"
	"github.com/atulya-singh/CourtVision/internal/repair"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

func repairCmd() *cobra.Command {
	var contextName, pool, arn string
	var reserve bool
	cmd := &cobra.Command{Use: "repair", Short: "Check or reserve a node repair"}
	cmd.PersistentFlags().StringVar(&contextName, "context", "", "Kubeconfig context (defaults to the current context)")
	cmd.PersistentFlags().StringVar(&pool, "pool", "", "Explicit self-managed Karpenter NodePool")
	preflight := &cobra.Command{
		Use:   "preflight NODE",
		Short: "Check node identity, repair policy, pool capacity, and ARC status",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if errs := validation.IsDNS1123Subdomain(args[0]); len(errs) != 0 {
				return fmt.Errorf("invalid node name: %s", errs[0])
			}
			if errs := validation.IsValidLabelValue(pool); pool == "" || len(errs) != 0 {
				return fmt.Errorf("a valid --pool is required")
			}
			config, _, err := metrics.Kubeconfig(contextName)
			if err != nil {
				return err
			}
			core, err := kubernetes.NewForConfig(config)
			if err != nil {
				return err
			}
			infra, err := dynamic.NewForConfig(config)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			target, err := repair.Check(ctx, core, infra, args[0], pool, func(ctx context.Context, zone, zoneID string) error {
				return repair.CheckARC(ctx, arn, config.Host, zone, zoneID)
			})
			if err != nil {
				return err
			}
			encoder := json.NewEncoder(cmd.OutOrStdout())
			if !reserve {
				return encoder.Encode(target)
			}
			reservation, err := repair.Reserve(ctx, core, target)
			if err != nil {
				return err
			}
			return encoder.Encode(reservation)
		},
	}
	preflight.Flags().StringVar(&arn, "eks-arn", "", "ARC-managed EKS cluster ARN")
	preflight.Flags().BoolVar(&reserve, "reserve", false, "Persist a repair reservation in kube-system")
	if err := preflight.MarkFlagRequired("eks-arn"); err != nil {
		panic(err)
	}
	release := &cobra.Command{
		Use:   "release NODE-UID",
		Short: "Release a matching reservation before execution",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if pool == "" {
				return fmt.Errorf("--pool is required")
			}
			core, _, err := metrics.NewCoreClient(contextName)
			if err != nil {
				return err
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 30*time.Second)
			defer cancel()
			return repair.Release(ctx, core, pool, types.UID(args[0]))
		},
	}
	cmd.AddCommand(preflight, release)
	return cmd
}
