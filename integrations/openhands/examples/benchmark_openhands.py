#!/usr/bin/env python3
"""
OpenHands Runtime Benchmark Suite: FastVMRuntime vs. OpenHands Default Options.

Measures and compares:
  1. Sandbox Session Startup (`connect()`)
  2. Per-Action Execution Latency (`IPythonRunCellAction` & `CmdRunAction`)
  3. 5-Branch MCTS / Tree-of-Thoughts Rollout (`FastVMRuntime.branch()` vs.
     OpenHands Default Container / Sequential State Re-initialization)
"""

from __future__ import annotations

import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import math
import os
import shutil
import subprocess
import sys
import time
from typing import Any, Callable

sys.path.insert(0, os.path.abspath(os.path.join(os.path.dirname(__file__), "../../..")))

from integrations.openhands import (
    CmdRunAction,
    FastVMRuntime,
    FileReadAction,
    FileWriteAction,
    IPythonRunCellAction,
)
from integrations.openhands.fastvm_runtime import OPENHANDS_AVAILABLE


def compute_stats(label: str, isolation: str, samples_ms: list[float]) -> dict[str, Any]:
    s = sorted(samples_ms)
    n = len(s)

    def pct(p: float) -> float:
        if n == 0:
            return 0.0
        idx = min(n - 1, max(0, math.ceil((p / 100.0) * n) - 1))
        return s[idx]

    return {
        "label": label,
        "isolation": isolation,
        "runs": n,
        "min_ms": round(s[0], 2) if n else 0.0,
        "p50_ms": round(pct(50), 2),
        "p95_ms": round(pct(95), 2),
        "p99_ms": round(pct(99), 2),
        "max_ms": round(s[-1], 2) if n else 0.0,
    }


def time_samples(fn: Callable[[], Any], runs: int, warmup: int = 2) -> list[float]:
    for _ in range(warmup):
        fn()
    samples: list[float] = []
    for _ in range(runs):
        t0 = time.perf_counter()
        fn()
        samples.append((time.perf_counter() - t0) * 1000.0)
    return samples


def check_docker_available() -> bool:
    if not shutil.which("docker"):
        return False
    try:
        res = subprocess.run(
            ["docker", "info"],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            timeout=3.0,
        )
        return res.returncode == 0
    except Exception:
        return False


