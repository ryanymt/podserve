"""A fake vLLM for the launcher's tests (P06 T2; the kinds, P07 T2; the adapter endpoints, P08 T2. Parked for P08's T8: `git mv` it to
pkg/render/launcher/, in place of the one there, unchanged).

It takes `--port=N` and `--served-model-name=NAME` from its arguments, serves GET /health and one API on 127.0.0.1,
and does what these environment variables say:
  FAKE_KIND                 the API: "" for POST /v1/completions, "embed" for /v1/embeddings, "rerank" for /v1/rerank.
                            As vLLM does, it answers 404 on the others'
  FAKE_LOG                  a file it appends one JSON object a line to: start (argv, cache files), completion (the kind's
                            request, with its path), signal
  FAKE_HEALTHY_AFTER        seconds before /health answers 200 (default 0.2)
  FAKE_UNHEALTHY_AFTER      seconds after it became healthy that /health turns 503 for good
  FAKE_BUSY_AFTER           seconds after it became healthy that /health stops answering, for FAKE_BUSY_FOR seconds
  FAKE_EXIT_BEFORE_HEALTH   an exit code: exit with it before /health ever answers 200
  FAKE_REJECT_CACHE         "1": exit 3 before /health if $VLLM_CACHE_ROOT/bad exists
  FAKE_WRITE_CACHE          "1": write $VLLM_CACHE_ROOT/torch_compile_cache/model/x.bin (1000 bytes) at start
  FAKE_COMPLETIONS_FAIL     how many of those requests answer 503 before one answers 200
  FAKE_LORA_DELAY           seconds each load of an adapter takes (default 0)
  FAKE_LORA_REFUSE          a name whose load answers 500 "no such module"
  FAKE_LORA_ALREADY         a name whose load answers vLLM's 400 for a name it has
  FAKE_UNLOAD_FAILS         how many unloads answer 500 before one works
  FAKE_SIGTERM              what SIGTERM does: an exit code (default 0), or "die" to die of the signal
  FAKE_SIGTERM_DELAY        seconds it keeps serving after SIGTERM before it does that (default 0)
With VLLM_ALLOW_RUNTIME_LORA_UPDATING=1 it has vLLM's POST /v1/load_lora_adapter and /v1/unload_lora_adapter, with vLLM's
statuses, and logs each as load (name, path, the folder's files with their sizes, the status) or unload (name, status, whether
the folder was still there).
"""
import http.server, json, os, signal, sys, threading, time

E = os.environ
port = next(int(a.split("=", 1)[1]) for a in sys.argv if a.startswith("--port="))
served = next((a.split("=", 1)[1] for a in sys.argv if a.startswith("--served-model-name=")), "")
root = E.get("VLLM_CACHE_ROOT", "")
t0 = time.monotonic()
API = {"": "/v1/completions", "embed": "/v1/embeddings", "rerank": "/v1/rerank"}[E.get("FAKE_KIND", "")]
ANSWER = {
    "/v1/completions": {"choices": [{"text": "pong"}], "model": served},
    "/v1/embeddings": {"data": [{"index": 0, "embedding": [0.6, 0.8]}], "model": served},
    "/v1/rerank": {"results": [{"index": 0, "relevance_score": 0.9}], "model": served},
}[API]
state = {"healthy_at": None, "completions": 0, "unloads": 0}
LORAS, BUSY = {}, threading.Lock()


def log(event, **kw):
    if E.get("FAKE_LOG"):
        with open(E["FAKE_LOG"], "a") as f:
            f.write(json.dumps({"event": event, "t": time.time(), **kw}) + "\n")


def cache_files():
    out = []
    if root and os.path.isdir(root):
        for d, _, fs in os.walk(root):
            out += [os.path.relpath(os.path.join(d, x), root) for x in fs]
    return sorted(out)


log("start", argv=sys.argv[1:], cache=cache_files(), env={k: E.get(k) for k in ("VLLM_CACHE_ROOT", "HF_HUB_OFFLINE")},
    guard=os.path.exists(os.path.join(E.get("PODSERVE_GUARD_DIR", "/nowhere"), "podserve_guard.py")))
if E.get("FAKE_REJECT_CACHE") == "1" and root and os.path.exists(os.path.join(root, "bad")):
    log("reject")
    sys.exit(3)
if E.get("FAKE_WRITE_CACHE") == "1" and root:
    os.makedirs(os.path.join(root, "torch_compile_cache", "model"), exist_ok=True)
    with open(os.path.join(root, "torch_compile_cache", "model", "x.bin"), "wb") as f:
        f.write(b"x" * 1000)
