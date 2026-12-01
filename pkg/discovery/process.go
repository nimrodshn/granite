package discovery

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// ProcessTarget identifies the host process measured by eBPF and its Pod
// cgroup, whose CPU weight can be changed relative to other Pods.
type ProcessTarget struct {
	PID    uint32
	Cgroup string
}

var ErrEngineCoreNotFound = errors.New("EngineCore process not found")

// FindEngineCore locates one vLLM EngineCore in a Kubernetes Pod. procRoot and
// cgroup.procs must expose host PIDs. Both cgroupfs and systemd Pod UID spellings
// are accepted. Reading /proc/PID/cgroup is insufficient because its path is
// relative to the reader's cgroup namespace.
// Ambiguous matches fail so a node agent cannot select an arbitrary process.
func FindEngineCore(procRoot, cgroupRoot, podUID string) (ProcessTarget, error) {
	if podUID == "" {
		return ProcessTarget{}, fmt.Errorf("Pod UID is required")
	}
	var found ProcessTarget
	err := filepath.WalkDir(cgroupRoot, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path == cgroupRoot {
				return walkErr
			}
			return nil
		}
		podCgroup := podPath(path, cgroupRoot, podUID)
		if !entry.IsDir() || podCgroup == "" {
			return nil // A cgroup may disappear while the tree is scanned.
		}
		procs, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if err != nil {
			return nil
		}
		for _, raw := range strings.Fields(string(procs)) {
			pid, err := strconv.ParseUint(raw, 10, 32)
			if err != nil || pid == 0 || !isEngineCore(filepath.Join(procRoot, raw)) {
				continue
			}
			if found.PID != 0 {
				return fmt.Errorf("multiple EngineCore processes found for Pod UID %s", podUID)
			}
			found = ProcessTarget{PID: uint32(pid), Cgroup: podCgroup}
		}
		return nil
	})
	if err != nil {
		return ProcessTarget{}, fmt.Errorf("scan host cgroups: %w", err)
	}
	if found.PID == 0 {
		return ProcessTarget{}, fmt.Errorf("%w for Pod UID %s", ErrEngineCoreNotFound, podUID)
	}
	return found, nil
}

func podPath(path, root, uid string) string {
	variants := []string{uid, strings.ReplaceAll(uid, "-", "_")}
	relative, err := filepath.Rel(root, path)
	if err != nil || relative == "." || strings.HasPrefix(relative, "..") {
		return ""
	}
	current := root
	for _, segment := range strings.Split(relative, string(filepath.Separator)) {
		current = filepath.Join(current, segment)
		for _, variant := range variants {
			marker := "pod" + variant
			if segment == marker || strings.HasPrefix(segment, marker+".") || strings.HasSuffix(segment, "-"+marker+".slice") {
				return current
			}
		}
	}
	return ""
}

func isEngineCore(procDir string) bool {
	if raw, err := os.ReadFile(filepath.Join(procDir, "cmdline")); err == nil {
		first := string(bytes.SplitN(raw, []byte{0}, 2)[0])
		if first == "VLLM::EngineCore" {
			return true
		}
	}
	if raw, err := os.ReadFile(filepath.Join(procDir, "comm")); err == nil {
		return strings.TrimSpace(string(raw)) == "VLLM::EngineCor"
	}
	return false
}
