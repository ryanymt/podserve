"""podserve's launcher (v0.4, P06 D10, D15, D16; the adapters and the guard, v0.6, P08): the wrapper
that runs vLLM in every model pod.

It runs as `python3 -c SOURCE [--env-hash=H] [--cache-bucket=B --cache-key=K] [--read-ahead=L]
[--snapshot] [--kind=K] [--adapter-max-bytes=N] -- ENGINE...`, embedded by pkg/render/launcher/
launcher.go, on the standard library alone. Under `-c` there is no __file__ and sys.argv[0] is `-c`:
the flags start at sys.argv[1]. Before the engine starts, its port (8081) answers; the compile cache
is fetched from the bucket and unpacked into VLLM_CACHE_ROOT (or missed, or given up) and the image's
small files are read ahead, each within its own limit. Then the engine starts, vLLM's /health is
waited for, the cache is stored once after a miss, the one real request of the model's kind is asked
(`--kind=embed` or `--kind=rerank`, v0.5; without it a completion), and the start is done. With
--snapshot (v0.4, K37) a start that wasn't a cache hit is run twice — the engine is stopped and
started once more, so the Pod snapshot holds what a hit's start holds — and once the startup probe
has seen /started the launcher writes to GKE's checkpoint path: the pod is saved there, or is a pod
restored from the save. With --adapter-max-bytes (v0.6, a LoRA base) the guard is written where
vLLM's PYTHONPATH takes it before the engine starts, and the adapters of the mounted list are
downloaded from the bucket and loaded into vLLM before the pod is Ready; while it serves, POST
/loras/sync makes the pod hold another list. On its port it answers / for the readiness probe and
the pool's health check, /started for the startup probe, /report for the operator and /drain,
/undrain for the sleep. It hands the pod the engine's exit code (128 + N when a signal N killed it),
restarts the engine once without the cache if vLLM refuses it, and forwards SIGTERM and SIGINT;
before the engine has started, a SIGTERM ends the launcher at once with 143.
docs/design/platform.md "The launcher", "The compile cache" and "The launcher and the adapters" are
the contract. The access token never reaches a log or the report.
"""
import base64
import gzip
import hashlib
import http.server
import io
import json
import os
import queue
import re
import shutil
import signal
import stat
import subprocess
import sys
import tarfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request

# The environment moves the launcher's seams (the pod sets none of them; the tests do).
LAUNCHER_PORT = int(os.environ.get("PODSERVE_LAUNCHER_PORT") or 8081)
GCS_URL = os.environ.get("PODSERVE_GCS_URL") or "https://storage.googleapis.com"
METADATA_URL = os.environ.get("PODSERVE_METADATA_URL") or "http://metadata.google.internal"
CACHE_TIMEOUT = float(os.environ.get("PODSERVE_CACHE_TIMEOUT") or 60)
CACHE_MAX_BYTES = int(os.environ.get("PODSERVE_CACHE_MAX_BYTES") or (1 << 30))
READ_AHEAD_TIMEOUT = float(os.environ.get("PODSERVE_READ_AHEAD_TIMEOUT") or 30)
READ_AHEAD_THREADS = 64
SMALL_FILE = 1 << 20  # the read-ahead reads every regular file under one mebibyte
CHECKPOINT_PATH = os.environ.get("PODSERVE_CHECKPOINT_PATH") or "/proc/gvisor/checkpoint"
SNAPSHOT_WAIT = float(os.environ.get("PODSERVE_SNAPSHOT_WAIT") or 60)
BUSY_GRACE = float(os.environ.get("PODSERVE_BUSY_GRACE") or 60)  # how long an engine too busy to answer /health still counts as up
ADAPTERS_DIR = os.environ.get("PODSERVE_ADAPTERS_DIR") or "/etc/podserve/adapters"
LORAS_DIR = os.environ.get("PODSERVE_LORAS_DIR") or "/cache/loras"
GUARD_DIR = os.environ.get("PODSERVE_GUARD_DIR") or "/cache/guard"
ADAPTER_TIMEOUT = float(os.environ.get("PODSERVE_ADAPTER_TIMEOUT") or 120)  # one adapter's download
LORA_CALL_TIMEOUT = float(os.environ.get("PODSERVE_LORA_CALL_TIMEOUT") or 60)  # one call to vLLM
SYNC_MAX_BYTES = 64 << 10   # /loras/sync's body
CONFIG_MAX = 1 << 20        # one adapter's adapter_config.json
MARKER = "_PODSERVE_COMPLETE"
CONFIG = "adapter_config.json"
WEIGHTS = "adapter_model.safetensors"

LOCK = threading.RLock()
REPORT = {}           # the operator's report, one dict under LOCK
ENGINE = None         # the engine's Popen, or None while no engine is running
ENGINE_ARGV = []
ENGINE_PORT = 8000    # vLLM's --port, read from the engine's own args
SERVED = ""           # vLLM's --served-model-name, read from the engine's own args
KIND = ""             # --kind, the model's kind: "embed" or "rerank" picks the readiness request
ROOT = ""             # VLLM_CACHE_ROOT
BUCKET = KEY = ""     # the compile cache's bucket and key; "" with the cache off
HEALTH_OK = False     # vLLM's /health has passed at least once
LAST_HEALTH = 0.0     # when the ready engine last answered (time.monotonic)
SNAPSHOT = False      # --snapshot: the pod saves itself there, or is a pod restored from the save
RESTARTED = True      # the snapshot's restart (step 6) is done, or no restart is owed
STARTED_OK = False    # a GET /started has been answered 200 (the kubelet's startup probe)
ADAPTER_MAX = 0       # --adapter-max-bytes, the largest adapter's weights; 0 is no LoRA base
MAX_LORAS = 0         # the engine's --max-cpu-loras: at most this many adapters on a list
ADAPTER_BUCKET = ""   # the model URI's bucket: only its models/hf/ adapters are taken
HELD = {}             # the adapters vLLM answers for: name -> uri, under LOCK
MAYBE = {}            # loads that got no answer and may have ended in vLLM all the same: name -> uri
RECORDS = {}          # the report's adapters: name -> {name, uri, state, bytes, seconds, error}
LIST = []             # the newest list taken, as (name, uri), under LOCK
LIST_ID = 0           # the newest list taken; DONE_ID, the newest one whose pass has finished
DONE_ID = 0
NEW_LIST = threading.Event()   # a list is waiting for the worker
GO = threading.Event()         # the engine is healthy: the worker may call it

