package agent

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/nimrodshn/granite/pkg/discovery"
	"github.com/nimrodshn/granite/pkg/model"
	"github.com/nimrodshn/granite/pkg/policy"
	"github.com/spf13/cobra"
)

const (
	defaultAgentObject     = "/sys/fs/cgroup/granite"
	defaultAppMetricsURL   = "http://localhost:8080/metrics"
	defaultGPUMetricsURL   = "http://localhost:8000/metrics"
	defaultAgentListen     = ":8081"
	defaultAgentInterval   = 5 * time.Second
	minAgentInterval       = time.Second
	agentScrapeTimeout     = 5 * time.Second
	agentReadHeaderTimeout = 3 * time.Second
	cpuWeightFile          = "cpu.weight"
)

var standaloneAgentCmd = &cobra.Command{
	Use:   "agent",
	Short: "Run a standalone telemetry and policy loop (observe by default)",
	RunE:  runAgent,
}

func StandaloneCommand() *cobra.Command { return standaloneAgentCmd }

type agentArgs struct {
	pid                                                         uint32
	object, appURL, gpuURL, gpuUUID, cgroup, listen, configPath string
	podUID, hostProc                                            string
	enable                                                      bool
	interval                                                    time.Duration
}

type report struct {
	Observation model.Observation `json:"observation"`
	Decision    model.Decision    `json:"decision"`
	Enforcement bool              `json:"enforcement_enabled"`
	Thresholds  policyThresholds  `json:"thresholds"`
	Error       string            `json:"error,omitempty"`
}

type policyThresholds struct {
	TTFTSLOSeconds          float64 `json:"ttft_slo_seconds"`
	ITLSLOSeconds           float64 `json:"itl_slo_seconds"`
	MinRunnableDelaySeconds float64 `json:"min_runnable_delay_seconds"`
	MaxGPUUtilization       float64 `json:"max_gpu_utilization"`
	MinSamples              uint64  `json:"min_samples"`
	ConsecutiveIntervals    int     `json:"consecutive_intervals"`
	TrialSeconds            float64 `json:"trial_seconds"`
	CooldownSeconds         float64 `json:"cooldown_seconds"`
	MinImprovement          float64 `json:"min_improvement"`
	MaxThroughputRegression float64 `json:"max_throughput_regression"`
}

func thresholdsFromPolicy(c policy.Policy) policyThresholds {
	return policyThresholds{
		TTFTSLOSeconds:          c.TTFTSLO,
		ITLSLOSeconds:           c.ITLSLO,
		MinRunnableDelaySeconds: c.MinDelay,
		MaxGPUUtilization:       c.MaxGPU,
		MinSamples:              c.MinSamples,
		ConsecutiveIntervals:    c.Consecutive,
		TrialSeconds:            c.Trial.Seconds(),
		CooldownSeconds:         c.Cooldown.Seconds(),
		MinImprovement:          c.MinImprovement,
		MaxThroughputRegression: c.MaxThroughputRegression,
	}
}

var agentCmdLineArgs agentArgs

func init() {
	f := standaloneAgentCmd.Flags()
	f.Uint32Var(&agentCmdLineArgs.pid, "pid", 0, "Target inference process PID")
	f.StringVar(&agentCmdLineArgs.podUID, "pod-uid", "", "Discover one vLLM EngineCore by Kubernetes Pod UID")
	f.StringVar(&agentCmdLineArgs.hostProc, "proc-root", procRoot, "Host procfs path (mount host /proc here in a sidecar)")
	f.StringVar(&agentCmdLineArgs.object, "object", defaultAgentObject, "Cgroup v2 object path for this agent")
	f.StringVar(&agentCmdLineArgs.appURL, "app-url", defaultAppMetricsURL, "Inference engine metrics URL")
	f.StringVar(&agentCmdLineArgs.gpuURL, "gpu-url", defaultGPUMetricsURL, "GPU metrics URL")
	f.StringVar(&agentCmdLineArgs.gpuUUID, "gpu-uuid", "", "Select a GPU utilization metric by DCGM UUID")
	f.StringVar(&agentCmdLineArgs.cgroup, "cgroup", "", "Target inference process cgroup (absolute path)")
	f.StringVar(&agentCmdLineArgs.listen, "listen", defaultAgentListen, "Agent HTTP listen address")
	f.BoolVar(&agentCmdLineArgs.enable, "enforce", false, "Enable CPU weight enforcement (requires --cgroup or --pod-uid)")
	f.DurationVar(&agentCmdLineArgs.interval, "interval", defaultAgentInterval, "Telemetry and policy loop interval")
	f.StringVar(&agentCmdLineArgs.configPath, "config", "", "Policy YAML file (defaults if omitted)")
}

func runAgent(cmd *cobra.Command, _ []string) (retErr error) {
	if cmd.Context().Err() != nil {
		return nil
	}
	if agentCmdLineArgs.podUID != "" {
		fmt.Fprintf(cmd.ErrOrStderr(), "granite waiting for EngineCore in Pod %s\n", agentCmdLineArgs.podUID)
	}
	args, err := resolveAgentTarget(cmd.Context(), agentCmdLineArgs)
	if err != nil {
		return err
	}
	fmt.Fprintf(cmd.ErrOrStderr(), "granite target pid=%d cgroup=%s\n", args.pid, args.cgroup)
	agent, err := newRuntimeAgent(runtimeAgentOptions{
		PID:        args.pid,
		Object:     args.object,
		AppURL:     args.appURL,
		GPUURL:     args.gpuURL,
		GPUUUID:    args.gpuUUID,
		Cgroup:     args.cgroup,
		ConfigPath: args.configPath,
		HostProc:   args.hostProc,
		Enforce:    args.enable,
		Interval:   args.interval,
	})
	if err != nil {
		return err
	}
	defer func() { retErr = errors.Join(retErr, agent.close()) }()

	server, serveErr, err := startAgentServer(args.listen, &agent.reports)
	if err != nil {
		return err
	}
	defer server.Close()
	return agent.run(cmd.Context(), serveErr, cmd.OutOrStdout())
}

func resolveAgentTarget(ctx context.Context, args agentArgs) (agentArgs, error) {
	if args.podUID == "" {
		return args, nil
	}
	if args.pid != 0 || args.cgroup != "" {
		return args, fmt.Errorf("--pod-uid cannot be combined with --pid or --cgroup")
	}
	if !filepath.IsAbs(args.hostProc) {
		return args, fmt.Errorf("--proc-root must be absolute")
	}
	for {
		target, err := discovery.FindEngineCore(args.hostProc, cgroupRoot, args.podUID)
		if err == nil {
			args.pid, args.cgroup = target.PID, target.Cgroup
			return args, nil
		}
		if !errors.Is(err, discovery.ErrEngineCoreNotFound) {
			return args, err
		}
		select {
		case <-ctx.Done():
			return args, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}
