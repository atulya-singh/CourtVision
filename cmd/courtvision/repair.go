package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"syscall"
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
	var contextName, pool, arn, executeARN string
	var reserve, exclusivePool, wait bool
	cmd := &cobra.Command{Use: "repair", Short: "Check, reserve, or execute a node repair"}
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
		Short: "Release a matching unused or completed reservation",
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
	execute := &cobra.Command{
		Use:   "execute NODE-UID",
		Short: "Run a checkpointed Karpenter repair for a reserved node",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if !exclusivePool || pool == "" || contextName == "" {
				return fmt.Errorf("execution requires --context, --pool, and --confirm-exclusive-repair")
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
			ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
			defer cancel()
			encoder := json.NewEncoder(cmd.OutOrStdout())
			for {
				stepCtx, finishStep := context.WithTimeout(ctx, time.Minute)
				progress, err := repair.Step(stepCtx, core, infra, pool, types.UID(args[0]), func(ctx context.Context, zone, zoneID string) error {
					return repair.CheckARC(ctx, executeARN, config.Host, zone, zoneID)
				})
				finishStep()
				if err != nil {
					return err
				}
				if err := encoder.Encode(progress); err != nil {
					return err
				}
				if !wait || progress.Complete() {
					return nil
				}
				timer := time.NewTimer(10 * time.Second)
				select {
				case <-ctx.Done():
					timer.Stop()
					return ctx.Err()
				case <-timer.C:
				}
			}
		},
	}
	execute.Flags().StringVar(&executeARN, "eks-arn", "", "ARC-managed EKS cluster ARN")
	execute.Flags().BoolVar(&exclusivePool, "confirm-exclusive-repair", false, "Confirm competing node repair is disabled for this dedicated pool")
	execute.Flags().BoolVar(&wait, "wait", false, "Continue advancing checkpoints for up to 30 minutes")
	if err := execute.MarkFlagRequired("eks-arn"); err != nil {
		panic(err)
	}
	cmd.AddCommand(preflight, release, execute)
	return cmd
}