# The guard (D-115) is written to GUARD_DIR/podserve_guard.py, which the pod's PYTHONPATH gives vLLM
# (`--middleware=podserve_guard.Guard`): vLLM's own adapter endpoints would let any client load a file
# from the pod's disk or take an adapter away, so they are closed to everyone but the launcher. The
# source is this string: the launcher is one file, and the vLLM image has nothing of ours.
GUARD = '''"""podserve's guard (v0.6, P08 D-115): vLLM\'s adapter endpoints, closed to everyone else.
An HTTP request whose path, percent-decoded, lower case and split at /, has a segment load_lora_adapter,
unload_lora_adapter or adapters is answered 403 for every caller but one on 127.0.0.1 or ::1 with none of
the forwarding headers (uvicorn takes the caller from X-Forwarded-For when the peer is on loopback, so
the address alone proves nothing). Every other request, and every non-HTTP scope, passes unchanged."""
import json
from urllib.parse import unquote

PATHS = {"load_lora_adapter", "unload_lora_adapter", "adapters"}
FORWARDED = {b"x-forwarded-for", b"forwarded", b"via", b"x-real-ip", b"x-envoy-external-address"}
LOOPBACK = {"127.0.0.1", "::1"}
BODY = json.dumps({"error": {"message": "adapters are managed by podserve", "type": "Forbidden",
                             "param": None, "code": 403}}, separators=(",", ":")).encode()


class Guard:
    """The ASGI middleware vLLM loads (`--middleware=podserve_guard.Guard`)."""

    def __init__(self, app):
        self.app = app

    async def __call__(self, scope, receive, send):
        if scope.get("type") == "http" and self.refused(scope):
            await send({"type": "http.response.start", "status": 403,
                        "headers": [(b"content-type", b"application/json"),
                                    (b"content-length", str(len(BODY)).encode())]})
            await send({"type": "http.response.body", "body": BODY})
            return
        await self.app(scope, receive, send)

    def refused(self, scope):
        """Whether this request is one of the adapter paths from a caller that isn\'t the launcher."""
        segments = [s.strip().lower() for s in unquote(scope.get("path") or "").split("/")]
        if not any(s in PATHS for s in segments):
            return False
        client = scope.get("client") or ("", 0)
        if client[0] not in LOOPBACK:  # no client address at all is no loopback caller either
            return True
        return any(name in dict(scope.get("headers") or ()) for name in FORWARDED)
'''


def log(what, **fields):
    """One JSON object a line on stdout, e.g. {"launcher":"cache","state":"hit","seconds":1.4}. The
    signal handler logs too, so this must never raise out of it: a lost line beats a dead launcher."""
    try:
        sys.stdout.write(json.dumps({"launcher": what, **fields}, separators=(",", ":")) + "\n")
        sys.stdout.flush()
    except Exception:
        pass  # e.g. the stream is closed, or a signal landed while the main thread was logging here


def usage(what):
    sys.stderr.write("launcher: %s\n" % what)
    sys.exit(2)


def parse_flags(argv):
    """The launcher's flags up to `--`, then the engine's command line (which must be there)."""
    flags, engine = {}, []
    for i, arg in enumerate(argv):
        if arg == "--":
            engine = argv[i + 1:]
            break
        if arg == "--snapshot":
            if "snapshot" in flags:
                usage("--snapshot given twice")
            flags["snapshot"] = True
            continue
        for name in ("env-hash", "cache-bucket", "cache-key", "read-ahead", "kind", "adapter-max-bytes"):
            prefix = "--%s=" % name
            if arg.startswith(prefix):
                if name in flags:
                    usage("--%s given twice" % name)
                flags[name] = arg[len(prefix):]
                break
        else:
            usage("unknown flag %r" % arg)
    else:
        usage("no -- before the engine's command line")
    if not engine:
        usage("no engine command after --")
    if ("cache-bucket" in flags) != ("cache-key" in flags):
        usage("--cache-bucket and --cache-key go together")
    if "cache-bucket" in flags and not os.environ.get("VLLM_CACHE_ROOT"):
        usage("the compile cache needs VLLM_CACHE_ROOT")
    if "kind" in flags and flags["kind"] not in ("embed", "rerank"):
        usage("unknown --kind '%s'" % flags["kind"])
    return flags, engine


def take_lora(flags):
    """--adapter-max-bytes=N turns the adapters on (v0.6): it takes the bucket (the model URI's), the
    base's served name and --max-cpu-loras from the engine's own arguments, and all three must be
    there. Returns whether this is a LoRA base."""
    global ADAPTER_MAX, MAX_LORAS, ADAPTER_BUCKET
    given = flags.get("adapter-max-bytes")
    if given is None:
        return False
    try:
        ADAPTER_MAX = int(given)
    except ValueError:
        usage("--adapter-max-bytes must be a whole number above 0")
    if ADAPTER_MAX <= 0:
        usage("--adapter-max-bytes must be a whole number above 0")
    model = next((a for a in ENGINE_ARGV if a.startswith("gs://")), "")
    served = next((a for a in ENGINE_ARGV if a.startswith("--served-model-name=")), "")
    loras = next((a for a in ENGINE_ARGV if a.startswith("--max-cpu-loras=")), "")
    if not model:
        usage("--adapter-max-bytes needs the engine's model URI")
    if not served:
        usage("--adapter-max-bytes needs --served-model-name")
    if not loras:
        usage("--adapter-max-bytes needs --max-cpu-loras")
    try:
        MAX_LORAS = int(loras.split("=", 1)[1])
    except ValueError:
        usage("--max-cpu-loras must be a whole number")
    ADAPTER_BUCKET = model.split("/")[2]
    return True


def write_guard():
    """Writes the guard (D-115) where the pod's PYTHONPATH takes vLLM, before the engine starts: a
    base never runs with open adapter endpoints."""
    try:
        os.makedirs(GUARD_DIR, exist_ok=True)
        with open(os.path.join(GUARD_DIR, "podserve_guard.py"), "w") as f:
            f.write(GUARD)
    except OSError as exc:
        sys.stderr.write("launcher: cannot write the guard: %s\n" % (str(exc) or exc.__class__.__name__))
        sys.exit(1)


def cache_object():
    return "compile/" + KEY + ".tar"


def gcs_token():
    """The metadata server's access token for the bucket. Never logged, never in the report."""
    request = urllib.request.Request(
        METADATA_URL + "/computeMetadata/v1/instance/service-accounts/default/token",
        headers={"Metadata-Flavor": "Google"})
    with urllib.request.urlopen(request, timeout=10) as r:
        return str(json.loads(r.read())["access_token"])


def empty_root():
    """Empties VLLM_CACHE_ROOT, keeping the folder, for a refused, failed or given-up cache."""
    try:
        os.makedirs(ROOT, exist_ok=True)
        names = os.listdir(ROOT)
    except OSError:
        return
    for name in names:
        path = os.path.join(ROOT, name)
        try:
            if os.path.isdir(path) and not os.path.islink(path):
                shutil.rmtree(path, ignore_errors=True)
            else:
                os.remove(path)
        except OSError:
            pass


