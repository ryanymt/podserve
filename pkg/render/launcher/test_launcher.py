"""The launcher's tests (P06 T2; --kind, P07 T2. Parked for P07's T8: `git mv` it to pkg/render/launcher/test_launcher.py,
in place of the one there, unchanged).

They pin docs/design/platform.md "The launcher": its command line, the compile cache's fetch and store against a fake
GCS and metadata server, the read-ahead, the engine's restart after a rejected cache, the answers on its port, the
drain, SIGTERM and the exit code. The engine is fake_engine.py (same folder). tests/launcher.test.sh runs them.
"""
import base64, gzip, http.server, io, json, os, shutil, signal, socket, subprocess, sys, tarfile, tempfile, threading, time
import unittest, urllib.error, urllib.parse, urllib.request

HERE = os.path.dirname(os.path.abspath(__file__))
with open(os.path.join(HERE, "launcher.py")) as _f:
    SOURCE = _f.read()
ENGINE = os.path.join(HERE, "fake_engine.py")
BUCKET, KEY = "podserve-cache-test", "k0123456789abcdef0123"
OBJECT = "compile/" + KEY + ".tar"
TOKEN = "test-token"


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def tar_of(files):
    """An uncompressed tar holding files ({name: bytes}), as the launcher stores the cache."""
    b = io.BytesIO()
    with tarfile.open(fileobj=b, mode="w") as t:
        for name, data in files.items():
            info = tarfile.TarInfo(name)
            info.size = len(data)
            t.addfile(info, io.BytesIO(data))
    return b.getvalue()


class QuietServer(http.server.ThreadingHTTPServer):
    """Prints no traceback for a client that hung up: the launcher does, at its limits, and some tests make it (Y4)."""

    def handle_error(self, request, client_address):
        if not isinstance(sys.exc_info()[1], ConnectionError):
            super().handle_error(request, client_address)


