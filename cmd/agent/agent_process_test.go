package agent

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProcessIdentityChecksHostCgroupMembership(t *testing.T) {
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	pidDir := filepath.Join(proc, "120")
	cgroup := filepath.Join(root, "cgroup")
	container := filepath.Join(cgroup, "container")
	for _, dir := range []string{pidDir, container} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	fields := make([]string, 20)
	for i := range fields {
		fields[i] = "0"
	}
	fields[0], fields[19] = "S", "98765"
	for path, value := range map[string]string{
		filepath.Join(pidDir, "stat"):            "120 (VLLM::EngineCore) " + strings.Join(fields, " ") + "\n",
		filepath.Join(pidDir, "cgroup"):          "0::/relative/to/reader\n",
		filepath.Join(cgroup, "cgroup.procs"):    "",
		filepath.Join(container, "cgroup.procs"): "120\n",
	} {
		if err := os.WriteFile(path, []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if identity, err := processIdentityAt(proc, 120, cgroup, true); err != nil || !strings.HasPrefix(identity, "98765") {
		t.Fatalf("identity %q: %v", identity, err)
	}
	if err := os.WriteFile(filepath.Join(container, "cgroup.procs"), []byte("121\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := processIdentityAt(proc, 120, cgroup, true); err == nil {
		t.Fatal("expected a failure when the PID leaves the target cgroup")
	}
}
