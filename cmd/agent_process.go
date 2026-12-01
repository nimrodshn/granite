package cmd

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

const (
	procRoot   = "/proc"
	cgroupRoot = "/sys/fs/cgroup"
	// /proc/PID/stat field 22, relative to field 3 after the command name.
	processStartTimeIndex = 19
)

func processIdentity(pid uint32, cgroup string, enforce bool) (string, error) {
	return processIdentityAt(procRoot, pid, cgroup, enforce)
}

func processIdentityAt(hostProc string, pid uint32, cgroup string, enforce bool) (string, error) {
	root := filepath.Join(hostProc, strconv.FormatUint(uint64(pid), 10))
	b, err := os.ReadFile(root + "/stat")
	if err != nil {
		return "", err
	}
	// comm can contain whitespace and parentheses; fields after its last ')' start at field 3.
	end := strings.LastIndexByte(string(b), ')')
	if end < 0 {
		return "", fmt.Errorf("invalid process stat")
	}
	fields := strings.Fields(string(b[end+1:]))
	if len(fields) <= processStartTimeIndex {
		return "", fmt.Errorf("incomplete process stat")
	}
	membership, err := os.ReadFile(root + "/cgroup")
	if err != nil {
		return "", err
	}
	if enforce {
		if filepath.Clean(cgroup) == cgroupRoot {
			return "", fmt.Errorf("cannot enforce on root cgroup")
		}
		found, err := processInCgroupTree(cgroup, pid)
		if err != nil {
			return "", err
		}
		if !found {
			return "", fmt.Errorf("target PID %d is not in cgroup subtree %s", pid, cgroup)
		}
	}
	return fields[processStartTimeIndex] + string(membership), nil
}

func processInCgroupTree(root string, pid uint32) (bool, error) {
	want := strconv.FormatUint(uint64(pid), 10)
	found := false
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path == root {
				return walkErr
			}
			return nil
		}
		if !entry.IsDir() {
			return nil
		}
		procs, err := os.ReadFile(filepath.Join(path, "cgroup.procs"))
		if err != nil {
			if path == root {
				return err
			}
			return nil
		}
		for _, entry := range strings.Fields(string(procs)) {
			if entry == want {
				found = true
				return filepath.SkipAll
			}
		}
		return nil
	})
	return found, err
}
