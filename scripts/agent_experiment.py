#!/usr/bin/env python3
"""Record a bounded, agent-controlled CPU-weight trial and aligned telemetry.

This runner starts load and CPU contention. Only Granite may change cpu.weight.
It requires an already-running agent with --enforce and records its thresholds.
"""

import argparse
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import platform
import signal
import statistics
import subprocess
import sys
import threading
import time
import urllib.request

from benchmark import percentile

CGROUP_ROOT = Path("/sys/fs/cgroup")
BENCHMARK = Path(__file__).with_name("benchmark.py")


def utc_now():
    return datetime.now(timezone.utc).isoformat()


def write_json(path, value):
    path.write_text(json.dumps(value, indent=2) + "\n", encoding="utf-8")


def target_identity(pid):
    proc = Path("/proc") / str(pid)
    raw = (proc / "stat").read_text(encoding="utf-8")
    end = raw.rfind(")")
    if end < 0 or len(raw[end + 1:].split()) <= 19:
        raise RuntimeError("invalid target process stat")
    start_time = raw[end + 1:].split()[19]
    memberships = [line[3:] for line in (proc / "cgroup").read_text(encoding="utf-8").splitlines()
                   if line.startswith("0::")]
    if len(memberships) != 1 or not memberships[0].startswith("/"):
        raise RuntimeError("target must have one cgroup v2 membership")
    relative = Path(memberships[0].lstrip("/"))
    if not relative.parts or ".." in relative.parts:
        raise RuntimeError("target must be in a non-root cgroup")
    cgroup = (CGROUP_ROOT / relative).resolve(strict=True)
    if os.path.commonpath((str(CGROUP_ROOT), str(cgroup))) != str(CGROUP_ROOT):
        raise RuntimeError("target cgroup escapes /sys/fs/cgroup")
    weight = cgroup / "cpu.weight"
    if not weight.is_file():
        raise RuntimeError("target cgroup has no cpu.weight")
    return {"start_time": start_time, "membership": memberships[0],
            "cgroup": str(cgroup), "weight_path": str(weight)}


def checked_command(argv):
    result = subprocess.run(argv, text=True, stdout=subprocess.PIPE,
                            stderr=subprocess.PIPE, check=False)
    if result.returncode:
        raise RuntimeError("%s failed: %s" % (" ".join(argv[:2]), result.stderr.strip()))
    return result.stdout.strip()


def optional_command(argv):
    try:
        result = subprocess.run(argv, text=True, stdout=subprocess.PIPE,
                                stderr=subprocess.DEVNULL, check=False)
    except OSError:
        return None
    return result.stdout.strip() if result.returncode == 0 else None


def stress_running(name):
    result = subprocess.run(["docker", "inspect", "--format", "{{.State.Running}}", name],
                            text=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                            check=False)
    return result.returncode == 0 and result.stdout.strip() == "true"


def stress_cpu(name):
    return float(checked_command(["docker", "stats", "--no-stream", "--format",
                                  "{{.CPUPerc}}", name]).rstrip("%"))


def run_benchmark(args, output_dir, requests):
    output_dir.mkdir()
    command = [sys.executable, str(BENCHMARK), "--url", args.url,
               "--model", args.model, "--prompt", args.prompt,
               "--requests", str(requests), "--concurrency", str(args.concurrency),
               "--max-tokens", str(args.max_tokens), "--timeout", str(args.timeout),
               "--details-file", str(output_dir / "requests.jsonl")]
    summary_path = output_dir / "summary.json"
    stderr_path = output_dir / "benchmark.stderr"
    with summary_path.open("w", encoding="utf-8") as summary, \
            stderr_path.open("w", encoding="utf-8") as stderr:
        process = subprocess.Popen(command, stdout=summary, stderr=stderr)
        try:
            return_code = process.wait()
        except BaseException:
            process.terminate()
            try:
                process.wait(timeout=5)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
            raise
    if return_code:
        raise RuntimeError("benchmark failed; inspect %s and %s" %
                           (summary_path, stderr_path))
    result = json.loads(summary_path.read_text(encoding="utf-8"))
    validate_summary(result, requests)
    return result


def validate_summary(result, requests):
    if result["completed"] != requests or result["errors"]:
        raise RuntimeError("benchmark did not complete all requests")
    if not (result.get("server_ttft_seconds") or {}).get("0.95"):
        raise RuntimeError("server-side TTFT is missing; restart vLLM with "
                           "--enable-per-request-metrics before this experiment")


