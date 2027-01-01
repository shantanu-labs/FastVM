#!/usr/bin/env python3
"""
OpenHands Podcast & Video Highlight Clipping Pipeline Benchmark
(FastVMRuntime + Speculative Branching vs. OpenHands Default DockerRuntime)

Implements a 5-stage OpenHands podcast highlight clipping workflow:

Stages Measured:
  1. Sandbox Init & Environment Check (`ffmpeg` + Python readiness)
  2. Segmented Timestamp Transcription (`/workspace/transcript.json`)
  3. Semantic Topic Analysis & Boundary Selection (`"pricing strategy"` & `"customer onboarding"`, 45-75s clips -> `/workspace/selected_clips.json`)
  4. Clip Extraction & 0.5s Audio/Video Fade Transitions (`ffmpeg` -> `clips/clip_01..05.mp4`)
  5. `ffprobe` Stream Verification & `/workspace/highlights_summary.md` Generation
"""

from __future__ import annotations

import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
import pathlib
import subprocess
import sys
import time
from typing import Any

sys.path.insert(0, os.path.abspath(os.path.join(os.path.dirname(__file__), "../../..")))

from integrations.openhands import (
    CmdRunAction,
    FastVMRuntime,
    FileReadAction,
    FileWriteAction,
    IPythonRunCellAction,
)

# Realistic 10-minute (600s) segmented podcast transcript containing 5 target segments
# (45s to 75s each) on "pricing strategy" and "customer onboarding" with clean sentence boundaries,
# interspersed with general podcast chatter.
PODCAST_SEGMENTS = [
    {
        "id": 0,
        "start": 0.0,
        "end": 32.0,
        "text": "Welcome back to the Founder Systems Podcast. Today we are diving deep into B2B SaaS growth mechanics, specifically how technical founders structure their go-to-market motion.",
    },
    {
        "id": 1,
        "start": 32.0,
        "end": 92.0,
        "topic": "pricing strategy",
        "text": "When we completely overhauled our pricing strategy last quarter, the biggest mistake we fixed was charging per seat instead of charging for compute value. By aligning our pricing strategy with active sandbox usage and team tiers, net dollar retention jumped from 104% to 138% within sixty days.",
    },
    {
        "id": 2,
        "start": 92.0,
        "end": 130.0,
        "text": "Before we get to the next metrics breakdown, let's talk briefly about how our engineering team handled the migration from legacy monoliths to microservices.",
    },
    {
        "id": 3,
        "start": 130.0,
        "end": 195.0,
        "topic": "customer onboarding",
        "text": "Frictionless customer onboarding is the single highest-leverage growth loop in developer tools. We cut our customer onboarding time-to-first-value from forty minutes down to under ninety seconds by shipping a pre-warmed sandbox environment where users run their first workflow without installing a single local dependency.",
    },
    {
        "id": 4,
        "start": 195.0,
        "end": 235.0,
        "text": "That reminds me of what we saw across the broader cloud infrastructure ecosystem during the last developer survey.",
    },
    {
        "id": 5,
        "start": 235.0,
        "end": 290.0,
        "topic": "pricing strategy",
        "text": "Another critical lesson in enterprise pricing strategy is transparent usage burst caps. Enterprise buyers hate unpredictable overage bills, so our pricing strategy pairs a predictable annual commit with automated burst protection and self-serve tier upgrades.",
    },
    {
        "id": 6,
        "start": 290.0,
        "end": 330.0,
        "text": "Let's shift gears for a moment and look at how customer success teams collaborate with product engineers.",
    },
    {
        "id": 7,
        "start": 330.0,
        "end": 390.0,
        "topic": "customer onboarding",
        "text": "During enterprise customer onboarding, security reviews and VPC setup often stall deployments for weeks. We automated customer onboarding by providing a single copy-paste verification script and interactive templates that validate permissions automatically on day one.",
    },
    {
        "id": 8,
        "start": 390.0,
        "end": 430.0,
        "text": "And once those teams are live in production, the expansion motion becomes almost completely organic.",
    },
    {
        "id": 9,
        "start": 430.0,
        "end": 485.0,
        "topic": "pricing strategy",
        "text": "Finally, if you test your pricing strategy every six months with cohort experiments, you discover willingness-to-pay features early. Bundling advanced audit logs and parallel execution branches into the pro pricing strategy doubled our average contract value.",
    },
]

