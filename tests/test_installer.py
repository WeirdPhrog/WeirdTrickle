"""Run the real installer in a temporary filesystem with fake network/opkg.

No router, privileges, network access or third-party Python modules are needed.
"""
import hashlib
import io
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import sys
import tarfile
import tempfile
import time
import unittest


FAKE = r'''#!/usr/bin/env python3
import os, pathlib, shutil, signal, subprocess, sys, tarfile
root = pathlib.Path(os.environ['FAKE_ROOT'])
name = pathlib.Path(sys.argv[0]).name
args = sys.argv[1:]
with (root / 'calls').open('a') as f:
    f.write(name + ' ' + ' '.join(args) + '\n')
def edit_config():  # Like the service, which may save its config at any time.
    (root / 'opt/var/lib/magitrickle/config.yaml').write_text(os.environ.get('FAKE_EDITED', 'groups: [edited]\n'))
if name == 'id':
    print('0')
elif name == 'sync':
    if os.environ.get('FAKE_EDIT_DURING_SYNC'): edit_config()
elif name == 'curl':
    url = next(x for x in args if x.startswith('https://'))
    filename = url.rsplit('/', 1)[1]
    source = root / 'release' / filename
    if not source.exists(): sys.exit(22)
    shutil.copyfile(source, args[args.index('-o') + 1])
elif name == 'opkg':
    command = args[0]
    if command == 'print-architecture':
        print('arch all 1\narch ' + os.environ.get('FAKE_ARCH', 'mipsel-3.4') + ' 10')
    elif command == 'status':
        if (root / 'installed').exists():
            print('Version: ' + (root / 'installed').read_text())
            if 'FAKE_STATUS' in os.environ:
                print('Status: ' + os.environ['FAKE_STATUS'])
            # Entware normally omits Description from status output.
            if 'FAKE_STATUS_DESCRIPTION' in os.environ:
                print('Description: ' + os.environ['FAKE_STATUS_DESCRIPTION'])
    elif command == 'compare-versions':
        left, relation, right = args[1:]
        equal = left == right
        newer = not equal and bool(os.environ.get('FAKE_NEWER'))
        if relation == '>':  # opkg/Debian: greater than OR equal.
            matches = newer or equal
        elif relation == '>>':
            matches = newer
        else:
            raise SystemExit('Unexpected version relation: ' + relation)
        sys.exit(0 if matches else 1)
    elif command == 'flag':
        if args[1] == 'hold' and os.environ.get('FAKE_HOLD_FAIL'): sys.exit(1)
        if args[1] == 'ok' and os.environ.get('FAKE_EDIT_DURING_FLAG'): edit_config()
        if args[1] == 'ok' and os.environ.get('FAKE_FLAG_FAIL'): sys.exit(1)
        (root / 'flag').write_text(args[1])
        if args[1] == 'ok' and 'FAKE_CTRL_C_DURING_FLAG' in os.environ:
            # opkg handles Ctrl-C itself: it saves the flag and exits with 130.
            signal.signal(signal.SIGINT, signal.SIG_IGN)
            os.killpg(0, signal.SIGINT)
            sys.exit(int(os.environ['FAKE_CTRL_C_DURING_FLAG']))
    elif command == '--force-downgrade':
        if (root / 'installed').exists() and (root / 'installed').read_text() == pathlib.Path(args[-1]).name.split('_')[1] and '--force-reinstall' not in args:
            sys.exit(0)  # opkg treats the same version as already installed.
        if '--force-reinstall' in args:  # opkg removes the installed package first.
            if os.environ.get('FAKE_OLD_SCRIPTS'):
                (root / 'opt/etc/opkg/magitrickle-fork.conf').unlink()
            else:
                for script in ['prerm', 'postrm']:
                    subprocess.run(['sh', str(root / script), 'remove'], check=True)
            for path in ['installed', 'conffile', 'opt/bin/magitrickled', 'opt/etc/init.d/S99magitrickle']:
                (root / path).unlink(missing_ok=True)
        if os.environ.get('FAKE_INSTALL_FAIL'):
            if os.environ.get('FAKE_EDIT_DURING_INSTALL'): edit_config()
            sys.exit(1)
        control = root / 'opt/lib/opkg/info/magitrickle.control'
        control.parent.mkdir(parents=True, exist_ok=True)
        control.write_text('Package: magitrickle\nDescription: WeirdTrickle DNS-based routing application\n')
        config = root / 'opt/var/lib/magitrickle/config.yaml'
        saved = config.with_name('config.yaml-opkg.backup')
        conffile = root / 'conffile'  # Exists if config.yaml belongs to the installed package.
        installed_files = root / 'opt/lib/opkg/info/magitrickle.list'
        with tarfile.open(args[-1]) as package, tarfile.open(fileobj=package.extractfile('./data.tar.gz')) as data:
            files = {member.name: data.extractfile(member).read() for member in data}
        template = files.pop('./opt/var/lib/magitrickle/config.yaml', None)
        cached = installed_files.read_text() if installed_files.exists() else ''
        if not template and subprocess.run(['sh', str(root / 'preinst'), 'upgrade']).returncode: sys.exit(1)
        if config.exists() and (conffile.exists() or template): shutil.copy2(config, saved)
        # opkg reads the list only now. If it ever changes that, the config must survive too.
        listed = cached if os.environ.get('FAKE_CACHED_LIST') or not installed_files.exists() else installed_files.read_text()
        if f'{config}\n' in listed and not template: config.unlink(missing_ok=True)  # An obsolete file.
        if os.environ.get('FAKE_KILL_DURING_INSTALL') == 'before unpacking':
            os.kill(os.getppid(), signal.SIGKILL)
            sys.exit(1)
        # opkg does not report a full disk.
        if os.environ.get('FAKE_DISK_FULL'):
            files = {path: content[:5] if path.endswith('.yaml') else content[:100] for path, content in files.items()}
        if template: files['./opt/var/lib/magitrickle/config.yaml'] = template
        for path, content in files.items():
            (root / path).parent.mkdir(parents=True, exist_ok=True)
            (root / path).write_bytes(content)
        if os.environ.get('FAKE_EDIT_DURING_INSTALL') == 'unpacking': edit_config()
        if os.environ.get('FAKE_KILL_DURING_INSTALL') == 'after unpacking':
            os.kill(os.getppid(), signal.SIGKILL)
            sys.exit(1)
        if os.environ.get('FAKE_PARTIAL_INSTALL_FAIL'): sys.exit(1)
        if template:
            if saved.exists(): saved.replace(config)
            conffile.touch()
        else:
            conffile.unlink(missing_ok=True)
        installed_files.write_text(f'{config}\n' if template else '')
        (root / 'installed').write_text(pathlib.Path(args[-1]).name.split('_')[1])
        init = root / 'opt/etc/init.d/S99magitrickle'
        if not init.exists(): shutil.copy(sys.argv[0], init)
        if subprocess.run(['sh', str(root / 'postinst'), 'configure']).returncode: sys.exit(1)
        if os.environ.get('FAKE_EDIT_DURING_INSTALL') == 'after': edit_config()
        if 'FAKE_SIGNAL_DURING_INSTALL' in os.environ:
            # A terminal signals the whole foreground process group.
            signal.signal(signal.SIGINT, signal.SIG_IGN)
            os.killpg(0, int(os.environ['FAKE_SIGNAL_DURING_INSTALL']))
    elif command == 'update':
        if os.environ.get('FAKE_EDIT_DURING_UPDATE'): edit_config()
        if os.environ.get('FAKE_FEED_FAIL'): sys.exit(1)
    else:
        raise SystemExit('Unexpected opkg command: ' + command)
elif name == 'S99magitrickle':
    if args == ['restart']:
        if os.environ.get('FAKE_KILL_BEFORE_RESTART'):
            os.kill(os.getppid(), signal.SIGKILL)
            sys.exit(1)
        if os.environ.get('FAKE_START_FAIL') or (root / 'opt/bin/magitrickled').read_bytes() == b'cut':
            sys.exit(255)
        shutil.copyfile(root / 'opt/var/lib/magitrickle/config.yaml', root / 'started_with')
    elif args == ['check'] and os.environ.get('FAKE_DIE_AFTER_START'):
        sys.exit(1)
    elif args == ['check'] and not (root / 'started_with').exists():
        sys.exit(int(os.environ.get('FAKE_CHECK', '0')))
elif name == 'check-config':
    assert len(args) == 2 and args[0] == '--check-config'
    snapshot = pathlib.Path(args[1])
    assert snapshot == pathlib.Path(sys.argv[0]).parent / 'config.yaml'
    shutil.copyfile(snapshot, root / 'checked')
    if os.environ.get('FAKE_EDIT_DURING_CHECK'): edit_config()
    if os.environ.get('FAKE_INVALID_CONFIG'):
        sys.exit('invalid dnsProxy.maxConcurrent')
else:
    raise SystemExit('Unexpected command: ' + name)
'''


