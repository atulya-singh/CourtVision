package repair

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// CheckARC binds the requested EKS ARN to the Kubernetes API endpoint before
// consulting ARC. It uses the operator's already-installed AWS CLI.
func CheckARC(ctx context.Context, arn, endpoint, zone, zoneID string) error {
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) != 6 || parts[0] != "arn" || parts[2] != "eks" || parts[3] == "" ||
		!strings.HasPrefix(parts[5], "cluster/") || len(parts[5]) == len("cluster/") {
		return fmt.Errorf("an EKS cluster ARN is required for ARC preflight")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	var eks struct {
		Cluster struct {
			ARN      string
			Endpoint string
		}
	}
	if err := awsJSON(ctx, parts[3], &eks, "eks", "describe-cluster", "--name", strings.TrimPrefix(parts[5], "cluster/")); err != nil {
		return fmt.Errorf("verify EKS cluster identity: %w", err)
	}
	if eks.Cluster.ARN != arn || endpoint == "" || strings.TrimRight(eks.Cluster.Endpoint, "/") != strings.TrimRight(endpoint, "/") {
		return fmt.Errorf("EKS cluster ARN does not match the selected Kubernetes endpoint")
	}
	var arc struct {
		ARN            string
		ZonalShifts    *[]json.RawMessage
		Autoshifts     *[]json.RawMessage
		AppliedWeights map[string]float64
	}
	if err := awsJSON(ctx, parts[3], &arc, "arc-zonal-shift", "get-managed-resource", "--resource-identifier", arn); err != nil {
		return fmt.Errorf("ARC status unavailable: %w", err)
	}
	if arc.ARN != arn || arc.ZonalShifts == nil || arc.Autoshifts == nil || len(arc.AppliedWeights) == 0 {
		return fmt.Errorf("ARC status incomplete or belongs to another resource")
	}
	if len(*arc.ZonalShifts) > 0 || len(*arc.Autoshifts) > 0 {
		return fmt.Errorf("repair blocked by active ARC zonal shift")
	}
	_, hasZone := arc.AppliedWeights[zone]
	_, hasZoneID := arc.AppliedWeights[zoneID]
	if !hasZone && (zoneID == "" || !hasZoneID) {
		return fmt.Errorf("ARC status does not cover availability zone %q", zone)
	}
	for name, weight := range arc.AppliedWeights {
		if name == "" || weight != 1 {
			return fmt.Errorf("repair blocked by ARC availability zone weight")
		}
	}
	return nil
}

func awsJSON(ctx context.Context, region string, response any, args ...string) error {
	args = append(args, "--region", region, "--output", "json", "--no-cli-pager", "--no-cli-auto-prompt")
	data, err := exec.CommandContext(ctx, "aws", args...).Output()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("AWS CLI %s %s: %w", args[0], args[1], err)
	}
	return json.Unmarshal(data, response)
}
