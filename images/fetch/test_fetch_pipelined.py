"""Parked spine test (P06 T2) for T8: `git mv` it to images/fetch/test_fetch_pipelined.py, unchanged.

It pins D12's pipelined copy (docs/design/platform.md "The fetch Job interface", step 5, v0.4): one file downloads
while the previous one uploads, at most one of each at a time and two files on scratch; uploads, events and the marker
keep Hub order; a failure on either side stops the copy, waits for the other side, leaves scratch empty and writes no
marker. test_fetch.py's cases still hold unchanged. The fakes block on each other, so an overlap is proved, not timed.
"""
import io
import json
import os
import sys
import tempfile
import threading
import types
import unittest
from unittest import mock

import fetch

BUCKET = "b"
PREFIX = "models/hf/Qwen/Qwen3-8B/b968826d9c46dd6066d109eabc6255188de91218"
ENV = {"PODSERVE_REPO": "Qwen/Qwen3-8B", "PODSERVE_REVISION": "b968826d9c46dd6066d109eabc6255188de91218",
       "PODSERVE_DEST": "gs://%s/%s" % (BUCKET, PREFIX), "PODSERVE_HF_TOKEN_SECRET": "projects/p/secrets/s",
       "PODSERVE_VERSION": "v0.4.0-test", "HF_HUB_DISABLE_PROGRESS_BARS": "1"}
FILES = [("config.json", 30), ("model-00001-of-00003.safetensors", 300), ("model-00002-of-00003.safetensors", 200),
         ("model-00003-of-00003.safetensors", 100), ("tokenizer.json", 40)]
WAIT = 5  # seconds a fake waits for the other side before it calls the overlap missing


class Trace:
    """What happened, in order, with how many downloads and uploads ran at once and how full scratch got."""

    def __init__(self, scratch):
        self.scratch, self.lock, self.events = scratch, threading.Lock(), []
        self.downloading = self.uploading = self.most_downloads = self.most_uploads = self.most_files = 0
        self.started = {}  # "download:NAME" / "upload:NAME" -> threading.Event

    def mark(self, what):
        with self.lock:
            self.events.append(what)
            self.started.setdefault(what.replace(":end", ""), threading.Event()).set()
            files = [f for f in os.listdir(self.scratch) if not f.startswith(".")]
            self.most_files = max(self.most_files, len(files))

    def wait(self, what):
        with self.lock:
            ev = self.started.setdefault(what, threading.Event())
        return ev.wait(WAIT)


class Hub:
    def __init__(self, trace, fail_on=None):
        self.trace, self.fail_on, self.downloads = trace, fail_on, []

    def model_info(self, repo, revision, token):
        return False, list(FILES)

    def download(self, repo, revision, name, dest_dir, token):
        t = self.trace
        with t.lock:
            t.downloading += 1
            t.most_downloads = max(t.most_downloads, t.downloading)
        try:
            t.mark("download:" + name)
            self.downloads.append(name)
            i = [n for n, _ in FILES].index(name)
            if i > 0:  # the previous file's upload has begun: this download overlaps it
                if not t.wait("upload:" + FILES[i - 1][0]):
                    raise AssertionError("download of %s: the upload of %s never began" % (name, FILES[i - 1][0]))
            if name == self.fail_on:
                raise RuntimeError("download of %s failed" % name)
            path = os.path.join(dest_dir, name)
            with open(path, "wb") as f:
                f.write(b"x" * dict(FILES)[name])
            t.mark("download:" + name + ":end")
            return path
        finally:
            with t.lock:
                t.downloading -= 1


class Store:
    def __init__(self, trace, fail_on=None, short=None):
        self.trace, self.fail_on, self.short = trace, fail_on, short
        self.objects, self.calls = {}, []

    def exists(self, bucket, name):
        return (bucket, name) in self.objects

    def upload(self, bucket, name, local_path):
        t = self.trace
        base = name.rsplit("/", 1)[1]
        with t.lock:
            t.uploading += 1
            t.most_uploads = max(t.most_uploads, t.uploading)
        try:
            t.mark("upload:" + base)
            self.calls.append(("upload", name))
            names = [n for n, _ in FILES]
            i = names.index(base)
            if i + 1 < len(names):  # the next file's download begins while this upload runs
                if not t.wait("download:" + names[i + 1]):
                    raise AssertionError("upload of %s: the download of %s never began" % (base, names[i + 1]))
            if base == self.fail_on:
                raise RuntimeError("upload of %s failed" % base)
            size = os.path.getsize(local_path) - (1 if base == self.short else 0)
            self.objects[(bucket, name)] = size
            t.mark("upload:" + base + ":end")
            return size
        finally:
            with t.lock:
                t.uploading -= 1

    def write_text(self, bucket, name, text):
        self.objects[(bucket, name)] = text
        self.calls.append(("write_text", name))