def unpack_archive(archive):
    """Unpacks one uncompressed tar into VLLM_CACHE_ROOT; a member that would escape is refused."""
    os.makedirs(ROOT, exist_ok=True)
    with tarfile.open(fileobj=io.BytesIO(archive), mode="r:") as t:
        t.extractall(ROOT, filter="data")


def pack_root():
    """VLLM_CACHE_ROOT as one uncompressed tar in memory; regular files only, no symlinks."""
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w") as t:
        for dirpath, dirnames, filenames in os.walk(ROOT):
            dirnames.sort()
            for name in sorted(filenames):
                path = os.path.join(dirpath, name)
                if os.path.islink(path) or not os.path.isfile(path):
                    continue
                info = tarfile.TarInfo(os.path.relpath(path, ROOT))
                info.size = os.path.getsize(path)
                with open(path, "rb") as f:
                    t.addfile(info, f)
    return buf.getvalue()


def fetch_cache():
    """Fetches compile/<KEY>.tar into memory and unpacks it, or misses, or empties the root. Within
    its limit only: a download that finishes late must not unpack into the engine's folder."""
    started = time.monotonic()
    url = "%s/storage/v1/b/%s/o/%s?alt=media" % (GCS_URL, urllib.parse.quote(BUCKET, safe=""),
                                                 urllib.parse.quote(cache_object(), safe=""))
    try:
        request = urllib.request.Request(url, headers={"Authorization": "Bearer " + gcs_token()})
        try:
            with urllib.request.urlopen(request, timeout=CACHE_TIMEOUT) as r:
                archive = r.read(CACHE_MAX_BYTES + 1)
        except urllib.error.HTTPError as e:
            if e.code != 404:
                raise
            e.close()  # a 404 is a miss: nothing in the bucket for this key yet
            with LOCK:
                if REPORT["compileCache"]["state"] != "pending":
                    return
                REPORT["compileCache"]["state"] = "miss"
            log("cache", state="miss", seconds=round(time.monotonic() - started, 2))
            return
        if len(archive) > CACHE_MAX_BYTES:
            raise ValueError("the archive is %d bytes, over the %d byte cap" % (len(archive), CACHE_MAX_BYTES))
        with LOCK:
            if REPORT["compileCache"]["state"] != "pending":
                return  # given up past the limit: leave the engine's folder alone
            unpack_archive(archive)
            seconds = round(time.monotonic() - started, 2)
            REPORT["compileCache"].update(state="hit", bytes=len(archive), seconds=seconds)
        log("cache", state="hit", bytes=len(archive), seconds=seconds)
    except Exception as exc:
        reason = str(exc) or exc.__class__.__name__
        with LOCK:
            if REPORT["compileCache"]["state"] != "pending":
                return
            empty_root()
            REPORT["compileCache"].update(state="error", bytes=0, error=reason)
        log("cache", state="error", error=reason)


def fetch_given_up():
    """The fetch's limit passed while it was still going: an error, and the engine compiles clean."""
    if REPORT["compileCache"]["state"] != "pending":
        return
    reason = "the fetch passed its %g s limit" % CACHE_TIMEOUT
    empty_root()
    REPORT["compileCache"].update(state="error", bytes=0, error=reason)
    log("cache", state="error", error=reason)


def store_cache():
    """After a miss only: pack the root, upload it once, within the cache's limit. Never fatal."""
    started = time.monotonic()
    try:
        archive = pack_root()
    except Exception as exc:
        reason = str(exc) or exc.__class__.__name__
        with LOCK:
            REPORT["compileCache"].update(state="not-stored", bytes=0, error=reason)
        log("cache", state="not-stored", error=reason)
        return
    if len(archive) > CACHE_MAX_BYTES:
        reason = "the packed cache is %d bytes, over the %d byte cap" % (len(archive), CACHE_MAX_BYTES)
        with LOCK:
            REPORT["compileCache"].update(state="not-stored", bytes=0, error=reason)
        log("cache", state="not-stored", error=reason)
        return
    result = {}

    def upload():
        try:
            url = "%s/upload/storage/v1/b/%s/o?uploadType=media&ifGenerationMatch=0&name=%s" % (
                GCS_URL, urllib.parse.quote(BUCKET, safe=""), urllib.parse.quote(cache_object(), safe=""))
            request = urllib.request.Request(url, data=archive, method="POST",
                                             headers={"Authorization": "Bearer " + gcs_token(),
                                                      "Content-Type": "application/x-tar"})
            with urllib.request.urlopen(request, timeout=CACHE_TIMEOUT) as r:
                result["code"] = r.status
                r.read()
        except urllib.error.HTTPError as e:
            result["code"] = e.code
            e.read()
            e.close()
        except Exception as exc:
            result["error"] = str(exc) or exc.__class__.__name__

    thread = threading.Thread(target=upload, name="store-cache", daemon=True)
    thread.start()
    while thread.is_alive():
        left = started + CACHE_TIMEOUT - time.monotonic()
        if left <= 0:
            with LOCK:
                REPORT["compileCache"].update(state="not-stored", bytes=0,
                                              error="the store passed its %g s limit" % CACHE_TIMEOUT)
            log("cache", state="not-stored", error="the store passed its limit")
            return  # the upload goes on in the background; the start does not wait for it
        thread.join(min(0.1, left))
    seconds = round(time.monotonic() - started, 2)
    with LOCK:
        code = result.get("code")
        if code == 200:
            REPORT["compileCache"].update(state="stored", bytes=len(archive), seconds=seconds, error="")
            state = "stored"
        elif code == 412:
            REPORT["compileCache"].update(state="exists", bytes=len(archive), seconds=seconds, error="")
            state = "exists"
        else:
            reason = result.get("error") or ("the store answered %s" % code if code else "the store failed")
            REPORT["compileCache"].update(state="not-stored", bytes=0, error=reason)
            state = "not-stored"
    log("cache", state=state, bytes=len(archive) if code in (200, 412) else 0, seconds=seconds)


