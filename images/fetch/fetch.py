"""podserve fetch job: copy one pinned Hugging Face revision into GCS.

The contract (environment variables, behaviour, progress lines, termination log, exit codes) is the
"fetch Job interface" section of docs/design/platform.md. Every progress line on stdout is one JSON
object; the final event (cached / done / error) is also written to /dev/termination-log so pkg/kube
can report the outcome without reading logs.

Run as `python -I /app/fetch.py` (isolated mode: the script's directory is not on sys.path).

The seam the tests use (images/fetch/test_fetch.py):
    run(env, hub, store, secrets, out, termination_log) -> exit code
    hub.model_info(repo, revision, token)               -> (gated: bool, files: [(name, size), ...])
    hub.download(repo, revision, name, dest_dir, token) -> local path of the downloaded file
    store.exists(bucket, object_name)                   -> bool
    store.upload(bucket, object_name, local_path)       -> size of the uploaded object
    store.write_text(bucket, object_name, text)
    secrets.latest(secret_name)                         -> str, or None when the secret has no version
main() builds the real clients (huggingface_hub, google-cloud-storage,
google-cloud-secret-manager) behind those methods and calls run(os.environ, ...). They are imported
inside the adapters so the tests can import this module without them.
"""
import json
import os
import re
import sys
import time
from concurrent.futures import ThreadPoolExecutor

# Top-level files copied from a revision: pkg/platform.FetchFileAllowed. Weights are safetensors
# only (D-015); configs, tokenizers and chat templates come along.
ALLOWED_SUFFIXES = (".safetensors", ".json", ".txt", ".model", ".jinja", ".tiktoken")
MARKER = "_PODSERVE_COMPLETE"

# An extra file's whole name, one folder at the repository's top then config.json (v0.5, P07 D4): the
# shape pkg/profile's Module.ConfigFile accepts. re.fullmatch, so a trailing newline doesn't slip in.
EXTRA_FILE = re.compile(r"[A-Za-z0-9_][A-Za-z0-9._-]*/config\.json")

# Large files go up in parts (platform.md step 5, v0.4): a file of CHUNKED_UPLOAD_MIN_BYTES or more
# is uploaded by transfer_manager in CHUNK_BYTES parts on CHUNK_WORKERS threads (T1 measured threads
# faster than the library's default processes).
CHUNKED_UPLOAD_MIN_BYTES = 256 << 20
CHUNK_BYTES = 64 << 20
CHUNK_WORKERS = 8


def _file_allowed(name):
    if "/" in name:  # top-level files only; subfolders (e.g. original/) are not served
        return False
    return name.endswith(ALLOWED_SUFFIXES)


def _extra_names(env):
    """PODSERVE_EXTRA_FILES (v0.5): the files to copy from subfolders, a JSON list; none when unset or
    empty. Parsed and checked here, before any call: a bad value raises for the UNEXPECTED handler."""
    value = env.get("PODSERVE_EXTRA_FILES") or ""
    if not value:
        return []
    try:
        names = json.loads(value)
    except ValueError as exc:
        raise ValueError(f"PODSERVE_EXTRA_FILES: {value!r} is not JSON ({exc})") from exc
    if not isinstance(names, list) or not all(isinstance(n, str) for n in names):
        raise ValueError(f"PODSERVE_EXTRA_FILES: {value!r}: want a JSON list of FOLDER/config.json names")
    for name in names:
        if not EXTRA_FILE.fullmatch(name):
            raise ValueError(f"PODSERVE_EXTRA_FILES: {name!r}: want FOLDER/config.json, one plain folder")
    return names


def _dest_parts(dest):
    """PODSERVE_DEST `gs://BUCKET/PREFIX` (no trailing slash) -> (bucket, prefix)."""
    _, sep, rest = dest.partition("gs://")
    bucket, sep, prefix = rest.partition("/")
    prefix = prefix.rstrip("/")
    if not sep or not bucket or not prefix:
        raise ValueError(f"PODSERVE_DEST {dest!r}: want gs://BUCKET/PREFIX")
    return bucket, prefix


def _emit(out, event):
    out.write(json.dumps(event, separators=(",", ":")) + "\n")
    out.flush()


