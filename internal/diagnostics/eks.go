// Package diagnostics collects operator-requested node diagnostic bundles.
package diagnostics

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// CollectEKS uses an existing kubectl-ekslogs installation. Each collection
// writes into a private directory so a retry cannot overwrite an older bundle.
func CollectEKS(ctx context.Context, node, contextName, outputDir string, timeout time.Duration, stdout, stderr io.Writer) (string, error) {
	if errs := validation.IsDNS1123Subdomain(node); len(errs) > 0 {
		return "", fmt.Errorf("invalid node name %q: %s", node, errs[0])
	}
	if timeout < time.Second || timeout%time.Second != 0 {
		return "", fmt.Errorf("collection timeout must be a positive whole number of seconds")
	}
	if _, err := exec.LookPath("kubectl"); err != nil {
		return "", fmt.Errorf("kubectl is required: %w", err)
	}
	plugin, err := exec.LookPath("kubectl-ekslogs")
	if err != nil {
		return "", fmt.Errorf("the AWS kubectl-ekslogs plugin must already be installed on PATH: %w", err)
	}
	config, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil {
		return "", fmt.Errorf("load kubeconfig: %w", err)
	}
	if contextName != "" {
		config.CurrentContext = contextName
	}
	if config.Contexts[config.CurrentContext] == nil {
		return "", fmt.Errorf("kubeconfig context %q does not exist", config.CurrentContext)
	}
	if err := clientcmdapi.MinifyConfig(config); err != nil {
		return "", fmt.Errorf("select kubeconfig context: %w", err)
	}
	configDir, err := os.MkdirTemp("", "courtvision-kubeconfig-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(configDir)
	configPath := filepath.Join(configDir, "config")
	if err := clientcmd.WriteToFile(*config, configPath); err != nil {
		return "", fmt.Errorf("write private kubeconfig: %w", err)
	}

	outputDir, err = filepath.Abs(outputDir)
	if err != nil {
		return "", fmt.Errorf("resolve bundle output directory: %w", err)
	}
	bundleDir, err := os.MkdirTemp(outputDir, "courtvision-node-")
	if err != nil {
		return "", fmt.Errorf("create private bundle directory: %w", err)
	}
	defer func() {
		// Remove the directory only if empty, preserving any partial output.
		_ = os.Remove(bundleDir)
	}()
	// Invoke the plugin directly so cancellation reaches its cleanup handler.
	cmd := exec.CommandContext(ctx, plugin, "--timeout",
		fmt.Sprintf("%ds", timeout/time.Second), "--output-dir", bundleDir, node)
	cmd.Env = append(os.Environ(), "KUBECONFIG="+configPath)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return "", fmt.Errorf("collect EKS logs for %s (output directory %s): %w", node, bundleDir, err)
	}
	bundle := filepath.Join(bundleDir, node+"-logs.tar.gz")
	info, err := os.Lstat(bundle)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		return "", fmt.Errorf("ekslogs did not produce a nonempty bundle at %s", bundle)
	}
	return bundle, nil
}