def read_ahead(arg):
    """Reads every small regular file of the listed folders (not subfolders, not symlinks) so their
    pages are cached before Python imports them. A list that doesn't decode is an error, a missing
    folder is no error; either way the start goes on."""
    started = time.monotonic()
    try:
        listed = gzip.decompress(base64.b64decode(arg, validate=True)).decode("utf-8", "replace")
    except Exception as exc:
        reason = str(exc) or exc.__class__.__name__
        with LOCK:
            if REPORT["readAhead"]["state"] == "running":
                REPORT["readAhead"].update(state="error", seconds=round(time.monotonic() - started, 2))
        log("read-ahead", state="error", error=reason)
        return
    paths = []
    for folder in listed.splitlines():
        if not folder:
            continue
        try:
            names = os.listdir(folder)
        except OSError:
            continue
        for name in names:
            path = os.path.join(folder, name)
            try:
                st = os.lstat(path)
            except OSError:
                continue
            if stat.S_ISREG(st.st_mode) and st.st_size < SMALL_FILE:
                paths.append(path)
    files, total = read_files(paths)
    seconds = round(time.monotonic() - started, 2)
    with LOCK:
        if REPORT["readAhead"]["state"] != "running":
            return  # given up past the limit
        REPORT["readAhead"].update(state="done", files=files, bytes=total, seconds=seconds)
    log("read-ahead", state="done", files=files, bytes=total, seconds=seconds)


def ahead_given_up():
    if REPORT["readAhead"]["state"] != "running":
        return
    REPORT["readAhead"]["state"] = "timeout"
    log("read-ahead", state="timeout")


def read_files(paths):
    """Reads the files on up to 64 threads; returns (files read, bytes read)."""
    if not paths:
        return 0, 0
    total, lock, pending = {"files": 0, "bytes": 0}, threading.Lock(), queue.Queue()
    for path in paths:
        pending.put(path)

    def worker():
        while True:
            try:
                path = pending.get_nowait()
            except queue.Empty:
                return
            try:
                with open(path, "rb") as f:
                    n = len(f.read())
            except OSError:
                n = -1
            with lock:
                total["files"] += n >= 0
                total["bytes"] += max(n, 0)

    threads = [threading.Thread(target=worker, daemon=True)
               for _ in range(min(READ_AHEAD_THREADS, len(paths)))]
    for t in threads:
        t.start()
    for t in threads:
        t.join()
    return total["files"], total["bytes"]


def start_engine():
    """Starts the engine once. The start and the terminating flag share one lock, so a signal that
    lands while the engine is being started either stops the start or is forwarded to it."""
    global ENGINE
    with LOCK:
        if REPORT["engine"]["terminating"]:
            return None  # no engine starts while terminating
        try:
            ENGINE = subprocess.Popen(ENGINE_ARGV)
        except OSError as exc:
            sys.stderr.write("launcher: cannot start %s: %s\n" % (ENGINE_ARGV[0], exc))
            os._exit(127)
        REPORT["engine"]["starts"] += 1
        REPORT["engine"]["pid"] = ENGINE.pid
    log("engine", state="start", pid=ENGINE.pid, starts=REPORT["engine"]["starts"])
    return ENGINE


def engine_exit_code(engine):
    """The engine's exit code, 128 + N when a signal N killed it (Popen.returncode is -N then)."""
    return 128 - engine.returncode if engine.returncode < 0 else engine.returncode


def wait_healthy(engine):
    """Asks vLLM's /health every 0.2 s (1 s timeout) until it answers 200; False once the engine exits."""
    while engine.poll() is None:
        try:
            with urllib.request.urlopen("http://127.0.0.1:%d/health" % ENGINE_PORT, timeout=1) as r:
                ok = r.status == 200
                r.read()
                if ok:
                    return True
        except Exception:
            pass
        time.sleep(0.2)
    return False


def one_request(engine):
    """The one real request of the model's kind (v0.5, P07 D2), retried every 0.2 s while the engine
    runs; the kind's path and body are pkg/platform.ReadyRequest's. Ready is its 200."""
    path, body = {
        "": ("/v1/completions", {"model": SERVED, "prompt": "ping", "max_tokens": 1}),
        "embed": ("/v1/embeddings", {"model": SERVED, "input": "ping"}),
        "rerank": ("/v1/rerank", {"model": SERVED, "query": "ping", "documents": ["ping"]}),
    }[KIND]
    data = json.dumps(body).encode()
    while engine.poll() is None:
        request = urllib.request.Request("http://127.0.0.1:%d%s" % (ENGINE_PORT, path), data=data,
                                         method="POST", headers={"Content-Type": "application/json"})
        try:
            with urllib.request.urlopen(request, timeout=30) as r:
                ok = r.status == 200
                r.read()
                if ok:
                    return True
        except Exception:
            pass
        time.sleep(0.2)
    return False


# --- the adapters (v0.6): the mounted list, /loras/sync and the one worker that loads them --------------

BAD_SHAPE = 'want {"adapters":[{"name":...,"uri":...}]}'
NAME_RE = re.compile(r"[A-Za-z0-9][A-Za-z0-9._/-]*")
URI_RE = re.compile(r"gs://([^/]+)/models/hf/[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*/[0-9a-f]{40}/")


def bad_list(text):
    """The first rule a list breaks, as the reason to refuse it with; None when it breaks none. One
    broken rule refuses the whole list, and nothing changes."""
    try:
        body = json.loads(text)
        ok = (isinstance(body, dict) and set(body) == {"adapters"} and isinstance(body["adapters"], list)
              and all(isinstance(e, dict) and set(e) == {"name", "uri"} and isinstance(e["name"], str)
                      and isinstance(e["uri"], str) for e in body["adapters"]))
    except ValueError:
        ok = False
    if not ok:
        return BAD_SHAPE
    if len(body["adapters"]) > MAX_LORAS:
        return "%d adapters, and the base takes %d" % (len(body["adapters"]), MAX_LORAS)
    seen = set()
    for e in body["adapters"]:
        name, uri = e["name"], e["uri"]
        if len(name) > 128 or not NAME_RE.fullmatch(name):
            return "bad name " + json.dumps(name)
        if name in seen or name == SERVED:
            return "the name %s is taken" % name
        seen.add(name)
        matched = URI_RE.fullmatch(uri)
        if not matched or matched.group(1) != ADAPTER_BUCKET:
            return "bad uri " + json.dumps(uri)
    return None


def adapter_folder(uri):
    """An adapter's folder: the first 20 hex characters of the SHA-256 of its uri. The name is never
    part of a path."""
    return os.path.join(LORAS_DIR, hashlib.sha256(uri.encode()).hexdigest()[:20])


def install(entries):
    """Stores a list as the newest one — the start's, or a sync's — and wakes the worker. An adapter
    already held and listed with the same uri stays as it is, so the same list again does nothing."""
    global LIST, LIST_ID
    with LOCK:
        LIST_ID += 1
        list_id = LIST_ID
        LIST = [(e["name"], e["uri"]) for e in entries]
        records = {}
        for name, uri in LIST:
            rec = RECORDS.get(name)
            records[name] = rec if rec and rec["uri"] == uri and rec["state"] == "loaded" else {
                "name": name, "uri": uri, "state": "pending", "bytes": 0, "seconds": 0.0, "error": ""}
        for name, uri in HELD.items():  # held, the list lacks it, and its unload hasn't gone through
            if name not in records:
                records[name] = dict(RECORDS.get(name) or {
                    "name": name, "uri": uri, "state": "loaded", "bytes": 0, "seconds": 0.0, "error": ""})
        RECORDS.clear()
        RECORDS.update(records)
    NEW_LIST.set()
    return list_id


