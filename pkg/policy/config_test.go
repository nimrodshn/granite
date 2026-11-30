package policy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writePolicyConfig(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadPolicyOverlaysDefaults(t *testing.T) {
	path := writePolicyConfig(t, `ttft_slo: 15ms
min_runnable_delay: 10us
max_gpu_utilization: 1
trial: 45s
cooldown: 2m
min_improvement: 0.1
max_throughput_regression: 0.08
`)
	cfg, err := LoadPolicy(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TTFTSLO != .015 || cfg.MinDelay != .00001 || cfg.MaxGPU != 1 ||
		cfg.Trial != 45*time.Second || cfg.Cooldown != 2*time.Minute ||
		cfg.MinImprovement != .1 || cfg.MaxThroughputRegression != .08 {
		t.Fatalf("wrong YAML overrides: %+v", cfg)
	}
	if cfg.ITLSLO != DefaultPolicy.ITLSLO || cfg.MinSamples != DefaultPolicy.MinSamples ||
		cfg.Consecutive != DefaultPolicy.Consecutive {
		t.Fatalf("omitted fields lost their defaults: %+v", cfg)
	}
	defaults, err := LoadPolicy("")
	if err != nil || defaults != DefaultPolicy {
		t.Fatalf("no config should use defaults: %+v, %v", defaults, err)
	}
}

func TestLoadPolicyRejectsInvalidYAML(t *testing.T) {
	for name, tc := range map[string]struct{ body, want string }{
		"unknown key":      {"not_a_policy_field: 1\n", "not_a_policy_field"},
		"duplicate key":    {"ttft_slo: 10ms\nttft_slo: 20ms\n", "already set"},
		"invalid duration": {"ttft_slo: 15\n", "ttft_slo"},
		"invalid GPU":      {"max_gpu_utilization: 1.1\n", "max_gpu_utilization"},
		"invalid trial":    {"trial: 0s\n", "trial"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadPolicy(writePolicyConfig(t, tc.body))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected %q, got %v", tc.want, err)
			}
		})
	}
}

func TestT4ExperimentConfigLoads(t *testing.T) {
	cfg, err := LoadPolicy("../../config/t4-experiment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MaxGPU != 1 || cfg.TTFTSLO != .015 || cfg.MinDelay != .00001 {
		t.Fatalf("unexpected T4 policy settings: %+v", cfg)
	}
}

func TestAgentExampleMatchesDefaults(t *testing.T) {
	settings, err := LoadPolicy("../../config/agent.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if settings != DefaultPolicy {
		t.Fatalf("agent example differs from defaults: %+v", settings)
	}
}
