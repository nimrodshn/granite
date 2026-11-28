# granite

granite combines CPU scheduling delay measurments with vLLM latency on a GPU
node. It measures the vLLM engine's runnable wait with eBPF, reads vLLM and DCGM
metrics, and can briefly increase the container's cgroup CPU weight.

## Quick start

The synthetic demo needs Go 1.25+ and runs without Linux, a GPU, or root:

```sh
make build
./bin/granite demo
make test
```

The demo prints policy decisions using synthetic data. It does not change host
settings.

## How it works

```mermaid
flowchart LR
  E[vLLM EngineCore threads] --> B[eBPF scheduler tracepoints]
  B --> R[Mean runnable wait per interval]
  V[vLLM latency and request rate] --> P[Policy]
  D[DCGM GPU utilization] --> P
  R --> P
  P -->|Only with --enforce| W[Container cpu.weight]
```

The [eBPF program](bpf/scheduler.bpf.c) records when a thread of the target
EngineCore process becomes runnable and when Linux next schedules it. The
[Go collector](pkg/telemetry/scheduler_linux.go) reports the mean wait across
those threads every five seconds. This is CPU scheduler wait, not GPU execution
time or per-thread tail latency. The vLLM API process may be a separate process;
the cgroup weight affects the whole container even though eBPF measures the
selected EngineCore process.

The [agent](cmd/agent.go) combines that delay with vLLM p95 time to first token
(TTFT), inter-token latency, completed-request rate, and DCGM GPU utilization.
The [policy](pkg/policy/engine.go) emits `observe`, `apply`, `hold`, or `rollback`.
The agent acts on `apply` only when started with `--enforce`; otherwise it only
reports what it would do.

| Path | Purpose |
| --- | --- |
| `cmd/`, `pkg/telemetry/`, `pkg/metrics/`, `pkg/policy/`, `pkg/enforce/` | Node agent and its measurement, decision, and weight-control code |
| `scripts/paired_experiment.py` | Manual, alternating weight comparison for a latency estimate |
| `scripts/agent_experiment.py` | Verify the agent itself changes and restores weight; align telemetry with TTFT |
| `pkg/discovery/`, `deploy/` | Read-only Kubernetes discovery and example manifests |

## Run on a Linux GPU node

Use a cgroup v2 host with kernel BTF at `/sys/kernel/btf/vmlinux`, raw scheduler
tracepoints, and permission to load BPF. Building the BPF object needs clang
with a BPF backend, bpftool, and libbpf headers. On Ubuntu, the packages are
typically `clang llvm bpftool libbpf-dev`. Generate the object on Linux:

```sh
make generate
make build
sudo docker top vllm -eo pid,ppid,comm,args
```

Choose the **host PID** of `VLLM::EngineCore` from the last command. If Ubuntu's
`bpftool` wrapper says it is missing despite an installed binary, put the
directory containing that binary on `PATH` before `make generate`.

Start in **observation mode**; replace the PID with the current one:

```sh
ENGINE_PID=<REPLACE_WITH_CURRENT_HOST_ENGINE_PID>
sudo ./bin/granite agent --pid "$ENGINE_PID" --object bpf/scheduler.o \
  --app-url http://127.0.0.1:8000/metrics \
  --gpu-url http://127.0.0.1:9400/metrics
```

The vLLM endpoint must provide the TTFT and inter-token latency histograms and
completed-request counter. The GPU endpoint must expose exactly one
`DCGM_FI_DEV_GPU_UTIL_RATIO` series (0–1) or `DCGM_FI_DEV_GPU_UTIL` series
(0–100). First scrapes warm up; no-request intervals and missing metrics produce
invalid observations. Check the latest report with
`curl -fsS http://127.0.0.1:8081/status`. The agent also serves `/metrics` and
`/healthz` on port 8081.

### Run with CPU-weight changes enabled

Stop the observation agent, find the current host cgroup of the engine, record
its weight, and restart the agent with `--enforce`:

```sh
ENGINE_PID=REPLACE_WITH_CURRENT_HOST_ENGINE_PID
CGROUP="/sys/fs/cgroup$(cut -d: -f3 /proc/$ENGINE_PID/cgroup)"
cat "$CGROUP/cpu.weight"
sudo ./bin/granite agent --pid "$ENGINE_PID" --object bpf/scheduler.o \
  --app-url http://127.0.0.1:8000/metrics \
  --gpu-url http://127.0.0.1:9400/metrics \
  --cgroup "$CGROUP" --enforce
```