def main() -> None:
    parser = argparse.ArgumentParser(
        description="Benchmark OpenHands FastVMRuntime vs OpenHands Default Runtimes"
    )
    parser.add_argument(
        "--url",
        default=os.environ.get("SANDBOX_API_URL", "http://localhost:8080"),
        help="FastVM (airboxd) HTTP control plane URL",
    )
    parser.add_argument("--runs", type=int, default=25, help="Number of benchmark iterations")
    parser.add_argument(
        "--docker-image",
        default="python:3.10-slim",
        help="Docker image used for OpenHands DockerRuntime comparison",
    )
    args = parser.parse_args()

    print("================================================================================")
    print("⚡ OPENHANDS RUNTIME BENCHMARK: FastVMRuntime vs. OpenHands Default Options")
    print(f"    Native openhands-ai package installed: {OPENHANDS_AVAILABLE}")
    print(f"    FastVM Control Plane URL:              {args.url}")
    print(f"    Iterations per workload:               {args.runs}")
    print("================================================================================\n")

    docker_ok = check_docker_available()
    if docker_ok:
        print(f"==> Ensuring Docker image '{args.docker_image}' is pulled...")
        subprocess.run(
            ["docker", "pull", "-q", args.docker_image],
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )

    # --------------------------------------------------------------------------
    # 1. Per-Action Execution Latency (IPythonRunCellAction)
    # --------------------------------------------------------------------------
    print(f"==> [1/3] Benchmarking OpenHands IPythonRunCellAction ({args.runs} runs)...")
    fastvm_rt = FastVMRuntime(base_url=args.url, sandbox_id="oh-bench-ipython")
    fastvm_rt.connect_sync()

    action_stats: list[dict[str, Any]] = []

    fastvm_action_samples = time_samples(
        lambda: fastvm_rt.run_ipython(IPythonRunCellAction(code="print(2 + 2)")),
        runs=args.runs,
    )
    action_stats.append(
        compute_stats(
            "OpenHands + FastVMRuntime (Warm Pool)",
            "Hardware KVM (Firecracker + AF_VSOCK)",
            fastvm_action_samples,
        )
    )

    # OpenHands CLIRuntime / LocalRuntime equivalent (spawns python3 subprocess per action)
    local_cli_samples = time_samples(
        lambda: subprocess.run(
            [sys.executable, "-c", "print(2 + 2)"],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            check=True,
        ),
        runs=args.runs,
    )
    action_stats.append(
        compute_stats(
            "OpenHands CLIRuntime / LocalSubprocess",
            "None (Host Process / No Isolation)",
            local_cli_samples,
        )
    )

    if docker_ok:
        # OpenHands Docker container per-sandbox execution
        docker_samples = time_samples(
            lambda: subprocess.run(
                [
                    "docker",
                    "run",
                    "--rm",
                    "--network",
                    "none",
                    args.docker_image,
                    "python3",
                    "-c",
                    "print(2 + 2)",
                ],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                check=True,
            ),
            runs=args.runs,
        )
        action_stats.append(
            compute_stats(
                "OpenHands DockerRuntime (Container Boundary)",
                "Shared Host Kernel (Docker runc)",
                docker_samples,
            )
        )

    fastvm_rt.close()

    # --------------------------------------------------------------------------
    # 2. Sandbox Session Initialization + Multi-Action Turn
    #    (connect + FileWriteAction + IPythonRunCellAction + FileReadAction + close)
    # --------------------------------------------------------------------------
    print(f"==> [2/3] Benchmarking Full OpenHands Multi-Action Turn ({args.runs} runs)...")

    def run_fastvm_turn() -> None:
        rt = FastVMRuntime(base_url=args.url)
        rt.connect_sync()
        rt.write(FileWriteAction(path="/tmp/oh_bench.py", content="val = 21 * 2\n"))
        rt.run_ipython(IPythonRunCellAction(code="x = 42; print(x)"))
        rt.read(FileReadAction(path="/tmp/oh_bench.py"))
        rt.close()

    turn_stats: list[dict[str, Any]] = []
    fastvm_turn_samples = time_samples(run_fastvm_turn, runs=args.runs)
    turn_stats.append(
        compute_stats(
            "OpenHands + FastVMRuntime (Full Session Turn)",
            "Hardware KVM (Firecracker Warm Pool)",
            fastvm_turn_samples,
        )
    )

    if docker_ok:
        def run_docker_turn() -> None:
            subprocess.run(
                [
                    "docker",
                    "run",
                    "--rm",
                    "--network",
                    "none",
                    args.docker_image,
                    "python3",
                    "-c",
                    "import pathlib; p=pathlib.Path('/tmp/oh_bench.py'); p.write_text('val = 21 * 2\\n'); x = 42; print(x); _ = p.read_text()",
                ],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                check=True,
            )

        docker_turn_samples = time_samples(run_docker_turn, runs=args.runs)
        turn_stats.append(
            compute_stats(
                "OpenHands DockerRuntime (Container Session Turn)",
                "Shared Host Kernel (Docker runc)",
                docker_turn_samples,
            )
        )

    # --------------------------------------------------------------------------
    # 3. 5-Branch MCTS / Tree-of-Thoughts Rollout Benchmark
    # --------------------------------------------------------------------------
    print(f"==> [3/3] Benchmarking 5-Branch MCTS Speculative Rollout ({min(args.runs, 15)} runs)...")
    mcts_runs = min(args.runs, 15)
    mcts_stats: list[dict[str, Any]] = []

    parent_rt = FastVMRuntime(base_url=args.url, sandbox_id="oh-mcts-bench-parent")
    parent_rt.connect_sync()
    parent_rt.run_ipython(
        IPythonRunCellAction(
            code=(
                "items = list(range(100))\n"
                "target = sum(items)\n"
                "def solve(arr): return sum(arr)\n"
            )
        )
    )

    def run_fastvm_mcts_5_branches() -> None:
        branches = [parent_rt.branch() for _ in range(5)]
        with ThreadPoolExecutor(max_workers=5) as pool:
            list(
                pool.map(
                    lambda b: b.run_ipython(
                        IPythonRunCellAction(code="assert solve(items) == target; print('OK')")
                    ),
                    branches,
                )
            )
        for b in branches:
            b.close()

    fastvm_mcts_samples = time_samples(run_fastvm_mcts_5_branches, runs=mcts_runs, warmup=1)
    parent_rt.close()
    mcts_stats.append(
        compute_stats(
            "FastVMRuntime.branch() (5 Parallel CoW Forks)",
            "Hardware KVM (Snapshot + State Hydration)",
            fastvm_mcts_samples,
        )
    )

    # Traditional sequential re-setup across 5 isolated subprocesses / containers
    def run_local_sequential_5_rollouts() -> None:
        for _ in range(5):
            subprocess.run(
                [
                    sys.executable,
                    "-c",
                    "items = list(range(100)); target = sum(items); solve = lambda arr: sum(arr); assert solve(items) == target",
                ],
                stdout=subprocess.PIPE,
                stderr=subprocess.PIPE,
                check=True,
            )

    local_mcts_samples = time_samples(run_local_sequential_5_rollouts, runs=mcts_runs, warmup=1)
    mcts_stats.append(
        compute_stats(
            "OpenHands CLIRuntime (5 Sequential Re-runs)",
            "None (5x Host Process Spawn, No Branching)",
            local_mcts_samples,
        )
    )

    if docker_ok:
        def run_docker_5_rollouts() -> None:
            for _ in range(5):
                subprocess.run(
                    [
                        "docker",
                        "run",
                        "--rm",
                        "--network",
                        "none",
                        args.docker_image,
                        "python3",
                        "-c",
                        "items = list(range(100)); target = sum(items); solve = lambda arr: sum(arr); assert solve(items) == target",
                    ],
                    stdout=subprocess.PIPE,
                    stderr=subprocess.PIPE,
                    check=True,
                )

        docker_mcts_samples = time_samples(run_docker_5_rollouts, runs=max(3, mcts_runs // 2), warmup=1)
        mcts_stats.append(
            compute_stats(
                "OpenHands DockerRuntime (5 Isolated Containers)",
                "Shared Host Kernel (5x Container Spin-up)",
                docker_mcts_samples,
            )
        )

    # Render Markdown Tables
    def print_table(title: str, rows: list[dict[str, Any]]) -> None:
        base = rows[0]["p50_ms"]
        print(f"\n### {title}\n")
        print(
            "| OpenHands Runtime Option | Isolation Boundary | Min (ms) | P50 (ms) | P95 (ms) | P99 (ms) | Speedup vs FastVM |"
        )
        print("| :--- | :--- | :---: | :---: | :---: | :---: | :---: |")
        for idx, r in enumerate(rows):
            ratio = r["p50_ms"] / base if base > 0 else 1.0
            rel = "**1.0x (Baseline)**" if idx == 0 else f"`{ratio:.1f}x slower`"
            p50_s = f"**`{r['p50_ms']:.2f} ms`**" if idx == 0 else f"`{r['p50_ms']:.2f} ms`"
            p95_s = f"**`{r['p95_ms']:.2f} ms`**" if idx == 0 else f"`{r['p95_ms']:.2f} ms`"
            print(
                f"| **{r['label']}** | {r['isolation']} | `{r['min_ms']:.2f} ms` | {p50_s} | {p95_s} | `{r['p99_ms']:.2f} ms` | {rel} |"
            )

    print_table("1. Single-Action Latency (`IPythonRunCellAction`)", action_stats)
    print_table("2. Multi-Action Agent Turn (`connect` + `write` + `run_ipython` + `read` + `close`)", turn_stats)
    print_table("3. 5-Way MCTS / Tree-of-Thoughts Candidate Patch Evaluation", mcts_stats)
    print("")


if __name__ == "__main__":
    main()
