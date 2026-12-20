package diagnostics

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCollectEKS(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses POSIX executable fixtures")
	}
	root := t.TempDir()
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	config := filepath.Join(root, "source-config")
	t.Setenv("KUBECONFIG", config)
	t.Setenv("TEST_CONFIG_PATH", filepath.Join(root, "used-config"))
	writeFixture(t, config, 0600, `apiVersion: v1
kind: Config
current-context: first
clusters:
- name: first
  cluster:
    server: https://first.example.com
- name: second
  cluster:
    server: https://second.example.com
contexts:
- name: first
  context:
    cluster: first
- name: second
  context:
    cluster: second
`)
	writeFixture(t, filepath.Join(root, "kubectl"), 0700, "#!/bin/sh\nexit 1\n")
	writeFixture(t, filepath.Join(root, "kubectl-ekslogs"), 0700, `#!/bin/sh
set -eu
test "$1" = --timeout
test "$2" = 120s
test "$3" = --output-dir
test "$5" = worker.example.com
test "$(grep '^current-context:' "$KUBECONFIG")" = 'current-context: second'
grep -q 'second.example.com' "$KUBECONFIG"
if grep -q 'first.example.com' "$KUBECONFIG"; then exit 1; fi
printf '%s' "$KUBECONFIG" > "$TEST_CONFIG_PATH"
if [ "${TEST_EMPTY_BUNDLE:-}" != 1 ]; then
    printf 'test bundle' > "$4/$5-logs.tar.gz"
fi
`)
	if _, err := CollectEKS(context.Background(), "worker.example.com", "missing", root, 2*time.Minute, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("expected missing context error, got %v", err)
	}
	bundle, err := CollectEKS(context.Background(), "worker.example.com", "second", root, 2*time.Minute, io.Discard, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(bundle)
	if err != nil || string(data) != "test bundle" {
		t.Fatalf("bundle contents = %q, error = %v", data, err)
	}
	info, err := os.Stat(filepath.Dir(bundle))
	if err != nil || info.Mode().Perm() != 0700 {
		t.Fatalf("bundle directory should have mode 0700, got %v, error = %v", info, err)
	}
	usedConfig, err := os.ReadFile(os.Getenv("TEST_CONFIG_PATH"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(string(usedConfig)); !os.IsNotExist(err) {
		t.Fatalf("temporary kubeconfig still exists or could not be checked: %v", err)
	}
	t.Setenv("TEST_EMPTY_BUNDLE", "1")
	_, err = CollectEKS(context.Background(), "worker.example.com", "second", root, 2*time.Minute, io.Discard, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "did not produce a nonempty bundle") {
		t.Fatalf("expected missing bundle error, got %v", err)
	}
}

func TestCollectEKSRejectsInvalidInput(t *testing.T) {
	for _, tc := range []struct {
		node    string
		timeout time.Duration
		want    string
	}{
		{"--s3", time.Minute, "invalid node name"},
		{"worker", time.Millisecond, "collection timeout"},
	} {
		_, err := CollectEKS(context.Background(), tc.node, "", t.TempDir(), tc.timeout, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("got %v, want %q", err, tc.want)
		}
	}
}

func writeFixture(t *testing.T, path string, mode os.FileMode, contents string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(contents), mode); err != nil {
		t.Fatal(err)
	}
}
