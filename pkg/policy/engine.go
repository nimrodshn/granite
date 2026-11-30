// Package policy implements a deterministic, bounded trial with hysteresis.
package policy

import (
	"math"
	"time"

	"github.com/nimrodshn/granite/pkg/model"
)

type Policy struct {
	// p95 time-to-first-token limit, in seconds.
	TTFTSLO float64
	// p95 inter-token latency limit, in seconds.
	ITLSLO float64
	// Minimum interval mean runnable wait, in seconds.
	MinDelay float64
	// GPU busy fraction gate: require utilization below this; 1 disables the gate.
	MaxGPU float64
	// Minimum scheduler events needed for a valid interval.
	MinSamples uint64
	// Number of consecutive intervals needed to trigger a trial.
	Consecutive int
	// Duration of a trial, in seconds.
	Trial time.Duration
	// Wait after rollback before another trial can start.
	Cooldown time.Duration
	// Score reduction needed to label an expired trial improved.
	MinImprovement float64
	// Maximum allowed request-rate drop during a trial.
	MaxThroughputRegression float64
}

var DefaultPolicy = Policy{
	TTFTSLO:                 .5,
	ITLSLO:                  .05,
	MinDelay:                .005,
	MaxGPU:                  .85,
	MinSamples:              20,
	Consecutive:             3,
	Trial:                   30 * time.Second,
	Cooldown:                time.Minute,
	MinImprovement:          .05,
	MaxThroughputRegression: .05,
}

type Engine struct {
	Policy   Policy
	streak   int
	active   bool
	until    time.Time
	cooldown time.Time
	baseline model.Observation
}

func NewEngine(c Policy) *Engine {
	return &Engine{
		Policy: c,
	}
}

func valid(o model.Observation) bool {
	for _, v := range []float64{o.TTFTP95Seconds, o.ITLP95Seconds, o.RequestsPerSecond, o.GPUUtilization, o.RunnableDelaySeconds} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return false
		}
	}
	return o.Valid && o.GPUUtilization <= 1 && !o.At.IsZero()
}

// Step emits apply/rollback intents. The caller must call Reset after a failed
// application; the engine never performs host mutations itself.
func (e *Engine) Step(observation model.Observation) model.Decision {
	policy := e.Policy
	if !valid(observation) || observation.Samples < policy.MinSamples {
		e.streak = 0
		if e.active {
			return e.rollback(observation.At, "missing telemetry; end trial")
		}
		return model.Decision{Action: "observe", Reason: "insufficient telemetry"}
	}
	if e.active {
		if observation.RequestsPerSecond < e.baseline.RequestsPerSecond*(1-policy.MaxThroughputRegression) ||
			observation.TTFTP95Seconds > e.baseline.TTFTP95Seconds*1.1 || observation.ITLP95Seconds > e.baseline.ITLP95Seconds*1.1 {
			return e.rollback(observation.At, "latency or throughput regressed")
		}
		if !observation.At.Before(e.until) {
			reason := "trial expired without sufficient improvement"
			if e.score(observation) <= e.score(e.baseline)*(1-policy.MinImprovement) {
				reason = "trial improved latency; restore baseline for bounded A/B evaluation"
			}
			return e.rollback(observation.At, reason)
		}
		return model.Decision{Action: "hold", Reason: "evaluate bounded trial"}
	}
	if observation.At.Before(e.cooldown) {
		return model.Decision{Action: "observe", Reason: "cooldown"}
	}
	if e.score(observation) <= 1 || observation.RunnableDelaySeconds < policy.MinDelay ||
		(policy.MaxGPU < 1 && observation.GPUUtilization >= policy.MaxGPU) {
		e.streak = 0
		return model.Decision{Action: "observe", Reason: "CPU bottleneck evidence not sufficient"}
	}
	e.streak++
	if e.streak < policy.Consecutive {
		return model.Decision{Action: "observe", Reason: "waiting for sustained contention"}
	}
	e.active, e.baseline, e.until, e.streak = true, observation, observation.At.Add(policy.Trial), 0
	reason := "sustained SLO violation, runnable delay, and GPU headroom"
	if policy.MaxGPU == 1 {
		reason = "sustained SLO violation and runnable delay; GPU utilization gate disabled"
	}
	return model.Decision{Action: "apply", Reason: reason}
}

func (e *Engine) score(o model.Observation) float64 {
	return math.Max(o.TTFTP95Seconds/e.Policy.TTFTSLO, o.ITLP95Seconds/e.Policy.ITLSLO)
}

func (e *Engine) rollback(now time.Time, reason string) model.Decision {
	e.Reset(now)
	return model.Decision{Action: "rollback", Reason: reason}
}

func (e *Engine) Reset(now time.Time) {
	e.active, e.streak, e.cooldown = false, 0, now.Add(e.Policy.Cooldown)
}
