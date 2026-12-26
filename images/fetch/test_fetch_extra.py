"""Spine test (P07 T2) for the fetch job's extra files (v0.5), parked under testdata/spine/fetch/. T4 moves it to
images/fetch/test_fetch_extra.py with `git mv`, unchanged.

An embedding model's pooling settings are in a subfolder, which the fetch otherwise leaves out. The Job names them in
PODSERVE_EXTRA_FILES (docs/design/platform.md, "The fetch Job interface").
"""
import json
import os
import unittest

import test_fetch as base

EXTRA = "1_Pooling/config.json"
FILES = [("1_Pooling/config.json", 11), ("1_Pooling/other.json", 3), ("2_Dense/config.json", 4), ("2_Dense/model.safetensors", 6),
         ("README.md", 20), ("config.json", 30), ("model.safetensors", 100), ("modules.json", 9), ("onnx/config.json", 5)]
COPIED = [EXTRA, "config.json", "model.safetensors", "modules.json"]
MARKER = (base.BUCKET, base.PREFIX + "/_PODSERVE_COMPLETE")


class Hub(base.FakeHub):
    """huggingface_hub keeps a file's folder under dest_dir."""

    def download(self, repo, revision, name, dest_dir, token):
        os.makedirs(os.path.dirname(os.path.join(dest_dir, name)), exist_ok=True)
        return super().download(repo, revision, name, dest_dir, token)


class ExtraFilesTest(unittest.TestCase):
    setUp = base.FetchTest.setUp
    run_fetch = base.FetchTest.run_fetch

    def fetch(self, extra, store=None, files=FILES, secrets=None, gated=False):
        self.env["PODSERVE_EXTRA_FILES"] = extra
        self.hub, self.store = Hub(files, gated=gated), store or base.FakeStore()
        self.secrets = secrets or base.FakeSecrets(None)
        return self.run_fetch(self.hub, self.store, self.secrets)

    def uploads(self):
        return [c[2][len(base.PREFIX) + 1:] for c in self.store.calls if c[0] == "upload"]

    def test_the_named_file_comes_along_and_nothing_else_from_a_folder(self):
        code, events, final = self.fetch(json.dumps([EXTRA]))
        self.assertEqual((code, final["event"], final["files"]), (0, "done", len(COPIED)))
        self.assertEqual(self.hub.downloads, COPIED)  # Hub order
        self.assertEqual(self.uploads(), COPIED)      # the folder kept
        marker = json.loads(self.store.objects[MARKER])
        self.assertEqual(marker["files"], [{"name": n, "size": dict(FILES)[n]} for n in COPIED])
        self.assertEqual([e["name"] for e in events if e["event"] == "file"], COPIED)

    def test_without_it_no_folder_is_copied(self):
        code, _, _ = self.run_fetch(Hub(FILES), store := base.FakeStore(), base.FakeSecrets(None))
        self.assertEqual(code, 0)
        self.assertEqual([c[2] for c in store.calls if c[0] == "upload"], [base.PREFIX + "/" + n for n in COPIED[1:]])

    def test_a_name_that_isnt_a_folders_config_is_refused_before_any_call(self):
        for value in ('["../config.json"]', '["/etc/config.json"]', '["a/b/config.json"]', '["config.json"]',
                      '["1_Pooling/model.safetensors"]', '["./config.json"]', '["-x/config.json"]', '[".git/config.json"]',
                      '["1_Pooling/config.json\\n"]', '["1_Pooling/config.json", "../x/config.json"]', '["1 Pooling/config.json"]',
                      '[1]', '"1_Pooling/config.json"', '{"1_Pooling/config.json": 1}', "1_Pooling/config.json"):
            with self.subTest(value):
                code, events, final = self.fetch(value)
                self.assertEqual((code, final["event"], final["code"]), (1, "error", "UNEXPECTED"))
                self.assertTrue(final["message"].startswith("PODSERVE_EXTRA_FILES: "), final["message"])
                self.assertEqual((self.store.calls, self.secrets.asked, self.hub.tokens), ([], [], []))

    def test_a_name_the_revision_lacks_is_an_error(self):
        for objects in ({}, {MARKER: "{}"}):
            code, _, final = self.fetch('["3_Pooling/config.json"]', store=base.FakeStore(objects))
            self.assertEqual(code, 1)
            self.assertEqual(final, {"event": "error", "code": "UNEXPECTED", "message": "3_Pooling/config.json is not in the repository"})
            self.assertEqual(self.uploads(), [])

    def test_cached_with_the_file_makes_no_call(self):
        store = base.FakeStore({MARKER: "{}", (base.BUCKET, base.PREFIX + "/" + EXTRA): 11})
        code, events, final = self.fetch(json.dumps([EXTRA]), store=store)
        self.assertEqual((code, events, final), (0, [{"event": "cached"}], {"event": "cached"}))
        self.assertEqual((self.hub.tokens, self.hub.downloads, self.secrets.asked), ([], [], []))

    # A revision v0.4 fetched: complete, but without the pooling settings.
    def test_cached_without_the_file_copies_only_that(self):
        code, events, final = self.fetch(json.dumps([EXTRA]), store=base.FakeStore({MARKER: "v0.4's"}),
                                         secrets=base.FakeSecrets("hf_abc"))
        self.assertEqual((code, final), (0, {"event": "cached"}))
        self.assertEqual([(e["event"], e.get("name")) for e in events], [("file", EXTRA), ("cached", None)])
        self.assertEqual(self.uploads(), [EXTRA])
        self.assertEqual(self.store.objects[MARKER], "v0.4's")
        self.assertEqual(self.hub.tokens, ["hf_abc"])

    def test_cached_without_the_file_can_still_fail(self):
        code, _, final = self.fetch(json.dumps([EXTRA]), store=base.FakeStore({MARKER: "{}"}), gated=True)
        self.assertEqual((code, final), (3, {"event": "error", "code": "GATED_NO_TOKEN"}))
        code, _, final = self.fetch(json.dumps([EXTRA]), store=base.FakeStore({MARKER: "{}"}, short="config.json"))
        self.assertEqual((code, final), (5, {"event": "error", "code": "SIZE_MISMATCH", "file": EXTRA}))

    def test_no_weights_is_still_refused(self):
        files = [(n, s) for n, s in FILES if n != "model.safetensors"]  # 2_Dense's weights don't count
        code, _, final = self.fetch(json.dumps([EXTRA]), files=files)
        self.assertEqual((code, final["code"]), (4, "NO_SAFETENSORS"))


if __name__ == "__main__":
    unittest.main()