def newer_list(list_id):
    """Whether a list was taken after the pass for list_id began: the pass starts over with it."""
    with LOCK:
        return LIST_ID > list_id


def drop_folder(uri):
    """Deletes an unloaded adapter's folder, unless another adapter held, or one whose load may have
    ended in vLLM, uses it (vLLM may still read it for a request in progress). A download's leftover
    <FOLDER>.part goes with it."""
    with LOCK:
        if uri in HELD.values() or uri in MAYBE.values():
            return
    shutil.rmtree(adapter_folder(uri), ignore_errors=True)
    shutil.rmtree(adapter_folder(uri) + ".part", ignore_errors=True)


def adapter_state(name, uri, state, **fields):
    """Records an adapter's new state and logs the change. False when a newer list has replaced it."""
    with LOCK:
        rec = RECORDS.get(name)
        if rec is None or rec["uri"] != uri:
            return False
        rec.update(state=state, **fields)
        shown = {"name": name, "state": rec["state"], "seconds": rec["seconds"], "error": rec["error"]}
    log("adapter", **shown)
    return True


def fail_adapter(name, uri, began, reason):
    """An adapter that won't download or load: failed, its folder gone, and the base goes on without
    it. Every pass tries it again."""
    adapter_state(name, uri, "failed", seconds=round(time.monotonic() - began, 2), error=reason)
    drop_folder(uri)


def gcs_reader(uri, name, token, deadline):
    """Opens one adapter file, from the pod's own bucket with the pod's token, as the compile cache's
    fetch is. A 404 is not fetched yet for the marker, <FILE> is not in the bucket for the rest."""
    left = deadline - time.monotonic()
    if left <= 0:
        raise TimeoutError("the download passed its %g s limit" % ADAPTER_TIMEOUT)
    quoted = urllib.parse.quote("%s%s" % (uri[len("gs://") + len(ADAPTER_BUCKET) + 1:], name), safe="")
    url = "%s/storage/v1/b/%s/o/%s?alt=media" % (GCS_URL, urllib.parse.quote(ADAPTER_BUCKET, safe=""), quoted)
    request = urllib.request.Request(url, headers={"Authorization": "Bearer " + token})
    try:
        return urllib.request.urlopen(request, timeout=left)
    except urllib.error.HTTPError as e:
        try:
            e.read()
        finally:
            e.close()
        if e.code == 404:
            raise ValueError("not fetched yet" if name == MARKER else "%s is not in the bucket" % name)
        raise ValueError("the bucket answered %s for %s" % (e.code, name))


def gcs_copy(response, limit, deadline, into):
    """Reads the answer into the open file `into`, at most `limit` bytes — one past the announced
    size, never more, so a file that lies about its size is found without being taken in — in chunks
    of at most a mebibyte, read1 so a chunk is whatever has arrived, the deadline checked after each
    chunk: a slow trickle cannot run past the download's limit. Returns the bytes read."""
    total = 0
    while total < limit:
        if deadline - time.monotonic() <= 0:
            raise TimeoutError("the download passed its %g s limit" % ADAPTER_TIMEOUT)
        chunk = response.read1(min(CONFIG_MAX, limit - total))
        if not chunk:
            break
        into.write(chunk)
        total += len(chunk)
    return total


def fetch_adapter(uri, folder, deadline):
    """Downloads one adapter into <FOLDER>: the completion marker, then the two files it announces,
    each written to <FOLDER>.part as it comes, which becomes <FOLDER> when both are complete. A
    folder already there is used as it is; a failed download leaves nothing behind. Returns the
    weights' size."""
    if os.path.isdir(folder):
        return os.path.getsize(os.path.join(folder, WEIGHTS))
    part = folder + ".part"
    shutil.rmtree(part, ignore_errors=True)
    os.makedirs(part)
    try:
        token = gcs_token()
        with gcs_reader(uri, MARKER, token, deadline) as response:
            marker = io.BytesIO()
            gcs_copy(response, CONFIG_MAX + 1, deadline, marker)
        marker = marker.getvalue()
        if len(marker) > CONFIG_MAX:
            raise ValueError("the completion marker is over %d bytes" % CONFIG_MAX)
        sizes = {f.get("name"): f.get("size") for f in json.loads(marker).get("files", ()) if isinstance(f, dict)}
        config_size, weights_size = sizes.get(CONFIG), sizes.get(WEIGHTS)
        if weights_size is None:
            raise ValueError(WEIGHTS + " is not in the bucket")
        if config_size is None:
            raise ValueError(CONFIG + " is not in the bucket")
        if weights_size > ADAPTER_MAX:
            raise ValueError("%s is %d bytes; the limit is %d" % (WEIGHTS, weights_size, ADAPTER_MAX))
        if config_size > CONFIG_MAX:
            raise ValueError("%s is %d bytes; the limit is %d" % (CONFIG, config_size, CONFIG_MAX))
        for name, size in ((CONFIG, config_size), (WEIGHTS, weights_size)):
            with gcs_reader(uri, name, token, deadline) as response, open(os.path.join(part, name), "wb") as f:
                got = gcs_copy(response, size + 1, deadline, f)
            if got != size:
                raise ValueError("%s has %d bytes, not %d" % (name, got, size))
        os.rename(part, folder)
        return weights_size
    except BaseException:
        shutil.rmtree(part, ignore_errors=True)
        raise


def vllm_message(text):
    """vLLM's own words out of its answer: the message of its {"error":{"message":...}} object, or
    the text as it is. The words `already been loaded` are in that message too, so the load's check
    works on it unchanged."""
    try:
        message = json.loads(text)["error"]["message"]
    except (ValueError, KeyError, TypeError):
        return text
    return message if isinstance(message, str) and message else text


def engine_call(path, body):
    """One JSON POST to vLLM on loopback: (status, message), or (0, why) when no answer came."""
    request = urllib.request.Request("http://127.0.0.1:%d%s" % (ENGINE_PORT, path),
                                     data=json.dumps(body).encode(), method="POST",
                                     headers={"Content-Type": "application/json"})
    try:
        with urllib.request.urlopen(request, timeout=LORA_CALL_TIMEOUT) as r:
            text = r.read().decode("utf-8", "replace")
            return r.status, text if r.status == 200 else vllm_message(text)
    except urllib.error.HTTPError as e:
        try:
            text = e.read().decode("utf-8", "replace")
        finally:
            e.close()
        return e.code, vllm_message(text)
    except Exception as exc:
        return 0, str(exc) or exc.__class__.__name__