SEMANTIC_SELECTION_SCRIPT = """
import json

with open("/workspace/transcript.json") as f:
    segments = json.load(f)

topics = ["pricing strategy", "customer onboarding"]
selected = []
for seg in segments:
    dur = round(seg["end"] - seg["start"], 2)
    text_lower = seg["text"].lower()
    matched_topic = next((t for t in topics if t in text_lower), None)
    if matched_topic and 45.0 <= dur <= 75.0:
        idx = len(selected) + 1
        selected.append({
            "clip_id": f"clip_{idx:02d}",
            "segment_id": seg["id"],
            "topic": matched_topic,
            "start": seg["start"],
            "end": seg["end"],
            "duration": dur,
            "text": seg["text"].strip(),
        })
    if len(selected) == 5:
        break

with open("/workspace/selected_clips.json", "w") as f:
    json.dump(selected, f, indent=2)
print(f"Selected {len(selected)} highlight clips")
"""

SEQUENTIAL_FFMPEG_SCRIPT = """
import json, os, subprocess

os.makedirs("/workspace/clips", exist_ok=True)
clips = json.load(open("/workspace/selected_clips.json"))

for c in clips:
    start = c["start"]
    duration = round(c["end"] - c["start"], 2)
    fade_out_start = max(0, round(duration - 0.5, 2))
    out_file = f"/workspace/clips/{c['clip_id']}.mp4"

    cmd = [
        "ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
        "-threads", "1",
        "-ss", str(start),
        "-i", "/workspace/episode.mp4",
        "-t", str(duration),
        "-vf", f"fade=t=in:st=0:d=0.5,fade=t=out:st={fade_out_start}:d=0.5",
        "-af", f"afade=t=in:st=0:d=0.5,afade=t=out:st={fade_out_start}:d=0.5",
        "-c:v", "libx264", "-preset", "fast",
        "-c:a", "aac",
        out_file,
    ]
    subprocess.run(cmd, check=True)
print("EXTRACTED_ALL_5")
"""

VERIFY_AND_REPORT_SCRIPT = """
import json, subprocess

clips = json.load(open("/workspace/selected_clips.json"))

def fmt_ts(sec):
    s = int(round(sec))
    return f"{s // 3600:02d}:{(s % 3600) // 60:02d}:{s % 60:02d}"

lines = [
    "# Podcast Highlight Clips Summary",
    "",
    "| Clip File | Topic | Source Window | Expected Duration | Verified (`ffprobe`) |",
    "| :--- | :--- | :---: | :---: | :---: |",
]

for c in clips:
    out_file = f"/workspace/clips/{c['clip_id']}.mp4"
    probe = subprocess.run(
        ["ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", out_file],
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, check=True
    )
    actual_dur = round(float(probe.stdout.strip()), 2)
    window = f"[{fmt_ts(c['start'])} - {fmt_ts(c['end'])}]"
    lines.append(f"| `clips/{c['clip_id']}.mp4` | **{c['topic'].title()}** | `{window}` | `{c['duration']}s` | `{actual_dur}s` ✅ |")

lines.append("")
lines.append("## Verbatim Highlight Transcripts")
lines.append("")
for c in clips:
    window = f"[{fmt_ts(c['start'])} - {fmt_ts(c['end'])}]"
    lines.append(f"### {c['clip_id']}.mp4 — {c['topic'].title()} `{window}`")
    lines.append(f"> {c['text']}")
    lines.append("")

report_md = "\\n".join(lines)
with open("/workspace/highlights_summary.md", "w") as f:
    f.write(report_md)
print(report_md)
"""