def _transfer(env, hub, store, out, selected, bucket, prefix, repo, revision, token):
    """The copy itself, step 5. Pipelined from v0.4 (P06 D12): one file downloads while the previous
    one uploads, at most one of each at a time, so scratch holds at most two files. Downloads, uploads
    and `file` events keep Hub order: a file's upload starts after the previous upload ended and after
    its own download ended. Returns (failure, copied, total): failure is (exit code, event) and stops
    the copy, or None when every file was copied."""
    scratch = env["PODSERVE_SCRATCH"]
    copied, total = [], 0

    def _download(name):
        return hub.download(repo, revision, name, scratch, token)

    failure = None  # (exit code, event) the copy stops on: a failed download or upload, or a size mismatch
    made = []       # the scratch files this copy created, so a stop deletes exactly those
    pool = ThreadPoolExecutor(max_workers=1)  # the downloads, one at a time, behind the uploads
    try:
        future = pool.submit(_download, selected[0][0])  # the first download starts at once
        began = time.monotonic()  # this file's clock: its download's start to its upload's end
        nxt = None  # (name, future, began) for the download running while this file uploads
        for i, (name, size) in enumerate(selected):
            try:
                local = future.result()  # waits for the download; a failed one raises here
            except Exception as exc:
                failure = (1, {"event": "error", "code": "UNEXPECTED", "message": str(exc)})
                break
            made.append(local)
            nxt = None
            if i + 1 < len(selected):  # started before the upload, so the two overlap
                next_name = selected[i + 1][0]
                nxt = (next_name, pool.submit(_download, next_name), time.monotonic())
            try:
                uploaded = store.upload(bucket, prefix + "/" + name, local)
            except Exception as exc:
                failure = (1, {"event": "error", "code": "UNEXPECTED", "message": str(exc)})
                break
            if uploaded != size:
                failure = (5, {"event": "error", "code": "SIZE_MISMATCH", "file": name})
                break
            try:
                os.remove(local)
            except OSError:
                pass  # the upload is verified; scratch is sized for the two files, not a second try
            copied.append({"name": name, "size": size})
            total += uploaded
            _emit(out, {"event": "file", "name": name, "bytes": uploaded,
                        "seconds": round(time.monotonic() - began, 3)})
            if nxt is not None:
                future, began = nxt[1], nxt[2]
        if failure is not None:
            # The copy stops: wait for the download in flight (its file or its error is dropped,
            # nothing new is downloaded), then leave this copy's files out of scratch. No marker.
            if nxt is not None:
                try:
                    made.append(nxt[1].result())
                except Exception:
                    made.append(os.path.join(scratch, nxt[0]))  # a partial file, best effort
            for path in made:
                try:
                    os.remove(path)
                except OSError:
                    pass  # scratch is left empty; what remains goes with the pod
    finally:
        pool.shutdown(wait=True)  # never leave a download thread running
    return failure, copied, total


def _copy(env, hub, store, secrets, out):
    """The copy of one revision. Emits progress as it goes and returns (exit code, final event)."""
    started = time.monotonic()
    try:
        extras = _extra_names(env)  # checked first, before any call
        bucket, prefix = _dest_parts(env["PODSERVE_DEST"])
        # 1. Already copied: the marker is what makes the revision servable. From v0.5 the extra files
        #    are looked for beside it: when some are missing (a revision v0.4 fetched), only they are
        #    copied, the marker is left as it is and the job still ends with cached.
        cached = store.exists(bucket, prefix + "/" + MARKER)
        missing = []
        if cached:
            missing = [name for name in extras if not store.exists(bucket, prefix + "/" + name)]
            if not missing:
                return 0, {"event": "cached"}  # nothing to do, no Hub or Secret Manager calls
        # 2. The token: latest secret version, stripped; none or whitespace-only means no token.
        token = secrets.latest(env["PODSERVE_HF_TOKEN_SECRET"])
        if token is not None:
            token = token.strip() or None
        repo, revision = env["PODSERVE_REPO"], env["PODSERVE_REVISION"]
        # 3. List the revision's files.
        gated, files = hub.model_info(repo, revision, token)
        if gated and token is None:
            return 3, {"event": "error", "code": "GATED_NO_TOKEN"}
        # An extra file the revision doesn't list is an error (v0.5): an embedding model without its
        # pooling settings would give wrong vectors.
        listed = {name for name, _ in files}
        for name in extras:
            if name not in listed:
                return 1, {"event": "error", "code": "UNEXPECTED",
                           "message": f"{name} is not in the repository"}
        # 4. What to copy: from v0.5 also the extra files, keeping their folder. Only a full copy has
        #    to filter like pkg/platform.FetchFileAllowed, and it must find weights among the files.
        if cached:
            selected = [(name, size) for name, size in files if name in missing]
        else:
            selected = [(name, size) for name, size in files if _file_allowed(name) or name in extras]
            if not any(name.endswith(".safetensors") for name, _ in selected):
                return 4, {"event": "error", "code": "NO_SAFETENSORS"}
        # 5. Pipelined: see _transfer.
        failure, copied, total = _transfer(env, hub, store, out, selected, bucket, prefix, repo, revision, token)
        if failure is not None:
            return failure
        if cached:  # the marker stays as it is; only the extra files were missing
            return 0, {"event": "cached"}
        # 6. The marker goes last: it is what makes the revision servable.
        marker = {"repo": repo, "revision": revision, "files": copied,
                  "podserve": env.get("PODSERVE_VERSION") or "dev"}
        store.write_text(bucket, prefix + "/" + MARKER,
                         json.dumps(marker, separators=(",", ":")))
        return 0, {"event": "done", "files": len(copied), "bytes": total,
                   "seconds": round(time.monotonic() - started, 3)}
    except Exception as exc:  # anything the steps above didn't expect
        return 1, {"event": "error", "code": "UNEXPECTED", "message": str(exc)}