def run_pass(wanted, list_id):
    """One pass of the worker over the list `wanted` (name -> uri): each adapter held, or one whose
    load may have ended in vLLM, that the list lacks, or has with another uri, is unloaded and its
    folder deleted; then each adapter the list has and the pod doesn't hold is downloaded and loaded,
    one at a time, in the list's order. Before each adapter it looks for a newer list, and starts
    over with that one. Returns whether the pass finished: a pass that stopped for a newer list is
    not done, and the start must not go on Ready because of it."""
    with LOCK:
        sitting = dict(MAYBE)  # the ones it holds, and the ones it may hold: all are unloaded as one
        sitting.update(HELD)
    for name, uri in sitting.items():
        if wanted.get(name) == uri:
            continue
        status, text = engine_call("/v1/unload_lora_adapter", {"lora_name": name})
        message = text or ("vLLM answered %s" % status if status else "vLLM is unreachable")
        with LOCK:
            rec = RECORDS.get(name)
            done = status in (200, 404)
            if done:
                HELD.pop(name, None)
                MAYBE.pop(name, None)
                newest = dict(LIST).get(name)
                if newest is None:  # a newer list may have taken the name back while we unloaded it
                    RECORDS.pop(name, None)
                else:
                    RECORDS[name] = {"name": name, "uri": newest, "state": "pending",
                                     "bytes": 0, "seconds": 0.0, "error": ""}
            else:  # it stays, whatever the list now says: the record tells the old uri as loaded
                old = rec if rec and rec["uri"] == uri else None
                RECORDS[name] = {"name": name, "uri": uri, "state": "loaded",
                                 "bytes": old["bytes"] if old else 0,
                                 "seconds": old["seconds"] if old else 0.0,
                                 "error": message}
        if done:
            drop_folder(uri)
            log("adapter", name=name, state="unloaded", seconds=0.0, error="")
        else:  # the report says loaded, with the error, and the next pass tries again
            log("adapter", name=name, state="loaded", seconds=0.0, error=message)
    for name, uri in wanted.items():
        if newer_list(list_id):
            return False
        with LOCK:
            if HELD.get(name):  # still held, whatever uri: its unload didn't go through, not this pass
                continue
            unsure = MAYBE.get(name)
            if unsure is not None and unsure != uri:  # its unload failed: not this pass
                continue
        began = time.monotonic()
        if not adapter_state(name, uri, "loading", bytes=0, seconds=0.0, error=""):
            continue  # a newer list took the name while this pass was unloading
        try:
            size = fetch_adapter(uri, adapter_folder(uri), began + ADAPTER_TIMEOUT)
            status, text = engine_call("/v1/load_lora_adapter", {"lora_name": name, "lora_path": adapter_folder(uri)})
        except Exception as exc:
            fail_adapter(name, uri, began, str(exc) or exc.__class__.__name__)
            continue
        with LOCK:
            loaded = status == 200 or (status == 400 and "already been loaded" in text)
            if loaded:  # a call that timed out here and ended there counts too
                HELD[name] = uri
                MAYBE.pop(name, None)
            elif status == 0:  # no answer: it may have ended in vLLM; the next pass settles it
                MAYBE[name] = uri
            else:  # vLLM answered, so it is not loaded: forget it
                HELD.pop(name, None)
                MAYBE.pop(name, None)
        if loaded:
            adapter_state(name, uri, "loaded", bytes=size,
                          seconds=round(time.monotonic() - began, 2), error="")
        elif status == 0:  # no answer: failed, but the folder stays — vLLM may be reading it
            adapter_state(name, uri, "failed", seconds=round(time.monotonic() - began, 2),
                          error=text or "vLLM is unreachable")
        else:
            fail_adapter(name, uri, began, text or ("vLLM answered %s" % status if status else "vLLM is unreachable"))
    return True


def work():
    """The one worker that loads: it takes the newest list and runs a pass, the start's included, so
    two loads never run at once. It waits for the engine to be healthy first: a sync that comes
    before that is kept for the start. Only a finished pass is done: one that stopped for a newer
    list is not, so the start waits for the newest list's own pass."""
    global DONE_ID
    GO.wait()
    while True:
        NEW_LIST.wait()
        NEW_LIST.clear()
        with LOCK:
            wanted, list_id = dict(LIST), LIST_ID
        try:
            finished = run_pass(wanted, list_id)
        except Exception as exc:  # the worker never dies, and a pass that raised is finished
            log("adapter", state="worker", error=str(exc) or exc.__class__.__name__)
            finished = True
        if finished:
            with LOCK:
                DONE_ID = max(DONE_ID, list_id)


def start_adapters():
    """The start's adapters, between steps 5 and 9: the mounted list, or a sync's when one came
    first. The start goes on when the newest list's pass is done, every adapter on it loaded or
    failed — a failed one never fails the base. A missing file is an empty list; one that breaks the
    rules is logged and counts as empty."""
    try:
        with open(os.path.join(ADAPTERS_DIR, "adapters.json"), "rb") as f:
            text = f.read(1 << 20).decode("utf-8", "replace")
    except OSError:
        entries = []
    else:
        reason = bad_list(text)
        if reason:
            log("launcher", state="bad adapters list", error=reason)
            entries = []
        else:
            entries = json.loads(text)["adapters"]
    with LOCK:
        if not LIST_ID:
            install(entries)
    GO.set()
    while True:
        with LOCK:
            if DONE_ID >= LIST_ID:
                return
        time.sleep(0.05)


def on_signal(num, _frame):
    """Marks terminating at once and hands the signal to the engine. With no engine running, the
    launcher ends at once with 128 + N: it doesn't wait for the cache or the read-ahead."""
    with LOCK:
        REPORT["engine"]["terminating"] = True
        engine = ENGINE
        if engine is None:
            log("launcher", state="terminating", signal=num)
            os._exit(128 + num)
    try:
        engine.send_signal(num)
    except (OSError, ValueError):
        pass  # it died between the check and the send
    log("launcher", state="terminating", signal=num)


def timed_out(error):
    """Whether a request failed because no answer came in time, not because it was refused or cut."""
    return isinstance(error, TimeoutError) or isinstance(getattr(error, "reason", None), TimeoutError)


