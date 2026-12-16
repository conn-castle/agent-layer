"""Test native fixture isolation and cancellation without launching Muse."""
import errno
import importlib.util
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from unittest import mock

sys.dont_write_bytecode = True

from project_paths import CACHE, RUNS
SOURCE = Path(__file__).with_name("test-muse-native.py").resolve()
spec = importlib.util.spec_from_file_location("fixture", SOURCE)
f = importlib.util.module_from_spec(spec)
spec.loader.exec_module(f)


def wait_for(predicate):
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(.05)
    raise AssertionError("Fixture condition did not occur within 10 seconds")


class FixtureSafetyTest(unittest.TestCase):
    def setUp(self):
        output = SOURCE.parents[1] / CACHE / "muse-fixture-tests"
        output.mkdir(parents=True, exist_ok=True)
        self.case = Path(tempfile.mkdtemp(dir=output))

    def test_sanitized_children_cannot_select_keychain(self):
        fake = self.case / "fake native"
        fake.write_text("#!" + sys.executable + "\nimport json, os, sys\n"
                        "print(json.dumps({'backend': os.environ['TBH_CREDENTIAL_BACKEND'], "
                        "'key': os.environ['META_API_KEY'], 'args': sys.argv[1:]}))\n")
        fake.chmod(0o700)
        wrapper = f.fixture_binary(fake, self.case)
        for env in ({}, {"TBH_CREDENTIAL_BACKEND": "keychain", "META_API_KEY": "unwanted"}):
            result = subprocess.run([str(wrapper), "argument with spaces"], env=env,
                                    check=True, capture_output=True, text=True)
            self.assertEqual(json.loads(result.stdout), {
                "backend": "file", "key": "local-fixture-not-a-real-key",
                "args": ["argument with spaces"]})

    def test_cancellation_and_parent_exit_stop_children_and_cancel_dispatch(self):
        for threaded in (False, True):
            for parent_exit in (False, True):
                with self.subTest(threaded=threaded, parent_exit=parent_exit):
                    case = self.case / f"threaded-{threaded}-parent-{parent_exit}"
                    case.mkdir()
                    records = case / RUNS / "fixture-id"
                    records.mkdir(parents=True)
                    (records / "dispatch.json").write_text('{"termination_confirmed": false}')
                    al = case / "al"
                    al.write_text("#!" + sys.executable + "\nfrom pathlib import Path\nimport sys\n"
                                  "assert sys.argv[1:] == ['dispatch', 'cancel', 'fixture-id']\n"
                                  "Path('cancelled').write_text('yes')\n"
                                  "print('{\"termination_confirmed\": true}')\n")
                    al.chmod(0o700)
                    driver = case / "driver.py"
                    if threaded:
                        body = (
                            "def worker(idx):\n"
                            " f.run([sys.executable, '-c', f\"import os,time;from pathlib import Path;"
                            "Path('child-{idx}.pid').write_text(str(os.getpid()));time.sleep(60)\"], p, os.environ, p/f'child-{idx}')\n"
                            " (p/f'after-{idx}').write_text('unexpected')\n"
                            "with f.fixture_guard():\n"
                            " f.register_workspace(p/'al', p, os.environ)\n"
                            " f.run_parallel([(worker, (0,)), (worker, (1,))], max_workers=2)\n"
                        )
                        pid_files = [case / "child-0.pid", case / "child-1.pid"]
                    else:
                        body = (
                            "with f.fixture_guard():\n"
                            " f.register_workspace(p/'al', p, os.environ)\n"
                            " f.run([sys.executable, '-c', \"import os,time;from pathlib import Path;"
                            "Path('child.pid').write_text(str(os.getpid()));time.sleep(60)\"], p, os.environ, p/'child')\n"
                        )
                        pid_files = [case / "child.pid"]
                    driver.write_text(
                        "import importlib.util, os, sys\nfrom pathlib import Path\n"
                        "sys.dont_write_bytecode=True\n"
                        "sys.path.insert(0, " + repr(str(SOURCE.parent)) + ")\n"
                        "s=importlib.util.spec_from_file_location('f', " + repr(str(SOURCE)) + ")\n"
                        "f=importlib.util.module_from_spec(s);s.loader.exec_module(f)\n"
                        "p=Path(" + repr(str(case)) + ")\n" + body)
                    launcher = None
                    process = None
                    log = (case / "driver.log").open("w")
                    try:
                        if parent_exit:
                            launcher = subprocess.Popen([sys.executable, "-c",
                                "import subprocess,sys; p=subprocess.Popen(sys.argv[1:]); "
                                "print(p.pid,flush=True);sys.stdin.read()", sys.executable, str(driver)],
                                stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=log, text=True)
                            driver_pid = int(launcher.stdout.readline())
                        else:
                            process = subprocess.Popen([sys.executable, str(driver)], stdout=log, stderr=log)
                            driver_pid = process.pid
                        wait_for(lambda: all(pf.exists() and pf.read_text().strip() for pf in pid_files))
                        child_pids = [int(pf.read_text()) for pf in pid_files]
                        if launcher:
                            launcher.stdin.close()
                            launcher.wait(timeout=5)
                        else:
                            os.kill(driver_pid, signal.SIGTERM)
                            self.assertEqual(process.wait(timeout=10), 128 + signal.SIGTERM)
                        wait_for(lambda: (case / "cancelled").exists())
                        for child_pid in child_pids:
                            def child_gone(pid=child_pid):
                                try:
                                    os.kill(pid, 0)
                                    return False
                                except ProcessLookupError:
                                    return True
                            wait_for(child_gone)
                        if threaded:
                            self.assertFalse((case / "after-0").exists())
                            self.assertFalse((case / "after-1").exists())
                    finally:
                        for candidate in (process, launcher):
                            if candidate and candidate.poll() is None:
                                candidate.kill()
                                candidate.wait()
                        if launcher:
                            launcher.stdout.close()
                        log.close()

    def test_parallel_worker_failure_cancels_sibling_promptly(self):
        case = self.case / "worker-failure-cancels-sibling"
        case.mkdir()
        started = case / "child-0.pid"
        after_sibling = case / "after-0"
        queued_ran = case / "queued-ran"

        def slow_worker():
            f.run([sys.executable, "-c",
                   "import os, time; from pathlib import Path; "
                   "Path('child-0.pid').write_text(str(os.getpid())); time.sleep(60)"],
                  case, os.environ, case / "child-0")
            after_sibling.write_text("unexpected")

        def failing_worker():
            wait_for(lambda: started.exists() and started.read_text().strip())
            raise RuntimeError("boom")

        def queued_worker():
            queued_ran.write_text("unexpected")

        with f.fixture_guard():
            start = time.monotonic()
            with self.assertRaisesRegex(RuntimeError, "boom"):
                f.run_parallel([(slow_worker, ()), (failing_worker, ()), (queued_worker, ())], max_workers=2)
            elapsed = time.monotonic() - start
        self.assertLess(elapsed, 10.0)
        child_pid = int(started.read_text())

        def child_gone():
            try:
                os.kill(child_pid, 0)
                return False
            except ProcessLookupError:
                return True

        wait_for(child_gone)
        self.assertFalse(after_sibling.exists())
        self.assertFalse(queued_ran.exists())

    def test_killpg_eperm_does_not_mask_error_or_strand_pgid(self):
        # On macOS (Darwin), killpg() on a zombie process group returns EPERM rather than ESRCH.
        case = self.case / "killpg-eperm"
        case.mkdir()
        started = case / "child.pid"
        real_killpg = os.killpg
        lock = threading.Lock()
        seen_pgids = set()

        def darwin_zombie_killpg(pgid, sig):
            with lock:
                already_killed = pgid in seen_pgids
                seen_pgids.add(pgid)
            if already_killed:
                raise PermissionError(errno.EPERM, "Operation not permitted")
            return real_killpg(pgid, sig)

        def slow_worker():
            f.run([sys.executable, "-c",
                   "import os, time; from pathlib import Path; "
                   "Path('child.pid').write_text(str(os.getpid())); time.sleep(60)"],
                  case, os.environ, case / "child")

        def failing_worker():
            wait_for(lambda: started.exists() and started.read_text().strip())
            raise RuntimeError("boom")

        with mock.patch.object(f.os, "killpg", side_effect=darwin_zombie_killpg):
            with f.fixture_guard():
                with self.assertRaisesRegex(RuntimeError, "boom"):
                    f.run_parallel([(slow_worker, ()), (failing_worker, ())], max_workers=2)
        self.assertEqual(f._active_pgids, set())


if __name__ == "__main__":
    unittest.main()