`--enforce` does **not** change the weight immediately. The default policy first
requires three consecutive valid five-second intervals with p95 TTFT above
500 ms **or** inter-token latency above 50 ms, mean runnable wait at least 5 ms,
at least 20 scheduler samples, and GPU utilization below 85%. It then doubles
`cpu.weight` for a 30-second trial and restores the original
weight on expiry, regression, or missing telemetry. A 60-second cooldown follows.
CPU weight is relative priority under contention, not a CPU reservation or a
way around a CPU quota.

On the T4/Qwen VM tested so far, TTFT was about 19–39 ms, mean runnable wait
about 20–67 µs, and GPU utilization often near 1. Those observations did **not**
meet the default gates, so the agent correctly stayed in `observe`. Enabling
enforcement alone cannot demonstrate a speedup.

The agent restores a weight it changed on normal shutdown and trial rollback.
After SIGKILL or a host crash, check the weight and restore it manually if
needed. An external change to the same weight is reported as a conflict.

## Run the two experiments

For a **server-side timing claim**, launch vLLM with
`--enable-per-request-metrics` and keep that setting fixed in every arm. The
[vLLM per-request metric](https://docs.vllm.ai/en/v0.34.0/features/per_request_metrics/)
reports time from scheduling to first output token; the benchmark also records
client-side TTFT. Restarting vLLM changes the host EngineCore PID, so restart
Granite with the new PID. Both scripts require the local `ubuntu:latest` image
for their bounded CPU-stress container.

### 1. Estimate the effect of CPU weight

Run the agent in **observation mode**. The paired runner itself alternates the
vLLM cgroup's weight between 100 and 200 while keeping CPU contention active.
It restores the starting weight and stops stress on normal exit or interruption.

```sh
ENGINE_PID=REPLACE_WITH_CURRENT_HOST_ENGINE_PID
python3 scripts/paired_experiment.py --pid "$ENGINE_PID" \
  --model Qwen/Qwen3-0.6B --dry-run
sudo python3 scripts/paired_experiment.py --pid "$ENGINE_PID" \
  --model Qwen/Qwen3-0.6B --pairs 5 --requests 200 --concurrency 1 \
  --require-server-metrics
```

Read `comparison.json` in the generated `experiment-results/` directory. It
reports paired client and server p95 TTFT changes, p99, and throughput. Verify
that all requests completed, contention remained active, and the original
weight was restored. The load generator runs on the same host, so client TTFT
can include its own CPU delay; prefer the server metric for the service claim.

### 2. Check automatic intervention and timing association

Stop the observation agent and restart it with `--enforce` as shown above. Then
run the separate agent-controlled runner in another terminal:

```sh
ENGINE_PID=REPLACE_WITH_CURRENT_HOST_ENGINE_PID
sudo python3 scripts/agent_experiment.py --pid "$ENGINE_PID" \
  --model Qwen/Qwen3-0.6B --dry-run
sudo python3 scripts/agent_experiment.py --pid "$ENGINE_PID" \
  --model Qwen/Qwen3-0.6B --requests 240 --concurrency 1
```

This runner **never writes `cpu.weight`**. It applies stronger CPU contention
(eight loops, Docker CPU shares 262144, ten-minute limit) and records the
agent's decisions, actual weight, eBPF runnable delay, vLLM histogram TTFT,
and per-request server TTFT. [Docker CPU shares](https://docs.docker.com/engine/containers/resource_constraints/)
are relative weights when CPU is contended. An automatic `apply` is not
guaranteed: `analysis.json` reports which default policy gates were met, whether
an `apply` coincided with the boosted weight, and whether `rollback` restored
it. `timeline.jsonl` and `load/requests.jsonl` preserve the underlying data.

The analysis also correlates interval mean runnable wait with vLLM p95 TTFT.
That is a time-aligned association, not proof that CPU delay caused a GPU stall.
Use the paired experiment for the speedup estimate and this trace to show
whether the **agent** made the change. If interrupted, follow the generated
`recovery.txt` if weight or stress remains active.

## Kubernetes scaffold

`deploy/controller.yaml` runs read-only Pod discovery, and `deploy/agent.yaml`
is an agent template that needs a real target PID, metrics URLs, node selector,
and BPF object. The controller does not mutate Pods or choose host PIDs. The
agent manifest mounts cgroups read-only by default; enforcement needs a writable
mount and explicit `--cgroup` / `--enforce` arguments.
