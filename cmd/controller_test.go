package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