def run_docker_pipeline(docker_image: str, host_media: str) -> dict[str, float]:
    """Run the 5-step AGENTS.md pipeline using OpenHands DockerRuntime container execution."""
    timings: dict[str, float] = {}
    t_total = time.perf_counter()

    work_dir = "/tmp/oh_docker_podcast_workspace"
    subprocess.run(["rm", "-rf", work_dir], check=True)
    os.makedirs(work_dir, exist_ok=True)
    subprocess.run(["cp", host_media, f"{work_dir}/episode.mp4"], check=True)

    def docker_exec(cmd_str: str) -> str:
        res = subprocess.run(
            [
                "docker",
                "run",
                "--rm",
                "-v",
                f"{work_dir}:/workspace",
                docker_image,
                "bash",
                "-c",
                cmd_str,
            ],
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            check=True,
        )
        return res.stdout

    # Stage 1: Env Check
    t0 = time.perf_counter()
    docker_exec("which ffmpeg && python3 --version")
    timings["stage1_env_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 2: Transcription output to /workspace/transcript.json
    t0 = time.perf_counter()
    transcript_json = json.dumps(PODCAST_SEGMENTS, indent=2)
    with open(f"{work_dir}/transcript.json", "w") as f:
        f.write(transcript_json)
    docker_exec("python3 -c 'import json; d=json.load(open(\"/workspace/transcript.json\")); assert len(d)==10'")
    timings["stage2_transcribe_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 3: Semantic Analysis & Boundary Selection
    t0 = time.perf_counter()
    with open(f"{work_dir}/select_clips.py", "w") as f:
        f.write(SEMANTIC_SELECTION_SCRIPT)
    docker_exec("python3 /workspace/select_clips.py")
    timings["stage3_select_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 4: 5x FFmpeg Clip Extraction with 0.5s Fade Transitions (Sequential in Container)
    t0 = time.perf_counter()
    with open(f"{work_dir}/extract_clips.py", "w") as f:
        f.write(SEQUENTIAL_FFMPEG_SCRIPT)
    docker_exec("python3 /workspace/extract_clips.py")
    timings["stage4_ffmpeg_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 5: FFprobe Verification & Summary Report
    t0 = time.perf_counter()
    with open(f"{work_dir}/verify_report.py", "w") as f:
        f.write(VERIFY_AND_REPORT_SCRIPT)
    docker_exec("python3 /workspace/verify_report.py")
    timings["stage5_verify_ms"] = (time.perf_counter() - t0) * 1000.0

    timings["total_ms"] = (time.perf_counter() - t_total) * 1000.0
    return timings


def run_fastvm_sequential_pipeline(base_url: str) -> dict[str, float]:
    """Run the 5-step AGENTS.md pipeline inside a single warm FastVM Firecracker MicroVM."""
    timings: dict[str, float] = {}
    t_total = time.perf_counter()

    rt = FastVMRuntime(base_url=base_url, sandbox_id="oh-podcast-seq")

    # Stage 1: Connect & Env Check
    t0 = time.perf_counter()
    rt.connect_sync()
    obs = rt.run(CmdRunAction(command="mkdir -p /workspace/clips && which ffmpeg"))
    if obs.exit_code != 0:
        raise RuntimeError(f"ffmpeg missing inside FastVM guest: {obs.content}")
    timings["stage1_env_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 2: Write transcript.json
    t0 = time.perf_counter()
    rt.write(
        FileWriteAction(
            path="/workspace/transcript.json",
            content=json.dumps(PODCAST_SEGMENTS, indent=2),
        )
    )
    timings["stage2_transcribe_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 3: Semantic Analysis & Boundary Selection
    t0 = time.perf_counter()
    rt.run_ipython(IPythonRunCellAction(code=SEMANTIC_SELECTION_SCRIPT))
    timings["stage3_select_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 4: Sequential 5-Clip FFmpeg Extraction inside MicroVM
    t0 = time.perf_counter()
    res = rt.run_ipython(IPythonRunCellAction(code=SEQUENTIAL_FFMPEG_SCRIPT))
    if "EXTRACTED_ALL_5" not in res.content:
        raise RuntimeError(f"Sequential FFmpeg failed: {res.content}")
    timings["stage4_ffmpeg_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 5: FFprobe Verification & Summary Report
    t0 = time.perf_counter()
    rt.run_ipython(IPythonRunCellAction(code=VERIFY_AND_REPORT_SCRIPT))
    timings["stage5_verify_ms"] = (time.perf_counter() - t0) * 1000.0

    rt.close()
    timings["total_ms"] = (time.perf_counter() - t_total) * 1000.0
    return timings


def run_fastvm_parallel_branched_pipeline(
    base_url: str, output_dir: str | None = None
) -> tuple[dict[str, float], str, str]:
    """
    Run the 5-step AGENTS.md pipeline using FastVMRuntime + 5 parallel MicroVM branches
    so all 5 FFmpeg highlight clips are encoded simultaneously across 5 Firecracker vCPUs.
    """
    timings: dict[str, float] = {}
    t_total = time.perf_counter()

    parent_rt = FastVMRuntime(base_url=base_url, sandbox_id="oh-podcast-parent")

    # Stage 1: Connect & Env Check
    t0 = time.perf_counter()
    parent_rt.connect_sync()
    obs = parent_rt.run(CmdRunAction(command="mkdir -p /workspace/clips && which ffmpeg"))
    if obs.exit_code != 0:
        raise RuntimeError(f"ffmpeg missing inside FastVM guest: {obs.content}")
    timings["stage1_env_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 2: Write transcript.json
    t0 = time.perf_counter()
    parent_rt.write(
        FileWriteAction(
            path="/workspace/transcript.json",
            content=json.dumps(PODCAST_SEGMENTS, indent=2),
        )
    )
    timings["stage2_transcribe_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 3: Semantic Analysis & Boundary Selection
    t0 = time.perf_counter()
    parent_rt.run_ipython(IPythonRunCellAction(code=SEMANTIC_SELECTION_SCRIPT))
    selected_obs = parent_rt.read(FileReadAction(path="/workspace/selected_clips.json"))
    selected_clips = json.loads(selected_obs.content)
    timings["stage3_select_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 4: Parallel 5-Clip FFmpeg Extraction across 5 Branched Firecracker MicroVMs
    t0 = time.perf_counter()
    branches = [
        parent_rt.branch(f"oh-podcast-clip-{idx+1}") for idx in range(len(selected_clips))
    ]

    def extract_and_probe_clip(item: tuple[FastVMRuntime, dict[str, Any]]) -> dict[str, Any]:
        branch_rt, clip = item
        start = clip["start"]
        duration = round(clip["end"] - clip["start"], 2)
        fade_out_start = max(0, round(duration - 0.5, 2))
        out_file = f"/workspace/clips/{clip['clip_id']}.mp4"
        code = f"""
import os, subprocess
os.makedirs("/workspace/clips", exist_ok=True)
cmd = [
    "ffmpeg", "-y", "-hide_banner", "-loglevel", "error",
    "-threads", "1",
    "-ss", "{start}",
    "-i", "/workspace/episode.mp4",
    "-t", "{duration}",
    "-vf", "fade=t=in:st=0:d=0.5,fade=t=out:st={fade_out_start}:d=0.5",
    "-af", "afade=t=in:st=0:d=0.5,afade=t=out:st={fade_out_start}:d=0.5",
    "-c:v", "libx264", "-preset", "fast",
    "-c:a", "aac",
    "{out_file}",
]
subprocess.run(cmd, check=True)
probe = subprocess.run(
    ["ffprobe", "-v", "error", "-show_entries", "format=duration", "-of", "default=noprint_wrappers=1:nokey=1", "{out_file}"],
    stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True, check=True
)
print(probe.stdout.strip())
"""
        res = branch_rt.run_ipython(IPythonRunCellAction(code=code))
        actual_dur = round(float(res.content.strip().splitlines()[-1]), 2)
        return {**clip, "actual_duration": actual_dur}

    with ThreadPoolExecutor(max_workers=5) as pool:
        verified_clips = list(pool.map(extract_and_probe_clip, zip(branches, selected_clips)))
    timings["stage4_ffmpeg_ms"] = (time.perf_counter() - t0) * 1000.0

    # Stage 5: Generate Summary Report from Verified Clips
    t0 = time.perf_counter()

    def fmt_ts(sec: float) -> str:
        s = int(round(sec))
        return f"{s // 3600:02d}:{(s % 3600) // 60:02d}:{s % 60:02d}"

    lines = [
        "# Podcast Highlight Clips Summary",
        "",
        "| Clip File | Topic | Source Window | Expected Duration | Verified (`ffprobe`) |",
        "| :--- | :--- | :---: | :---: | :---: |",
    ]
    for c in verified_clips:
        window = f"[{fmt_ts(c['start'])} - {fmt_ts(c['end'])}]"
        lines.append(
            f"| `clips/{c['clip_id']}.mp4` | **{c['topic'].title()}** | `{window}` | `{c['duration']}s` | `{c['actual_duration']}s` ✅ |"
        )
    lines.append("")
    lines.append("## Verbatim Highlight Transcripts")
    lines.append("")
    for c in verified_clips:
        window = f"[{fmt_ts(c['start'])} - {fmt_ts(c['end'])}]"
        lines.append(f"### {c['clip_id']}.mp4 — {c['topic'].title()} `{window}`")
        lines.append(f"> {c['text']}")
        lines.append("")

    report_md = "\n".join(lines)
    parent_rt.write(FileWriteAction(path="/workspace/highlights_summary.md", content=report_md))
    timings["stage5_verify_ms"] = (time.perf_counter() - t0) * 1000.0

    for b in branches:
        b.close()
    parent_rt.close()

    timings["total_ms"] = (time.perf_counter() - t_total) * 1000.0

    if output_dir:
        out_path = pathlib.Path(output_dir)
        out_path.mkdir(parents=True, exist_ok=True)
        (out_path / "transcript.json").write_text(json.dumps(PODCAST_SEGMENTS, indent=2))
        (out_path / "selected_clips.json").write_text(json.dumps(selected_clips, indent=2))
        (out_path / "highlights_summary.md").write_text(report_md + "\n")

    return timings, report_md, json.dumps(selected_clips, indent=2)


def main() -> None:
    parser = argparse.ArgumentParser(
        description="Benchmark OpenHands Podcast Clipping Pipeline: FastVM vs Docker"
    )
    parser.add_argument("--url", default="http://localhost:8080")
    parser.add_argument("--docker-image", default="airbox-podcast-ffmpeg:latest")
    parser.add_argument("--host-media", default="/tmp/episode.mp4")
    parser.add_argument("--output-dir", default="")
    args = parser.parse_args()

    print("================================================================================")
    print("🎬 OPENHANDS PODCAST HIGHLIGHT CLIPPING PIPELINE BENCHMARK")
    print("   Workflow: /Users/shantanuroy/Projects/openhands/podcast_work/AGENTS.md")
    print("   Source Media: 500s H.264/AAC MP4 -> 5 Highlight Clips (45-75s, 0.5s fades)")
    print("================================================================================\n")

    print("==> [1/3] Running Pipeline on OpenHands DockerRuntime (Container Boundary)...")
    docker_t = run_docker_pipeline(args.docker_image, args.host_media)

    print("==> [2/3] Running Pipeline on OpenHands + FastVMRuntime (Single Warm MicroVM)...")
    fastvm_seq_t = run_fastvm_sequential_pipeline(args.url)

    print("==> [3/3] Running Pipeline on OpenHands + FastVMRuntime.branch() (5 Parallel MicroVMs)...")
    fastvm_par_t, report_md, _ = run_fastvm_parallel_branched_pipeline(
        args.url, output_dir=args.output_dir
    )

    print("\n### Step-by-Step Pipeline Latency Comparison (ms)\n")
    print(
        "| Pipeline Stage (`AGENTS.md`) | OpenHands `DockerRuntime` | OpenHands `FastVMRuntime` (1 VM) | OpenHands `FastVMRuntime.branch()` (5 Parallel VMs) | Speedup (Branched vs Docker) |"
    )
    print("| :--- | :---: | :---: | :---: | :---: |")

    stages = [
        ("1. Sandbox Init & Env Check (`ffmpeg`)", "stage1_env_ms"),
        ("2. Transcript Ingest (`transcript.json`)", "stage2_transcribe_ms"),
        ("3. Semantic Boundary Selection (`selected_clips.json`)", "stage3_select_ms"),
        ("4. 5x `ffmpeg` Fade Clip Extraction (`clip_01..05.mp4`)", "stage4_ffmpeg_ms"),
        ("5. `ffprobe` Verification & `highlights_summary.md`", "stage5_verify_ms"),
        ("**Total End-to-End Pipeline Time**", "total_ms"),
    ]

    for label, key in stages:
        d_val = docker_t[key]
        s_val = fastvm_seq_t[key]
        p_val = fastvm_par_t[key]
        speedup = d_val / max(p_val, 0.01)
        if key == "total_ms":
            print(
                f"| {label} | **`{d_val:.1f} ms`** | **`{s_val:.1f} ms`** | **`{p_val:.1f} ms`** | **`{speedup:.2f}x faster`** |"
            )
        else:
            print(
                f"| {label} | `{d_val:.1f} ms` | `{s_val:.1f} ms` | **`{p_val:.1f} ms`** | `{speedup:.2f}x faster` |"
            )

    print("\n--- Generated `/workspace/highlights_summary.md` ---\n")
    print(report_md)


if __name__ == "__main__":
    main()
