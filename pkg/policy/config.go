package policy

import (
	"fmt"
	"math"
	"os"
	"time"

	"go.yaml.in/yaml/v2"
)

// policyFile uses pointers so omitted YAML fields keep their defaults.
type policyFile struct {
	TTFTSLO                 *string  `yaml:"ttft_slo"`
	ITLSLO                  *string  `yaml:"itl_slo"`
	MinDelay                *string  `yaml:"min_runnable_delay"`
	MaxGPU                  *float64 `yaml:"max_gpu_utilization"`
	MinSamples              *uint64  `yaml:"min_samples"`
	Consecutive             *int     `yaml:"consecutive_intervals"`
	Trial                   *string  `yaml:"trial"`
	Cooldown                *string  `yaml:"cooldown"`
	MinImprovement          *float64 `yaml:"min_improvement"`
	MaxThroughputRegression *float64 `yaml:"max_throughput_regression"`
}

// LoadPolicy overlays a strict YAML file on the default policy. An empty path
// selects the defaults. Unknown or duplicate keys fail before the agent starts.
func LoadPolicy(path string) (Policy, error) {
	cfg := DefaultPolicy
	if path == "" {
		return cfg, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Policy{}, fmt.Errorf("read policy config: %w", err)
	}
	var file policyFile
	if err := yaml.UnmarshalStrict(data, &file); err != nil {
		return Policy{}, fmt.Errorf("parse policy config: %w", err)
	}
	for _, item := range []struct {
		name  string
		value *string
		set   func(time.Duration)
	}{
		{"ttft_slo", file.TTFTSLO, func(d time.Duration) { cfg.TTFTSLO = d.Seconds() }},
		{"itl_slo", file.ITLSLO, func(d time.Duration) { cfg.ITLSLO = d.Seconds() }},
		{"min_runnable_delay", file.MinDelay, func(d time.Duration) { cfg.MinDelay = d.Seconds() }},
		{"trial", file.Trial, func(d time.Duration) { cfg.Trial = d }},
		{"cooldown", file.Cooldown, func(d time.Duration) { cfg.Cooldown = d }},
	} {
		if item.value != nil {
			duration, err := time.ParseDuration(*item.value)
			if err != nil {
				return Policy{}, fmt.Errorf("%s: %w", item.name, err)
			}
			item.set(duration)
		}
	}
	if file.MaxGPU != nil {
		cfg.MaxGPU = *file.MaxGPU
	}
	if file.MinSamples != nil {
		cfg.MinSamples = *file.MinSamples
	}
	if file.Consecutive != nil {
		cfg.Consecutive = *file.Consecutive
	}
	if file.MinImprovement != nil {
		cfg.MinImprovement = *file.MinImprovement
	}
	if file.MaxThroughputRegression != nil {
		cfg.MaxThroughputRegression = *file.MaxThroughputRegression
	}
	if err := cfg.Validate(); err != nil {
		return Policy{}, err
	}
	return cfg, nil
}

func (c Policy) Validate() error {
	if c.TTFTSLO <= 0 || c.ITLSLO <= 0 || c.MinDelay <= 0 ||
		math.IsNaN(c.TTFTSLO) || math.IsNaN(c.ITLSLO) || math.IsNaN(c.MinDelay) {
		return fmt.Errorf("ttft_slo, itl_slo, and min_runnable_delay must be positive")
	}
	if math.IsNaN(c.MaxGPU) || c.MaxGPU <= 0 || c.MaxGPU > 1 {
		return fmt.Errorf("max_gpu_utilization must be in (0,1]")
	}
	if c.MinSamples == 0 || c.Consecutive < 1 {
		return fmt.Errorf("min_samples and consecutive_intervals must be positive")
	}
	if c.Trial <= 0 || c.Cooldown < 0 {
		return fmt.Errorf("trial must be positive and cooldown nonnegative")
	}
	if math.IsNaN(c.MinImprovement) || c.MinImprovement < 0 || c.MinImprovement >= 1 ||
		math.IsNaN(c.MaxThroughputRegression) || c.MaxThroughputRegression < 0 || c.MaxThroughputRegression >= 1 {
		return fmt.Errorf("min_improvement and max_throughput_regression must be in [0,1)")
	}
	return nil
}
