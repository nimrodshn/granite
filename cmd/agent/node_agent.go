package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"sync"
	"time"

	"github.com/nimrodshn/granite/pkg/discovery"
	"github.com/spf13/cobra"
)

type nodeAgentArgs struct {
	controllerURL       string
	node                string
	object              string
	hostProc            string
	gpuURL              string
	gpuUUID             string
	configPath          string
	interval            time.Duration
	policyInterval      time.Duration
	appPort, maxTargets int
	enforce             bool
}

var nodeArgs nodeAgentArgs

var nodeAgentCmd = &cobra.Command{
	Use:   "node-agent",
	Short: "Manage selected vLLM Pods on this GPU node",
	RunE:  runNodeAgent,
}

func NodeCommand() *cobra.Command { return nodeAgentCmd }

func init() {
	f := nodeAgentCmd.Flags()
	f.StringVar(&nodeArgs.controllerURL, "controller-url", "http://granite-controller:8080/targets", "Controller target inventory URL")
	f.StringVar(&nodeArgs.node, "node", "", "This node's Kubernetes name")
	f.StringVar(&nodeArgs.object, "object", defaultAgentObject, "Scheduler eBPF object path")
	f.StringVar(&nodeArgs.hostProc, "proc-root", procRoot, "Host procfs mount path")
	f.StringVar(&nodeArgs.gpuURL, "gpu-url", defaultGPUMetricsURL, "Node-local DCGM metrics URL")
	f.StringVar(&nodeArgs.gpuUUID, "gpu-uuid", "", "Default GPU UUID when Pods lack granite.ai/gpu-uuid annotation")
	f.StringVar(&nodeArgs.configPath, "config", "", "Policy YAML file")
	f.DurationVar(&nodeArgs.interval, "interval", 10*time.Second, "Controller reconciliation interval")
	f.DurationVar(&nodeArgs.policyInterval, "policy-interval", defaultAgentInterval, "Per-target telemetry interval")
	f.IntVar(&nodeArgs.appPort, "app-port", 8000, "vLLM metrics port on each Pod IP")
	f.IntVar(&nodeArgs.maxTargets, "max-targets", 16, "Maximum vLLM Pods managed on this node")
	f.BoolVar(&nodeArgs.enforce, "enforce", false, "Enable bounded CPU weight trials")
}

func runNodeAgent(cmd *cobra.Command, _ []string) error {
	a := nodeArgs
	if a.node == "" || a.interval < time.Second || a.policyInterval < minAgentInterval || a.appPort < 1 || a.appPort > 65535 || a.maxTargets < 1 || !filepath.IsAbs(a.hostProc) {
		return fmt.Errorf("--node, absolute --proc-root, valid port/max-targets and intervals >= 1s are required")
	}
	if _, err := url.ParseRequestURI(a.controllerURL); err != nil {
		return fmt.Errorf("invalid controller URL: %w", err)
	}
	s := &nodeSupervisor{args: a, active: map[string]*managedTarget{}, output: cmd.OutOrStdout(), errors: cmd.ErrOrStderr()}
	defer s.stopAll()
	ticker := time.NewTicker(a.interval)
	defer ticker.Stop()
	for {
		workloads, err := fetchNodeTargets(cmd.Context(), a.controllerURL, a.node)
		if err != nil {
			fmt.Fprintf(s.errors, "controller inventory unavailable: %v\n", err)
			s.reconcile(nil) // fail closed when desired state is unknown
		} else if err := s.reconcile(workloads); err != nil {
			fmt.Fprintf(s.errors, "reconcile targets: %v\n", err)
			s.reconcile(nil)
		}
		select {
		case <-cmd.Context().Done():
			return nil
		case <-ticker.C:
		}
	}
}

func fetchNodeTargets(ctx context.Context, endpoint, node string) ([]discovery.Workload, error) {
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, fmt.Errorf("controller URL must use HTTP or HTTPS")
	}
	q := u.Query()
	q.Set("node", node)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	client := &http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("controller HTTP %d", resp.StatusCode)
	}
	var workloads []discovery.Workload
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&workloads); err != nil {
		return nil, err
	}
	for _, w := range workloads {
		if w.Node != node || w.UID == "" || net.ParseIP(w.IP) == nil {
			return nil, fmt.Errorf("invalid workload target %s/%s", w.Namespace, w.Name)
		}
	}
	return workloads, nil
}

