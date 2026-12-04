package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/nimrodshn/granite/pkg/enforce"
	"github.com/nimrodshn/granite/pkg/metrics"
	"github.com/nimrodshn/granite/pkg/model"
	"github.com/nimrodshn/granite/pkg/policy"
	"github.com/nimrodshn/granite/pkg/telemetry"
)

// runtimeAgent owns node-local resources and policy state for one target process.
// Its policy loop is sequential; only the HTTP report store is shared.
type runtimeAgent struct {
	enable       bool
	hostProc     string
	pid          uint32
	cgroup       string
	interval     time.Duration
	identity     string
	scheduler    *telemetry.Scheduler
	scraper      *metrics.Scraper
	engine       *policy.Engine
	weight       *enforce.Weight
	reports      reportStore
	claimTrial   func() bool
	releaseTrial func()
}

type runtimeAgentOptions struct {
	PID        uint32
	Object     string
	AppURL     string
	GPUURL     string
	GPUUUID    string
	Cgroup     string
	ConfigPath string
	HostProc   string
	Enforce    bool
	Interval   time.Duration
}

func newRuntimeAgent(opts runtimeAgentOptions) (*runtimeAgent, error) {
	pol, err := policy.LoadPolicy(opts.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("load policy config: %w", err)
	}
	if err := validateAgent(opts, pol); err != nil {
		return nil, err
	}
	identity, err := processIdentityAt(opts.HostProc, opts.PID, opts.Cgroup, opts.Enforce)
	if err != nil {
		return nil, fmt.Errorf("failed to get process identity: %w", err)
	}
	scheduler, err := telemetry.Open(opts.Object, opts.PID)
	if err != nil {
		return nil, fmt.Errorf("failed to open telemetry: %w", err)
	}
	return &runtimeAgent{
		enable:    opts.Enforce,
		hostProc:  opts.HostProc,
		pid:       opts.PID,
		cgroup:    opts.Cgroup,
		interval:  opts.Interval,
		identity:  identity,
		scheduler: scheduler,
		scraper: &metrics.Scraper{
			VLLMURL: opts.AppURL,
			GPUURL:  opts.GPUURL,
			GPUUUID: opts.GPUUUID,
		},
		engine: policy.NewEngine(pol),
		weight: &enforce.Weight{
			Path: filepath.Join(opts.Cgroup, cpuWeightFile),
		},
	}, nil
}

func validateAgent(opts runtimeAgentOptions, policy policy.Policy) error {
	if opts.Interval < minAgentInterval {
		return fmt.Errorf("--interval must be >= 1s")
	}
	if opts.PID == 0 {
		return fmt.Errorf("positive --pid is required")
	}
	if !filepath.IsAbs(opts.HostProc) {
		return fmt.Errorf("--proc-root must be absolute")
	}
	if opts.Enforce && (opts.Cgroup == "" || !filepath.IsAbs(opts.Cgroup)) {
		return fmt.Errorf("--enforce requires an absolute --cgroup")
	}
	return policy.Validate()
}

// close restores the intervention before detaching telemetry. Rollback errors
// remain visible to RunE even when another error caused the loop to stop.
func (a *runtimeAgent) close() error {
	defer a.scheduler.Close()
	if err := a.weight.Rollback(); err != nil {
		return fmt.Errorf("restore cpu.weight during cleanup: %w", err)
	}
	if a.releaseTrial != nil {
		a.releaseTrial()
	}
	return nil
}

func (a *runtimeAgent) run(ctx context.Context, serveErr <-chan error, output io.Writer) error {
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	encoder := json.NewEncoder(output)
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-serveErr:
			return fmt.Errorf("server error: %w", err)
		case now := <-ticker.C:
			if err := a.step(ctx, now, encoder); err != nil {
				if ctx.Err() != nil && errors.Is(err, ctx.Err()) {
					return nil
				}
				return err
			}
		}
	}
}

// step runs one telemetry and policy interval for a single target process.
// It verifies the target identity, collects an observation, asks the policy for
// a decision, and applies or rolls back cpu.weight when enforcement is enabled.
// Node agents must claim the shared trial slot before applying a weight change.
// Collection errors invalidate the observation but still produce a report;
// identity, enforcement, and report-write errors stop the loop.
func (a *runtimeAgent) step(ctx context.Context, now time.Time, encoder *json.Encoder) error {
	if err := a.checkIdentity(); err != nil {
		return err
	}
	observation, collectionErr := a.observe(ctx, now)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	decision := a.engine.Step(observation)
	if decision.Action == "apply" && a.enable && a.claimTrial != nil && !a.claimTrial() {
		a.engine.Reset(now)
		decision = model.Decision{Action: "observe", Reason: "another Pod owns the node CPU weight trial"}
	}
	if err := a.enforceDecision(decision); err != nil {
		if decision.Action == "apply" && a.releaseTrial != nil {
			a.releaseTrial()
		}
		return err
	}
	r := report{
		Observation: observation,
		Decision:    decision,
		Enforcement: a.enable,
		Thresholds:  thresholdsFromPolicy(a.engine.Policy),
	}
	if collectionErr != nil {
		r.Error = collectionErr.Error()
	}
	a.reports.publish(r)
	if err := encoder.Encode(r); err != nil {
		return fmt.Errorf("failed to write report: %w", err)
	}
	return nil
}

func (a *runtimeAgent) checkIdentity() error {
	current, err := processIdentityAt(a.hostProc, a.pid, a.cgroup, a.enable)
	if err != nil {
		return fmt.Errorf("check target process identity: %w", err)
	}
	if current != a.identity {
		return fmt.Errorf("target process identity/cgroup changed")
	}
	return nil
}

// observe combines a set of several sources into a new observation from the vLLM and GPU metrics endpoints, and from the kernel scheduler.
// Collection failures invalidate observations so the policy can end a trial;
// they do not terminate the agent, which can recover on a later interval.
func (a *runtimeAgent) observe(ctx context.Context, now time.Time) (model.Observation, error) {
	scrapeCtx, cancel := context.WithTimeout(ctx, min(a.interval, agentScrapeTimeout))
	defer cancel()
	observation, scrapeErr := a.scraper.Sample(scrapeCtx, now)
	if ctx.Err() != nil {
		return model.Observation{}, ctx.Err()
	}
	delay, count, kernelErr := a.scheduler.Sample()
	observation.RunnableDelaySeconds, observation.Samples = delay, count
	observation.Valid = observation.Valid && scrapeErr == nil && kernelErr == nil
	return observation, errors.Join(scrapeErr, kernelErr)
}

func (a *runtimeAgent) enforceDecision(d model.Decision) error {
	switch d.Action {
	case "apply":
		if a.enable {
			if err := a.weight.Apply(); err != nil {
				return fmt.Errorf("apply cpu.weight: %w", err)
			}
		}
	case "rollback":
		if err := a.weight.Rollback(); err != nil {
			return fmt.Errorf("restore cpu.weight: %w", err)
		}
		if a.releaseTrial != nil {
			a.releaseTrial()
		}
	}
	return nil
}