TEMPLATE = b'package defaults\n'


class InstallerTests(unittest.TestCase):
    version = '2.5.6'

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.env = dict(os.environ, FAKE_ROOT=str(self.root))
        self.opt = self.root / 'opt'
        for directory in ['bin', 'etc/init.d', 'etc/ndm']:
            (self.opt / directory).mkdir(parents=True, exist_ok=True)
        for name in ['opkg', 'curl', 'id', 'sync']:
            self.executable(self.opt / 'bin' / name, FAKE)
        self.executable(self.opt / 'etc/init.d/S99magitrickle', FAKE)

        def sandbox(path):
            source = (Path(__file__).resolve().parents[1] / path).read_text()
            # Leave relative archive member names (./opt/...) intact.
            source = re.sub(r'(?<!\.)/opt', str(self.opt), source)
            return source.replace('/tmp/magitrickle-update.', str(self.root / 'magitrickle-update.'))

        for name in ['preinst', 'postinst', 'prerm', 'postrm']:
            # Makefile fills in the size of the template.
            script = sandbox(f'files/entware/_ipk/control/{name}').replace('@TEMPLATE_SIZE@', str(len(TEMPLATE)))
            (self.root / name).write_text(script)
        source = sandbox('install.sh')
        source = source.replace('sleep 2', ':')
        self.script = self.root / 'install.sh'
        self.script.write_text(source)
        self.release = self.root / 'release'
        self.release.mkdir()
        self.prepare_release(type(self).version)

    def prepare_release(self, version, checker=FAKE.encode(), config='usr/share/magitrickle/config.yaml'):
        self.version = version
        (self.release / 'VERSION').write_text(self.version + '\n')

        # Match the nested tar.gz format and member names from make package_ipk.
        def pack(files):
            output = io.BytesIO()
            with tarfile.open(fileobj=output, mode='w:gz') as archive:
                for name, content in files.items():
                    entry = tarfile.TarInfo(name)
                    entry.size = len(content)
                    archive.addfile(entry, io.BytesIO(content))
            return output.getvalue()

        payload = pack({'./opt/bin/magitrickled': checker, f'./opt/{config}': TEMPLATE})
        data = pack({'./data.tar.gz': payload})
        self.manifest = ''
        for target in ['mipsel-3.4', 'mipsel-3.4_kn', 'aarch64-3.10_kn']:
            filename = f'magitrickle_{self.version}-1_entware_{target}.ipk'
            (self.release / filename).write_bytes(data)
            self.manifest += hashlib.sha256(data).hexdigest() + '  ' + filename + '\n'
        (self.release / 'SHA256SUMS').write_text(self.manifest)

    def prepare_old_release(self):
        # Packages up to 2.6.2 contain the user's config.yaml itself.
        self.prepare_release('2.5.5', config='var/lib/magitrickle/config.yaml')

    def executable(self, path, source):
        path.write_text(source)
        path.chmod(0o755)

    def run_installer(self, *args, success=True):
        result = subprocess.run(['sh', str(self.script), *args], cwd=self.root, env=self.env, text=True, capture_output=True, timeout=30, start_new_session=True)
        self.last_result = result
        self.assertEqual(result.returncode == 0, success, result.stdout + result.stderr)
        return (self.root / 'calls').read_text()

    def existing_config(self, version='0.8.0-1', description='WeirdTrickle DNS-based routing application'):
        (self.root / 'installed').write_text(version)
        control = self.opt / 'lib/opkg/info/magitrickle.control'
        control.parent.mkdir(parents=True, exist_ok=True)
        control.write_text(f'Package: magitrickle\nVersion: {version}\nDescription: {description}\n')
        config = self.opt / 'var/lib/magitrickle/config.yaml'
        control.with_suffix('.list').write_text(f'{self.opt}/bin/magitrickled\n')
        if version != self.version + '-1':  # An older package, which contains config.yaml.
            (self.root / 'conffile').touch()
            control.with_suffix('.list').write_text(f'{self.opt}/bin/magitrickled\n{config}\n')
        config.parent.mkdir(parents=True)
        config.write_bytes(b'groups: [custom]\nsubscriptions: [custom]\n')
        (self.opt / 'bin/magitrickled').write_bytes(b'installed program')
        return config

    def seed_backups(self, count=3):
        directory = self.opt / 'var/backups/magitrickle'
        directory.mkdir(parents=True, exist_ok=True)
        names = [
            'before-2026.10.16.20-20261016T120000Z-31.tar.gz',
            'before-2.0.2-20261018T120000Z-32.tar.gz',
            'before-2.1.0-20261019T120000Z-33.tar.gz',
        ]
        archives = []
        for index, name in enumerate(names[:count]):
            archive = directory / name
            archive.write_bytes(f'previous backup {index}'.encode())
            # Future mtimes simulate a router whose clock has since moved back.
            stamp = time.time() + 86400 + index
            os.utime(archive, (stamp, stamp))
            archives.append(archive)
        return archives

    def test_fresh_keenetic_install(self):
        calls = self.run_installer()
        self.assertNotIn('--check-config', calls)
        self.assertIn('https://github.com/WeirdPhrog/WeirdTrickle/releases/', calls)
        self.assertIn(f'/download/v{self.version}/magitrickle_{self.version}-1_entware_mipsel-3.4_kn.ipk', calls)
        self.assertEqual((self.root / 'flag').read_text(), 'hold')
        self.assertIn('arch mipsel-3.4_kn 250', (self.opt / 'etc/opkg/magitrickle-fork.conf').read_text())
        self.assertIn('S99magitrickle check', calls)
        self.assertEqual(calls.count('S99magitrickle restart'), 1)
        self.assertEqual((self.root / 'started_with').read_bytes(), TEMPLATE)

    def test_conflicting_mt_c_package_stops_before_install(self):
        control = self.opt / 'lib/opkg/info/mt-c.control'
        control.parent.mkdir(parents=True, exist_ok=True)
        control.write_text('Package: mt-c\n')
        calls = self.run_installer(success=False)
        self.assertIn('mt-c', self.last_result.stderr)
        self.assertNotIn('opkg update', calls)
        self.assertNotIn('opkg flag', calls)
        self.assertNotIn('S99magitrickle', calls)
        self.assertFalse((self.root / 'installed').exists())

    def run_script(self, name, success=True):
        result = subprocess.run(['sh', str(self.root / name), 'configure'], text=True, capture_output=True,
                                env=dict(self.env, PATH=f'{self.opt}/bin:{self.env["PATH"]}'))
        self.assertEqual(result.returncode == 0, success, result.stderr)
        return result.stderr

    def test_postinst_keeps_the_config_and_starts_the_service(self):
        config = self.existing_config()
        before = config.read_bytes()
        saved = config.with_name('config.yaml-opkg.backup')
        template = self.opt / 'usr/share/magitrickle/config.yaml'
        template.parent.mkdir(parents=True)
        template.write_bytes(TEMPLATE)
        for content, copy, expected, left in [
            (before, None, before, []), (before, before, before, []), (before, b'', before, []),
            (before, b'old', before, ['config.yaml-opkg.old']),
            (None, before, before, []), (None, None, TEMPLATE, []), (None, b'', TEMPLATE, ['config.yaml-opkg.backup']),
        ]:
            with self.subTest(config=content, copy=copy):
                config.with_name('config.yaml-opkg.old').unlink(missing_ok=True)
                for path, data in [(config, content), (saved, copy)]:
                    path.unlink(missing_ok=True)
                    if data is not None: path.write_bytes(data)
                self.run_script('postinst')
                self.assertEqual((self.root / 'started_with').read_bytes(), expected)
                self.assertEqual([path.name for path in config.parent.iterdir() if path != config], left)

    def test_postinst_reports_a_service_that_does_not_start(self):
        self.existing_config()
        self.env['FAKE_START_FAIL'] = '1'
        self.run_script('postinst', success=False)
        # The updater restarts the service itself.
        (self.root / 'magitrickle-update.lock').mkdir()
        self.run_script('postinst')

    def test_postinst_does_not_use_an_incomplete_template(self):
        template = self.opt / 'usr/share/magitrickle/config.yaml'
        template.parent.mkdir(parents=True)
        for content in [b'', TEMPLATE[:5], None]:
            with self.subTest(template=content):
                template.unlink(missing_ok=True)
                if content is not None: template.write_bytes(content)
                self.assertIn('/opt may be full', self.run_script('postinst', success=False))
                self.assertFalse((self.opt / 'var/lib/magitrickle/config.yaml').exists())
        self.assertFalse((self.root / 'started_with').exists())

    def test_preinst_stops_if_the_right_config_is_unknown(self):
        config = self.existing_config()
        saved = config.with_name('config.yaml-opkg.backup')
        before = config.read_bytes()
        file_list = self.opt / 'lib/opkg/info/magitrickle.list'
        listed = file_list.read_text()
        saved.write_bytes(before)
        self.executable(self.opt / 'bin/cmp', f'#!/bin/sh\n[ -z "$FAKE_READ_FAIL" ] || exit 2\nexec {shutil.which("cmp")} "$@"\n')
        for content, failing in [(TEMPLATE, ''), (before, '1')]:
            with self.subTest(config=content, failing=failing):
                config.write_bytes(content)
                self.env['FAKE_READ_FAIL'] = failing
                self.assertIn('Keep the right one as config.yaml', self.run_script('preinst', success=False))
                self.assertEqual((config.read_bytes(), saved.read_bytes()), (content, before))
                self.assertEqual(file_list.read_text(), listed)
        self.env['FAKE_READ_FAIL'] = ''
        for content in [before, None]:  # The files are the same, or only the copy is left.
            with self.subTest(config=content):
                if content is None: config.unlink()
                self.run_script('preinst')
                self.assertEqual(config.read_bytes(), before)
                self.assertNotIn(str(config), file_list.read_text())

    def test_preinst_stops_if_opkg_would_delete_the_config(self):
        config = self.existing_config()
        before = config.read_bytes()
        self.executable(self.opt / 'bin/sed', '#!/bin/sh\nexit 1\n')
        self.assertIn('opkg would delete config.yaml', self.run_script('preinst', success=False))
        self.assertNotIn('S99magitrickle restart', self.run_installer(success=False))
        self.assertEqual((self.root / 'installed').read_text(), '0.8.0-1')
        self.assertEqual((self.opt / 'bin/magitrickled').read_bytes(), b'installed program')
        self.assertEqual((self.root / 'flag').read_text(), 'hold')
        (self.opt / 'bin/sed').unlink()
        self.run_installer()
        self.assertEqual((self.root / 'started_with').read_bytes(), before)

    def test_new_installation_is_repeated_after_a_full_disk(self):
        self.env['FAKE_DISK_FULL'] = '1'
        self.run_installer(success=False)
        self.assertIn('/opt may be full', self.last_result.stderr)
        self.assertFalse((self.opt / 'var/lib/magitrickle/config.yaml').exists())
        del self.env['FAKE_DISK_FULL']
        self.run_installer()
        self.assertEqual((self.root / 'started_with').read_bytes(), TEMPLATE)

    def test_hold_failure_does_not_skip_restoring_and_starting(self):
        before = self.existing_config().read_bytes()
        self.env['FAKE_HOLD_FAIL'] = '1'
        calls = self.run_installer(success=False)
        self.assertEqual(calls.count('S99magitrickle restart'), 1)
        self.assertEqual((self.root / 'started_with').read_bytes(), before)

    def test_unavailable_package_feed_does_not_block_install(self):
        # opkg reports a failure if any of the configured feeds fails.
        self.env['FAKE_FEED_FAIL'] = '1'
        self.run_installer()
        self.assertIn('package lists were not refreshed', self.last_result.stderr)
        self.assertEqual((self.root / 'installed').read_text(), self.version + '-1')

    def test_unavailable_package_feed_does_not_block_update(self):
        config = self.existing_config('2.5.5-1')
        before = config.read_bytes()
        self.env['FAKE_FEED_FAIL'] = '1'
        self.run_installer()
        self.assertEqual((self.root / 'installed').read_text(), self.version + '-1')
        self.assertEqual((self.root / 'checked').read_bytes(), before)
        self.assertEqual(config.read_bytes(), before)
        self.assertEqual((self.root / 'started_with').read_bytes(), before)
        self.assertEqual((self.root / 'flag').read_text(), 'hold')
        backup, = (self.opt / 'var/backups/magitrickle').glob('*.tar.gz')
        with tarfile.open(backup) as archive:
            self.assertEqual(archive.extractfile('var/lib/magitrickle/config.yaml').read(), before)

    def test_edit_during_index_update_survives_install(self):
        config = self.existing_config()
        self.env['FAKE_EDIT_DURING_UPDATE'] = '1'
        self.run_installer()
        self.assertEqual(config.read_bytes(), b'groups: [edited]\n')
        self.assertEqual((self.root / 'checked').read_bytes(), config.read_bytes())
        backup, = (self.opt / 'var/backups/magitrickle').glob('*.tar.gz')
        with tarfile.open(backup) as archive:
            self.assertEqual(archive.extractfile('var/lib/magitrickle/config.yaml').read(), config.read_bytes())

    def test_update_backs_up_and_preserves_config(self):
        config = self.existing_config()
        before = config.read_bytes()
        calls = self.run_installer()
        self.assertEqual(calls.count('check-config --check-config'), 1)
        self.assertLess(calls.index('opkg update'), calls.index('--check-config'))
        self.assertLess(calls.index('--check-config'), calls.index('opkg flag ok'))
        self.assertEqual((self.root / 'checked').read_bytes(), before)
        self.assertEqual(config.read_bytes(), before)
        self.assertEqual(calls.count('S99magitrickle restart'), 1)
        self.assertEqual((self.root / 'started_with').read_bytes(), before)
        archives = list((self.opt / 'var/backups/magitrickle').glob('*.tar.gz'))
        self.assertEqual(len(archives), 1)
        self.assertEqual(archives[0].stat().st_mode & 0o777, 0o600)
        with tarfile.open(archives[0]) as archive:
            self.assertEqual(archive.extractfile('var/lib/magitrickle/config.yaml').read(), before)
        # The archive must be on the disk before opkg replaces any files.
        self.assertLess(calls.index('sync'), calls.index('opkg --force-downgrade'))
        self.assertLess(calls.index('opkg flag ok'), calls.index('opkg --force-downgrade'))
        self.assertLess(calls.index('opkg --force-downgrade'), calls.index('opkg flag hold'))
        # So must be the new program before the next run is told to trust it.
        self.assertLess(calls.index('opkg --force-downgrade'), calls.rindex('sync'))

    def test_invalid_config_stops_before_backup_or_package_changes(self):
        config = self.existing_config('2.5.5-1')
        before = config.read_bytes()
        old = self.seed_backups(2)
        self.env['FAKE_INVALID_CONFIG'] = '1'
        calls = self.run_installer(success=False)
        self.assertIn('invalid dnsProxy.maxConcurrent', self.last_result.stderr)
        self.assertNotIn('opkg flag', calls)
        self.assertNotIn('opkg --force-downgrade', calls)
        self.assertNotIn('S99magitrickle', calls)
        self.assertEqual(config.read_bytes(), before)
        self.assertEqual(set(old[0].parent.iterdir()), set(old))
        self.assertFalse(list(self.root.glob('magitrickle-update.*')))

    def test_missing_checker_stops_update(self):
        self.existing_config()
        self.prepare_release(self.version, checker=b'')
        calls = self.run_installer(success=False)
        self.assertNotIn('opkg flag', calls)
        self.assertNotIn('S99magitrickle', calls)

    @unittest.skipUnless(sys.platform == 'linux' and shutil.which('go'), 'requires Linux and Go')
    def test_new_daemon_checks_config_before_install(self):
        project = Path(__file__).resolve().parents[1]
        binary = self.root / 'magitrickled'
        subprocess.run(['go', 'build', '-tags', 'entware entware_kn', '-o', binary, './cmd/magitrickled'],
                       cwd=project / 'src/backend', check=True)
        self.prepare_release(self.version, checker=binary.read_bytes())
        config = self.existing_config('2.5.5-1')
        config.write_text('configVersion: 0.7.0\napp: {dnsProxy: {maxConcurrent: 0}}\n')
        self.assertNotIn('opkg flag', self.run_installer(success=False))
        self.assertIn('invalid dnsProxy.maxConcurrent', self.last_result.stderr)
        shutil.copyfile(project / 'files/entware/usr/share/magitrickle/config.yaml', config)
        self.assertIn('S99magitrickle restart', self.run_installer())
        self.assertIn('Configuration OK', self.last_result.stdout)

    def test_rollback_skips_old_daemon_which_would_ignore_arguments(self):
        self.existing_config(self.version + '-1')
        self.prepare_old_release()
        calls = self.run_installer('--version', self.version)
        self.assertNotIn('--check-config', calls)
        self.assertIn('does not support', self.last_result.stderr)
        self.assertIn('opkg --force-downgrade install', calls)

    def test_backup_rotation_keeps_new_and_latest_previous_and_ignores_other_files(self):
        config = self.existing_config()
        old = self.seed_backups()
        self.env['QUOTING_STYLE'] = 'shell-always'
        directory = old[0].parent
        unrelated = [directory / 'manual.tar.gz', directory / 'before-manual.tar.gz',
                     directory / 'before-1.0.0-20261018T120000Z-44\nextra.tar.gz',
                     directory / 'before-1.0.0-20261018T120000Z-47.tar.gz\noutside.tar.gz']
        for path in unrelated:
            path.write_bytes(b'untouched')
        subdirectory = directory / 'before-1.0.0-20261018T120000Z-45.tar.gz'
        subdirectory.mkdir()
        outside = self.root / 'outside.tar.gz'
        outside.write_bytes(b'outside')
        link = directory / 'before-1.0.0-20261018T120000Z-46.tar.gz'
        link.symlink_to(outside)

        self.run_installer()

        self.assertFalse(old[0].exists())
        self.assertFalse(old[1].exists())
        self.assertEqual(old[2].read_bytes(), b'previous backup 2')
        new = set(directory.iterdir()) - set(old) - set(unrelated) - {subdirectory, link}
        self.assertEqual(len(new), 1)
        current = new.pop()
        with tarfile.open(current) as archive:
            self.assertEqual(archive.extractfile('var/lib/magitrickle/config.yaml').read(), config.read_bytes())
        self.assertEqual(set(directory.iterdir()), {old[2], current, *unrelated, subdirectory, link})
        self.assertTrue(link.is_symlink())
        self.assertEqual(outside.read_bytes(), b'outside')
        self.assertTrue(all(path.read_bytes() == b'untouched' for path in unrelated))

    def test_current_version_rotates_without_creating_another_archive(self):
        self.existing_config(self.version + '-1')
        old = self.seed_backups()
        (old[0].parent / '.backup.incomplete').write_bytes(b'interrupted backup')
        self.assertNotIn('opkg update', self.run_installer())
        self.assertEqual(set(old[0].parent.iterdir()), set(old[1:]))

    def test_check_does_not_rotate_backups(self):
        self.existing_config()
        old = self.seed_backups()
        incomplete = old[0].parent / '.backup.incomplete'
        incomplete.write_bytes(b'interrupted backup')
        self.run_installer('--check')
        self.assertEqual(set(old[0].parent.iterdir()), {*old, incomplete})

    def test_failed_archive_preserves_both_previous_backups(self):
        self.existing_config()
        old = self.seed_backups(2)
        self.executable(self.opt / 'bin/tar', '#!/bin/sh\n[ "$1" = -czf ] || exec /bin/tar "$@"\nprintf partial > "$2"\nexit 1\n')
        self.assertNotIn('opkg --force-downgrade', self.run_installer(success=False))
        self.assertEqual(set(old[0].parent.iterdir()), set(old))
        self.assertEqual([path.read_bytes() for path in old], [b'previous backup 0', b'previous backup 1'])
        self.assertFalse((self.root / 'magitrickle-update.lock').exists())

    def test_failed_archive_rename_preserves_both_previous_backups(self):
        self.existing_config()
        old = self.seed_backups(2)
        self.executable(self.opt / 'bin/mv', '#!/bin/sh\nexit 1\n')
        self.assertNotIn('opkg --force-downgrade', self.run_installer(success=False))
        self.assertEqual(set(old[0].parent.iterdir()), set(old))

    def test_failed_install_retains_new_backup_with_two_archive_limit(self):
        config = self.existing_config()
        old = self.seed_backups(2)
        self.env['FAKE_PARTIAL_INSTALL_FAIL'] = '1'
        self.run_installer(success=False)
        archives = set(old[0].parent.glob('*.tar.gz'))
        self.assertEqual(len(archives), 2)
        self.assertIn(old[1], archives)
        current = next(path for path in archives if path != old[1])
        with tarfile.open(current) as archive:
            self.assertEqual(archive.extractfile('var/lib/magitrickle/config.yaml').read(), config.read_bytes())

    def test_plain_entware_uses_plain_target(self):
        (self.opt / 'etc/ndm').rmdir()
        calls = self.run_installer()
        self.assertIn(f'entware_mipsel-3.4.ipk', calls)
        self.assertNotIn('entware_mipsel-3.4_kn.ipk', calls)

    def test_arm64_keenetic(self):
        self.env['FAKE_ARCH'] = 'aarch64-3.10'
        self.assertIn('entware_aarch64-3.10_kn.ipk', self.run_installer())

    def test_check_is_read_only(self):
        self.existing_config()
        calls = self.run_installer('--check')
        self.assertNotIn('opkg update', calls)
        self.assertNotIn('opkg flag', calls)
        self.assertFalse((self.opt / 'etc/opkg').exists())

    def test_old_persistent_lock_does_not_block_update(self):
        lock = self.opt / 'var/lock/magitrickle-update.lock'
        lock.mkdir(parents=True)
        self.assertIn('opkg --force-downgrade', self.run_installer())
        self.assertFalse((self.root / 'magitrickle-update.lock').exists())

    def test_concurrent_update_is_rejected(self):
        lock = self.root / 'magitrickle-update.lock'
        lock.mkdir()
        self.assertNotIn('opkg --force-downgrade', self.run_installer(success=False))
        self.assertTrue(lock.exists(), 'must not remove another updater lock')

    def test_architecture_registration_removed_only_on_uninstall(self):
        config = self.opt / 'etc/opkg/magitrickle-fork.conf'
        config.parent.mkdir(parents=True)
        for action, update, remains in [('upgrade', '', True), ('remove', '1', True), ('remove', '', False), ('purge', '', False)]:
            with self.subTest(action=action, update=update):
                config.write_text('arch mipsel-3.4_kn 250\n')
                subprocess.run(['sh', str(self.root / 'postrm'), action], check=True, env=dict(self.env, MAGITRICKLE_UPDATE=update))
                self.assertEqual(config.exists(), remains)

    def test_service_stops_only_on_uninstall(self):
        for action, update, pid, stops, removed in [
            ('upgrade 9.9.9-1', '', '42', False, True),
            ('remove', '1', '42', False, True),  # Reinstallation.
            ('remove', '', '', True, True),
            ('remove', '', '42', True, False),  # Still running after the stop.
        ]:
            with self.subTest(action=action, update=update, pid=pid):
                (self.root / 'calls').write_text('')
                self.executable(self.opt / 'bin/pidof', f'#!/bin/sh\necho {pid}\n')
                result = subprocess.run(['sh', str(self.root / 'prerm'), *action.split()], capture_output=True,
                                        env=dict(self.env, MAGITRICKLE_UPDATE=update))
                self.assertEqual(result.returncode == 0, removed)
                self.assertEqual((self.root / 'calls').read_text(), 'S99magitrickle stop\n' if stops else '')

    def test_current_version_is_noop(self):
        self.existing_config(self.version + '-1')
        self.assertNotIn('opkg --force-downgrade', self.run_installer())
        self.assertIn('Already up to date.', self.last_result.stdout)
        self.assertNotIn('migration is required', self.last_result.stdout)

    def test_current_version_starts_a_service_left_stopped(self):
        config = self.existing_config(self.version + '-1')
        for check, restarts in [('0', 0), ('2', 0), ('1', 1)]:  # ready, starting, stopped
            with self.subTest(check=check):
                self.env['FAKE_CHECK'] = check
                (self.root / 'calls').unlink(missing_ok=True)
                calls = self.run_installer()
                self.assertEqual(calls.count('S99magitrickle restart'), restarts)
                self.assertNotIn('opkg --force-downgrade', calls)
        self.assertEqual((self.root / 'started_with').read_bytes(), config.read_bytes())

    def test_current_version_restores_a_lost_hold(self):
        self.existing_config()
        self.env['FAKE_HOLD_FAIL'] = '1'
        self.run_installer(success=False)
        self.env['FAKE_STATUS'] = 'install user installed'
        self.run_installer(success=False)
        self.assertIn('flag hold magitrickle failed', self.last_result.stderr)
        self.assertIn('S99magitrickle check', (self.root / 'calls').read_text())
        del self.env['FAKE_HOLD_FAIL']
        self.run_installer()
        self.assertEqual((self.root / 'flag').read_text(), 'hold')

        self.env['FAKE_STATUS'] = 'install hold installed'
        (self.root / 'calls').unlink()
        self.assertNotIn('opkg flag', self.run_installer())

    def test_failed_service_check_is_reported(self):
        self.existing_config(self.version + '-1')
        self.env['FAKE_CHECK'] = '126'
        self.assertNotIn('S99magitrickle restart', self.run_installer(success=False))
        self.assertIn('exited with code 126', self.last_result.stderr)

    def test_missing_init_script_is_reinstalled(self):
        config = self.existing_config(self.version + '-1')
        (self.opt / 'etc/init.d/S99magitrickle').unlink()
        self.assertIn('opkg --force-downgrade --force-reinstall install', self.run_installer())
        self.assertEqual((self.root / 'started_with').read_bytes(), config.read_bytes())

    def test_incomplete_program_is_not_started_and_the_next_run_reinstalls_it(self):
        config = self.existing_config()
        before = config.read_bytes()
        self.env['FAKE_DISK_FULL'] = '1'
        self.assertNotIn('S99magitrickle restart', self.run_installer(success=False))
        self.assertIn('not written completely', self.last_result.stderr)
        self.assertFalse((self.opt / 'bin/magitrickled').exists())  # Frees space for the next attempt.
        self.assertEqual((self.root / 'flag').read_text(), 'hold')
        self.assertEqual(config.read_bytes(), before)

        del self.env['FAKE_DISK_FULL']
        calls = self.run_installer()
        self.assertIn('opkg --force-downgrade --force-reinstall install', calls)
        self.assertNotIn('S99magitrickle stop', calls)
        self.assertEqual((self.root / 'started_with').read_bytes(), before)

    def test_unverified_installation_is_repeated(self):
        config = self.existing_config()
        before = config.read_bytes()
        self.executable(self.opt / 'bin/sha256sum', '#!/bin/sh\nif [ -n "$FAKE_READ_FAIL" ] && grep -q force-downgrade '
                                                    f'"{self.root}/calls"; then exit 1; fi\nexec {shutil.which("sha256sum")} "$@"\n')
        self.env.update(FAKE_DISK_FULL='1', FAKE_READ_FAIL='1')
        self.assertNotIn('S99magitrickle restart', self.run_installer(success=False))
        self.assertIn('Cannot read the installed program', self.last_result.stderr)
        # The reading error says nothing about the program, so it stays.
        self.assertEqual((self.opt / 'bin/magitrickled').read_bytes(), FAKE.encode()[:100])

        # The old service still runs, but this must not hide the cut program.
        del self.env['FAKE_DISK_FULL'], self.env['FAKE_READ_FAIL']
        self.assertIn('opkg --force-downgrade --force-reinstall install', self.run_installer())
        self.assertEqual((self.opt / 'bin/magitrickled').read_bytes(), FAKE.encode())
        self.assertEqual((self.root / 'started_with').read_bytes(), before)
        (self.root / 'calls').unlink()
        self.assertNotIn('opkg --force-downgrade', self.run_installer())

    def test_unreadable_program_is_not_reinstalled(self):
        self.existing_config(self.version + '-1')
        program = self.opt / 'bin/magitrickled'
        program.unlink()
        program.mkdir()  # Reading it fails even for root.
        self.env.update(FAKE_CHECK='1', FAKE_START_FAIL='1')
        self.assertNotIn('opkg --force-downgrade', self.run_installer(success=False))
        self.assertIn('Cannot read the installed program', self.last_result.stderr)

    def test_failed_reinstall_keeps_the_service_and_registration(self):
        config = self.existing_config(self.version + '-1')
        before = config.read_bytes()
        registration = self.opt / 'etc/opkg/magitrickle-fork.conf'
        for old_scripts in ['', '1']:
            with self.subTest(old_scripts=old_scripts):
                (self.root / 'installed').write_text(self.version + '-1')
                (self.opt / 'bin/magitrickled').unlink(missing_ok=True)
                self.env.update(FAKE_INSTALL_FAIL='1', FAKE_OLD_SCRIPTS=old_scripts)
                self.assertNotIn('S99magitrickle stop', self.run_installer(success=False))
                self.assertIn('no longer installed', self.last_result.stderr)
                self.assertEqual(registration.read_text(), 'arch mipsel-3.4_kn 250\n')
                self.assertEqual(config.read_bytes(), before)
        del self.env['FAKE_INSTALL_FAIL']
        self.run_installer()
        self.assertEqual((self.root / 'started_with').read_bytes(), before)

    def test_missing_space_stops_before_any_changes(self):
        config = self.existing_config()
        config.write_bytes(b'#' * 600_000)
        for available, success in [(1000, False), (1300, True)]:  # Room for the config twice.
            with self.subTest(available=available):
                self.executable(self.opt / 'bin/df', '#!/bin/sh\necho Filesystem 1024-blocks Used Available Capacity Mounted on\n'
                                                     f'echo /dev/sda1 9999 1 {available} 1% /opt\n')
                self.assertEqual('opkg flag ok' in self.run_installer(success=success), success)
                self.assertEqual('Not enough free space' in self.last_result.stderr, not success)
                self.assertEqual((self.opt / 'var/backups/magitrickle').exists(), success)

    def test_config_saved_during_the_update_is_kept(self):
        for env, success in [
            ({'FAKE_EDIT_DURING_CHECK': '1'}, True),
            ({'FAKE_EDIT_DURING_SYNC': '1'}, True),
            ({'FAKE_EDIT_DURING_FLAG': '1'}, True),
            ({'FAKE_EDIT_DURING_FLAG': '1', 'FAKE_FLAG_FAIL': '1'}, False),
            ({'FAKE_EDIT_DURING_FLAG': '1', 'FAKE_INSTALL_FAIL': '1'}, False),
            ({'FAKE_EDIT_DURING_INSTALL': 'unpacking'}, True),
            ({'FAKE_EDIT_DURING_INSTALL': 'unpacking', 'FAKE_PARTIAL_INSTALL_FAIL': '1'}, False),
            ({'FAKE_EDIT_DURING_INSTALL': 'after'}, True),
        ]:
            for package in ['new', 'old', 'old, with a cached list']:
                with self.subTest(package=package, **env):
                    self.setUp()
                    config = self.existing_config(self.version + '-0' if package == 'new' else '0.8.0-1')
                    if package == 'new':
                        (self.root / 'conffile').unlink()
                        (self.opt / 'lib/opkg/info/magitrickle.list').write_text('')
                    if 'cached' in package: self.env['FAKE_CACHED_LIST'] = '1'
                    # The beginning of the old config, as after deleting the last subscription.
                    self.env.update(env, FAKE_EDITED='groups: [custom]\n')
                    self.run_installer(success=success)
                    self.assertEqual(config.read_text(), 'groups: [custom]\n')
                    self.assertFalse(config.with_name('config.yaml-opkg.backup').exists())
                    self.assertEqual((self.root / 'flag').read_text(), 'hold')

                    for name in env: del self.env[name]
                    self.run_installer()
                    self.assertEqual((self.root / 'started_with').read_text(), 'groups: [custom]\n')

    def test_rollback_to_a_package_with_its_own_config(self):
        for env, success in [
            ({}, True),
            ({'FAKE_EDIT_DURING_FLAG': '1'}, True),
            ({'FAKE_EDIT_DURING_FLAG': '1', 'FAKE_PARTIAL_INSTALL_FAIL': '1'}, False),
        ]:
            with self.subTest(**env):
                self.setUp()
                config = self.existing_config(self.version + '-1')
                expected = b'groups: [edited]\n' if env else config.read_bytes()
                self.prepare_old_release()
                self.env.update(env)
                self.run_installer('--version', self.version, success=success)
                self.assertEqual(config.read_bytes(), expected)
                self.assertEqual(list(config.parent.iterdir()), [config])

    def test_interrupted_installation_does_not_lose_the_config(self):
        for old_release, moment, cached, recovers in [
            (False, 'before unpacking', '', True), (False, 'after unpacking', '', True), (False, 'after unpacking', '1', True),
            (True, 'before unpacking', '', True), (True, 'after unpacking', '', False),
        ]:
            with self.subTest(old_release=old_release, moment=moment, cached=cached):
                self.setUp()
                self.env['FAKE_CACHED_LIST'] = cached
                config = self.existing_config()
                before = config.read_bytes()
                if old_release: self.prepare_old_release()
                self.env['FAKE_KILL_DURING_INSTALL'] = moment
                self.run_installer('--version', self.version, success=False)
                del self.env['FAKE_KILL_DURING_INSTALL']
                (self.root / 'magitrickle-update.lock').rmdir()  # A reboot clears /tmp.
                (self.root / 'calls').unlink()

                saved = config.with_name('config.yaml-opkg.backup')
                if not old_release and not cached:
                    self.assertEqual(config.read_bytes(), before)
                    saved.write_bytes(b'')  # A power loss may leave the copy empty.
                if not recovers:
                    # The default config could also be a new one of the user.
                    for _ in range(4):
                        self.assertNotIn('opkg flag', self.run_installer('--version', self.version, success=False))
                        self.assertIn('Keep the right one as config.yaml', self.last_result.stderr)
                        self.assertEqual(config.read_bytes(), TEMPLATE)
                        self.assertEqual(saved.read_bytes(), before)
                    self.assertEqual(len(list((self.opt / 'var/backups/magitrickle').glob('*.tar.gz'))), 1)
                    saved.rename(config)
                self.run_installer('--version', self.version)
                self.assertEqual((self.root / 'started_with').read_bytes(), before)
                self.assertEqual(list(config.parent.iterdir()), [config])

    def test_left_copy_of_the_config_means_an_unfinished_installation(self):
        # The old installer has no other mark for it.
        config = self.existing_config(self.version + '-1')
        before = config.read_bytes()
        saved = config.with_name('config.yaml-opkg.backup')
        for content, copy in [(None, before), (before, before), (before, b'')]:
            with self.subTest(config=content, copy=copy):
                config.unlink()
                if content is not None: config.write_bytes(content)
                saved.write_bytes(copy)
                self.assertIn('opkg --force-downgrade --force-reinstall install', self.run_installer())
                self.assertEqual((self.root / 'started_with').read_bytes(), before)
                self.assertFalse(saved.exists())
                (self.root / 'calls').unlink()
                self.assertNotIn('opkg --force-downgrade', self.run_installer())

    def test_failed_config_restoration_is_reported_and_repeated(self):
        config = self.existing_config()
        before = config.read_bytes()
        self.env.update(FAKE_PARTIAL_INSTALL_FAIL='1', FAKE_CACHED_LIST='1')
        self.executable(self.opt / 'bin/mv', f'#!/bin/sh\nif grep -q force-downgrade "{self.root}/calls"; then exit 1; fi\n'
                                             f'exec {shutil.which("mv")} "$@"\n')
        self.assertNotIn('S99magitrickle restart', self.run_installer(success=False))
        archive, = (self.opt / 'var/backups/magitrickle').glob('*.tar.gz')
        self.assertIn(f'Your settings are in {archive}', self.last_result.stderr)
        self.assertEqual((self.root / 'flag').read_text(), 'hold')
        self.assertFalse(config.exists())

        del self.env['FAKE_PARTIAL_INSTALL_FAIL']
        (self.opt / 'bin/mv').unlink()
        self.run_installer()
        self.assertEqual((self.root / 'started_with').read_bytes(), before)

    def test_missing_config_is_reported(self):
        self.existing_config().unlink()
        self.run_installer()
        self.assertIn('config.yaml is missing', self.last_result.stderr)
        self.assertEqual((self.root / 'started_with').read_bytes(), TEMPLATE)

    def test_lost_hold_is_reported(self):
        for failure in ['FAKE_FLAG_FAIL', 'FAKE_INSTALL_FAIL']:
            with self.subTest(failure=failure):
                self.setUp()
                self.existing_config()
                self.env.update({failure: '1', 'FAKE_HOLD_FAIL': '1'})
                self.run_installer(success=False)
                self.assertIn('Run: opkg flag hold magitrickle', self.last_result.stderr)

    def test_service_that_dies_after_the_restart_is_reported_every_time(self):
        self.existing_config()
        self.env['FAKE_DIE_AFTER_START'] = '1'
        for message in ['service is not running', 'although the program is intact']:
            self.run_installer(success=False)
            self.assertIn(message, self.last_result.stderr)
        del self.env['FAKE_DIE_AFTER_START']
        self.run_installer()
        (self.root / 'calls').unlink()
        self.assertNotIn('S99magitrickle restart', self.run_installer())

    def test_interrupted_restart_is_repeated_without_reinstalling(self):
        for failure in ['FAKE_KILL_BEFORE_RESTART', 'FAKE_START_FAIL']:
            with self.subTest(failure=failure):
                self.setUp()
                self.existing_config()
                self.env[failure] = '1'
                self.run_installer(success=False)
                if failure == 'FAKE_KILL_BEFORE_RESTART':  # A reboot also clears /tmp.
                    (self.root / 'magitrickle-update.lock').rmdir()

                # The previous version may still run, so the service looks healthy.
                del self.env[failure]
                (self.root / 'calls').unlink()
                calls = self.run_installer()
                self.assertEqual(calls.count('S99magitrickle restart'), 1)
                self.assertNotIn('.ipk', calls)
                (self.root / 'calls').unlink()
                self.assertNotIn('S99magitrickle restart', self.run_installer())

    def test_unknown_space_or_size_stops_before_any_changes(self):
        self.existing_config()
        for name, source in [('df', 'exit 1'), ('tar', f'case "$1" in -t*) exit 1 ;; esac\nexec {shutil.which("tar")} "$@"')]:
            with self.subTest(failing=name):
                self.executable(self.opt / 'bin' / name, f'#!/bin/sh\n{source}\n')
                self.assertNotIn('opkg flag', self.run_installer(success=False))
                self.assertIn('Nothing installed', self.last_result.stderr)
                self.assertFalse((self.opt / 'var/backups/magitrickle').exists())
                (self.opt / 'bin' / name).unlink()

    def test_cut_program_is_reinstalled_when_the_service_does_not_start(self):
        self.existing_config(self.version + '-1')
        (self.opt / 'bin/magitrickled').write_bytes(b'cut')
        self.env['FAKE_CHECK'] = '1'
        self.assertIn('opkg --force-downgrade --force-reinstall install', self.run_installer())
        self.assertEqual((self.opt / 'bin/magitrickled').read_bytes(), FAKE.encode())

    def test_intact_program_is_not_reinstalled_when_the_service_does_not_start(self):
        self.existing_config(self.version + '-1')
        (self.opt / 'bin/magitrickled').write_bytes(FAKE.encode())
        self.env.update(FAKE_CHECK='1', FAKE_START_FAIL='1')
        self.assertNotIn('opkg --force-downgrade', self.run_installer(success=False))
        self.assertIn('program is intact', self.last_result.stderr)
        self.assertFalse((self.opt / 'var/backups/magitrickle').exists())

    def test_half_installed_current_version_is_reinstalled(self):
        self.existing_config(self.version + '-1')
        self.env['FAKE_STATUS'] = 'install hold installed'
        self.assertNotIn('opkg --force-downgrade', self.run_installer())
        self.env['FAKE_STATUS'] = 'install user unpacked'
        self.assertIn('opkg --force-downgrade --force-reinstall install', self.run_installer())

    def test_hangup_or_ctrl_c_during_install_does_not_leave_the_service_stopped(self):
        before = self.existing_config().read_bytes()
        for sent in [signal.SIGHUP, signal.SIGINT]:
            with self.subTest(signal=sent.name):
                (self.root / 'installed').write_text('0.8.0-1')
                (self.root / 'started_with').unlink(missing_ok=True)
                (self.opt / 'var/lib/magitrickle/config.yaml').write_bytes(before)
                self.env['FAKE_SIGNAL_DURING_INSTALL'] = str(int(sent))
                self.run_installer()
                self.assertEqual((self.root / 'started_with').read_bytes(), before)
                self.assertEqual((self.root / 'flag').read_text(), 'hold')
                self.assertFalse(list(self.root.glob('magitrickle-update.*')))

    def test_ctrl_c_while_the_hold_is_lifted_does_not_lose_it(self):
        before = self.existing_config().read_bytes()
        # Before opkg finished, then right after it.
        for code, installs in [('130', False), ('0', True)]:
            with self.subTest(code=code):
                self.env['FAKE_CTRL_C_DURING_FLAG'] = code
                calls = self.run_installer(success=installs)
                self.assertEqual('opkg --force-downgrade' in calls, installs)
                self.assertEqual((self.root / 'flag').read_text(), 'hold')
                self.assertEqual((self.opt / 'var/lib/magitrickle/config.yaml').read_bytes(), before)

    def test_installed_212_without_status_description_rotates_without_reinstall(self):
        self.prepare_release('2.1.2')
        config = self.existing_config('2.1.2-1')
        before = config.read_bytes()
        old = self.seed_backups()
        calls = self.run_installer()
        self.assertNotIn('opkg update', calls)
        self.assertNotIn('opkg --force-downgrade', calls)
        self.assertIn('Already up to date.', self.last_result.stdout)
        self.assertNotIn('migration is required', self.last_result.stdout)
        self.assertEqual(config.read_bytes(), before)
        self.assertEqual(set(old[0].parent.iterdir()), set(old[1:]))

    def test_status_description_fallback_when_control_file_is_missing(self):
        self.existing_config(self.version + '-1')
        (self.opt / 'lib/opkg/info/magitrickle.control').unlink()
        self.env['FAKE_STATUS_DESCRIPTION'] = 'WeirdTrickle DNS-based routing application'
        self.assertNotIn('opkg --force-downgrade', self.run_installer())
        self.assertIn('Already up to date.', self.last_result.stdout)

    def test_same_version_upstream_is_reinstalled_and_preserves_config(self):
        config = self.existing_config(self.version + '-1', description='DNS-based routing application')
        before = config.read_bytes()
        calls = self.run_installer()
        self.assertIn('opkg --force-downgrade --force-reinstall install', calls)
        self.assertEqual(config.read_bytes(), before)
        self.assertEqual((self.root / 'flag').read_text(), 'hold')
        self.assertEqual(len(list((self.opt / 'var/backups/magitrickle').glob('*.tar.gz'))), 1)

    def test_same_version_unknown_package_is_not_mistaken_for_fork(self):
        self.existing_config(self.version + '-1', description='')
        self.assertIn('opkg --force-downgrade --force-reinstall install', self.run_installer())

    def test_check_same_version_upstream_does_not_reinstall(self):
        self.existing_config(self.version + '-1', description='DNS-based routing application')
        calls = self.run_installer('--check')
        self.assertNotIn('opkg update', calls)
        self.assertNotIn('opkg --force-downgrade', calls)
        self.assertNotIn('opkg flag', calls)

    def test_corrupt_package_never_installs(self):
        self.existing_config()
        for package in self.release.glob('*.ipk'):
            package.write_bytes(b'corrupt')
        calls = self.run_installer(success=False)
        self.assertNotIn('--check-config', calls)
        self.assertIn('checksum mismatch', self.last_result.stderr)
        self.assertNotIn('opkg update', calls)
        self.assertNotIn('opkg flag', calls)

    def test_missing_checksum_never_installs(self):
        (self.release / 'SHA256SUMS').write_text('')
        self.assertNotIn('opkg update', self.run_installer(success=False))

    def test_invalid_version_never_installs(self):
        for version in ['../bad', '01.0.0', '1.0', '1.0.0\nextra', '2026.10.16.20']:
            with self.subTest(version=version):
                (self.release / 'VERSION').write_text(version)
                self.assertNotIn('opkg update', self.run_installer(success=False))

    def test_calendar_version_migrates_without_losing_config(self):
        config = self.existing_config('2026.10.16.20-1')
        before = config.read_bytes()
        self.env['FAKE_NEWER'] = '1'
        calls = self.run_installer()
        self.assertIn('opkg --force-downgrade install', calls)
        self.assertEqual((self.root / 'installed').read_text(), self.version + '-1')
        self.assertEqual(config.read_bytes(), before)

    def test_semver_downgrade_still_refused(self):
        self.existing_config('2.6.0-1')
        self.env['FAKE_NEWER'] = '1'
        self.assertNotIn('opkg update', self.run_installer(success=False))

    def test_next_patch_release_installs(self):
        self.existing_config('1.0.0-1')
        self.prepare_release('1.0.1')
        self.run_installer()
        self.assertEqual((self.root / 'installed').read_text(), '1.0.1-1')

    def test_explicit_legacy_release_remains_available(self):
        self.existing_config('1.0.0-1')
        self.prepare_release('2026.10.16.20')
        calls = self.run_installer('--version', self.version)
        self.assertNotIn('/latest/', calls)
        self.assertIn('/download/v2026.10.16.20/', calls)
        self.assertNotIn('--check-config', calls)

    def test_download_failure_never_installs(self):
        (self.release / 'SHA256SUMS').unlink()
        self.assertNotIn('opkg update', self.run_installer(success=False))

    def test_failed_install_restores_hold(self):
        config = self.existing_config()
        before = config.read_bytes()
        self.env['FAKE_INSTALL_FAIL'] = '1'
        self.run_installer(success=False)
        self.assertEqual((self.root / 'flag').read_text(), 'hold')
        self.assertEqual(config.read_bytes(), before)

    def test_automatic_downgrade_refused(self):
        self.existing_config('9999.1.1.1-1')
        self.env['FAKE_NEWER'] = '1'
        self.assertNotIn('opkg update', self.run_installer(success=False))

    def test_partial_install_failure_restores_config(self):
        config = self.existing_config()
        before = config.read_bytes()
        self.env['FAKE_PARTIAL_INSTALL_FAIL'] = '1'
        self.run_installer(success=False)
        self.assertEqual(config.read_bytes(), before)

    def test_explicit_version_allows_rollback(self):
        self.existing_config('9999.1.1.1-1')
        self.env['FAKE_NEWER'] = '1'
        calls = self.run_installer('--version', self.version)
        self.assertNotIn('/latest/', calls)
        self.assertIn('opkg --force-downgrade install', calls)


if __name__ == '__main__':
    unittest.main()