if E.get("FAKE_EXIT_BEFORE_HEALTH"):
    time.sleep(0.2)
    log("exit", code=int(E["FAKE_EXIT_BEFORE_HEALTH"]))
    sys.exit(int(E["FAKE_EXIT_BEFORE_HEALTH"]))


def healthy():
    now = time.monotonic()
    if now - t0 < float(E.get("FAKE_HEALTHY_AFTER", "0.2")):
        return False
    if state["healthy_at"] is None:
        state["healthy_at"] = now
    after = E.get("FAKE_UNHEALTHY_AFTER")
    return not (after and now - state["healthy_at"] > float(after))


def error(code, message):
    return code, json.dumps({"error": {"message": message, "type": "InvalidUserInput", "param": None, "code": code}}).encode()


def load(req):
    name, path = req["lora_name"], req["lora_path"]
    if not BUSY.acquire(blocking=False):
        log("overlap", name=name)
        BUSY.acquire()
    try:
        time.sleep(float(E.get("FAKE_LORA_DELAY", "0")))
        files = {x: os.path.getsize(os.path.join(path, x)) for x in sorted(os.listdir(path))} if os.path.isdir(path) else None
        if name == E.get("FAKE_LORA_REFUSE"):
            answer = error(500, "no such module")
        elif name == served:
            answer = error(400, "The lora adapter '%s' conflicts with a served base model." % name)
        elif name in LORAS or name == E.get("FAKE_LORA_ALREADY"):
            answer = error(400, "The lora adapter '%s' has already been loaded. If you want to load the adapter in place, set "
                                "'load_inplace' to True." % name)
        elif files is None:
            answer = error(404, "No adapter found for %s" % path)
        else:
            answer = 200, b"Success: LoRA adapter added successfully."
        if answer[0] == 200 or name == E.get("FAKE_LORA_ALREADY"):
            LORAS[name] = path
        log("load", name=name, path=path, files=files, status=answer[0], n=state["completions"])
        return answer
    finally:
        BUSY.release()


def unload(req):
    name = req["lora_name"]
    state["unloads"] += 1
    if state["unloads"] <= int(E.get("FAKE_UNLOAD_FAILS", "0")):
        answer = error(500, "try again")
    elif name not in LORAS:
        answer = error(404, "The lora adapter '%s' cannot be found." % name)
    else:
        answer = 200, b"Success: LoRA adapter removed successfully."
    log("unload", name=name, status=answer[0], folder=os.path.isdir(LORAS.get(name, "/nowhere")))
    if answer[0] == 200:
        del LORAS[name]
    return answer


class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def answer(self, code, body=b"{}"):
        self.send_response(code)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/health":
            busy = E.get("FAKE_BUSY_AFTER")
            if busy and state["healthy_at"] is not None:
                since = time.monotonic() - state["healthy_at"] - float(busy)
                if 0 <= since < float(E["FAKE_BUSY_FOR"]):
                    time.sleep(float(E["FAKE_BUSY_FOR"]) - since)
            self.answer(200 if healthy() else 503)
        else:
            self.answer(404)

    def do_POST(self):
        body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
        if E.get("VLLM_ALLOW_RUNTIME_LORA_UPDATING") == "1" and self.path in ("/v1/load_lora_adapter", "/v1/unload_lora_adapter"):
            if self.headers.get("Content-Type") != "application/json":
                return self.answer(415)
            return self.answer(*(load if self.path == "/v1/load_lora_adapter" else unload)(json.loads(body)))
        if self.path != API:
            log("not-found", path=self.path)
            return self.answer(404)
        state["completions"] += 1
        req = json.loads(body or b"{}")
        log("completion", n=state["completions"], path=self.path, request=req)
        if state["completions"] <= int(E.get("FAKE_COMPLETIONS_FAIL", "0")) or not healthy():
            return self.answer(503)
        self.answer(200, json.dumps(ANSWER).encode())


def on_term(n, f):
    log("signal", signum=n)
    time.sleep(float(E.get("FAKE_SIGTERM_DELAY", "0")))
    what = E.get("FAKE_SIGTERM", "0")
    if what == "die":
        signal.signal(n, signal.SIG_DFL)
        os.kill(os.getpid(), n)
    os._exit(int(what))


signal.signal(signal.SIGTERM, on_term)
signal.signal(signal.SIGINT, on_term)


class Server(http.server.ThreadingHTTPServer):
    def handle_error(self, request, client_address):
        if not isinstance(sys.exc_info()[1], ConnectionError):  # a client that hung up is no error here
            super().handle_error(request, client_address)


srv = Server(("127.0.0.1", port), H)
threading.Thread(target=srv.serve_forever, daemon=True).start()
while True:
    time.sleep(0.1)
