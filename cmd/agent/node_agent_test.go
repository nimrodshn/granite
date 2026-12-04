package agent

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestFetchNodeTargetsRejectsWrongNode(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("node") != "gpu-a" {
			t.Errorf("missing node filter: %s", r.URL.RawQuery)
		}
		_, _ = w.Write([]byte(`[{"uid":"a","node":"gpu-b","ip":"10.0.0.1"}]`))
	}))
	defer s.Close()
	if _, err := fetchNodeTargets(context.Background(), s.URL, "gpu-a"); err == nil || !strings.Contains(err.Error(), "invalid workload") {
		t.Fatalf("expected node mismatch error, got %v", err)
	}
}

func TestNodeTrialArbiter(t *testing.T) {
	s := &nodeSupervisor{}
	if !s.claimTrial("pod-a") || s.claimTrial("pod-b") {
		t.Fatal("only one Pod may own the trial")
	}
	s.releaseTrial("pod-b")
	if s.claimTrial("pod-b") {
		t.Fatal("another Pod must not release the owner")
	}
	s.releaseTrial("pod-a")
	if !s.claimTrial("pod-b") {
		t.Fatal("trial should become available after rollback")
	}
}
