package cmd

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"time"

	"github.com/nimrodshn/granite/pkg/discovery"
	"github.com/spf13/cobra"
)

var controllerCmd = &cobra.Command{
	Use:   "controller",
	RunE:  newController,
	Short: "Publish the desired vLLM Pod inventory for node agents",
}

type controllerArgs struct {
	client                 discovery.Client
	selector, node, listen string
	once                   bool
	interval               time.Duration
}

var cmdLineArgs controllerArgs

const sa = "/var/run/secrets/kubernetes.io/serviceaccount/"

func init() {
	f := controllerCmd.Flags()
	f.StringVar(&cmdLineArgs.client.URL, "api-url", "https://kubernetes.default.svc", "Kubernetes API URL")
	f.StringVar(&cmdLineArgs.client.TokenFile, "token-file", sa+"token", "Service account token file")
	f.StringVar(&cmdLineArgs.client.CAFile, "ca-file", sa+"ca.crt", "Kubernetes CA file")
	f.StringVar(&cmdLineArgs.selector, "selector", "granite.ai/engine=vllm", "Workload label selector")
	f.StringVar(&cmdLineArgs.node, "node", os.Getenv("NODE_NAME"), "Optional node name filter")
	f.StringVar(&cmdLineArgs.listen, "listen", ":8080", "Controller HTTP listen address")
	f.BoolVar(&cmdLineArgs.once, "once", false, "Discover once and exit")
	f.DurationVar(&cmdLineArgs.interval, "interval", 30*time.Second, "Discovery interval")

}

func newController(cmd *cobra.Command, args []string) error {
	if cmd.Context().Err() != nil {
		return nil
	}
	if cmdLineArgs.interval < time.Second {
		return fmt.Errorf("--interval must be at least 1s")
	}
	store := &targetInventory{}
	var server *http.Server
	var serverErr <-chan error
	if !cmdLineArgs.once {
		server = &http.Server{Addr: cmdLineArgs.listen, Handler: store, ReadHeaderTimeout: 3 * time.Second, WriteTimeout: 5 * time.Second}
		listener, err := net.Listen("tcp", cmdLineArgs.listen)
		if err != nil {
			return fmt.Errorf("listen for node agents: %w", err)
		}
		errors := make(chan error, 1)
		serverErr = errors
		go func() {
			if err := server.Serve(listener); err != nil && err != http.ErrServerClosed {
				errors <- err
			}
		}()
		defer server.Close()
	}
	for {
		workloads, err := cmdLineArgs.client.Discover(cmd.Context(),
			cmdLineArgs.selector,
			cmdLineArgs.node,
		)
		if err != nil {
			if cmd.Context().Err() != nil {
				return nil
			}
			if cmdLineArgs.once {
				return fmt.Errorf("discover workloads: %w", err)
			}
			store.set(nil, false)
			fmt.Fprintf(cmd.ErrOrStderr(), "discover workloads: %v\n", err)
		} else {
			store.set(workloads, true)
		}
		if cmdLineArgs.once {
			if err := json.NewEncoder(cmd.OutOrStdout()).Encode(workloads); err != nil {
				return fmt.Errorf("write workload inventory: %w", err)
			}
			return nil
		}
		timer := time.NewTimer(cmdLineArgs.interval)
		select {
		case <-cmd.Context().Done():
			timer.Stop()
			return nil
		case err := <-serverErr:
			timer.Stop()
			return fmt.Errorf("controller server: %w", err)
		case <-timer.C:
		}
	}
}

type targetInventory struct {
	mu        sync.RWMutex
	workloads []discovery.Workload
	ready     bool
}

func (s *targetInventory) set(workloads []discovery.Workload, ready bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.workloads, s.ready = workloads, ready
}

func (s *targetInventory) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/readyz" {
		s.mu.RLock()
		ready := s.ready
		s.mu.RUnlock()
		if !ready {
			http.Error(w, "inventory unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		return
	}
	if r.URL.Path != "/targets" || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("node") == "" {
		http.Error(w, "node query is required", http.StatusBadRequest)
		return
	}
	s.mu.RLock()
	ready := s.ready
	workloads := append([]discovery.Workload(nil), s.workloads...)
	s.mu.RUnlock()
	if !ready {
		http.Error(w, "inventory unavailable", http.StatusServiceUnavailable)
		return
	}
	result := make([]discovery.Workload, 0)
	for _, workload := range workloads {
		if workload.Node == r.URL.Query().Get("node") {
			result = append(result, workload)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(result)
}
