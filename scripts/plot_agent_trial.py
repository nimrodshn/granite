#!/usr/bin/env python3
"""Plot the recorded T4 agent trial. Requires Matplotlib."""

import json
from pathlib import Path

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt


ROOT = Path(__file__).resolve().parents[1]
DATA = ROOT / "docs/experiments/2026-11-30-t4-agent-trial.json"
OUTPUT = ROOT / "docs/experiments/2026-11-30-t4-agent-trial.png"


def main():
    record = json.loads(DATA.read_text(encoding="utf-8"))
    by_weight = record["results"]["by_weight"]
    weights = ("100", "200")
    colors = ("#4C78A8", "#F58518")

    fig, axes = plt.subplots(1, 2, figsize=(10, 4.5), dpi=160)
    panels = (
        ("Server-side p95 TTFT", "Milliseconds", "request_server_ttft_p95_seconds", 1000,
         "stable_requests", "requests"),
        ("Mean CPU runnable wait", "Microseconds", "mean_runnable_delay_seconds", 1_000_000,
         "valid_intervals_excluding_transitions", "intervals"),
    )
    for ax, (title, unit, field, scale, count_field, count_unit) in zip(axes, panels):
        values = [by_weight[weight][field] * scale for weight in weights]
        bars = ax.bar(weights, values, color=colors, width=0.55)
        ax.set_title(title, loc="left", fontsize=12, weight="bold")
        ax.set_ylabel(unit)
        ax.set_xlabel("cpu.weight")
        ax.set_ylim(0, max(values) * 1.37)
        for spine in ("top", "right"):
            ax.spines[spine].set_visible(False)
        ax.yaxis.grid(True, color="#e1e5e9", linewidth=0.7)
        ax.set_axisbelow(True)
        for bar, weight, value in zip(bars, weights, values):
            count = by_weight[weight][count_field]
            ax.text(bar.get_x() + bar.get_width() / 2, value + max(values) * 0.025,
                    f"{value:.2f}\n{count} {count_unit}", ha="center", va="bottom", fontsize=9)

    reduction = 100 * (1 - by_weight["200"]["request_server_ttft_p95_seconds"] /
                       by_weight["100"]["request_server_ttft_p95_seconds"])
    fig.suptitle(f"T4 agent trial: observed {reduction:.1f}% lower server p95 TTFT",
                 fontsize=14, weight="bold", y=0.98)
    fig.text(0.5, 0.025,
             "Two agent-controlled trials · non-randomized comparison · values supplied from the VM",
             ha="center", fontsize=9, color="#4d5966")
    fig.tight_layout(rect=(0, 0.07, 1, 0.91), w_pad=3)
    fig.savefig(OUTPUT, dpi=160, facecolor="white")
    plt.close(fig)


if __name__ == "__main__":
    main()
