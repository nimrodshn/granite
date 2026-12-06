<p align="center">
  <img src="docs/granite.png" width="400">
</p>

# granite

granite combines CPU scheduling delay measurements with vLLM latency on a GPU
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

The [agent](cmd/agent/agent.go) combines that delay with vLLM p95 time to first
token (TTFT), inter-token latency, completed-request rate, and DCGM GPU utilization.
The [policy](pkg/policy/engine.go) emits `observe`, `apply`, `hold`, or `rollback`.
The agent acts on `apply` only when started with `--enforce`; otherwise it only
reports what it would do.

Each telemetry tick calls `runtimeAgent.step` for one target. It verifies that
the PID still identifies the same process, collects vLLM, DCGM, and eBPF data,
then passes the observation to the policy. For an `apply` decision, a node
agent first claims the node's single trial slot; with `--enforce`, it then
raises the target cgroup's CPU weight. A `rollback` decision restores the
original weight and releases the slot. Finally, the step publishes the latest
observation, decision, thresholds, and any collection error to its report
output. Missing metrics invalidate that interval and can end an active trial;
failure to verify the process or change the weight stops that target's loop.

| Path | Purpose |
| --- | --- |
| `cmd/`, `pkg/telemetry/`, `pkg/metrics/`, `pkg/policy/`, `pkg/enforce/` | Node agent and its measurement, decision, and weight-control code |
| `scripts/agent_experiment.py` | Exercise the agent's policy under load and record weight changes and TTFT |
| `pkg/discovery/`, `deploy/` | Read-only Kubernetes discovery and example manifests |

## Run on a standalone Linux GPU node

Start vLLM and DCGM exporter on the node first. vLLM must expose `/metrics` on
port 8000 and DCGM exporter on port 9400. Use a cgroup v2 host with kernel BTF
at `/sys/kernel/btf/vmlinux`, raw scheduler tracepoints, and permission to load
BPF. Building the BPF object needs clang with a BPF backend, bpftool, and
libbpf headers. On Ubuntu, the packages are typically
`clang llvm bpftool libbpf-dev`. From the repository root on Linux, build and
check the endpoints:

```sh
make generate
make build
curl -fsS http://127.0.0.1:8000/metrics | grep '^# TYPE vllm:time_to_first_token_seconds'
curl -fsS http://127.0.0.1:9400/metrics | grep '^DCGM_FI_DEV_GPU_UTIL'
sudo docker top vllm -eo pid,ppid,comm,args
```

Choose the **host PID** of `VLLM::EngineCore` from the last command. If Ubuntu's
`bpftool` wrapper says it is missing despite an installed binary, put the
directory containing that binary on `PATH` before `make generate`.

Start in **observation mode**; replace the PID with the current one:

```sh
ENGINE_PID=REPLACE_WITH_CURRENT_HOST_ENGINE_PID
sudo ./bin/granite agent --pid "$ENGINE_PID" --object bpf/scheduler.o \
  --app-url http://127.0.0.1:8000/metrics \
  --gpu-url http://127.0.0.1:9400/metrics \
  --listen 127.0.0.1:8081
```

The vLLM endpoint must provide the TTFT and inter-token latency histograms and
completed-request counter. The GPU endpoint must expose exactly one
`DCGM_FI_DEV_GPU_UTIL_RATIO` series (0–1) or `DCGM_FI_DEV_GPU_UTIL` series
(0–100). First scrapes warm up; no-request intervals and missing metrics produce
invalid observations. Send inference requests in another shell, then check the
latest report with `curl -fsS http://127.0.0.1:8081/status`. The agent also
serves `/metrics` and `/healthz` on port 8081.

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

`--enforce` does **not** change the weight immediately. By default, the policy
requires three consecutive valid five-second intervals with p95 TTFT above
500 ms **or** inter-token latency above 50 ms, mean runnable wait at least 5 ms,
at least 20 scheduler samples, and GPU utilization below 85%. It then doubles
`cpu.weight` for a 30-second trial and restores the original weight on expiry,
regression, or missing telemetry. A 60-second cooldown follows.
CPU weight is relative priority under contention, not a CPU reservation or a
way around a CPU quota.

### Policy configuration

