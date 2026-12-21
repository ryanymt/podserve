# GKE Pod snapshot fixtures (P06 T1, 2026-12-20)

Recorded live by the T1 spike's `fixtures1.sh` on the development project (GKE
1.37.2-gke.1803000, Autopilot), on CPU nodes under GKE Sandbox, with one container per pod: the
spike's `cpusnap.py --one`, which holds 4 GiB of random memory and asks for its own snapshot the way
podserve's launcher does (`/proc/gvisor/checkpoint`). Each state is three `kubectl get -o json` files:
the pod (`.pod.json`), the namespace's events about it (`.events.json`) and the PodSnapshots of its
policy (`.snaps.json`). Redacted with `~/p06-live/t1/redact.sh` (project, project number, buckets).

The policies grouped by the label `podserve.dev/cache-key`; podserve groups by
`podserve.dev/snapshot-group` (K38), so a test that matches a group sets that label itself.

| State | Pod | What it shows |
|---|---|---|
| `mid-snapshot` | `f1-…-44mc7`, Guaranteed | frozen: `vllm` started, not Ready, no `PodRestored`; its PodSnapshot `Checkpoint=True`, reason `AwaitingCheckpoint` |
| `cold-saved` | `f1-…-44mc7` | after the save: Ready; the PodSnapshot `Ready=True` (`AllSnapshotsAvailable`) |
| `restored` | `f1-…-jtskg` | a new pod restored from that save: `PodRestored=True` and Ready at the same second (07:01:51); no PodSnapshot of its own |
| `snapshot-refused` | `f2-…-kxspb` | the storage config named a bucket GKE can't write: the pod serves, its PodSnapshot `Checkpoint=False`, reason `Failed` |
| `restore-refused` | `f3-…-442g7`, Burstable | a restore GKE refused (Burstable, saved on a small node and restored on a bigger one, so the kubelet gave it another `oom_score_adj`: NOTES.md §4): `vllm` not started, 3 restarts, last termination `StartError` (128), waiting `RunContainerError`; a `GKEPodSnapshotting` warning ("falling back to a cold start of pod") 1 s after the first `Failed` event, and `BackOff` events |

The GPU's restores (`u1`, part B: one on the node that saved it, one on a new node from a snapshot 71 minutes old) are
recorded in the T1 spike's evidence (its NOTES.md §4, "On an L4"; `out/runs/u1-restore-new.*`).
