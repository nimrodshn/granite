package cmd

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nimrodshn/granite/pkg/discovery"
)

func TestControllerInventoryFiltersNodeAndFailsClosed(t *testing.T) {
	s := &targetInventory{}
	request := httptest.NewRequest(http.MethodGet, "/targets?node=gpu-a", nil)
	response := httptest.NewRecorder()
	s.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected unavailable inventory, got %d", response.Code)
	}
	s.set([]discovery.Workload{{UID: "a", Node: "gpu-a"}, {UID: "b", Node: "gpu-b"}}, true)
	response = httptest.NewRecorder()
	s.ServeHTTP(response, request)
	var targets []discovery.Workload
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &targets) != nil || len(targets) != 1 || targets[0].UID != "a" {
		t.Fatalf("unexpected node inventory: %d %s", response.Code, response.Body.String())
	}
	s.set(nil, false)
	response = httptest.NewRecorder()
	s.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected fail-closed inventory, got %d", response.Code)
	}
}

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
