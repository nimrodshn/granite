# Granite

A small implementation of the AI Runtime Optimizer proposal: correlate vLLM
latency with Linux runnable delay and test whether a bounded CPU-weight change
helps. Observation is the default. This is an experiment scaffold; no performance
improvement has been established yet.

## Quick start

Requires Go 1.25 or newer. The synthetic demo runs on macOS and Linux without root,
a GPU, Kubernetes, or generated BPF objects:

```sh
make build
./bin/granite demo
make test
```

The demo emits JSON observations and proposed actions: observe, apply, hold,
rollback, and cooldown. Its improvement is synthetic and it never changes the host.

## Components

| Component | Implementation |
| --- | --- |
| `cmd/` | Cobra commands: `agent`, `controller`, `demo` |
| `bpf/` | CO-RE raw scheduler tracepoints, bounded per-thread runnable timestamps, per-CPU totals |
| `pkg/telemetry/` | Cilium program/map loading, attachment cleanup, interval mean scheduling delay |
| `pkg/metrics/` | vLLM histogram deltas and p95 estimation; completed request rate; GPU gauge |
| `pkg/policy/` | Engine-independent evidence gates, trial evaluation and cooldown |
| `pkg/enforce/` | Cgroup v2 CPU-weight boost and restoration |
| `pkg/discovery/` | Read-only Kubernetes Pod inventory using service-account HTTPS |
| `deploy/` | Container/Kubernetes, contention and Prometheus examples |
| `scripts/benchmark.py` | Concurrent streaming request benchmark using Python's standard library |
| `scripts/paired_experiment.py` | Bounded single-node CPU contention and paired CPU-weight comparison |

The node's fast loop needs no Kubernetes API calls. The discovery command is the
controller skeleton: it discovers running labeled Pods, nodes, IPs, UIDs and
container IDs, and emits JSON inventory every 30 seconds. Policies remain local
CLI configuration, so API outages do not interrupt node decisions. Automatic
container-to-host-PID resolution and controller-to-agent policy delivery are
extension points, not implemented features.

## How the agent measures CPU delay

```mermaid
flowchart LR
  E[EngineCore CPU threads] --> B[eBPF scheduler tracepoints]
  B --> C[Runnable-wait counters]
  C --> G[Go: five-second mean delay]
  V[vLLM request metrics] --> O[Observation]
  D[DCGM GPU metric] --> O
  G --> O
  O --> P[Policy decision]
  P -->|Only with --enforce| W[Container cpu.weight]
  X[Paired experiment script] -->|Manual 100 / 200 comparison| W
```

The agent puts the host EngineCore process ID in the eBPF `target` map. The
[scheduler program](bpf/scheduler.bpf.c) filters on that process's TGID, so it
measures all its Linux threads. A container can also have a separate API server
process; that process is not included in this eBPF measurement. When a target
thread becomes runnable, eBPF saves its timestamp by thread ID. When Linux next
schedules it on a CPU, eBPF adds the elapsed wait to per-CPU counters. An exit
event removes a thread's pending timestamp.

Every five seconds, [Go telemetry](pkg/telemetry/scheduler_linux.go) subtracts
the previous counters and computes `interval delay / interval samples / 1e9`.
The result is mean seconds waited **per runnable event** across the EngineCore
threads. It is not GPU time, total CPU usage, a per-thread report, or tail latency.
The [agent loop](cmd/agent.go) combines that mean with vLLM latency/throughput
and DCGM GPU utilization before asking the policy for a decision.

eBPF only collects scheduling data. With `--enforce`, Go may change the target
cgroup's `cpu.weight`; in the paired experiment, the Python runner changes it
directly. That cgroup contains the whole vLLM container, so the weight applies
to its API server and EngineCore processes, even though eBPF watches EngineCore.

## Linux node experiment

Use an isolated cgroup v2 Linux 5.15+ GPU node with kernel BTF at
`/sys/kernel/btf/vmlinux`, raw scheduler tracepoints, and permission to load BPF.
Install LLVM clang with a BPF backend, bpftool, and libbpf development headers
(for example Ubuntu packages `clang llvm bpftool libbpf-dev`). Apple clang cannot
compile this BPF program. Kernel builds lacking the required BTF fields or hooks
will fail to load rather than silently substitute telemetry.

```sh
make generate  # on Linux: generates vmlinux.h and bpf/scheduler.o
make build
sudo ./bin/granite agent --pid 12345 \
  --object bpf/scheduler.o \
  --app-url http://127.0.0.1:8000/metrics \
  --gpu-url http://127.0.0.1:9400/metrics
```