def run(env, hub, store, secrets, out, termination_log="/dev/termination-log"):
    """Copy one pinned revision into GCS; returns the exit code (docs/design/platform.md)."""
    code, final = _copy(env, hub, store, secrets, out)
    _emit(out, final)
    try:  # a failure here must never change the exit code
        with open(termination_log, "w") as f:
            f.write(json.dumps(final, separators=(",", ":")) + "\n")
    except OSError:
        pass
    return code


class Hub:
    """huggingface_hub behind hub.model_info / hub.download."""

    def model_info(self, repo, revision, token):
        from huggingface_hub import HfApi
        info = HfApi().model_info(repo, revision=revision, files_metadata=True, token=token)
        # gated is False, "auto" or "manual"; any of the strings means a token is required.
        gated = bool(info.gated)
        files = [(s.rfilename, s.size if s.size is not None else 0) for s in info.siblings]
        return gated, files

    def download(self, repo, revision, name, dest_dir, token):
        from huggingface_hub import hf_hub_download
        return hf_hub_download(repo, name, revision=revision, local_dir=dest_dir, token=token)


class Store:
    """google.cloud.storage behind store.exists / store.upload / store.write_text."""

    def __init__(self):
        from google.cloud import storage
        self._client = storage.Client()

    def _blob(self, bucket, name):
        return self._client.bucket(bucket).blob(name)

    def exists(self, bucket, name):
        return self._blob(bucket, name).exists()

    def upload(self, bucket, name, local_path):
        blob = self._blob(bucket, name)
        if os.path.getsize(local_path) >= CHUNKED_UPLOAD_MIN_BYTES:
            from google.cloud.storage import transfer_manager
            transfer_manager.upload_chunks_concurrently(
                local_path, blob, chunk_size=CHUNK_BYTES,
                worker_type=transfer_manager.THREAD, max_workers=CHUNK_WORKERS)
        else:
            blob.upload_from_filename(local_path, timeout=3600)
        blob.reload()  # the size as GCS stored it, not what we sent
        return blob.size

    def write_text(self, bucket, name, text):
        self._blob(bucket, name).upload_from_string(text, content_type="application/json")


class Secrets:
    """google.cloud.secretmanager behind secrets.latest."""

    def __init__(self):
        from google.cloud import secretmanager
        self._client = secretmanager.SecretManagerServiceClient()

    def latest(self, name):
        from google.api_core import exceptions
        try:
            version = self._client.access_secret_version(name=f"{name}/versions/latest")
        except (exceptions.NotFound, exceptions.FailedPrecondition):
            return None  # no version, or a disabled one: run without a token
        return version.payload.data.decode()


def main() -> int:
    return run(os.environ, Hub(), Store(), Secrets(), sys.stdout)


if __name__ == "__main__":
    sys.exit(main())
