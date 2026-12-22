package repair

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCheckARCFailsClosed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses a POSIX executable fixture")
	}
	dir := t.TempDir()
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const arn = "arn:aws:eks:us-east-1:123456789012:cluster/test"
	script := `#!/bin/sh
set -eu
case "$1" in
eks) printf '%s' '{"cluster":{"arn":"arn:aws:eks:us-east-1:123456789012:cluster/test","endpoint":"https://test.example.com"}}' ;;
arc-zonal-shift) printf '%s' "$TEST_ARC" ;;
*) exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(dir, "aws"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, endpoint, response, blocker string
	}{
		{"clear", "https://test.example.com", `"zonalShifts":[],"autoshifts":[],"appliedWeights":{"us-east-1a":1}`, ""},
		{"wrong cluster", "https://other.example.com", "", "does not match"},
		{"active", "https://test.example.com", `"zonalShifts":[{}],"autoshifts":[],"appliedWeights":{"us-east-1a":1}`, "active ARC"},
		{"missing zone", "https://test.example.com", `"zonalShifts":[],"autoshifts":[],"appliedWeights":{"us-east-1b":1}`, "does not cover"},
		{"incomplete", "https://test.example.com", `"autoshifts":[],"appliedWeights":{"us-east-1a":1}`, "incomplete"},
		{"shifted weight", "https://test.example.com", `"zonalShifts":[],"autoshifts":[],"appliedWeights":{"us-east-1a":0}`, "zone weight"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_ARC", `{"arn":"`+arn+`",`+tc.response+`}`)
			err := CheckARC(context.Background(), arn, tc.endpoint, "us-east-1a", "")
			if tc.blocker == "" && err != nil || tc.blocker != "" && (err == nil || !strings.Contains(err.Error(), tc.blocker)) {
				t.Fatalf("CheckARC = %v, want blocker %q", err, tc.blocker)
			}
		})
	}
}
