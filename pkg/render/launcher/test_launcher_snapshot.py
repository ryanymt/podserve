"""The launcher's snapshot path (P06 T20, parked for T21: `git mv` it to pkg/render/launcher/test_launcher_snapshot.py,
unchanged).

They pin docs/design/platform.md "The launcher", steps 6 and 8, and the report's `snapshot` (K37): with --snapshot, the
engine's one restart after a start that wasn't a cache hit, before /started turns 200; the save's trigger after a
GET /started answered 200 (the kubelet's probe) or PODSERVE_SNAPSHOT_WAIT without one; the answers resume, restore and
anything else. GKE's /proc/gvisor/checkpoint is a plain file here (PODSERVE_CHECKPOINT_PATH): the launcher opens it for
reading and writing, writes "1" and reads the rest, so a file holding "0" and an answer gives that answer, and its first
byte says whether the launcher wrote. The helpers are test_launcher.py's.
"""
import os, time, unittest

import test_launcher as tl


class Snapshot(unittest.TestCase):
    setUp, tearDown = tl.Launcher.setUp, tl.Launcher.tearDown
    start, get, report, wait_for, wait_ready = tl.Launcher.start, tl.Launcher.get, tl.Launcher.report, tl.Launcher.wait_for, tl.Launcher.wait_ready
    exit_code, stderr, engine_log, events, stop = tl.Launcher.exit_code, tl.Launcher.stderr, tl.Launcher.engine_log, tl.Launcher.events, tl.Launcher.stop

    def checkpoint(self, answer="resume"):
        """The fake checkpoint file, "0" then the answer GKE gives; returns its path."""
        path = os.path.join(self.tmp, "checkpoint")
        with open(path, "w") as f:
            f.write("0" + answer + "\n")
        return path

    def written(self, path):
        with open(path) as f:
            return f.read(1) == "1"

    def snap_env(self, path, wait="30"):
        return {"PODSERVE_CHECKPOINT_PATH": path, "PODSERVE_SNAPSHOT_WAIT": wait}

    def started_200(self):
        """Asks GET /started as the kubelet's startup probe does, until it answers 200."""
        self.wait_for("GET /started is 200", lambda: self.get("/started")[0] == 200)

    def answers(self):
        return self.get("/report")[0] == 200

    def snapshot_state(self, want):
        return self.wait_for("snapshot state " + want,
                             lambda: self.answers() and self.report()["snapshot"]["state"] == want and self.report())

    def engine_started(self):
        self.wait_for("started", lambda: self.answers() and self.report()["engine"]["started"])

    # --- off ------------------------------------------------------------------------------------------------------

    def test_without_the_flag_there_is_no_save(self):
        path = self.checkpoint()
        self.start(cache=False, env=self.snap_env(path, "0.2"))
        self.wait_ready()
        self.started_200()
        time.sleep(0.6)
        self.assertEqual(self.report()["snapshot"], {"state": "off", "seconds": 0, "error": ""})
        self.assertFalse(self.written(path))
        self.assertEqual(len(self.events("start")), 1)

    # --- the restart (K37) ------------------------------------------------------------------------------------------

    def test_a_start_without_a_hit_restarts_the_engine_before_started(self):
        path = self.checkpoint()
        self.start(cache=False, flags=["--snapshot"], env=self.snap_env(path))
        self.started_200()
        starts = self.events("start")
        self.assertEqual(len(starts), 2, "the engine starts twice before /started is 200")
        self.assertEqual(len(self.events("signal")), 1, "the first engine is stopped with a signal")
        self.assertEqual(starts[1]["argv"], starts[0]["argv"])
        self.assertEqual(self.report()["engine"]["starts"], 2)
        self.snapshot_state("saved")
        self.wait_ready()

    def test_a_miss_restarts_after_the_store(self):
        path = self.checkpoint()
        self.start(flags=["--snapshot"], env=dict(self.snap_env(path), FAKE_WRITE_CACHE="1"))
        self.started_200()
        self.assertEqual(len(self.gcs.uploads()), 1, "the store comes before the restart")
        starts = self.events("start")
        self.assertEqual(len(starts), 2)
        self.assertEqual(starts[0]["cache"], [])
        self.assertEqual(starts[1]["cache"], [os.path.join("torch_compile_cache", "model", "x.bin")],
                         "the second start reads the cache the first compiled")
        self.assertEqual(self.report()["compileCache"]["state"], "stored")

    def test_a_hit_does_not_restart(self):
        self.gcs.objects[tl.OBJECT] = tl.tar_of({"torch_compile_cache/model/y.bin": b"y" * 10})
        path = self.checkpoint()
        self.start(flags=["--snapshot"], env=self.snap_env(path))
        self.started_200()
        self.snapshot_state("saved")
        self.assertEqual(len(self.events("start")), 1)
        self.assertEqual(self.report()["compileCache"]["state"], "hit")

    # --- the trigger ------------------------------------------------------------------------------------------------

    def test_the_save_waits_for_the_probes_200(self):
        path = self.checkpoint()
        self.start(cache=False, flags=["--snapshot"], env=self.snap_env(path))
        self.engine_started()
        time.sleep(0.8)  # no GET /started yet: no save
        self.assertEqual(self.report()["snapshot"]["state"], "waiting")
        self.assertFalse(self.written(path))
        self.assertEqual(self.get("/")[0], 503, "not Ready before the save")
        self.started_200()
        r = self.snapshot_state("saved")
        self.assertTrue(self.written(path))
        self.assertGreaterEqual(r["snapshot"]["seconds"], 0)
        self.assertEqual(r["snapshot"]["error"], "")
        self.wait_ready()
        self.assertGreaterEqual(len(self.events("completion")), 1, "the real completion comes after the save")

    def test_without_a_probe_it_doesnt_save(self):
        """No GET /started answered 200 within PODSERVE_SNAPSHOT_WAIT: no save, and the start goes on cold (the T20
        review's m6: a pod frozen before the kubelet saw it start is out of the operator's sight)."""
        path = self.checkpoint()
        self.start(cache=False, flags=["--snapshot"], env=self.snap_env(path, "0.5"))
        r = self.snapshot_state("error")
        self.assertEqual(r["snapshot"]["error"], "no startup probe answered")
        self.wait_ready()
        self.assertFalse(self.written(path), "it wrote to the checkpoint file without the probe's 200")

    def test_a_restored_pod_reports_restored(self):
        path = self.checkpoint("restore")
        self.start(cache=False, flags=["--snapshot"], env=self.snap_env(path))
        self.started_200()
        self.snapshot_state("restored")
        self.wait_ready()

    def test_any_other_answer_is_an_error_and_the_start_goes_on(self):
        path = self.checkpoint("error")
        self.start(cache=False, flags=["--snapshot"], env=self.snap_env(path))
        self.started_200()
        r = self.snapshot_state("error")
        self.assertTrue(r["snapshot"]["error"])
        self.wait_ready()

    def test_no_checkpoint_file_is_an_error_and_the_start_goes_on(self):
        self.start(cache=False, flags=["--snapshot"], env=self.snap_env(os.path.join(self.tmp, "nothing-here")))
        self.started_200()
        r = self.snapshot_state("error")
        self.assertTrue(r["snapshot"]["error"])
        self.wait_ready()

    def test_sigterm_before_the_save_skips_it(self):
        path = self.checkpoint()
        self.start(cache=False, flags=["--snapshot"], env=self.snap_env(path))
        self.engine_started()
        self.stop(0)
        self.assertFalse(self.written(path))


if __name__ == "__main__":
    unittest.main()
