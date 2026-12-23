package diagnostics

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

var (
	bucketName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)
	regionName = regexp.MustCompile(`^[a-z]{2}(?:-[a-z0-9]+)+-[0-9]+$`)
	accountID  = regexp.MustCompile(`^[0-9]{12}$`)
)

// ArchiveEKS uploads an existing local bundle to an explicitly selected S3
// bucket. The local copy remains available if the upload fails.
func ArchiveEKS(ctx context.Context, bundle, bucket, owner, region string) (string, error) {
	if !bucketName.MatchString(bucket) || !accountID.MatchString(owner) {
		return "", fmt.Errorf("a general-purpose S3 bucket name and its 12-digit AWS account ID are required")
	}
	if !regionName.MatchString(region) {
		return "", fmt.Errorf("the bucket's AWS region is required")
	}
	endpoint := "https://s3." + region + ".amazonaws.com"
	if strings.HasPrefix(region, "cn-") {
		endpoint += ".cn"
	}
	path, err := filepath.Abs(bundle)
	if err != nil {
		return "", fmt.Errorf("resolve bundle path: %w", err)
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", fmt.Errorf("read bundle: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 || !strings.HasSuffix(path, ".tar.gz") {
		return "", fmt.Errorf("archive requires a nonempty regular .tar.gz file")
	}
	aws, err := exec.LookPath("aws")
	if err != nil {
		return "", fmt.Errorf("the AWS CLI must already be installed: %w", err)
	}
	checkCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, err := archiveAWS(checkCtx, aws, "get-public-access-block", bucket, owner, region, endpoint)
	if err != nil {
		return "", err
	}
	var result struct {
		PublicAccessBlockConfiguration struct {
			BlockPublicAcls, IgnorePublicAcls, BlockPublicPolicy, RestrictPublicBuckets bool
		}
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return "", fmt.Errorf("invalid S3 public access block response: %w", err)
	}
	block := result.PublicAccessBlockConfiguration
	if !block.BlockPublicAcls || !block.IgnorePublicAcls || !block.BlockPublicPolicy || !block.RestrictPublicBuckets {
		return "", fmt.Errorf("S3 bucket %q must have all four bucket-level public access blocks enabled", bucket)
	}
	key := "courtvision/diagnostics/" + rand.Text() + ".tar.gz"
	location := "s3://" + bucket + "/" + key
	uploadCtx, stopUpload := context.WithTimeout(ctx, 10*time.Minute)
	defer stopUpload()
	if _, err := archiveAWS(uploadCtx, aws, "put-object", bucket, owner, region, endpoint, "--body", path,
		"--key", key, "--if-none-match", "*", "--content-type", "application/gzip"); err != nil {
		return "", fmt.Errorf("archive upload did not confirm success for %s; local bundle retained: %w", location, err)
	}
	return location, nil
}

func archiveAWS(ctx context.Context, aws, action, bucket, owner, region, endpoint string, options ...string) ([]byte, error) {
	args := append([]string{"s3api", action, "--bucket", bucket, "--expected-bucket-owner", owner,
		"--region", region, "--endpoint-url", endpoint, "--output", "json", "--no-cli-pager", "--no-cli-auto-prompt"}, options...)
	cmd := exec.CommandContext(ctx, aws, args...)
	cmd.Env = append(os.Environ(), "AWS_IGNORE_CONFIGURED_ENDPOINT_URLS=true")
	cmd.WaitDelay = 5 * time.Second
	output, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, fmt.Errorf("AWS CLI %s failed: %w", action, err)
	}
	return output, nil
}