def read_status(url):
    with urllib.request.urlopen(url, timeout=3) as response:
        report = json.load(response)
    if not report.get("enforcement_enabled"):
        raise RuntimeError("agent must run with --enforce")
    if not isinstance(report.get("thresholds"), dict):
        raise RuntimeError("agent has no threshold report; rebuild and restart Granite")
    return report


def monitor(stop, path, weight_path, url):
    with path.open("w", encoding="utf-8") as output:
        while not stop.is_set():
            entry = {"captured_at_epoch": time.time()}
            try:
                entry["report"] = read_status(url)
                entry["weight"] = int(weight_path.read_text(encoding="utf-8").strip())
            except Exception as exc:
                entry["error"] = str(exc)
            output.write(json.dumps(entry) + "\n")
            output.flush()
            stop.wait(0.5)


def correlation(pairs):
    if len(pairs) < 3:
        return None
    left, right = zip(*pairs)
    if len(set(left)) < 2 or len(set(right)) < 2:
        return None
    mean_left, mean_right = statistics.mean(left), statistics.mean(right)
    numerator = sum((x - mean_left) * (y - mean_right) for x, y in pairs)
    denominator = (sum((x - mean_left) ** 2 for x in left) *
                   sum((y - mean_right) ** 2 for y in right)) ** 0.5
    return numerator / denominator if denominator else None


def request_weight(record, timeline):
    start, finish = record["started_at_epoch"], record["finished_at_epoch"]
    before = [entry for entry in timeline if entry.get("weight") is not None and
              entry["captured_at_epoch"] <= start]
    if not before or start - before[-1]["captured_at_epoch"] > 2:
        return None
    during = [entry for entry in timeline if start < entry["captured_at_epoch"] <= finish]
    after = [entry for entry in timeline if entry["captured_at_epoch"] >= finish]
    if not after or after[0]["captured_at_epoch"] - finish > 2:
        return None
    weights = [before[-1]["weight"], after[0].get("weight")]
    weights.extend(entry.get("weight") for entry in during)
    return weights[0] if all(weight == weights[0] for weight in weights) else None