def engine_up():
    """Asks vLLM's /health once, for `GET /`. Taking in a request of megabytes holds vLLM's API server
    for seconds (19 s measured, on 5 MB of embedding inputs) and /health with it: an answer that
    doesn't come within a second is an engine at work, up for as long as BUSY_GRACE after its last
    200. A refused connection or another status is an engine that is down, at once."""
    global LAST_HEALTH
    try:
        with urllib.request.urlopen("http://127.0.0.1:%d/health" % ENGINE_PORT, timeout=1) as r:
            r.read()
            if r.status != 200:
                return False
    except Exception as e:
        with LOCK:
            alive = ENGINE is not None and ENGINE.poll() is None
            return alive and timed_out(e) and time.monotonic() - LAST_HEALTH < BUSY_GRACE
    with LOCK:
        LAST_HEALTH = time.monotonic()
    return True


def started_ok():
    """`GET /started` and the report's engine.started: vLLM's /health passed and, after a miss, the
    store is done or given up, and with --snapshot the restart (step 6) is done too — the steps
    come in order, so a snapshot taken after `started` holds no upload in flight and a hit's KV
    cache."""
    with LOCK:
        return HEALTH_OK and REPORT["compileCache"]["state"] != "miss" and RESTARTED


def started_answered():
    """Records that a `GET /started` has been answered 200 (the kubelet's startup probe): the save
    (step 8) waits for it before it writes."""
    global STARTED_OK
    with LOCK:
        STARTED_OK = True


def snapshot_save():
    """The save (v0.4, K37, step 8): once a `GET /started` has been answered 200 (the kubelet's
    probe, so the pod shows `started` while it is frozen), the launcher writes 1 to the checkpoint
    path and reads the answer — GKE freezes the pod there and saves it. `resume` means this pod was
    saved and serves on, `restore` that it is a new pod restored from the save; anything else, a
    path that doesn't exist or an error is an `error`, and the start goes on cold. It is never
    fatal. Without the probe's 200 within SNAPSHOT_WAIT it doesn't save at all: a pod frozen before
    the kubelet saw it start would show `loading`, out of the operator's sight, and its startup
    probe could fail during the save. A SIGTERM before the write skips it."""
    deadline = time.monotonic() + SNAPSHOT_WAIT
    while True:
        with LOCK:
            if REPORT["engine"]["terminating"]:
                return  # the pod is going; the state stays waiting
            answered = STARTED_OK
        if answered or time.monotonic() >= deadline:
            break
        time.sleep(0.05)
    if not answered:
        with LOCK:
            REPORT["snapshot"].update(state="error", error="no startup probe answered")
        log("snapshot", state="error", error="no startup probe answered")
        return
    started = time.monotonic()
    try:
        with open(CHECKPOINT_PATH, "r+") as f:
            f.write("1")
            f.flush()
            answer = f.read().strip()
    except OSError as exc:
        reason = str(exc) or exc.__class__.__name__
        seconds = round(time.monotonic() - started, 2)
        with LOCK:
            REPORT["snapshot"].update(state="error", seconds=seconds, error=reason)
        log("snapshot", state="error", seconds=seconds, error=reason)
        return
    seconds = round(time.monotonic() - started, 2)
    state = {"resume": "saved", "restore": "restored"}.get(answer)
    if state is None:
        reason = "the checkpoint answered %r" % answer
        with LOCK:
            REPORT["snapshot"].update(state="error", seconds=seconds, error=reason)
        log("snapshot", state="error", seconds=seconds, error=reason)
        return
    with LOCK:
        REPORT["snapshot"].update(state=state, seconds=seconds, error="")
    log("snapshot", state=state, seconds=seconds)


class Handler(http.server.BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_args):
        pass

    def answer(self, code, body):
        try:
            self.send_response(code)
            self.send_header("Content-Length", str(len(body)))
            self.end_headers()
            self.wfile.write(body)
        except OSError:
            pass  # the asking pod went away

    def text(self, code, word):
        self.answer(code, (word + "\n").encode())

    def _body(self):
        """Reads what the request carries (up to a mebibyte), so a kept-alive connection stays in step."""
        try:
            length = min(int(self.headers.get("Content-Length") or 0), 1 << 20)
        except ValueError:
            length = 0
        if length > 0:
            return self.rfile.read(length)
        return b""

    def do_GET(self):
        path = urllib.parse.urlsplit(self.path).path
        self._body()
        if path == "/":
            with LOCK:
                engine = dict(REPORT["engine"])
            if engine["terminating"]:
                return self.text(503, "terminating")
            if engine["draining"]:
                return self.text(503, "draining")
            if not engine["ready"]:
                return self.text(503, "starting")
            healthy = engine_up()  # it may take seconds
            with LOCK:  # a signal or a drain that landed while it was asked fails the answer here
                if REPORT["engine"]["terminating"]:
                    return self.text(503, "terminating")
                if REPORT["engine"]["draining"]:
                    return self.text(503, "draining")
            return self.text(200, "ok") if healthy else self.text(503, "unhealthy")
        if path == "/started":
            ok = started_ok()
            if ok:
                started_answered()
            return self.text(200, "ok") if ok else self.text(503, "starting")
        if path == "/report":
            with LOCK:
                snapshot = dict(REPORT)
                snapshot["engine"] = dict(REPORT["engine"])
                snapshot["engine"]["started"] = started_ok()
                if ADAPTER_MAX:
                    snapshot["adapters"] = [dict(r) for _, r in sorted(RECORDS.items())]
                body = json.dumps(snapshot, separators=(",", ":")).encode()
            return self.answer(200, body)
        if path == "/loras/sync":
            return self.text(405 if ADAPTER_MAX else 404, "method not allowed" if ADAPTER_MAX else "not found")
        if path in ("/drain", "/undrain"):
            return self.text(405, "method not allowed")
        return self.text(404, "not found")

    def loras_sync(self, body):
        """POST /loras/sync (v0.6): takes a list, stores it as the newest and wakes the worker, which
        makes the pod hold it. It answers at once; the report says what the pod holds."""
        if not ADAPTER_MAX:
            return self.text(404, "not found")
        given = self.headers.get("Content-Length")
        try:
            length = int(given)
        except (TypeError, ValueError):
            length = None
        if given is None or length is None or length > SYNC_MAX_BYTES:
            return self.text(413, "too large")
        reason = bad_list(body.decode("utf-8", "replace"))
        if reason:
            log("adapter", state="refused", error=reason)
            return self.text(400, reason)
        install(json.loads(body)["adapters"])
        return self.text(200, "ok")

    def do_POST(self):
        path = urllib.parse.urlsplit(self.path).path
        body = self._body()
        if path == "/loras/sync":
            return self.loras_sync(body)
        if path in ("/drain", "/undrain"):
            with LOCK:
                REPORT["engine"]["draining"] = path == "/drain"
            log("launcher", state="drained" if path == "/drain" else "undrained")
            return self.text(200, "ok")
        if path in ("/", "/started", "/report"):
            return self.text(405, "method not allowed")
        return self.text(404, "not found")


