package metrics

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
)

func TestIntervalHistogramsAndMissingGPU(t *testing.T) {
	count, gpu := 100, true
	gpuName, gpuValue := "DCGM_FI_DEV_GPU_UTIL", 40.0
	itl := "vllm:inter_token_latency_seconds"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "# TYPE vllm:request_success_total counter\nvllm:request_success_total %d\n", count)
		for _, name := range []string{"vllm:time_to_first_token_seconds", itl} {
			fmt.Fprintf(w, "# TYPE %s histogram\n%s_bucket{le=\"0.1\"} %d\n%s_bucket{le=\"1\"} %d\n%s_bucket{le=\"+Inf\"} %d\n%s_count %d\n%s_sum 1\n", name, name, count/2, name, count, name, count, name, count, name)
		}
		if gpu {
			fmt.Fprintf(w, "# TYPE %s gauge\n%s %g\n", gpuName, gpuName, gpuValue)
		}
	}))
	defer server.Close()
	s := &Scraper{VLLMURL: server.URL, GPUURL: server.URL}
	now := time.Now()
	if _, err := s.Sample(context.Background(), now); err == nil {
		t.Fatal("first scrape must warm up")
	}
	count += 20
	o, err := s.Sample(context.Background(), now.Add(5*time.Second))
	if err != nil {
		t.Fatal(err)
	}
	if !o.Valid || o.RequestsPerSecond != 4 || o.GPUUtilization != .4 || o.TTFTP95Seconds < .9 {
		t.Fatalf("bad observation: %+v", o)
	}
	count = 10
	if _, err := s.Sample(context.Background(), now.Add(10*time.Second)); err == nil {
		t.Fatal("counter reset must invalidate interval")
	}
	count += 20
	gpu = false
	if o, err := s.Sample(context.Background(), now.Add(15*time.Second)); err == nil || o.Valid || o.At.IsZero() {
		t.Fatal("missing GPU must not be treated as headroom")
	}
	gpu, itl = true, "vllm:time_per_output_token_seconds"
	count += 20
	if _, err := s.Sample(context.Background(), now.Add(20*time.Second)); err == nil {
		t.Fatal("metric alias change requires a new baseline")
	}
	count += 20
	if o, err := s.Sample(context.Background(), now.Add(25*time.Second)); err != nil || !o.Valid {
		t.Fatalf("legacy metric: %+v, %v", o, err)
	}
	gpuName, gpuValue = "DCGM_FI_DEV_GPU_UTIL_RATIO", .4
	count += 20
	if o, err := s.Sample(context.Background(), now.Add(30*time.Second)); err != nil || !o.Valid || o.GPUUtilization != .4 {
		t.Fatalf("ratio metric: %+v, %v", o, err)
	}
	gpuValue = 40 // A percent value under the ratio name must be rejected.
	count += 20
	if o, err := s.Sample(context.Background(), now.Add(35*time.Second)); err == nil || o.Valid || o.At.IsZero() {
		t.Fatalf("invalid ratio accepted: %+v, %v", o, err)
	}
}

func TestGPUUUIDSelection(t *testing.T) {
	name, a, b := "UUID", "GPU-a", "GPU-b"
	one, two := .2, .7
	gauge := dto.MetricType_GAUGE
	family := &dto.MetricFamily{Type: &gauge, Metric: []*dto.Metric{
		{Label: []*dto.LabelPair{{Name: &name, Value: &a}}, Gauge: &dto.Gauge{Value: &one}},
		{Label: []*dto.LabelPair{{Name: &name, Value: &b}}, Gauge: &dto.Gauge{Value: &two}},
	}}
	series := map[string]*dto.MetricFamily{"DCGM_FI_DEV_GPU_UTIL_RATIO": family}
	if _, err := readGPUUtilizationForUUID(series, ""); err == nil {
		t.Fatal("multiple GPUs without UUID must fail")
	}
	if got, err := readGPUUtilizationForUUID(series, b); err != nil || got != two {
		t.Fatalf("selected utilization = %v, %v", got, err)
	}
	if _, err := readGPUUtilizationForUUID(series, "GPU-missing"); err == nil {
		t.Fatal("missing GPU must fail")
	}
}