def analyze(timeline, requests, original, boosted, thresholds):
    reports = {}
    decisions = []
    for entry in timeline:
        report = entry.get("report")
        if not report:
            continue
        if report.get("thresholds") != thresholds:
            raise RuntimeError("agent thresholds changed during experiment")
        observation = report.get("observation") or {}
        at = observation.get("at")
        if at and at not in reports:
            reports[at] = (entry.get("weight"), observation)
            decisions.append({"at": at, "weight": entry.get("weight"),
                              "action": (report.get("decision") or {}).get("action"),
                              "reason": (report.get("decision") or {}).get("reason")})
    observations = list(reports.values())
    transition_times = {d["at"] for d in decisions if d["action"] in ("apply", "rollback")}
    valid = [(weight, o) for weight, o in observations if o.get("valid") and
             o.get("requests_per_second", 0) > 0]
    by_weight = {}
    for weight in (original, boosted):
        windows = [o for w, o in valid if w == weight and o["at"] not in transition_times]
        pairs = [(o["mean_runnable_delay_seconds"], o["ttft_p95_seconds"])
                 for o in windows]
        stable_requests = [r for r in requests if "error" not in r and
                           request_weight(r, timeline) == weight]
        by_weight[str(weight)] = {
            "valid_intervals": len(windows), "stable_requests": len(stable_requests),
            "runnable_delay_vs_vllm_p95_ttft_pearson": correlation(pairs),
            "mean_runnable_delay_seconds": (statistics.mean(x for x, _ in pairs)
                                            if pairs else None),
            "vllm_p95_ttft_seconds": (statistics.mean(y for _, y in pairs)
                                      if pairs else None),
            "request_server_ttft_p95_seconds": percentile(
                [r["server_ttft_seconds"] for r in stable_requests
                 if "server_ttft_seconds" in r], .95),
            "request_client_ttft_p95_seconds": percentile(
                [r["ttft_seconds"] for r in stable_requests], .95),
        }
    all_pairs = [(o["mean_runnable_delay_seconds"], o["ttft_p95_seconds"])
                 for _, o in valid]
    weights = [entry.get("weight") for entry in timeline if entry.get("weight") is not None]
    gates = {"slo_breached": 0, "runnable_delay_met": 0,
             "gpu_condition_met": 0, "all_gates": 0,
             "longest_consecutive_all_gates": 0}
    streak = 0
    for _, o in observations:
        if not o.get("valid") or o.get("requests_per_second", 0) <= 0:
            streak = 0
            continue
        enough_samples = o.get("scheduling_samples", 0) >= thresholds["min_samples"]
        slo = (o.get("ttft_p95_seconds", 0) > thresholds["ttft_slo_seconds"] or
               o.get("itl_p95_seconds", 0) > thresholds["itl_slo_seconds"])
        delay = o.get("mean_runnable_delay_seconds", 0) >= thresholds["min_runnable_delay_seconds"]
        gpu = (thresholds["max_gpu_utilization"] == 1 or
               o.get("gpu_utilization", 1) < thresholds["max_gpu_utilization"])
        gates["slo_breached"] += slo
        gates["runnable_delay_met"] += delay
        gates["gpu_condition_met"] += gpu
        matched = enough_samples and slo and delay and gpu
        gates["all_gates"] += matched
        streak = streak + 1 if matched else 0
        gates["longest_consecutive_all_gates"] = max(gates["longest_consecutive_all_gates"], streak)
    control_p95 = by_weight[str(original)]["request_server_ttft_p95_seconds"]
    boost_p95 = by_weight[str(boosted)]["request_server_ttft_p95_seconds"]
    return {"apply_reported": any(d["action"] == "apply" for d in decisions),
            "rollback_reported": any(d["action"] == "rollback" for d in decisions),
            "apply_weight_verified": any(d["action"] == "apply" and d["weight"] == boosted
                                         for d in decisions),
            "rollback_weight_verified": any(d["action"] == "rollback" and d["weight"] == original
                                            for d in decisions),
            "boost_weight_observed": boosted in weights,
            "final_weight": weights[-1] if weights else None,
            "valid_intervals": len(valid), "policy_thresholds": thresholds,
            "policy_gates": gates,
            "observed_server_p95_reduction_fraction": (1 - boost_p95 / control_p95
                                                       if control_p95 and boost_p95 else None),
            "runnable_delay_vs_vllm_p95_ttft_pearson": correlation(all_pairs),
            "by_weight": by_weight, "decisions": decisions}


def parse_args():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--pid", type=int, required=True, help="Current host PID of VLLM::EngineCore")
    p.add_argument("--model", required=True)
    p.add_argument("--url", default="http://127.0.0.1:8000")
    p.add_argument("--agent-url", default="http://127.0.0.1:8081/status")
    p.add_argument("--prompt", default="Explain how CPU scheduling affects inference latency.")
    p.add_argument("--requests", type=int, default=240)
    p.add_argument("--concurrency", type=int, default=1)
    p.add_argument("--max-tokens", type=int, default=128)
    p.add_argument("--timeout", type=float, default=120)
    p.add_argument("--warmup-requests", type=int, default=5)
    p.add_argument("--stress-workers", type=int, default=4)
    p.add_argument("--stress-shares", type=int, default=8192)
    p.add_argument("--stress-seconds", type=int, default=600)
    p.add_argument("--stress-image", default="ubuntu:latest")
    p.add_argument("--min-stress-cpu", type=float, default=100)
    p.add_argument("--expected-weight", type=int, default=100)
    p.add_argument("--output-dir", type=Path)
    p.add_argument("--dry-run", action="store_true")
    args = p.parse_args()
    if min(args.pid, args.requests, args.concurrency, args.max_tokens, args.timeout,
           args.stress_workers, args.stress_seconds, args.stress_shares,
           args.expected_weight) <= 0 or args.warmup_requests < 0:
        p.error("PID, counts, timeout, stress settings, and expected weight must be positive")
    return args


