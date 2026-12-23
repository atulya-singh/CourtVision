package diagnostics

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestArchiveEKS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX executable fixtures")
	}
	root := t.TempDir()
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	bundle := filepath.Join(root, "node-logs.tar.gz")
	writeFixture(t, bundle, 0600, "fixture bundle")
	t.Setenv("TEST_UPLOAD", filepath.Join(root, "upload"))
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
	writeFixture(t, filepath.Join(root, "aws"), 0700, `#!/bin/sh
set -eu
test "$AWS_IGNORE_CONFIGURED_ENDPOINT_URLS" = true
test "$1" = s3api
test "$3" = --bucket
test "$4" = private-test-bucket
test "$5" = --expected-bucket-owner
test "$6" = 123456789012
test "$7" = --region
test "$8" = us-east-1
test "$9" = --endpoint-url
test "${10}" = https://s3.us-east-1.amazonaws.com
case "$2" in
  get-public-access-block)
    printf '%s' "$TEST_BLOCK"
    ;;
  put-object)
    printf '%s\n' "$@" > "$TEST_UPLOAD"
    test "${TEST_UPLOAD_FAILURE:-}" != true
    ;;
  *) exit 1 ;;
esac
`)
	ctx := context.Background()
	const owner = "123456789012"
	const bucket = "private-test-bucket"
	t.Setenv("TEST_BLOCK", `{"PublicAccessBlockConfiguration":{"BlockPublicAcls":true,"IgnorePublicAcls":true,"BlockPublicPolicy":true}}`)
	if _, err := ArchiveEKS(ctx, bundle, bucket, owner, "us-east-1"); err == nil {
		t.Fatal("expected missing public access control to block upload")
	}
	if _, err := os.Stat(os.Getenv("TEST_UPLOAD")); !os.IsNotExist(err) {
		t.Fatalf("upload should have been skipped: %v", err)
	}
	t.Setenv("TEST_BLOCK", `{"PublicAccessBlockConfiguration":{"BlockPublicAcls":true,"IgnorePublicAcls":true,"BlockPublicPolicy":true,"RestrictPublicBuckets":true}}`)
	location, err := ArchiveEKS(ctx, bundle, bucket, owner, "us-east-1")
	if err != nil || !strings.HasPrefix(location, "s3://private-test-bucket/courtvision/diagnostics/") {
		t.Fatalf("unexpected archive result %q: %v", location, err)
	}
	called, err := os.ReadFile(os.Getenv("TEST_UPLOAD"))
	if err != nil || !strings.Contains(string(called), "--if-none-match\n*\n") || !strings.Contains(string(called), "--body\n"+bundle+"\n") {
		t.Fatalf("unexpected upload arguments %q: %v", called, err)
	}
	t.Setenv("TEST_UPLOAD_FAILURE", "true")
	if _, err := ArchiveEKS(ctx, bundle, bucket, owner, "us-east-1"); err == nil || !strings.Contains(err.Error(), "local bundle retained") {
		t.Fatalf("expected archive failure, got %v", err)
	}
	if _, err := os.Stat(bundle); err != nil {
		t.Fatalf("local bundle should be retained: %v", err)
	}
}