type managedTarget struct {
	workload discovery.Workload
	cancel   context.CancelFunc
	done     chan struct{}
}

type nodeSupervisor struct {
	args       nodeAgentArgs
	active     map[string]*managedTarget
	output     io.Writer
	errors     io.Writer
	writeMu    sync.Mutex
	trialMu    sync.Mutex
	trialOwner string
}

func (s *nodeSupervisor) claimTrial(uid string) bool {
	s.trialMu.Lock()
	defer s.trialMu.Unlock()
	if s.trialOwner != "" {
		return false
	}
	s.trialOwner = uid
	return true
}

func (s *nodeSupervisor) releaseTrial(uid string) {
	s.trialMu.Lock()
	defer s.trialMu.Unlock()
	if s.trialOwner == uid {
		s.trialOwner = ""
	}
}

func (s *nodeSupervisor) reconcile(desired []discovery.Workload) error {
	if len(desired) > s.args.maxTargets {
		return fmt.Errorf("%d targets exceed --max-targets=%d", len(desired), s.args.maxTargets)
	}
	wanted := make(map[string]discovery.Workload, len(desired))
	for _, w := range desired {
		if _, exists := wanted[w.UID]; exists {
			return fmt.Errorf("duplicate Pod UID %s", w.UID)
		}
		wanted[w.UID] = w
	}
	for uid, target := range s.active {
		w, exists := wanted[uid]
		if !exists || w.IP != target.workload.IP || w.GPUUUID != target.workload.GPUUUID {
			target.cancel()
			<-target.done
			delete(s.active, uid)
		}
	}
	for uid, w := range wanted {
		if s.active[uid] != nil {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		target := &managedTarget{workload: w, cancel: cancel, done: make(chan struct{})}
		s.active[uid] = target
		go func() {
			defer close(target.done)
			s.runTarget(ctx, w)
		}()
	}
	return nil
}

func (s *nodeSupervisor) stopAll() {
	for uid, target := range s.active {
		target.cancel()
		<-target.done
		delete(s.active, uid)
	}
}

func (s *nodeSupervisor) runTarget(ctx context.Context, w discovery.Workload) {
	lastError := ""
	for ctx.Err() == nil {
		target, err := discovery.FindEngineCore(s.args.hostProc, cgroupRoot, w.UID)
		if err == nil {
			gpuUUID := w.GPUUUID
			if gpuUUID == "" {
				gpuUUID = s.args.gpuUUID
			}
			appURL := fmt.Sprintf(
				"http://%s/metrics",
				net.JoinHostPort(w.IP, fmt.Sprint(s.args.appPort)),
			)
			agent, err := newRuntimeAgent(runtimeAgentOptions{
				PID:        target.PID,
				Object:     s.args.object,
				AppURL:     appURL,
				GPUURL:     s.args.gpuURL,
				GPUUUID:    gpuUUID,
				Cgroup:     target.Cgroup,
				ConfigPath: s.args.configPath,
				HostProc:   s.args.hostProc,
				Enforce:    s.args.enforce,
				Interval:   s.args.policyInterval,
			})
			if err == nil {
				lastError = ""
				agent.claimTrial = func() bool { return s.claimTrial(w.UID) }
				agent.releaseTrial = func() { s.releaseTrial(w.UID) }
				s.logf("target %s/%s pid=%d cgroup=%s", w.Namespace, w.Name, target.PID, target.Cgroup)
				err = agent.run(ctx, nil, &targetReportWriter{supervisor: s, workload: w})
				err = errors.Join(err, agent.close())
			}
		}
		if ctx.Err() != nil {
			if err != nil {
				s.logf("target %s/%s cleanup: %v", w.Namespace, w.Name, err)
			}
			return
		}
		if err != nil && err.Error() != lastError {
			s.logf("target %s/%s: %v", w.Namespace, w.Name, err)
			lastError = err.Error()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

type targetReportWriter struct {
	supervisor *nodeSupervisor
	workload   discovery.Workload
}

func (w *targetReportWriter) Write(p []byte) (int, error) {
	w.supervisor.writeMu.Lock()
	defer w.supervisor.writeMu.Unlock()
	_, err := fmt.Fprintf(w.supervisor.output, "%s/%s %s", w.workload.Namespace, w.workload.Name, p)
	return len(p), err
}

func (s *nodeSupervisor) logf(format string, args ...any) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	fmt.Fprintf(s.errors, format+"\n", args...)
}