class Secrets:
    def latest(self, name):
        return None


class Pipelined(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.scratch = os.path.join(self.tmp.name, "scratch")
        os.makedirs(self.scratch)
        self.term = os.path.join(self.tmp.name, "termination-log")
        self.trace = Trace(self.scratch)

    def run_fetch(self, hub, store):
        out = io.StringIO()
        code = fetch.run(dict(ENV, PODSERVE_SCRATCH=self.scratch), hub, store, Secrets(), out, self.term)
        events = [json.loads(l) for l in out.getvalue().splitlines() if l.strip()]
        with open(self.term) as f:
            return code, events, json.loads(f.read())

    def leftovers(self):
        return [f for f in os.listdir(self.scratch) if not f.startswith(".")]

    def test_each_download_overlaps_the_previous_upload(self):
        hub, store = Hub(self.trace), Store(self.trace)
        code, events, final = self.run_fetch(hub, store)
        self.assertEqual(code, 0, final)
        names = [n for n, _ in FILES]
        self.assertEqual(hub.downloads, names)
        self.assertEqual([c[1] for c in store.calls if c[0] == "upload"], [PREFIX + "/" + n for n in names])
        self.assertEqual(store.calls[-1], ("write_text", PREFIX + "/_PODSERVE_COMPLETE"))
        self.assertEqual([e["name"] for e in events if e["event"] == "file"], names)
        self.assertEqual(final["event"], "done")
        self.assertEqual(final["bytes"], sum(s for _, s in FILES))
        self.assertEqual(self.trace.most_downloads, 1, "at most one download at a time")
        self.assertEqual(self.trace.most_uploads, 1, "at most one upload at a time")
        self.assertLessEqual(self.trace.most_files, 2, "at most two files on scratch")
        self.assertEqual(self.leftovers(), [])
        marker = json.loads(store.objects[(BUCKET, PREFIX + "/_PODSERVE_COMPLETE")])
        self.assertEqual(marker["files"], [{"name": n, "size": s} for n, s in FILES])

    def test_a_failed_upload_stops_the_copy(self):
        hub, store = Hub(self.trace), Store(self.trace, fail_on="model-00002-of-00003.safetensors")
        code, events, final = self.run_fetch(hub, store)
        self.assertEqual(code, 1)
        self.assertEqual(final["code"], "UNEXPECTED")
        self.assertIn("upload of model-00002-of-00003.safetensors failed", final["message"])
        self.assertNotIn((BUCKET, PREFIX + "/_PODSERVE_COMPLETE"), store.objects)
        self.assertNotIn("tokenizer.json", hub.downloads, "no download starts after a failure")
        self.assertEqual(self.leftovers(), [], "scratch is left empty")
        self.assertEqual(self.trace.downloading, 0, "the download in flight was waited for")

    def test_a_failed_download_stops_the_copy(self):
        hub, store = Hub(self.trace, fail_on="model-00003-of-00003.safetensors"), Store(self.trace)
        code, events, final = self.run_fetch(hub, store)
        self.assertEqual(code, 1)
        self.assertIn("download of model-00003-of-00003.safetensors failed", final["message"])
        self.assertNotIn((BUCKET, PREFIX + "/_PODSERVE_COMPLETE"), store.objects)
        self.assertNotIn(("upload", PREFIX + "/model-00003-of-00003.safetensors"), store.calls)
        self.assertEqual(self.leftovers(), [])
        self.assertEqual(self.trace.uploading, 0, "the upload in flight was waited for")

    def test_a_size_mismatch_still_stops_before_the_marker(self):
        hub, store = Hub(self.trace), Store(self.trace, short="model-00001-of-00003.safetensors")
        code, events, final = self.run_fetch(hub, store)
        self.assertEqual(code, 5)
        self.assertEqual(final, {"event": "error", "code": "SIZE_MISMATCH", "file": "model-00001-of-00003.safetensors"})
        self.assertNotIn((BUCKET, PREFIX + "/_PODSERVE_COMPLETE"), store.objects)
        self.assertEqual(self.leftovers(), [])

    def test_the_real_store_chunks_large_files(self):
        # The adapter's settings (platform.md): files of CHUNKED_UPLOAD_MIN_BYTES or more go through
        # transfer_manager.upload_chunks_concurrently in CHUNK_BYTES chunks with CHUNK_WORKERS threads.
        self.assertEqual(fetch.CHUNKED_UPLOAD_MIN_BYTES, 256 << 20)
        self.assertEqual(fetch.CHUNK_BYTES, 64 << 20)
        self.assertEqual(fetch.CHUNK_WORKERS, 8)


class FakeGoogleStorage:
    """A google.cloud.storage stand-in for the real Store: a Client, blobs, and transfer_manager with the signature of
    google-cloud-storage 3.4.1's upload_chunks_concurrently. It records each upload and what each was given."""

    def __init__(self, fail_parts=False):
        self.calls, self.fail_parts = [], fail_parts
        fake = self

        class Blob:
            def __init__(self, bucket, name):
                self.bucket, self.name, self.size, self._stored = bucket, name, None, None

            def upload_from_filename(self, filename, *args, **kwargs):
                fake.calls.append(("single", self.name, filename))
                self._stored = os.path.getsize(filename)

            def reload(self, *args, **kwargs):
                fake.calls.append(("reload", self.name))
                self.size = self._stored

        class Bucket:
            def __init__(self, name):
                self.name = name

            def blob(self, name):
                return Blob(self.name, name)

        class Client:
            def __init__(self, *args, **kwargs):
                pass

            def bucket(self, name):
                return Bucket(name)

        def upload_chunks_concurrently(filename, blob, content_type=None, chunk_size=32 << 20, deadline=None,
                                       worker_type="process", max_workers=8, *, checksum="auto", timeout=60, retry=None):
            fake.calls.append(("chunked", blob.name, filename,
                               {"chunk_size": chunk_size, "worker_type": worker_type, "max_workers": max_workers}))
            if fake.fail_parts:  # the library cancels the multipart upload, then raises
                raise RuntimeError("part 3 of %s failed" % blob.name)
            blob._stored = os.path.getsize(filename)

        tm = types.ModuleType("google.cloud.storage.transfer_manager")
        tm.PROCESS, tm.THREAD = "process", "thread"
        tm.upload_chunks_concurrently = upload_chunks_concurrently
        storage = types.ModuleType("google.cloud.storage")
        storage.Client, storage.transfer_manager = Client, tm
        cloud = types.ModuleType("google.cloud")
        cloud.storage = storage
        google = types.ModuleType("google")
        google.cloud = cloud
        self.modules = {"google": google, "google.cloud": cloud, "google.cloud.storage": storage,
                        "google.cloud.storage.transfer_manager": tm}


class RealStore(unittest.TestCase):
    """fetch.Store against FakeGoogleStorage (review M7 at the T2 checkpoint): which upload a file gets, with T1's
    settings (64 MiB parts on 8 threads, measured with threads), and the size read back after it."""

    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)

    def sparse(self, size):
        path = os.path.join(self.tmp.name, "f%d" % size)
        with open(path, "wb") as f:
            f.truncate(size)  # sparse: no disk used
        return path

    def store(self, fake):
        patcher = mock.patch.dict(sys.modules, fake.modules)
        patcher.start()
        self.addCleanup(patcher.stop)
        return fetch.Store()

    def test_a_large_file_goes_up_in_parts_on_threads(self):
        fake = FakeGoogleStorage()
        path = self.sparse(fetch.CHUNKED_UPLOAD_MIN_BYTES)
        size = self.store(fake).upload(BUCKET, PREFIX + "/model.safetensors", path)
        self.assertEqual(size, fetch.CHUNKED_UPLOAD_MIN_BYTES)
        self.assertEqual(fake.calls, [
            ("chunked", PREFIX + "/model.safetensors", path, {"chunk_size": 64 << 20, "worker_type": "thread", "max_workers": 8}),
            ("reload", PREFIX + "/model.safetensors")])

    def test_a_smaller_file_is_one_upload(self):
        fake = FakeGoogleStorage()
        path = self.sparse(fetch.CHUNKED_UPLOAD_MIN_BYTES - 1)
        size = self.store(fake).upload(BUCKET, PREFIX + "/config.json", path)
        self.assertEqual(size, fetch.CHUNKED_UPLOAD_MIN_BYTES - 1)
        self.assertEqual(fake.calls, [("single", PREFIX + "/config.json", path), ("reload", PREFIX + "/config.json")])

    def test_a_failed_part_fails_the_upload(self):
        fake = FakeGoogleStorage(fail_parts=True)
        path = self.sparse(fetch.CHUNKED_UPLOAD_MIN_BYTES)
        with self.assertRaisesRegex(RuntimeError, "part 3 of .*model.safetensors failed"):
            self.store(fake).upload(BUCKET, PREFIX + "/model.safetensors", path)
        self.assertEqual([c[0] for c in fake.calls], ["chunked"], "no size is read back from a failed upload")


if __name__ == "__main__":
    unittest.main()
