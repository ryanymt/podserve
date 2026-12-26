"""podserve's launcher (v0.4, P06 D10, D15, D16): the wrapper that runs vLLM in every model pod.

It runs as `python3 -c SOURCE [--env-hash=H] [--cache-bucket=B --cache-key=K] [--read-ahead=L]
[--snapshot] [--kind=K] -- ENGINE...`, embedded by pkg/render/launcher/launcher.go, on the standard
library alone. Under `-c` there is no __file__ and sys.argv[0] is `-c`: the flags start at sys.argv[1].
Before the engine starts, its port (8081) answers; the compile cache is fetched from the bucket and
unpacked into VLLM_CACHE_ROOT (or missed, or given up) and the image's small files are read ahead,
each within its own limit. Then the engine starts, vLLM's /health is waited for, the cache is
stored once after a miss, the one real request of the model's kind is asked (`--kind=embed` or
`--kind=rerank`, v0.5; without it a completion), and the start is done. With --snapshot
(v0.4, K37) a start that wasn't a cache hit is run twice — the engine is stopped and started once
more, so the Pod snapshot holds what a hit's start holds — and once the startup probe has seen
/started the launcher writes to GKE's checkpoint path: the pod is saved there, or is a pod restored
from the save. On its port it answers / for the readiness probe and the pool's health check,
/started for the startup probe, /report for the operator and /drain, /undrain for the sleep. It
hands the pod the engine's exit code (128 + N when a signal N killed it), restarts the engine once
without the cache if vLLM refuses it, and forwards SIGTERM and SIGINT; before the engine has
started, a SIGTERM ends the launcher at once with 143.
docs/design/platform.md "The launcher" and "The compile cache" are the contract. The access token
never reaches a log or the report.
"""
import base64
import gzip
import http.server
import io
import json
import os
import queue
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
        for name in ("env-hash", "cache-bucket", "cache-key", "read-ahead", "kind"):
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
    """The one real request of the model's kind (v0.5, P07 D9), retried every 0.2 s while the engine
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
        """Reads what the request carries, so a kept-alive connection stays in step."""
        try:
            length = min(int(self.headers.get("Content-Length") or 0), 1 << 20)
        except ValueError:
            length = 0
        if length > 0:
            self.rfile.read(length)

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
            return self.text(200, "ok") if engine_up() else self.text(503, "unhealthy")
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
                body = json.dumps(snapshot, separators=(",", ":")).encode()
            return self.answer(200, body)
        if path in ("/drain", "/undrain"):
            return self.text(405, "method not allowed")
        return self.text(404, "not found")

    def do_POST(self):
        path = urllib.parse.urlsplit(self.path).path
        self._body()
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
    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGINT, on_signal)
    serve()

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
            # The save (step 8) waits for the startup probe's 200; then the one real request
            # (step 9) turns the pod Ready.
            if SNAPSHOT:
                snapshot_save()
            if not one_request(engine):
                break
            with LOCK:
                LAST_HEALTH = time.monotonic()  # it has just answered a real request
                REPORT["engine"]["ready"] = True
            log("launcher", state="ready", starts=REPORT["engine"]["starts"])
            engine.wait()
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