def serve():
    """The launcher's port answers before anything else."""
    try:
        server = http.server.ThreadingHTTPServer(("", LAUNCHER_PORT), Handler)
    except OSError as exc:
        sys.stderr.write("launcher: cannot listen on port %d: %s\n" % (LAUNCHER_PORT, exc))
        sys.exit(1)
    threading.Thread(target=server.serve_forever, name="http", daemon=True).start()


def wait_for_step(thread, deadline, give_up):
    """Waits for one start step's thread within its limit; past it, one give_up() and the start goes on."""
    while thread.is_alive():
        left = deadline - time.monotonic()
        if left <= 0:
            with LOCK:
                if thread.is_alive():
                    give_up()
            return
        thread.join(min(0.1, left))


def main():
    global REPORT, ENGINE_ARGV, ENGINE_PORT, SERVED, KIND, ROOT, BUCKET, KEY, HEALTH_OK, LAST_HEALTH
    global SNAPSHOT, RESTARTED, STARTED_OK
    flags, ENGINE_ARGV = parse_flags(sys.argv[1:])
    for arg in ENGINE_ARGV:
        if arg.startswith("--port="):
            ENGINE_PORT = int(arg.split("=", 1)[1])
        elif arg.startswith("--served-model-name="):
            SERVED = arg.split("=", 1)[1]
    lora = take_lora(flags)  # a usage error exits here, before the port answers
    ROOT = os.environ.get("VLLM_CACHE_ROOT", "")
    BUCKET, KEY = flags.get("cache-bucket", ""), flags.get("cache-key", "")
    KIND = flags.get("kind", "")
    SNAPSHOT = "snapshot" in flags
    STARTED_OK = False
    REPORT = {
        "envHash": flags.get("env-hash", ""),
        "cacheKey": KEY,
        "compileCache": {"state": "pending" if BUCKET else "off", "bytes": 0, "seconds": 0.0, "error": ""},
        "readAhead": {"state": "off", "files": 0, "bytes": 0, "seconds": 0.0},
        "snapshot": {"state": "waiting" if SNAPSHOT else "off", "seconds": 0.0, "error": ""},
        "engine": {"starts": 0, "started": False, "ready": False, "draining": False, "terminating": False},
    }
    if lora:
        REPORT["adapters"] = []
    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGINT, on_signal)
    serve()
    # With the adapters on, the guard is written before any engine starts (a base never runs with
    # open adapter endpoints), and the worker takes the lists the mounted file and /loras/sync give it.
    if lora:
        write_guard()
        threading.Thread(target=work, name="adapters", daemon=True).start()

    # The compile cache and the read-ahead run together, each within its own limit.
    now = time.monotonic()
    fetch_t = ahead_t = None
    fetch_deadline = ahead_deadline = 0.0
    if BUCKET:
        fetch_deadline = now + CACHE_TIMEOUT
        fetch_t = threading.Thread(target=fetch_cache, name="fetch-cache", daemon=True)
        fetch_t.start()
    if "read-ahead" in flags:
        REPORT["readAhead"]["state"] = "running"
        ahead_deadline = now + READ_AHEAD_TIMEOUT
        ahead_t = threading.Thread(target=read_ahead, args=(flags["read-ahead"],), name="read-ahead", daemon=True)
        ahead_t.start()
    if fetch_t:
        wait_for_step(fetch_t, fetch_deadline, fetch_given_up)
    if ahead_t:
        wait_for_step(ahead_t, ahead_deadline, ahead_given_up)

    # The engine, started once more without the cache if vLLM refuses it after a hit (step 4), and
    # with --snapshot once more after a start that wasn't a hit (step 6, K37).
    attempt = 0
    restarted = False  # this start is the snapshot's own second one
    while True:
        engine = start_engine()
        if engine is None:
            sys.exit(128 + signal.SIGTERM)  # terminating won the race; no engine starts after it
        if wait_healthy(engine):
            was_restart, restarted = restarted, False
            with LOCK:
                HEALTH_OK = True
                if was_restart:
                    RESTARTED = True  # the restart (step 6) is done: /started may turn 200 (step 7)
                # The restart (step 6) is owed when this start wasn't a cache hit, the cache off
                # included. It comes before /started turns 200 (step 7), so it is decided here,
                # with HEALTH_OK under one lock: /started never answers 200 in between.
                restart = (SNAPSHOT and not was_restart and not REPORT["engine"]["terminating"]
                           and REPORT["compileCache"]["state"] != "hit")
                if restart:
                    RESTARTED = False
            log("engine", state="healthy", starts=REPORT["engine"]["starts"])
            with LOCK:
                miss = bool(BUCKET) and REPORT["compileCache"]["state"] == "miss"
            if miss:
                store_cache()
            if restart:
                # The engine is stopped and started once more with the same command: vLLM reads the
                # compile cache the first start wrote into VLLM_CACHE_ROOT, so the snapshot holds a
                # hit's larger KV cache. An early exit in the second start ends the launcher below.
                log("engine", state="restart", starts=REPORT["engine"]["starts"])
                engine.send_signal(signal.SIGTERM)
                engine.wait()
                restarted = True
                continue
            # The adapters (v0.6, between steps 5 and 9) are loaded before the pod is Ready; then the
            # save (step 8) waits for the startup probe's 200, and the one real request (step 9)
            # turns the pod Ready.
            if lora:
                start_adapters()
            if SNAPSHOT:
                snapshot_save()
            if not one_request(engine):
                break
            with LOCK:
                LAST_HEALTH = time.monotonic()  # it has just answered a real request
                REPORT["engine"]["ready"] = True
            log("launcher", state="ready", starts=REPORT["engine"]["starts"])
            while engine.poll() is None:
                # Not engine.wait(): a signal that lands just as the main thread enters that call is only
                # noted, and its handler wouldn't run until the engine exits. The pod would ignore its SIGTERM.
                time.sleep(0.2)
            break
        with LOCK:
            state = REPORT["compileCache"]["state"]
            terminating = REPORT["engine"]["terminating"]
        code = engine_exit_code(engine)
        if state == "hit" and not terminating and attempt == 0:
            attempt = 1
            with LOCK:
                empty_root()
                REPORT["compileCache"].update(state="rejected",
                                              error="vLLM refused the cache (exit %d)" % code)
            log("cache", state="rejected", error=REPORT["compileCache"]["error"])
            continue
        log("engine", state="exit", code=code, starts=REPORT["engine"]["starts"])
        sys.exit(code)
    log("engine", state="exit", code=engine_exit_code(engine), starts=REPORT["engine"]["starts"])
    sys.exit(engine_exit_code(engine))


main()