The [policy configuration](pkg/policy/engine.go) uses seconds for latency and
runnable wait, fractions for GPU utilization and relative changes, and counts
for samples and intervals. Pass a YAML file with `--config`; omitted keys keep
their defaults, and unknown or duplicate keys cause startup to fail. Without
`--config`, the agent uses every default below.

[config/agent.example.yaml](config/agent.example.yaml) is a complete example
using those defaults. From the repository root, start the agent in observation
mode with it:

```sh
ENGINE_PID=REPLACE_WITH_CURRENT_HOST_ENGINE_PID
sudo ./bin/granite agent --pid "$ENGINE_PID" --object bpf/scheduler.o \
  --app-url http://127.0.0.1:8000/metrics \
  --gpu-url http://127.0.0.1:9400/metrics \
  --config config/agent.example.yaml
```

The YAML controls the policy only. The target PID, metrics URLs, cgroup path,
and `--enforce` are still command-line options. Edit a copy of the example for
your workload and restart the agent to load changes. Use
[config/t4-experiment.yaml](config/t4-experiment.yaml) for the T4 trial below;
its lower thresholds are experimental.

| Field / YAML key | Default | Effect |
| --- | ---: | --- |
| `TTFTSLO` / `ttft_slo` | `500ms` | p95 time to first token limit. TTFT above this **or** ITL above `ITLSLO` breaches the latency target. |
| `ITLSLO` / `itl_slo` | `50ms` | p95 inter-token latency limit. |
| `MinDelay` / `min_runnable_delay` | `5ms` | Minimum mean CPU runnable wait per scheduler event needed before a trial. |
| `MaxGPU` / `max_gpu_utilization` | `0.85` | GPU busy fraction must be below this value; `1` disables this gate. |
| `MinSamples` / `min_samples` | `20` | Minimum scheduler events in an interval. Fewer samples end an active trial. |
| `Consecutive` / `consecutive_intervals` | `3` | Number of valid intervals that must meet all evidence gates before applying weight. |
| `Trial` / `trial` | `30s` | Duration of an applied-weight trial, checked on policy ticks. Earlier rollback is possible. |
| `Cooldown` / `cooldown` | `1m` | Time after rollback before another trial can start. |
| `MinImprovement` / `min_improvement` | `0.05` | A 5% reduction in the policy's latency score labels an expired trial “improved”; the weight is still restored. |
| `MaxThroughputRegression` / `max_throughput_regression` | `0.05` | Roll back if completed-request rate drops by more than 5% versus the pre-trial observation. |

`MaxGPU` is a coarse guard against changing CPU priority when the GPU appears
busy. It measures utilization, **not GPU memory use** or proof of GPU
saturation. A CPU delay can still matter at high utilization. The default
`0.85` blocks an apply at or above 85%; `1` disables only this gate and still
requires a valid GPU metric.

The latency score is `max(TTFT / TTFTSLO, ITL / ITLSLO)`. The policy also rolls
back if either latency rises more than 10% during a trial; that regression
threshold is currently fixed in code. The pre-trial baseline is one
observation, so a single trial is exploratory.

The agent restores a weight it changed on normal shutdown and trial rollback.
After SIGKILL or a host crash, check the weight and restore it manually if
needed. An external change to the same weight is reported as a conflict.

## Test the agent under load

