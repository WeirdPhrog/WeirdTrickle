"""Exercise the Keenetic init script with a fake process table."""
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import tempfile
import threading
import time
import unittest


INIT = Path(__file__).resolve().parents[1] / 'files/entware_kn/etc/init.d/S99magitrickle'


class KeeneticInitTests(unittest.TestCase):
    def test_boot_start_stop_and_failed_restart(self):
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            script = root / 'init.sh'
            mock = """pidof() { if [ -f alive ]; then echo 42; fi; }
killall() { [ -f stuck ] || rm -f alive; }
test_daemon() { echo launch >> starts; touch alive; }
logger() { :; }
sleep() { command sleep 0.06; }
socat() {
  if [ -f dying ]; then rm -f alive; return 1; fi
  if [ -f delayed ]; then rm -f delayed; echo 'HTTP/1.0 503 Unavailable'; return; fi
  echo 'HTTP/1.0 200 OK'
}
"""
            source = INIT.read_text().replace('magitrickled', 'test_daemon')
            source = source.replace('-S "$socket"', '-f ready').replace('left=120', 'left=4').replace('LIMIT=60', 'LIMIT=5')
            script.write_bytes((mock + source).encode())

            def action(name, code=0):
                result = subprocess.run(['sh', str(script), name], cwd=root,
                                        capture_output=True, timeout=6)
                self.assertEqual(result.returncode, code, result.stdout + result.stderr)

            action('start')
            action('start')
            action('check', 2)
            action('stop')
            action('check', 1)
            action('restart', 1)  # PID alone never confirms readiness
            (root / 'ready').touch()
            action('check')
            (root / 'stuck').touch()
            action('restart', 255)
            (root / 'stuck').unlink()
            (root / 'delayed').touch()
            action('restart')
            self.assertFalse((root / 'delayed').exists())
            action('stop')
            action('check', 1)
            (root / 'dying').touch()
            action('restart', 1)
            action('check', 1)
            self.assertEqual((root / 'starts').read_text().splitlines(), ['launch'] * 4)

    def test_restart_survives_a_closed_terminal_and_ctrl_c(self):
        for sent in [signal.SIGHUP, signal.SIGINT]:
            with self.subTest(signal=sent.name), tempfile.TemporaryDirectory() as work:
                root = Path(work)
                script = root / 'init.sh'
                script.write_text("""pidof() { if [ -f alive ]; then echo 42; fi; }
killall() { touch stopping; }
test_daemon() { touch alive started; }
logger() { :; }
socat() { echo 'HTTP/1.0 200 OK'; }
sleep() {
  command sleep 0.05
  if [ -f release ]; then rm -f alive release; fi
}
""" + INIT.read_text().replace('magitrickled', 'test_daemon').replace('-S "$socket"', '-f alive'))
                (root / 'alive').touch()
                # Its own process group, as a job of an interactive shell has.
                process = subprocess.Popen(['sh', str(script), 'restart'], cwd=root, start_new_session=True,
                                           stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
                deadline = time.monotonic() + 5
                while not (root / 'stopping').exists() and time.monotonic() < deadline:
                    time.sleep(0.01)
                os.killpg(process.pid, sent)
                time.sleep(0.1)
                (root / 'release').touch()
                self.assertEqual(process.wait(timeout=6), 0)
                self.assertTrue((root / 'started').exists())

    @unittest.skipUnless(shutil.which('socat') and hasattr(socket, 'AF_UNIX'), 'needs socat and Unix sockets')
    def test_check_contacts_the_local_api(self):
        with tempfile.TemporaryDirectory() as work, socket.socket(socket.AF_UNIX) as server:
            path = str(Path(work) / 'probe.sock')
            server.bind(path)
            server.listen()
            server.settimeout(4)
            script = Path(work) / 'init.sh'
            source = INIT.read_text().replace('/opt/var/run/magitrickle.sock', path)
            script.write_text('pidof() { echo 42; }\n' + source)

            def probe():
                return subprocess.run(['sh', str(script), 'check'], capture_output=True, timeout=6)

            request = []

            def respond():
                conn, _ = server.accept()
                with conn:
                    request.append(conn.makefile('rb').readline())
                    conn.sendall(b'HTTP/1.0 200 OK\r\nContent-Length: 2\r\n\r\n{}')

            handler = threading.Thread(target=respond)
            handler.start()
            result = probe()
            handler.join()
            self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
            self.assertEqual(request, [b'GET /api/v1/system/routing HTTP/1.0\r\n'])
            server.close()  # stale socket after an unclean shutdown
            self.assertEqual(probe().returncode, 2)
