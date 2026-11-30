import contextlib
import io
import json
from pathlib import Path
from types import SimpleNamespace
import tempfile
import unittest
from unittest.mock import patch

import agent_experiment
import benchmark


THRESHOLDS = {"ttft_slo_seconds": .015, "itl_slo_seconds": .05,
              "min_runnable_delay_seconds": .00001, "max_gpu_utilization": 1,
              "min_samples": 20, "consecutive_intervals": 3}


class FakeStream:
    def __enter__(self):
        return self

    def __exit__(self, *_args):
        return False

    def __iter__(self):
        return iter([
            b'data: {"choices":[{"text":"A","finish_reason":null}],"system_fingerprint":"vllm-test"}\n',
            b'data: {"choices":[{"text":"B","finish_reason":"length"}]}\n',
            b'data: {"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":2},"metrics":{"time_to_first_token_ms":12.3}}\n',
            b'data: [DONE]\n',
        ])


class ExperimentTest(unittest.TestCase):
    def test_benchmark_records_client_and_server_timing(self):
        with tempfile.TemporaryDirectory() as directory:
            details = Path(directory) / "requests.jsonl"

            def open_stream(request, timeout):
                self.assertEqual(json.loads(request.data)["stream_options"], {"include_usage": True})
                self.assertGreater(timeout, 0)
                return FakeStream()

            output = io.StringIO()
            argv = ["benchmark.py", "--model", "test-model", "--requests", "3",
                    "--concurrency", "2", "--details-file", str(details)]
            with patch("benchmark.urllib.request.urlopen", side_effect=open_stream), \
                    patch("sys.argv", argv), contextlib.redirect_stdout(output):
                benchmark.main()
            summary = json.loads(output.getvalue())
            records = [json.loads(line) for line in details.read_text().splitlines()]
            self.assertEqual(summary["completed"], 3)
            self.assertEqual(summary["server_ttft_seconds"]["0.95"], .0123)
            self.assertEqual(summary["completion_tokens"], 6)
            self.assertEqual({r["request_id"] for r in records}, {0, 1, 2})
            self.assertTrue(all(r["started_at_epoch"] <= r["first_content_at_epoch"]
                                <= r["finished_at_epoch"] for r in records))

    def test_analysis_matches_agent_actions_to_weight_and_server_latency(self):
        timeline = []
        for index, (weight, delay, ttft, action) in enumerate([
                (100, .00002, .04, "observe"), (200, .00003, .03, "apply"),
                (200, .00004, .025, "hold"), (100, .00005, .045, "rollback")]):
            timeline.append({"captured_at_epoch": 100 + index * 10, "weight": weight,
                             "report": {"thresholds": THRESHOLDS,
                                        "observation": {"at": "t%d" % index,
                                         "valid": True, "requests_per_second": 1.3,
                                         "scheduling_samples": 100, "gpu_utilization": 1,
                                         "itl_p95_seconds": .0095,
                                         "mean_runnable_delay_seconds": delay,
                                         "ttft_p95_seconds": ttft},
                                        "decision": {"action": action}}})
        timeline.append({"captured_at_epoch": 132, "weight": 100,
                         "report": timeline[-1]["report"]})
        timeline.insert(1, {"captured_at_epoch": 103, "weight": 100})
        timeline.insert(3, {"captured_at_epoch": 113, "weight": 200})
        requests = [{"started_at_epoch": 101, "finished_at_epoch": 102,
                     "server_ttft_seconds": .04, "ttft_seconds": .05},
                    {"started_at_epoch": 111, "finished_at_epoch": 112,
                     "server_ttft_seconds": .03, "ttft_seconds": .04}]
        result = agent_experiment.analyze(timeline, requests, 100, 200, THRESHOLDS)
        self.assertTrue(result["apply_weight_verified"])
        self.assertTrue(result["rollback_weight_verified"])
        self.assertEqual(result["policy_gates"]["all_gates"], 4)
        self.assertEqual(result["by_weight"]["100"]["stable_requests"], 1)
        self.assertEqual(result["by_weight"]["200"]["stable_requests"], 1)
        self.assertAlmostEqual(result["observed_server_p95_reduction_fraction"], .25)

    def test_policy_gate_streak_resets_on_missing_telemetry(self):
        timeline = []
        for index, valid in enumerate([True, False, True, True]):
            timeline.append({"captured_at_epoch": 100 + index * 5, "weight": 100,
                             "report": {"thresholds": THRESHOLDS, "observation": {
                                 "at": "t%d" % index, "valid": valid,
                                 "requests_per_second": 1.3 if valid else 0,
                                 "scheduling_samples": 100, "ttft_p95_seconds": .8,
                                 "itl_p95_seconds": .08, "mean_runnable_delay_seconds": .01,
                                 "gpu_utilization": .5},
                                 "decision": {"action": "observe"}}})
        gates = agent_experiment.analyze(timeline, [], 100, 200, THRESHOLDS)["policy_gates"]
        self.assertEqual(gates["all_gates"], 3)
        self.assertEqual(gates["longest_consecutive_all_gates"], 2)

    def test_server_timing_is_required(self):
        summary = {"completed": 2, "errors": [], "server_ttft_seconds": None}
        with self.assertRaisesRegex(RuntimeError, "--enable-per-request-metrics"):
            agent_experiment.validate_summary(summary, 2)

    def test_load_failure_stops_stress_without_writing_weight(self):
        with tempfile.TemporaryDirectory() as directory:
            weight = Path(directory) / "cpu.weight"
            weight.write_text("100\n")
            identity = {"start_time": "1", "membership": "/test",
                        "cgroup": directory, "weight_path": str(weight)}
            args = SimpleNamespace(pid=123, model="test", url="http://localhost:8000",
                                   agent_url="http://localhost:8081/status", prompt="test",
                                   requests=2, concurrency=1, max_tokens=2, timeout=1,
                                   warmup_requests=0, stress_workers=1, stress_shares=8192,
                                   stress_seconds=60, min_stress_cpu=100,
                                   stress_image="ubuntu:latest", expected_weight=100,
                                   output_dir=Path(directory) / "results", dry_run=False)

            def failed_benchmark(_args, _output_dir, _requests):
                self.assertEqual(weight.read_text(), "100\n")
                raise RuntimeError("injected load failure")

            with patch("agent_experiment.parse_args", return_value=args), \
                    patch("agent_experiment.target_identity", return_value=identity), \
                    patch("agent_experiment.os.geteuid", return_value=0), \
                    patch("agent_experiment.read_status", return_value={
                        "enforcement_enabled": True, "thresholds": THRESHOLDS}), \
                    patch("agent_experiment.checked_command", return_value="container-id"), \
                    patch("agent_experiment.stress_running", return_value=True), \
                    patch("agent_experiment.stress_cpu", return_value=398), \
                    patch("agent_experiment.monitor"), \
                    patch("agent_experiment.run_benchmark", side_effect=failed_benchmark), \
                    patch("agent_experiment.time.sleep"), \
                    patch("agent_experiment.subprocess.run") as docker_stop:
                with self.assertRaisesRegex(RuntimeError, "injected load failure"):
                    agent_experiment.main()
            self.assertEqual(weight.read_text(), "100\n")
            self.assertEqual(docker_stop.call_args.args[0][:2], ["docker", "stop"])


if __name__ == "__main__":
    unittest.main()