For a **server-side timing claim**, launch vLLM with
`--enable-per-request-metrics` and keep that setting fixed in every arm. The
[vLLM per-request metric](https://docs.vllm.ai/en/v0.34.0/features/per_request_metrics/)
reports time from scheduling to first output token; the benchmark also records
client-side TTFT. Restarting vLLM changes the host EngineCore PID, so restart
Granite with the new PID. The runner requires the local `ubuntu:latest` image
for its bounded CPU-stress container.

The [T4 experiment YAML](config/t4-experiment.yaml) records all ten policy
fields. Stop the previous agent and start this trial configuration in one
terminal:

```sh
ENGINE_PID=REPLACE_WITH_CURRENT_HOST_ENGINE_PID
CGROUP="/sys/fs/cgroup$(cut -d: -f3 /proc/$ENGINE_PID/cgroup)"
sudo ./bin/granite agent --pid "$ENGINE_PID" --object bpf/scheduler.o \
  --app-url http://127.0.0.1:8000/metrics \
  --gpu-url http://127.0.0.1:9400/metrics \
  --cgroup "$CGROUP" --enforce --config config/t4-experiment.yaml
```

The YAML sets `ttft_slo: 15ms`, `min_runnable_delay: 10us`, and
`max_gpu_utilization: 1`. These trial settings make intervention possible under
the previously measured load; they do **not** validate the default policy's
GPU-headroom rule. The agent reports its loaded settings in `/status`, and the
runner saves them with the results. Restart the agent after editing the file.

With the agent running in another terminal, run:

```sh
ENGINE_PID=REPLACE_WITH_CURRENT_HOST_ENGINE_PID
sudo python3 scripts/agent_experiment.py --pid "$ENGINE_PID" \
  --model Qwen/Qwen3-0.6B --dry-run
sudo python3 scripts/agent_experiment.py --pid "$ENGINE_PID" \
  --model Qwen/Qwen3-0.6B --requests 240 --concurrency 1
```

The runner **never writes `cpu.weight`**. It applies CPU contention
(four loops, Docker CPU shares 8192, ten-minute limit) and records the
agent's decisions, actual weight, eBPF runnable delay, vLLM histogram TTFT,
and per-request server TTFT. [Docker CPU shares](https://docs.docker.com/engine/containers/resource_constraints/)
are relative weights when CPU is contended. An automatic `apply` is not
guaranteed: `analysis.json` reports the configured gates, whether an `apply`
coincided with the boosted weight, and whether `rollback` restored it.
`timeline.jsonl` and `load/requests.jsonl` preserve the underlying data.

The analysis compares server-side p95 TTFT for requests observed at the original
and boosted weights, and correlates interval mean runnable wait with vLLM p95
TTFT. Because the policy changes weight after seeing slow intervals, this
single adaptive run is exploratory, not a causal speedup estimate. Repeat
independent runs with the same workload and report request counts, throughput,
and neighboring-workload effects before claiming an improvement. If interrupted,
follow the generated `recovery.txt` if weight or stress remains active.

## Kubernetes deployment

The [controller manifest](deploy/controller.yaml) runs a read-only controller
that lists Running Pods with `granite.ai/engine=vllm` and serves the desired
workload list at `/targets?node=NODE_NAME`. The [agent manifest](deploy/agent.yaml)
runs a DaemonSet with one Granite node agent on each labeled GPU node. Each agent
reconciles the list, finds each Pod's `VLLM::EngineCore` host PID and its parent
Pod cgroup, and runs one telemetry and policy loop per target. The node agent
allows at most **one CPU-weight trial per node** at a time. The controller does
not change Pod specs or cgroups; it needs only Pod `list` permission. Each
target loads its own eBPF collection; the node agent defaults to
`--max-targets=16` and fails closed above that limit.

```mermaid
flowchart LR
    K[Kubernetes API] -->|Running vLLM Pods every 30s| C[Granite controller]
    N[Granite node agent] -->|GET targets for this node every 10s| C
    C -->|JSON target list| N
    V[vLLM metrics from Pod IP] --> N
    D[DCGM metrics from local Service] --> N
    B[eBPF scheduler telemetry] --> N
    N -->|optional bounded trial| W[Pod cgroup cpu.weight]
```

Kubernetes deploys the agent through the DaemonSet's `nodeSelector`:
`granite.ai/gpu-node: "true"`. It creates one agent Pod on each node with that
label; Granite itself does not schedule those Pods. The separate
`granite.ai/engine=vllm` label goes on vLLM Pod templates so the controller
knows which workloads to report. The controller Deployment can run on any node.

The DaemonSet injects its node's `spec.nodeName` into `NODE_NAME` and starts
`node-agent --node=$(NODE_NAME)` with
`--controller-url=http://granite-controller:8080/targets`. Every 10 seconds,
the agent makes an HTTP `GET` through the controller Service in the same
namespace, for example:

```text
GET http://granite-controller:8080/targets?node=gpu-node-1
```

The controller returns a JSON list of matching Pods on that node, including
their UID and Pod IP. The agent uses that list to start or stop local policy
loops. It does not query the Kubernetes API directly; only the controller has
Pod-list permission. If the request fails or the controller returns an
unavailable inventory, the agent stops its target loops and attempts rollback.

### Deploy and verify

1. On a Linux builder with Clang, bpftool, libbpf headers, and BTF, generate
   the eBPF object, then build and push the image:

   ```sh
   make generate
   docker build -t REGISTRY/granite:TAG .
   docker push REGISTRY/granite:TAG
   ```

   The Dockerfile packages `bpf/scheduler.o` at
   `/opt/granite/scheduler.o`, so there is no per-node object copy or build.
   The object uses BPF CO-RE relocations against each node's BTF; verify it
   loads on every supported node kernel. Build an image for each node CPU
   architecture. Nodes need cgroup v2 and BTF; the node agent needs privileged
   host access to load BPF.

2. Label the **vLLM Pod templates** with `granite.ai/engine: vllm` so new Pods
   carry the label. Label each GPU node that should run an agent:

   ```sh
   kubectl label node GPU_NODE granite.ai/gpu-node=true
   kubectl get nodes -l granite.ai/gpu-node=true
   ```

   The DaemonSet's node selector places the agent; the controller discovers
   labeled vLLM Pods but does not deploy agents. If GPU nodes are tainted, add
   a matching toleration to the DaemonSet.

3. Point `GPU_METRICS_URL` in `deploy/agent.yaml` at a DCGM exporter Service with
   `internalTrafficPolicy: Local`, so each node agent reaches only an exporter
   on its own node. If the NVIDIA GPU Operator manages DCGM, set
   `dcgmExporter.service.internalTrafficPolicy: Local` through its
   [supported configuration](https://docs.nvidia.com/datacenter/dcgm/latest/installation/install-dcgm-exporter.html).
   Alternatively, copy `deploy/dcgm-local-service.example.yaml`, set the
   exporter's namespace and Pod selector, and apply it as a separate Service.
   Replace `REPLACE_WITH_DCGM_NAMESPACE` in the agent manifest. A node with no
   local exporter has no endpoint and produces invalid GPU observations. The
   node agent scrapes each selected vLLM Pod at `http://POD_IP:8000/metrics`;
   vLLM must be reachable at its Pod IP, and network policy must allow the
   scrape. Set `--app-port` in the DaemonSet args if vLLM uses another port.

4. In `deploy/controller.yaml`, replace `REPLACE_WITH_NAMESPACE` with the
   Granite namespace. In both manifests, replace `REPLACE_WITH_GRANITE_IMAGE`
   with the image from step 1. Apply both manifests in the same namespace:

   ```sh
   kubectl create namespace granite
   kubectl -n granite apply -f deploy/controller.yaml -f deploy/agent.yaml
   kubectl -n granite rollout status deployment/granite-controller
   kubectl -n granite rollout status daemonset/granite-agent
   kubectl -n granite get pods -o wide
   ```

   Use `granite` for `REPLACE_WITH_NAMESPACE` in this example. The DaemonSet
   starts without `--enforce`, so it only observes and reports decisions.

5. Inspect the controller inventory and one node agent. In one shell, run
   `kubectl -n granite port-forward svc/granite-controller 8080:8080`; in
   another, run:

   ```sh
   curl -fsS 'http://127.0.0.1:8080/targets?node=GPU_NODE'
   kubectl -n granite logs GRANITE_AGENT_POD -c agent --tail=50
   ```

   The inventory should contain the labeled vLLM Pods on that node. Each
   agent log line identifies its Pod. Idle observations show `valid:false`;
   send inference requests and look for valid observations with scheduling
   samples. If controller inventory is unavailable, the node agent stops its
   target loops and restores any weight it changed.

To enable bounded weight trials, add `--enforce` to the node-agent args and
change the cgroup volume mount in `deploy/agent.yaml` to `readOnly: false`. If
the defaults do not fit your workload, mount a policy YAML file from a
ConfigMap and add `--config=/path/to/policy.yaml`. Check the selected cgroups
and measure neighboring Pods before drawing a performance conclusion. The node
agent releases its one-trial lock after rollback. A failed rollback leaves the
lock held in that process; inspect and restore the cgroup before restarting it.
The weight is applied to the Pod cgroup because cgroup CPU weights divide CPU
time among sibling cgroups; changing only the engine container's weight would
not necessarily change the Pod's share against other Pods.

DCGM GPU utilization is GPU-wide, including when Pods share a GPU. On nodes
with multiple GPUs, annotate each vLLM Pod with `granite.ai/gpu-uuid: GPU-...`
so its loop selects the matching DCGM series. The Pod UID does not reveal the
GPU assignment, and Granite does not configure GPU sharing. A missing or
ambiguous GPU metric invalidates that observation.
