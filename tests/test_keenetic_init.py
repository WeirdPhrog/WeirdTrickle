"""Exercise the Keenetic init script with a fake process table."""
from pathlib import Path
import subprocess
import tempfile
import unittest


class KeeneticInitTests(unittest.TestCase):
    def test_boot_start_stop_and_failed_restart(self):
        src = Path(__file__).resolve().parents[1] / 'files/entware_kn/etc/init.d/S99magitrickle'
        with tempfile.TemporaryDirectory() as work:
            root = Path(work)
            script = root / 'init.sh'
            # No real pidof, killall, daemon or logger is used.
            script.write_text("""pidof() { if [ -f alive ]; then echo 42; fi; }
killall() { [ -f stuck ] || rm -f alive; }
test_daemon() { echo launch >> starts; touch alive; }
logger() { :; }
sleep() { command sleep 0.04; }
""" + src.read_text().replace('magitrickled', 'test_daemon').replace('cut -d. -f1 /proc/uptime', 'echo 42'))

            def action(name, success=True):
                result = subprocess.run(['sh', str(script), name], cwd=root,
                                        capture_output=True, timeout=4)
                self.assertEqual(result.returncode == 0, success, result.stdout + result.stderr)

            action('start')
            action('start')
            action('check')
            (root / 'stuck').touch()
            action('restart', success=False)
            (root / 'stuck').unlink()
            action('restart')
            action('stop')
            action('check', success=False)
            self.assertEqual((root / 'starts').read_text().splitlines(), ['launch', 'launch'])
