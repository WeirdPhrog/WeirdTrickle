"""Build packages from fake binaries with the real Makefile."""
import io
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest


PROJECT = Path(__file__).resolve().parents[1]


@unittest.skipUnless(shutil.which('make'), 'requires make')
class PackageTests(unittest.TestCase):
    def build(self, platform, target):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        root = Path(temp.name)
        for name in ['Makefile', 'VERSION', 'install.sh']:
            shutil.copy(PROJECT / name, root)
        shutil.copytree(PROJECT / 'files', root / 'files')
        program = root / f'.build/{platform}_{target}/compile/magitrickled'
        program.parent.mkdir(parents=True)
        program.write_bytes(os.urandom(300_000))
        page = root / 'src/frontend/dist/index.html'
        page.parent.mkdir(parents=True)
        page.write_bytes(b'page')
        # Everything after the build itself, which "-o" skips.
        result = subprocess.run(['make', '-o', 'build', 'package_ipk', f'PLATFORM={platform}', f'TARGET={target}'],
                                cwd=root, text=True, capture_output=True, timeout=60)
        self.assertEqual(result.returncode, 0, result.stdout + result.stderr)
        package, = (root / '.build').glob('*.ipk')
        with tarfile.open(package) as archive:
            return [tarfile.open(fileobj=io.BytesIO(archive.extractfile(f'./{name}.tar.gz').read()))
                    for name in ['control', 'data']]

    def test_size_and_file_order(self):
        for platform, target in [('entware', 'mipsel-3.4_kn'), ('entware', 'armv7-3.2'), ('openwrt', 'aarch64_generic')]:
            with self.subTest(platform=platform, target=target):
                control, data = self.build(platform, target)
                fields = dict(line.split(': ', 1) for line in control.extractfile('./control').read().decode().splitlines())
                size = sum(member.size for member in data)
                self.assertGreaterEqual(int(fields['Installed-Size']), size)
                self.assertLess(int(fields['Installed-Size']), size + 200_000)

                names = data.getnames()
                self.assertEqual(len(names), len(set(names)))
                self.assertIn('/usr/share/magitrickle/skins/default/index.html', ''.join(names))
                self.assertEqual(Path(names[-1]).name, 'magitrickled')
                # On Entware, opkg must not know about the user's config.yaml.
                configs = [name for name in names if name.endswith('/config.yaml')]
                self.assertEqual(configs, ['./opt/usr/share/magitrickle/config.yaml'] if platform == 'entware'
                                 else ['./etc/magitrickle/state/config.yaml'])
                self.assertEqual('./conffiles' in control.getnames(), platform == 'openwrt')
                seen = set()
                for member in data:
                    self.assertTrue(member.name == '.' or str(Path(member.name).parent) in seen, member.name)
                    seen.add(str(Path(member.name)))

    def test_entware_scripts(self):
        control, data = self.build('entware', 'mipsel-3.4')
        size = data.getmember('./opt/usr/share/magitrickle/config.yaml').size
        self.assertIn(f'= {size} ]', control.extractfile('./postinst').read().decode())
        for name in ['preinst', 'prerm', 'postinst', 'postrm']:
            self.assertEqual(control.getmember(f'./{name}').mode & 0o111, 0o111, name)


if __name__ == '__main__':
    unittest.main()