def main():
    args = parse_args()
    identity = target_identity(args.pid)
    weight_path = Path(identity["weight_path"])
    original = int(weight_path.read_text(encoding="utf-8").strip())
    if original != args.expected_weight:
        raise RuntimeError("cpu.weight is %d, expected %d" % (original, args.expected_weight))
    boosted = min(original * 2, 10000)
    output_dir = args.output_dir or Path("experiment-results") / datetime.now(timezone.utc).strftime("agent-%Y%m%d-%H%M%S")
    stress_name = "granite-agent-exp-%d-%d" % (args.pid, int(time.time()))
    loop = "for i in {1..%d}; do (while :; do :; done) & done; wait" % args.stress_workers
    stress_command = ["docker", "run", "-d", "--rm", "--pull=never",
                      "--name", stress_name, "--cpu-shares", str(args.stress_shares),
                      args.stress_image, "timeout", "%ds" % args.stress_seconds,
                      "bash", "-c", loop]
    manifest = {"started_at": utc_now(), "pid": args.pid, "target": identity,
                "model": args.model, "url": args.url, "agent_url": args.agent_url,
                "original_weight": original, "expected_boost_weight": boosted,
                "requests": args.requests, "concurrency": args.concurrency,
                "max_tokens": args.max_tokens, "stress_command": stress_command,
                "host": platform.uname()._asdict(),
                "granite_revision": optional_command(["git", "-c", "safe.directory=" + str(Path.cwd()),
                                                         "rev-parse", "HEAD"])}
    if args.dry_run:
        print(json.dumps(manifest, indent=2))
        return
    if os.geteuid() != 0:
        raise RuntimeError("run with sudo to manage Docker")
    status = read_status(args.agent_url)
    thresholds = status["thresholds"]
    manifest["policy_thresholds"] = thresholds
    output_dir.mkdir(parents=True, exist_ok=False)
    write_json(output_dir / "manifest.json", manifest)
    (output_dir / "recovery.txt").write_text(
        "The runner never writes cpu.weight. If Granite or the host is killed, check the\n"
        "weight and restore it only if this trial left the expected boost active:\n"
        "sudo sh -c 'printf \"%d\\n\" > %s'\n" % (original, weight_path) +
        "sudo docker stop %s\n" % stress_name, encoding="utf-8")
    stop = threading.Event()
    thread = threading.Thread(target=monitor, args=(stop, output_dir / "timeline.jsonl",
                                                   weight_path, args.agent_url), daemon=True)
    stress_started = False
    try:
        if args.warmup_requests:
            print("Warming up vLLM and checking server TTFT", flush=True)
            run_benchmark(args, output_dir / "warmup", args.warmup_requests)
        checked_command(stress_command)
        stress_started = True
        time.sleep(2)
        if not stress_running(stress_name) or stress_cpu(stress_name) < args.min_stress_cpu:
            raise RuntimeError("CPU contender is not active at the required level")
        thread.start()
        print("Recording agent-controlled trial under CPU contention", flush=True)
        run_benchmark(args, output_dir / "load", args.requests)
        if target_identity(args.pid) != identity:
            raise RuntimeError("target process identity or cgroup changed")
        if not stress_running(stress_name):
            raise RuntimeError("CPU contender stopped during load")
        deadline = time.monotonic() + 45
        while int(weight_path.read_text(encoding="utf-8").strip()) != original and time.monotonic() < deadline:
            time.sleep(1)
        time.sleep(2)  # Capture the final agent report after weight restoration.
    finally:
        stop.set()
        if thread.is_alive():
            thread.join(timeout=3)
        if stress_started:
            subprocess.run(["docker", "stop", "--time", "2", stress_name],
                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL, check=False)
    timeline = [json.loads(line) for line in (output_dir / "timeline.jsonl").read_text().splitlines()]
    requests = [json.loads(line) for line in (output_dir / "load" / "requests.jsonl").read_text().splitlines()]
    result = analyze(timeline, requests, original, boosted, thresholds)
    write_json(output_dir / "analysis.json", result)
    print(json.dumps(result, indent=2), flush=True)
    if not result["apply_weight_verified"]:
        raise RuntimeError("agent apply/weight increase not observed; inspect timeline.jsonl")
    if not result["rollback_weight_verified"] or result["final_weight"] != original:
        raise RuntimeError("agent rollback/weight restoration not observed; inspect recovery.txt")
    print("Results saved in %s" % output_dir, flush=True)


if __name__ == "__main__":
    def interrupt(signum, _frame):
        raise KeyboardInterrupt("received signal %d" % signum)

    signal.signal(signal.SIGTERM, interrupt)
    if hasattr(signal, "SIGHUP"):
        signal.signal(signal.SIGHUP, interrupt)
    try:
        main()
    except (KeyboardInterrupt, OSError, RuntimeError, ValueError) as exc:
        print("experiment failed: %s" % exc, file=sys.stderr)
        sys.exit(1)
