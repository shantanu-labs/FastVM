# OpenHands Runtime Integration & MCTS Branching Specification

This document specifies how **[OpenHands](https://github.com/All-Hands-AI/OpenHands)** (formerly OpenDevin) integrates with **FastVM (`airboxd`)** via the [`FastVMRuntime`](../integrations/openhands/fastvm_runtime.py) adapter (`integrations/openhands/`).

---

## 1. Action-to-API Mapping Specification

OpenHands agents emit typed `Action` events and expect typed `Observation` events. `FastVMRuntime` maps each OpenHands action directly to `airboxd` REST endpoints bound to a pinned `sandbox_id`:

| OpenHands Method / Action | `airboxd` HTTP Endpoint | Execution Language | Return Observation / Output |
| :--- | :--- | :--- | :--- |
| `connect()` / `connect_sync()` | `POST /v1/execute` | `"python"` (`pass`) | Acquires a warm Firecracker microVM and pins `sandbox_id` in `SandboxManager.pinnedInstances` |
| `run(CmdRunAction)` | `POST /v1/execute` | `"bash"` | `CmdOutputObservation(content, command, exit_code)` |
| `run_ipython(IPythonRunCellAction)` | `POST /v1/execute` | `"python"` | `IPythonRunCellObservation(content, code)` (persists variables & functions in `/tmp/airbox_py_state.pkl`) |
| `read(FileReadAction)` | `POST /v1/execute` | `"python"` (`pathlib.Path.read_text`) | `FileReadObservation(content, path)` or `ErrorObservation` |
| `write(FileWriteAction)` | `POST /v1/execute` | `"python"` (`base64` $\rightarrow$ `write_bytes`) | `FileWriteObservation(content="", path)` or `ErrorObservation` |
| `branch(new_sandbox_id)` | `POST /v1/sandboxes/{id}/branch` | N/A (Snapshot + Hydrate) | New `FastVMRuntime` bound to the forked `sandbox_id` |
| `start_job(code, language)` | `POST /v1/jobs` | `"python"` / `"bash"` | `JobInfo` (`HTTP 202 Accepted` in `<1ms`) |
| `close()` | `DELETE /v1/sandboxes/{id}` | N/A | Releases TAP device, removes `/dev/shm` overlay, and returns VM to `warmPool` |

---

## 2. Multi-Language Stateful Session Specification

An OpenHands coding session interleaves `IPythonRunCellAction` (`"python"`) and `CmdRunAction` (`"bash"`) against the **same** `sandbox_id`.

### Wire Protocol (`POST /v1/execute`)
```json
{
  "sandbox_id": "oh-a1b2c3d4",
  "language": "python",
  "code": "dataset = [10, 20, 30, 40]\ndef compute_metric(items):\n    return sum(items) / len(items)",
  "timeout_ms": 30000
}
```

### In-Guest State Persistence Rules (`cmd/agent-init/main.go` & `pkg/sandbox/mock.go`)
1. **Instance Pinning**: Any `/v1/execute` call with a non-empty `sandbox_id` pins the backing `Instance` in `SandboxManager.pinnedInstances[sandbox_id]`.
2. **Per-Request Language Routing (`ExecuteLang`)**: Subsequent requests to the same `sandbox_id` dynamically switch between the warm in-guest Python worker (`"python"`) and `/bin/bash -c` (`"bash"`) inside the same rootfs overlay.
3. **Variable & Function Serialization**:
   - Standard picklable objects (`int`, `float`, `str`, `list`, `dict`, `set`) are serialized directly via `pickle.dumps`.
   - User-defined functions (`types.FunctionType`) are serialized as `("__airbox_func__", marshal.dumps(fn.__code__), fn.__name__, fn.__defaults__)` and reconstructed into the active namespace on subsequent calls and across `branch()` forks.

---

## 3. Speculative State Branching Specification (MCTS / Tree-of-Thoughts)

Tree-of-Thoughts and Monte Carlo Tree Search (MCTS) coding agents evaluate $N$ candidate patches from a common state. Instead of mutating a single container and running `git reset --hard`, `FastVMRuntime.branch()` forks the live sandbox into $N$ isolated sandboxes.

```mermaid
sequenceDiagram
    autonumber
    participant OH as OpenHands Agent
    participant API as airboxd (/v1)
    participant Parent as Parent Sandbox (oh-parent)
    participant Branch1 as Branch 1 (oh-patch-1)
    participant Branch2 as Branch 2 (oh-patch-2)

    OH->>API: POST /v1/execute (sandbox_id="oh-parent", code="setup_repo_and_state()")
    API->>Parent: Execute & persist state
    OH->>API: POST /v1/sandboxes/oh-parent/branch {"new_sandbox_id": "oh-patch-1"}
    API->>Parent: Export state + PauseVM + CreateSnapshot + ResumeVM
    API->>Branch1: Hydrate cloned state into warm VM
    OH->>API: POST /v1/sandboxes/oh-parent/branch {"new_sandbox_id": "oh-patch-2"}
    API->>Branch2: Hydrate cloned state into warm VM
    par Parallel Candidate Evaluation
        OH->>Branch1: POST /v1/execute (Candidate Patch 1 + pytest)
        OH->>Branch2: POST /v1/execute (Candidate Patch 2 + pytest)
    end
    OH->>API: DELETE /v1/sandboxes/oh-patch-1 (discard failed rollout)
```

### Branch Endpoint Contract
* **Request:** `POST /v1/sandboxes/{parent_id}/branch`
  ```json
  {
    "new_sandbox_id": "oh-branch-patch-1"
  }
  ```
* **Response (`200 OK`):**
  ```json
  {
    "parent_sandbox_id": "oh-parent",
    "sandbox_id": "oh-branch-patch-1",
    "driver": "firecracker",
    "snapshot_path": "/dev/shm/airbox-overlays/snap-oh-branch-patch-1.vmstate",
    "memory_path": "/dev/shm/airbox-overlays/snap-oh-branch-patch-1.mem",
    "duration_ms": 4
  }
  ```
* **Isolation Guarantee**: Mutations to Python globals, functions, or files inside `oh-branch-patch-1` do not affect `oh-parent` or sibling branches.

---

## 4. Sandbox Teardown Contract (`DELETE /v1/sandboxes/{id}`)

When an OpenHands session or MCTS rollout branch finishes, calling `runtime.close()` issues:
* **Request:** `DELETE /v1/sandboxes/{id}`
* **Response (`200 OK`):**
  ```json
  {
    "sandbox_id": "oh-branch-patch-1",
    "status": "terminated"
  }
  ```
* **Server Action (`SandboxManager.DestroySandbox`)**:
  1. Removes `id` from `sandboxes`, `pinnedInstances`, and `recentInstances`.
  2. Releases the allocated `/30` TAP interface back to `NetlinkPool`.
  3. Deletes `/dev/shm/airbox-overlays/rootfs-<id>.ext4`.
  4. Stops or recycles the underlying microVM instance.

---

## 5. Verified Benchmark Results (GCP `n2-standard-2` Linux KVM Node)

Measured via `./scripts/benchmark-openhands.sh --provision-gcp --runs 25` on an Ubuntu 22.04 KVM host running **Firecracker `v1.7.0`** (Guest Kernel `5.10.209`) and **Docker (`runc`)**:

### A. Single-Action Latency (`IPythonRunCellAction`: `print(2 + 2)`)

| OpenHands Runtime Option | Isolation Boundary | Min (ms) | P50 (ms) | P95 (ms) | P99 (ms) | Relative Latency |
| :--- | :--- | :---: | :---: | :---: | :---: | :---: |
| **OpenHands + `FastVMRuntime` (Warm Pool)** | **Hardware KVM (`Firecracker` + `AF_VSOCK`)** | **`1.70 ms`** | **`1.89 ms`** | **`2.15 ms`** | **`2.33 ms`** | **1.0x (Baseline)** |
| **OpenHands `CLIRuntime` / LocalSubprocess** | None (Host Process / No Isolation) | `15.12 ms` | `15.59 ms` | `16.23 ms` | `16.45 ms` | `8.2x slower` |
| **OpenHands `DockerRuntime` (Container Boundary)** | Shared Host Kernel (`Docker runc`) | `222.68 ms` | `236.54 ms` | `248.74 ms` | `249.03 ms` | **`125.2x slower`** |

### B. Full Multi-Action Agent Turn (`connect` + `write` + `run_ipython` + `read` + `close`)

| OpenHands Runtime Option | Isolation Boundary | Min (ms) | P50 (ms) | P95 (ms) | P99 (ms) | Relative Latency |
| :--- | :--- | :---: | :---: | :---: | :---: | :---: |
| **OpenHands + `FastVMRuntime` (Full Session Turn)** | **Hardware KVM (`Firecracker` Warm Pool)** | **`8.93 ms`** | **`10.30 ms`** | **`21.93 ms`** | **`22.03 ms`** | **1.0x (Baseline)** |
| **OpenHands `DockerRuntime` (Container Session Turn)** | Shared Host Kernel (`Docker runc`) | `296.03 ms` | `309.30 ms` | `317.95 ms` | `318.98 ms` | **`30.0x slower`** |

### C. 5-Way MCTS / Tree-of-Thoughts Candidate Patch Evaluation

| OpenHands Runtime Option | Isolation Boundary | Min (ms) | P50 (ms) | P95 (ms) | P99 (ms) | Relative Latency |
| :--- | :--- | :---: | :---: | :---: | :---: | :---: |
| **`FastVMRuntime.branch()` (5 Parallel CoW Forks)** | **Hardware KVM (Snapshot + State Hydration)** | **`323.46 ms`** | **`328.96 ms`** | **`340.77 ms`** | **`340.77 ms`** | **1.0x (Baseline)** |
| **OpenHands `DockerRuntime` (5 Isolated Containers)** | Shared Host Kernel (5x Container Spin-up) | `1177.13 ms` | `1185.03 ms` | `1205.76 ms` | `1205.76 ms` | **`3.6x slower`** |

---

## 6. Verification & Reproduction

* **Automated Go + Python Test Suite:**
  ```bash
  go test -v -race ./tests/unit -run "TestOpenHands"
  ```
* **Standalone MCTS Branching Demo:**
  ```bash
  python3 integrations/openhands/examples/mcts_branching_demo.py --url http://localhost:8080
  ```
* **Reproduce Head-to-Head Benchmark (Local or Ephemeral GCP KVM Node):**
  ```bash
  ./scripts/benchmark-openhands.sh --provision-gcp --runs 25
  ```