class FakeGCS:
    """GCS's JSON API and the metadata server's token, on one port. objects maps an object name to its bytes."""

    def __init__(self):
        self.objects, self.requests = {}, []
        self.get_status, self.get_delay, self.upload_status, self.upload_delay = None, 0.0, None, 0.0
        fake = self

        class H(http.server.BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def answer(self, code, body=b""):
                self.send_response(code)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_GET(self):
                u = urllib.parse.urlsplit(self.path)
                fake.requests.append(("GET", self.path, dict(self.headers), b""))
                if u.path == "/computeMetadata/v1/instance/service-accounts/default/token":
                    if self.headers.get("Metadata-Flavor") != "Google":
                        return self.answer(403)
                    return self.answer(200, json.dumps({"access_token": TOKEN, "expires_in": 3599, "token_type": "Bearer"}).encode())
                prefix = "/storage/v1/b/" + BUCKET + "/o/"
                if not u.path.startswith(prefix) or urllib.parse.parse_qs(u.query).get("alt") != ["media"]:
                    return self.answer(404)
                if self.headers.get("Authorization") != "Bearer " + TOKEN:
                    return self.answer(401)
                time.sleep(fake.get_delay)
                if fake.get_status:
                    return self.answer(fake.get_status)
                name = urllib.parse.unquote(u.path[len(prefix):])
                if name not in fake.objects:
                    return self.answer(404)
                self.answer(200, fake.objects[name])

            def do_POST(self):
                body = self.rfile.read(int(self.headers.get("Content-Length", "0")))
                fake.requests.append(("POST", self.path, dict(self.headers), body))
                u = urllib.parse.urlsplit(self.path)
                q = urllib.parse.parse_qs(u.query)
                if u.path != "/upload/storage/v1/b/" + BUCKET + "/o" or q.get("uploadType") != ["media"]:
                    return self.answer(404)
                if self.headers.get("Authorization") != "Bearer " + TOKEN:
                    return self.answer(401)
                time.sleep(fake.upload_delay)
                if fake.upload_status:
                    return self.answer(fake.upload_status)
                name = q["name"][0]
                if q.get("ifGenerationMatch") == ["0"] and name in fake.objects:
                    return self.answer(412)
                fake.objects[name] = body
                self.answer(200, json.dumps({"name": name, "size": str(len(body))}).encode())

        self.server = QuietServer(("127.0.0.1", 0), H)
        self.url = "http://127.0.0.1:%d" % self.server.server_address[1]
        threading.Thread(target=self.server.serve_forever, daemon=True).start()

    def uploads(self):
        return [r for r in self.requests if r[0] == "POST"]

    def downloads(self):
        return [r for r in self.requests if r[0] == "GET" and "/storage/" in r[1]]

    def close(self):
        self.server.shutdown()
        self.server.server_close()


class Launcher(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp()
        self.root = os.path.join(self.tmp, "cache", "vllm")
        self.gcs = FakeGCS()
        self.port, self.engine_port = free_port(), free_port()
        self.log = os.path.join(self.tmp, "engine.log")
        self.proc = None

    def tearDown(self):
        if self.proc:  # the launcher leads its own process group: the engine it started goes with it, even after it exited
            try:
                os.killpg(self.proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            self.proc.wait()
        if self.proc:
            self.out.close()
            self.err.close()
        self.gcs.close()
        shutil.rmtree(self.tmp, ignore_errors=True)

    # --- running it -------------------------------------------------------------------------------------------

    def start(self, flags=None, cache=True, env=None, engine_args=None):
        """Starts the launcher the way render does: python3 -c SOURCE FLAGS -- ENGINE...; flags come after
        --env-hash, and cache=True adds --cache-bucket and --cache-key."""
        args = ["--env-hash=0123456789ab"]
        if cache:
            args += ["--cache-bucket=" + BUCKET, "--cache-key=" + KEY]
        args += flags or []
        engine = [sys.executable, ENGINE, "--port=%d" % self.engine_port, "--served-model-name=test/model"]
        e = dict(os.environ, VLLM_CACHE_ROOT=self.root, HF_HUB_OFFLINE="1", FAKE_LOG=self.log,
                 PODSERVE_LAUNCHER_PORT=str(self.port), PODSERVE_GCS_URL=self.gcs.url, PODSERVE_METADATA_URL=self.gcs.url)
        e.update(env or {})
        self.out = open(os.path.join(self.tmp, "launcher.out"), "w")
        self.err = open(os.path.join(self.tmp, "launcher.err"), "w")
        self.proc = subprocess.Popen([sys.executable, "-c", SOURCE] + args + ["--"] + (engine_args or engine),
                                     env=e, stdout=self.out, stderr=self.err, start_new_session=True)
        return self.proc

    def get(self, path, method="GET"):
        req = urllib.request.Request("http://127.0.0.1:%d%s" % (self.port, path), method=method,
                                     data=b"" if method == "POST" else None)
        try:
            with urllib.request.urlopen(req, timeout=3) as r:
                return r.status, r.read()
        except urllib.error.HTTPError as e:
            return e.code, e.read()
        except OSError:
            return None, b""

    def report(self):
        code, body = self.get("/report")
        self.assertEqual(code, 200, body)
        return json.loads(body)

    def wait_for(self, what, cond, timeout=15):
        end = time.monotonic() + timeout
        while time.monotonic() < end:
            v = cond()
            if v:
                return v
            if self.proc.poll() is not None:
                break
            time.sleep(0.05)
        v = cond()
        if not v:
            self.fail("%s: not within %ss; launcher exit %s\nstderr: %s" % (what, timeout, self.proc.poll(), self.stderr()))
        return v

    def wait_ready(self):
        self.wait_for("GET / is 200", lambda: self.get("/")[0] == 200)

    def exit_code(self, timeout=15):
        try:
            return self.proc.wait(timeout)
        except subprocess.TimeoutExpired:
            self.fail("the launcher didn't exit; stderr: " + self.stderr())

    def stderr(self):
        self.err.flush()
        with open(os.path.join(self.tmp, "launcher.err")) as f:
            return f.read()

    def engine_log(self):
        if not os.path.exists(self.log):
            return []
        with open(self.log) as f:
            return [json.loads(l) for l in f if l.strip()]

    def events(self, name):
        return [e for e in self.engine_log() if e["event"] == name]

    def stop(self, expect=0):
        self.proc.send_signal(signal.SIGTERM)
        self.assertEqual(self.exit_code(), expect)

    # --- the command line ---------------------------------------------------------------------------------------

    def test_no_engine_is_a_usage_error(self):
        for argv in (["--env-hash=x"], ["--env-hash=x", "--"]):
            p = subprocess.run([sys.executable, "-c", SOURCE] + argv, capture_output=True, text=True, timeout=10,
                               env=dict(os.environ, PODSERVE_LAUNCHER_PORT=str(self.port)))
            self.assertEqual(p.returncode, 2, argv)
            self.assertTrue(p.stderr.startswith("launcher: "), p.stderr)

    def test_an_unknown_flag_is_a_usage_error(self):
        p = subprocess.run([sys.executable, "-c", SOURCE, "--env-hash=x", "--nope=1", "--", "true"],
                           capture_output=True, text=True, timeout=10, env=dict(os.environ, PODSERVE_LAUNCHER_PORT=str(self.port)))
        self.assertEqual(p.returncode, 2)
        self.assertTrue(p.stderr.startswith("launcher: "), p.stderr)

    def test_the_cache_needs_both_flags_and_a_root(self):
        for argv, env in ((["--cache-bucket=b", "--", "true"], {}), (["--cache-key=k", "--", "true"], {}),
                          (["--cache-bucket=b", "--cache-key=k", "--", "true"], {"VLLM_CACHE_ROOT": ""})):
            e = dict(os.environ, PODSERVE_LAUNCHER_PORT=str(self.port), VLLM_CACHE_ROOT=self.root)
            e.update(env)
            p = subprocess.run([sys.executable, "-c", SOURCE, "--env-hash=x"] + argv, capture_output=True, text=True, timeout=10, env=e)
            self.assertEqual(p.returncode, 2, argv)
            self.assertTrue(p.stderr.startswith("launcher: "), p.stderr)

    def test_an_engine_that_cannot_start_exits_127(self):
        self.start(cache=False, engine_args=[os.path.join(self.tmp, "no-such-engine")])
        self.assertEqual(self.exit_code(), 127)

    # --- no cache, no read-ahead --------------------------------------------------------------------------------

    def test_with_every_lever_off_it_runs_the_engine_and_answers(self):
        self.start(cache=False)
        self.wait_ready()
        self.assertEqual(self.get("/started")[0], 200)
        start = self.events("start")
        self.assertEqual(len(start), 1)
        self.assertEqual(start[0]["argv"], ["--port=%d" % self.engine_port, "--served-model-name=test/model"])
        self.assertEqual(start[0]["env"], {"VLLM_CACHE_ROOT": self.root, "HF_HUB_OFFLINE": "1"})
        r = self.report()
        self.assertEqual(r["envHash"], "0123456789ab")
        self.assertEqual(r["cacheKey"], "")
        self.assertEqual(r["compileCache"]["state"], "off")
        self.assertEqual(r["readAhead"]["state"], "off")
        self.assertIsInstance(r["engine"].pop("pid"), int)
        self.assertEqual(r["engine"], {"starts": 1, "started": True, "ready": True, "draining": False, "terminating": False})
        self.assertEqual(self.gcs.requests, [])
        # The one real completion: the served name, one token.
        c = self.events("completion")
        self.assertGreaterEqual(len(c), 1)
        self.assertEqual(c[-1]["request"]["model"], "test/model")
        self.assertEqual(c[-1]["request"]["max_tokens"], 1)
        self.stop(0)
        self.assertEqual(len(self.events("signal")), 1)

    def test_the_port_answers_before_the_engine_is_healthy(self):
        self.start(cache=False, env={"FAKE_HEALTHY_AFTER": "2"})
        self.wait_for("the launcher answers", lambda: self.get("/report")[0] == 200)
        self.assertEqual(self.get("/")[0], 503)
        self.assertEqual(self.get("/started")[0], 503)
        self.assertFalse(self.report()["engine"]["started"])
        self.wait_ready()

    def test_ready_waits_for_a_completion(self):
        self.start(cache=False, env={"FAKE_COMPLETIONS_FAIL": "3"})
        self.wait_ready()
        self.assertGreaterEqual(len(self.events("completion")), 4)
        self.assertTrue(self.report()["engine"]["ready"])

    # --- the model's kind (v0.5) ----------------------------------------------------------------------------------

    def test_each_kind_is_asked_its_own_request(self):
        # The bodies are pkg/platform.ReadyRequest's (pkg/platform/ready_test.go pins them there).
        for kind, path, body in (
                ("embed", "/v1/embeddings", {"model": "test/model", "input": "ping"}),
                ("rerank", "/v1/rerank", {"model": "test/model", "query": "ping", "documents": ["ping"]})):
            with self.subTest(kind):
                self.start(flags=["--kind=" + kind], cache=False, env={"FAKE_KIND": kind, "FAKE_COMPLETIONS_FAIL": "2"})
                self.wait_ready()
                asked = self.events("completion")
                self.assertGreaterEqual(len(asked), 3)  # two 503s, then the answer
                self.assertEqual({e["path"] for e in asked}, {path})
                self.assertEqual(asked[-1]["request"], body)
                self.assertEqual(self.events("not-found"), [])
                self.stop(0)
                self.out.close()
                self.err.close()
                os.remove(self.log)
        self.start(cache=False)  # for tearDown, and the default again
        self.wait_ready()
        self.assertEqual(self.events("completion")[-1]["request"], {"model": "test/model", "prompt": "ping", "max_tokens": 1})

    def test_a_kind_that_doesnt_answer_is_never_ready(self):
        # An embedding engine answers /v1/embeddings only: asked for a completion, the pod must stay out of the pool.
        self.start(cache=False, env={"FAKE_KIND": "embed"})
        self.wait_for("a request", lambda: len(self.events("not-found")) >= 3)
        self.assertEqual(self.get("/")[0], 503)
        self.assertFalse(self.report()["engine"]["ready"])

    def test_another_kind_is_a_usage_error(self):
        for flags in (["--kind=text"], ["--kind="], ["--kind=embed", "--kind=embed"]):
            p = subprocess.run([sys.executable, "-c", SOURCE, "--env-hash=x"] + flags + ["--", "true"],
                               capture_output=True, text=True, timeout=10, env=dict(os.environ, PODSERVE_LAUNCHER_PORT=str(self.port)))
            self.assertEqual(p.returncode, 2, flags)
            self.assertTrue(p.stderr.startswith("launcher: "), p.stderr)

    # --- the compile cache ----------------------------------------------------------------------------------------

    def test_a_miss_starts_clean_and_stores_once(self):
        self.start(env={"FAKE_WRITE_CACHE": "1"})
        self.wait_ready()
        self.assertEqual(self.events("start")[0]["cache"], [])
        d = self.gcs.downloads()
        self.assertEqual(len(d), 1)
        self.assertEqual(urllib.parse.unquote(urllib.parse.urlsplit(d[0][1]).path), "/storage/v1/b/%s/o/%s" % (BUCKET, OBJECT))
        up = self.wait_for("one upload", lambda: self.gcs.uploads())
        self.assertEqual(len(up), 1)
        _, path, headers, body = up[0]
        q = urllib.parse.parse_qs(urllib.parse.urlsplit(path).query)
        self.assertEqual(q, {"uploadType": ["media"], "ifGenerationMatch": ["0"], "name": [OBJECT]})
        self.assertEqual(headers.get("Content-Type"), "application/x-tar")
        with tarfile.open(fileobj=io.BytesIO(body)) as t:
            names = [os.path.normpath(m.name) for m in t.getmembers() if m.isfile()]
        self.assertEqual(names, [os.path.join("torch_compile_cache", "model", "x.bin")])
        r = self.wait_for("stored", lambda: self.report()["compileCache"]["state"] == "stored" and self.report())
        self.assertEqual(r["compileCache"]["bytes"], len(body))
        self.assertEqual(r["cacheKey"], KEY)
        self.assertEqual(r["engine"]["starts"], 1)

    def test_a_hit_is_unpacked_before_the_engine_starts(self):
        archive = tar_of({"torch_compile_cache/model/y.bin": b"y" * 10, "modelinfos/a.json": b"{}"})
        self.gcs.objects[OBJECT] = archive
        self.start()
        self.wait_ready()
        self.assertEqual(self.events("start")[0]["cache"], [os.path.join("modelinfos", "a.json"), os.path.join("torch_compile_cache", "model", "y.bin")])
        r = self.report()
        self.assertEqual(r["compileCache"]["state"], "hit")
        self.assertEqual(r["compileCache"]["bytes"], len(archive))
        time.sleep(0.5)
        self.assertEqual(self.gcs.uploads(), [])

    def test_an_archive_already_there_is_exists(self):
        self.gcs.upload_status = 412
        self.start(env={"FAKE_WRITE_CACHE": "1"})
        self.wait_ready()
        self.wait_for("exists", lambda: self.report()["compileCache"]["state"] == "exists")

    def test_a_failed_upload_is_not_fatal(self):
        self.gcs.upload_status = 500
        self.start(env={"FAKE_WRITE_CACHE": "1"})
        self.wait_ready()
        r = self.wait_for("not-stored", lambda: self.report()["compileCache"]["state"] == "not-stored" and self.report())
        self.assertTrue(r["compileCache"]["error"])

    def test_the_store_comes_before_started(self):
        # Review M5 at the T2 checkpoint: after a miss, /started stays 503 until the store is done or given up.
        self.gcs.upload_delay = 1.5
        self.start(env={"FAKE_WRITE_CACHE": "1"})
        self.wait_for("the upload begins", lambda: self.gcs.uploads())
        self.assertEqual(self.get("/started"), (503, b"starting\n"))
        self.assertFalse(self.report()["engine"]["started"])
        self.wait_ready()
        self.assertEqual(self.report()["compileCache"]["state"], "stored")

    def test_a_slow_store_is_given_up_at_its_limit(self):
        # The store has the cache's limit (PODSERVE_CACHE_TIMEOUT): past it the start goes on, and the state is not-stored.
        self.gcs.upload_delay = 4
        t = time.monotonic()
        self.start(env={"FAKE_WRITE_CACHE": "1", "PODSERVE_CACHE_TIMEOUT": "1"})
        self.wait_ready()
        self.assertLess(time.monotonic() - t, 3.5)
        r = self.report()
        self.assertEqual(r["compileCache"]["state"], "not-stored")
        self.assertTrue(r["compileCache"]["error"])

    def test_an_archive_over_the_cap_is_an_error(self):
        # Review note 9 at the T2 checkpoint: the archive is read into memory, so it has a cap (PODSERVE_CACHE_MAX_BYTES,
        # 1 GiB); one over it is an error, and the engine starts clean.
        self.gcs.objects[OBJECT] = tar_of({"torch_compile_cache/model/y.bin": b"y" * 5000})
        self.start(env={"PODSERVE_CACHE_MAX_BYTES": "4096"})
        self.wait_ready()
        r = self.report()
        self.assertEqual(r["compileCache"]["state"], "error")
        self.assertTrue(r["compileCache"]["error"])
        self.assertEqual(self.events("start")[0]["cache"], [])
        time.sleep(0.5)
        self.assertEqual(self.gcs.uploads(), [])

    def test_a_cache_over_the_cap_is_not_stored(self):
        self.start(env={"FAKE_WRITE_CACHE": "1", "PODSERVE_CACHE_MAX_BYTES": "1024"})
        self.wait_ready()
        r = self.report()
        self.assertEqual(r["compileCache"]["state"], "not-stored")
        self.assertTrue(r["compileCache"]["error"])
        self.assertEqual(self.gcs.uploads(), [])

    def test_a_failed_download_starts_clean(self):
        self.gcs.get_status = 500
        self.start(env={"FAKE_WRITE_CACHE": "1"})
        self.wait_ready()
        r = self.report()
        self.assertEqual(r["compileCache"]["state"], "error")
        self.assertTrue(r["compileCache"]["error"])
        self.assertEqual(self.events("start")[0]["cache"], [])
        time.sleep(0.5)
        self.assertEqual(self.gcs.uploads(), [])

    def test_a_slow_download_is_given_up_at_its_limit(self):
        self.gcs.get_delay = 4
        t = time.monotonic()
        self.start(env={"PODSERVE_CACHE_TIMEOUT": "1"})
        self.wait_for("the engine starts", lambda: self.events("start"))
        self.assertLess(time.monotonic() - t, 3.5)
        self.wait_ready()
        self.assertEqual(self.report()["compileCache"]["state"], "error")

    def test_the_report_while_fetching(self):
        self.gcs.get_delay = 1.5
        self.start()
        r = self.wait_for("the report", lambda: self.get("/report")[0] == 200 and self.report())
        self.assertEqual(r["compileCache"]["state"], "pending")
        self.assertEqual(r["engine"]["starts"], 0)
        self.assertEqual(self.get("/")[1].strip(), b"starting")
        self.wait_ready()

    def test_an_archive_that_escapes_its_folder_is_refused(self):
        self.gcs.objects[OBJECT] = tar_of({"../escaped.txt": b"no"})
        self.start()
        self.wait_ready()
        self.assertEqual(self.report()["compileCache"]["state"], "error")
        self.assertFalse(os.path.exists(os.path.join(self.tmp, "cache", "escaped.txt")))
        self.assertEqual(self.events("start")[0]["cache"], [])

    def test_a_rejected_cache_restarts_the_engine_once_without_it(self):
        self.gcs.objects[OBJECT] = tar_of({"bad": b"!"})
        self.start(env={"FAKE_REJECT_CACHE": "1"})
        self.wait_ready()
        starts = self.events("start")
        self.assertEqual([s["cache"] for s in starts], [["bad"], []])
        r = self.report()
        self.assertEqual(r["compileCache"]["state"], "rejected")
        self.assertEqual(r["engine"]["starts"], 2)
        time.sleep(0.5)
        self.assertEqual(self.gcs.uploads(), [], "a rejected key is never stored again")

    def test_a_second_failure_after_a_rejection_passes_its_exit_code(self):
        self.gcs.objects[OBJECT] = tar_of({"bad": b"!"})
        self.start(env={"FAKE_EXIT_BEFORE_HEALTH": "5"})
        self.assertEqual(self.exit_code(), 5)
        self.assertEqual(len(self.events("start")), 2)

    def test_an_engine_that_fails_without_a_cache_is_not_restarted(self):
        self.start(env={"FAKE_EXIT_BEFORE_HEALTH": "7"})
        self.assertEqual(self.exit_code(), 7)
        self.assertEqual(len(self.events("start")), 1)

    # --- the read-ahead ---------------------------------------------------------------------------------------------

    def test_the_read_ahead_reads_the_small_files_of_each_listed_folder(self):
        a, b, sub = os.path.join(self.tmp, "a"), os.path.join(self.tmp, "b"), os.path.join(self.tmp, "a", "sub")
        for d in (a, b, sub):
            os.makedirs(d)
        files = {os.path.join(a, "1.py"): 100, os.path.join(a, "2.so"): (1 << 20) - 1, os.path.join(a, "big.bin"): 1 << 20,
                 os.path.join(b, "3.pyc"): 50, os.path.join(sub, "not-listed.py"): 10}
        for p, n in files.items():
            with open(p, "wb") as f:
                f.write(b"z" * n)
        os.symlink(os.path.join(b, "3.pyc"), os.path.join(a, "link.pyc"))
        listed = "\n".join([a, b, os.path.join(self.tmp, "missing")]) + "\n"
        arg = base64.b64encode(gzip.compress(listed.encode())).decode()
        self.start(flags=["--read-ahead=" + arg], cache=False)
        self.wait_ready()
        r = self.report()["readAhead"]
        self.assertEqual(r["state"], "done")
        self.assertEqual(r["files"], 3)  # 1.py, 2.so and 3.pyc: not the 1 MiB file, the link, or the subfolder's
        self.assertEqual(r["bytes"], 100 + (1 << 20) - 1 + 50)

    def test_a_bad_read_ahead_list_is_not_fatal(self):
        self.start(flags=["--read-ahead=!!not-base64"], cache=False)
        self.wait_ready()
        self.assertEqual(self.report()["readAhead"]["state"], "error")

    # --- the drain, health, SIGTERM and the exit code ------------------------------------------------------------------

    def test_drain_and_undrain(self):
        self.start(cache=False)
        self.wait_ready()
        self.assertEqual(self.get("/drain", "POST")[0], 200)
        code, body = self.get("/")
        self.assertEqual((code, body.strip()), (503, b"draining"))
        self.assertEqual(self.get("/started")[0], 200)
        self.assertTrue(self.report()["engine"]["draining"])
        self.assertEqual(self.get("/undrain", "POST")[0], 200)
        self.assertEqual(self.get("/")[0], 200)

    def test_an_unhealthy_engine_fails_the_check(self):
        self.start(cache=False, env={"FAKE_UNHEALTHY_AFTER": "1"})
        self.wait_ready()
        self.wait_for("GET / fails", lambda: self.get("/") == (503, b"unhealthy\n"))

    def test_a_busy_engine_stays_up_within_the_grace(self):
        # A large batch holds vLLM's API server, /health with it: the pod must not leave the pool for it (v0.5, P07 T16).
        self.start(cache=False, env={"FAKE_BUSY_AFTER": "1", "FAKE_BUSY_FOR": "4"})
        self.wait_ready()
        slow, end = 0, time.time() + 6
        while time.time() < end:
            t = time.time()
            self.assertEqual(self.get("/"), (200, b"ok\n"))
            slow += time.time() - t > 0.9
            time.sleep(0.1)
        self.assertGreater(slow, 0)  # it was asked while /health didn't answer

    def test_an_engine_that_never_answers_again_fails_the_check_after_the_grace(self):
        self.start(cache=False, env={"FAKE_BUSY_AFTER": "0.5", "FAKE_BUSY_FOR": "60", "PODSERVE_BUSY_GRACE": "2"})
        self.wait_ready()
        self.wait_for("GET / fails", lambda: self.get("/") == (503, b"unhealthy\n"))

    def test_sigterm_fails_the_check_at_once_and_passes_the_engines_code(self):
        self.start(cache=False, env={"FAKE_SIGTERM": "9"})
        self.wait_ready()
        self.proc.send_signal(signal.SIGTERM)
        self.assertEqual(self.exit_code(), 9)
        self.assertEqual(len(self.events("signal")), 1)

    def test_while_terminating_the_check_fails(self):
        self.start(cache=False, env={"FAKE_SIGTERM_DELAY": "2"})
        self.wait_ready()
        self.proc.send_signal(signal.SIGTERM)
        self.assertEqual(self.get("/"), (503, b"terminating\n"))
        self.assertTrue(self.report()["engine"]["terminating"])
        self.assertEqual(self.exit_code(), 0)

    def test_an_engine_killed_by_a_signal_exits_128_plus_it(self):
        self.start(cache=False, env={"FAKE_SIGTERM": "die"})
        self.wait_ready()
        self.proc.send_signal(signal.SIGTERM)
        self.assertEqual(self.exit_code(), 128 + signal.SIGTERM)

    def test_the_engines_own_exit_code_passes(self):
        self.start(cache=False)
        self.wait_ready()
        pid = self.wait_for("the engine's pid", lambda: self.report()["engine"].get("pid"))
        os.kill(pid, signal.SIGTERM)  # the fake exits 0 on SIGTERM
        self.assertEqual(self.exit_code(), 0)

    def test_sigterm_before_the_engine_starts_exits_143_at_once(self):
        # Review M6 at the T2 checkpoint: the pod is going; the cache's fetch isn't waited for, and no engine starts.
        self.gcs.get_delay = 4
        self.start()
        self.wait_for("fetching", lambda: self.get("/report")[0] == 200 and self.report()["compileCache"]["state"] == "pending")
        t = time.monotonic()
        self.proc.send_signal(signal.SIGTERM)
        self.assertEqual(self.exit_code(), 128 + signal.SIGTERM)
        self.assertLess(time.monotonic() - t, 2)
        time.sleep(0.5)
        self.assertEqual(self.events("start"), [])

    def test_sigterm_while_a_cached_engine_loads_does_not_restart_it(self):
        # Review M6: an engine that exits on SIGTERM before /health passed was stopped, not refused the cache.
        self.gcs.objects[OBJECT] = tar_of({"torch_compile_cache/model/y.bin": b"y" * 10})
        self.start(env={"FAKE_HEALTHY_AFTER": "5", "FAKE_SIGTERM_DELAY": "1"})
        self.wait_for("the engine starts", lambda: self.events("start"))
        self.proc.send_signal(signal.SIGTERM)
        self.wait_for("terminating", lambda: self.report()["engine"]["terminating"])
        self.assertEqual(self.report()["compileCache"]["state"], "hit")
        self.assertEqual(self.exit_code(), 0)
        self.assertEqual(len(self.events("start")), 1, "no second start while terminating")

    def test_unknown_paths_and_methods(self):
        self.start(cache=False)
        self.wait_ready()
        self.assertEqual(self.get("/nope")[0], 404)
        self.assertEqual(self.get("/drain")[0], 405)
        self.assertEqual(self.get("/", "POST")[0], 405)


if __name__ == "__main__":
    unittest.main()