Replace `12345` with the **host TGID of the engine process**. All its threads are
included; child processes and separate vLLM API/worker processes are not. Choose
the process relevant to the experiment and run one agent per target if necessary,
with distinct listening ports. Restart the agent when the target process restarts;
it checks process start time and cgroup membership to detect PID reuse or movement.

The vLLM endpoint must expose classic Prometheus histograms
`vllm:time_to_first_token_seconds`, `vllm:inter_token_latency_seconds` (or the
older `vllm:time_per_output_token_seconds`), and the `vllm:request_success_total`
counter (also accepts the unsuffixed `vllm:request_success`). These correspond to
the [vLLM production metrics](https://docs.vllm.ai/en/stable/usage/metrics/).
It must represent one workload with a stable
set of labeled series. First scrapes warm up; counter resets, empty intervals,
missing metrics and unsupported histogram ranges suppress trials. Quantiles are
estimated by interpolation over **interval bucket deltas**, rather than lifetime
counters. Metric names may need an adapter for other vLLM versions.

The GPU endpoint must expose exactly one `DCGM_FI_DEV_GPU_UTIL_RATIO` gauge (0-1)
or the older `DCGM_FI_DEV_GPU_UTIL` gauge (0-100 percent) for the GPU serving this
workload. A multi-GPU DCGM endpoint must be filtered before use. Missing or
ambiguous GPU data is not evidence of headroom.

Inspect JSON logs or the loopback HTTP endpoints:

```sh
curl http://127.0.0.1:8081/status
curl http://127.0.0.1:8081/metrics
curl http://127.0.0.1:8081/healthz
```

`/healthz` returns 503 until application and kernel telemetry are available.
`granite_telemetry_valid` marks unavailable data; other exported values should be
interpreted only when it is 1. The scheduling statistic is an interval **mean
per runnable wait**, not p95 or run-queue depth.

### Enable a trial

Supply the exact non-root host cgroup v2 directory from `/proc/12345/cgroup`:

```sh
sudo ./bin/granite agent --pid 12345 \
  --object bpf/scheduler.o \
  --app-url http://127.0.0.1:8000/metrics \
  --gpu-url http://127.0.0.1:9400/metrics \
  --cgroup /sys/fs/cgroup/REPLACE_WITH_TARGET_CGROUP --enforce
```

Default evidence and bounds:

- p95 TTFT above 500ms or inter-token latency above 50ms.
- Mean runnable delay at least 5ms, at least 20 scheduler samples per interval,
  GPU utilization below 85%, for three consecutive 5-second intervals.
- Double the target cgroup's CPU weight, capped at Linux's maximum of 10000.
  A relative weight is not a CPU reservation and does not bypass CPU quota.
- Compare to the pre-trial observation; roll back immediately on >10% latency
  regression, >5% completed-request throughput regression, or unavailable telemetry.
- Restore after 30 seconds even when improved; require a 60-second cooldown.
  Logs distinguish a >=5% improvement from an inconclusive trial.

This limits continuous intervention and supplies repeatable A/B trials. Observation
mode emits the same hypothetical actions with `enforcement_enabled: false`.
The baseline is one observation; statistically robust evaluation belongs in the
benchmark procedure below, not in this small deterministic rule.

Graceful SIGINT/SIGTERM, normal expiry, process identity change, and application
errors attempt restoration. An externally modified weight is left untouched and
reported as a conflict. SIGKILL, node crash, or power loss cannot run restoration;
record the original weight before enabling enforcement and restore it manually
after such a failure. Persistent rollback journaling is future work. A bounded
weight boost alone does not guarantee fairness: measure neighboring workloads.

### Kubernetes scaffold

```sh
docker build -t granite:dev .
kubectl apply -f deploy/controller.yaml
kubectl label pod YOUR_VLLM_POD granite.ai/engine=vllm
kubectl logs deployment/granite-controller
```

Load/push the image into your cluster as needed. The manifests default to the
`default` namespace; adjust the ClusterRoleBinding subject if using another.
The controller only requires `list` permission on Pods. It does not mutate Pods.
Its direct REST client uses in-cluster service-account files; `--api-url`,
`--token-file` and `--ca-file` also support an explicitly configured API endpoint.

For the agent, install the generated BPF object at `/opt/granite/scheduler.o` on
the node, edit the node selector, target TGID, and metrics URLs in
`deploy/agent.yaml`, then apply that file. This template intentionally starts with
an invalid PID until configured. It runs privileged with host PID/network access
for the experiment and mounts cgroups read-only for observation. Enabling writes
requires a writable cgroup mount and explicit `--cgroup` / `--enforce` arguments.
The binary-only container does not build BPF objects at runtime.

### Repeatable comparison

For a single Linux GPU node with vLLM already serving requests, first start the
agent in observation mode as shown above. Use the **current host engine PID** and
run the paired comparison from the repository root:

```sh
python3 scripts/paired_experiment.py --pid HOST_ENGINE_PID \
  --model Qwen/Qwen3-0.6B --dry-run
sudo python3 scripts/paired_experiment.py --pid HOST_ENGINE_PID \
  --model Qwen/Qwen3-0.6B --pairs 5 --requests 200 --concurrency 1 \
  --require-server-metrics
```

For a server-side claim, add `--enable-per-request-metrics` to the existing
vLLM launch command before starting the comparison. This requires restarting
vLLM, then finding its new host engine PID and restarting the Granite agent.
The [vLLM per-request metrics](https://docs.vllm.ai/en/v0.34.0/features/per_request_metrics/)
include server-side time to first token in the final usage chunk. The benchmark
requests that chunk. `--require-server-metrics` makes the warmup fail before CPU
contention starts if the timing is absent. Keep the vLLM flag the same in both
arms; it can add CPU overhead. This per-request TTFT measures scheduling to first
output token; the client TTFT also includes request delivery and response streaming.

The script requires a local `ubuntu:latest` image (`sudo docker pull ubuntu:latest`
if missing). It warms up vLLM, starts four CPU loops in a separate Docker cgroup,
and alternates weight 100 and 200 within each pair. The stress container has a
one-hour limit and must remain active through every arm; the script aborts if it
stops, if the target PID/cgroup changes, or if `cpu.weight` changes unexpectedly.
The original weight and stress container are restored/stopped on normal exit,
errors, SIGINT, SIGTERM and SSH hangup. For SIGKILL or a host crash, use the generated
`recovery.txt` in the result directory. The dry run prints the planned order and
does not change the host. On the T4/Qwen setup used here, five pairs of 200
requests per arm take roughly 25 minutes at 1.3 requests/second.

Results go into `experiment-results/<UTC timestamp>/`: `manifest.json` records
the order and setup, each arm has `benchmark/requests.jsonl` with per-request
first-content latency, total duration, returned token usage, and server-side
TTFT when vLLM provides it, plus `benchmark/summary.json` and `agent.jsonl`.
`comparison.json` reports paired client and server p95 changes, p99, throughput,
and median p95 changes. A positive reduction means the boosted arm was faster.
Verify that all requests completed, stress CPU stayed high, and the original
weight was restored. This tests the CPU-weight intervention directly. The agent
should stay in observation mode; its automatic apply/rollback path is a separate
test. The client here runs on the same four-core host as the CPU contender, so
its own CPU wait can affect client-side TTFT. Use a separate load-generator host
before
claiming a service-side latency benefit. Compare server-side TTFT when available.

### Agent-controlled trial and timing association

Use this after the paired comparison to show that the **agent** applies and
restores `cpu.weight`. The runner never writes that file. Restart vLLM with
`--enable-per-request-metrics` in its existing launch configuration, find the
new host `VLLM::EngineCore` PID with `sudo docker top vllm -eo pid,ppid,comm,args`,
and stop the observation-mode agent. Preserve the existing container's GPU,
port, model, volume, and restart settings when recreating it. Then build the
current Granite binary and run the agent in one terminal:

```sh
make build
ENGINE_PID=REPLACE_WITH_CURRENT_HOST_ENGINE_PID
CGROUP="/sys/fs/cgroup$(cut -d: -f3 /proc/$ENGINE_PID/cgroup)"
cat "$CGROUP/cpu.weight"
sudo ./bin/granite agent --pid "$ENGINE_PID" --object bpf/scheduler.o \
  --app-url http://127.0.0.1:8000/metrics \
  --gpu-url http://127.0.0.1:9400/metrics \
  --cgroup "$CGROUP" --enforce \
  > agent-trial.jsonl
```

This runs the unmodified default policy. The earlier VM observations (19–39ms
vLLM p95 TTFT, 20–67µs mean runnable wait, GPU utilization often near 1)
did not meet its 500ms TTFT, 5ms runnable-wait, or below-85% GPU gates. The
runner uses stronger, bounded CPU contention to test whether those gates can
be reached. An apply is **not guaranteed**: if the agent stays in `observe`,
record that outcome and inspect the actual telemetry. Do not claim the agent
automatically intervened when its gates were not met. An apply/rollback trace
does not by itself establish a latency improvement.

In another terminal, check `curl -fsS http://127.0.0.1:8081/status` for
`"enforcement_enabled":true`, then run:

```sh
ENGINE_PID=REPLACE_WITH_CURRENT_HOST_ENGINE_PID
sudo python3 scripts/agent_experiment.py --pid "$ENGINE_PID" \
  --model Qwen/Qwen3-0.6B --dry-run
sudo python3 scripts/agent_experiment.py --pid "$ENGINE_PID" \
  --model Qwen/Qwen3-0.6B --requests 240 --concurrency 1
```

The runner defaults to eight CPU loops with Docker CPU shares set to 262144 for
at most ten minutes. This is deliberately stronger than the earlier four-loop,
8192-share contention. [Docker CPU shares](https://docs.docker.com/engine/containers/resource_constraints/)
are relative weights under CPU
contention; verify the actual stress-container `cpu.weight` and CPU use on the
VM. The runner warms up and verifies server-side TTFT, starts bounded CPU stress,
polls agent status and the cgroup weight twice per second, runs the load, and
waits for restoration. Its `analysis.json` reports whether `apply` coincided
with the boosted weight and `rollback` with the restored weight.
`timeline.jsonl` preserves each raw observation and weight sample;
`load/requests.jsonl` contains timestamped client and server timing. The
`default_policy_gates` counts show whether the built-in SLO, runnable-delay,
and GPU conditions were met, including the longest run of intervals that met
all three. The policy needs three consecutive matching intervals to apply.
The analysis calculates Pearson correlation between **mean runnable wait** and
**vLLM histogram p95 TTFT** across valid five-second intervals, overall and by
weight. It also gives per-request server TTFT p95 for requests whose weight was
stable from start to finish. A missing or undefined correlation is reported as
`null`; identical values or too few intervals do not support a coefficient.

These are time-aligned associations, not proof that CPU delay caused a GPU
stall. vLLM TTFT includes work outside GPU execution, the eBPF value is an
average across the engine's threads, and DCGM utilization is a coarse device
busy fraction. Use the randomized paired experiment's server-side TTFT and
throughput results for the speedup estimate. Report both the paired result and
the agent-controlled apply/rollback trace; do not present the agent trial alone
as a causal performance comparison. If the process is interrupted, the runner
stops its stress container but leaves weight restoration to Granite; check
`recovery.txt` if the weight remains boosted.

For Kubernetes, the following manual procedure uses the contention Job:

Start one vLLM deployment using your chosen model and pinned engine version, expose
its metrics, and provide DCGM telemetry for its GPU. Keep model, request prompt,
token limit and concurrency fixed across each comparison:

```sh
python3 scripts/benchmark.py --model YOUR_MODEL --requests 200 --concurrency 8 > baseline.json
# Edit the node selector before applying the bounded five-minute contention Job.
kubectl apply -f deploy/contention.yaml
python3 scripts/benchmark.py --model YOUR_MODEL --requests 200 --concurrency 8 > contention.json
# Start the agent with --enforce and the target cgroup, then repeat.
python3 scripts/benchmark.py --model YOUR_MODEL --requests 200 --concurrency 8 > trial.json
kubectl delete job granite-cpu-contention
```

Save agent logs and Prometheus data for all phases. Use sufficiently long runs to
cover warmup, evidence accumulation, the trial, and cooldown. Repeat across prompt
sizes, concurrency, and CPU pressure, randomizing baseline/trial order and allowing
warmup before measuring. Compare TTFT p50/p95/p99, vLLM token latency and throughput,
GPU utilization, scheduling delay, agent overhead and neighboring workload latency.
The Python script measures TTFT and content-chunk gaps; streamed chunks can contain
multiple tokens, so chunk gaps are **not** token ITL. Use engine metrics for ITL.

Run negative controls with a saturated GPU, low CPU delay, or missing GPU telemetry;
there should be no apply decision. One paired comparison is exploratory; repeat
across independent runs and workloads before claiming a general improvement.

## Next extensions

Automatic Pod/container/cgroup/TGID mapping and policy distribution; per-thread
delay histograms, CPU migrations and execution time; multiple GPU/engine adapters;
durable crash recovery and neighbor fairness budgets; affinity comparison and
statistically stronger trial evaluation. Investigate `sched_ext` only if measured
results show simpler controls are insufficient. GPU kernel scheduling remains
outside this project.
