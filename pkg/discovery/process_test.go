package discovery

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFindEngineCore(t *testing.T) {
	const uid = "3a9ced52-a13f-2048-b914-cda69d0ebfb9"
	for _, tc := range []struct {
		name, membership string
	}{
		{"systemd", "/kubepods.slice/kubepods-burstable.slice/kubepods-burstable-pod3a9ced52_a13f_2048_b914_cda69d0ebfb9.slice/cri-container.scope"},
		{"cgroupfs", "/kubepods/burstable/pod3a9ced52-a13f-2048-b914-cda69d0ebfb9/container"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			proc := filepath.Join(root, "proc")
			cgroup := filepath.Join(root, "cgroup")
			writeCgroup(t, cgroup, tc.membership, "120\n121\n")
			writeCgroup(t, cgroup, "/kubepods/burstable/podother/container", "122\n")
			writeProc(t, proc, "120", "VLLM::EngineCore\x00", "VLLM::EngineCor\n")
			writeProc(t, proc, "121", "python3\x00", "python3\n")
			writeProc(t, proc, "122", "VLLM::EngineCore\x00", "VLLM::EngineCor\n")
			target, err := FindEngineCore(proc, cgroup, uid)
			if err != nil {
				t.Fatal(err)
			}
			if target.PID != 120 || target.Cgroup != filepath.Join(cgroup, strings.TrimPrefix(filepath.Dir(tc.membership), "/")) {
				t.Fatalf("unexpected target: %+v", target)
			}
		})
	}
}

func TestFindEngineCoreMissingAndAmbiguous(t *testing.T) {
	const uid = "3a9ced52-a13f-2048-b914-cda69d0ebfb9"
	root := t.TempDir()
	proc := filepath.Join(root, "proc")
	cgroup := filepath.Join(root, "cgroup")
	if _, err := FindEngineCore(proc, cgroup, uid); err == nil {
		t.Fatal("expected read error")
	}
	if err := os.Mkdir(cgroup, 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := FindEngineCore(proc, cgroup, uid); !errors.Is(err, ErrEngineCoreNotFound) {
		t.Fatalf("expected not found, got %v", err)
	}
	membership := "/kubepods/pod" + uid + "/container"
	writeCgroup(t, cgroup, membership, "120\n121\n")
	writeProc(t, proc, "120", "VLLM::EngineCore\x00", "VLLM::EngineCor\n")
	writeProc(t, proc, "121", "VLLM::EngineCore\x00", "VLLM::EngineCor\n")
	if _, err := FindEngineCore(proc, cgroup, uid); err == nil || !strings.Contains(err.Error(), "multiple") {
		t.Fatalf("expected ambiguity, got %v", err)
	}
}

func writeProc(t *testing.T, proc, pid, cmdline, comm string) {
	t.Helper()
	dir := filepath.Join(proc, pid)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{"cmdline": cmdline, "comm": comm} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(value), 0600); err != nil {
			t.Fatal(err)
		}
	}
}

func writeCgroup(t *testing.T, root, relative, pids string) {
	t.Helper()
	dir := filepath.Join(root, strings.TrimPrefix(relative, "/"))
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup.procs"), []byte(pids), 0600); err != nil {
		t.Fatal(err)
	}
}
