import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

from script.check_private_files import blocked


class CheckPrivateFiles(unittest.TestCase):
    def test_custom_exports_and_credentials(self):
        for name, data in [
            ('tmp/photo.png', b''), ('custom/BACKUP-12-2.json', b''),
            ('notes.txt', b'socks5://example:fixture@127.0.0.1:1080'),
            ('x.csv', b'127.0.0.1:1080:example:fixture'),
            ('renamed', b'{"state":{"nodes":[],"mappings":[]}}'),
            ('renamed.txt', b'[{"addr":"localhost:1080","password":"fixture"}]'),
            ('changed.json', b'{"admin_pass":"fixture"}'),
        ]:
            self.assertTrue(blocked(name, data), name)
        self.assertFalse(blocked('config.example.json', b'{"admin_pass":""}'))

    def test_import_formats_even_in_docs_and_test_folders(self):
        for row in (b'socks://u:fixture@127.0.0.1:1080', b'u:p@ss@127.0.0.1:1080',
                    b'127.0.0.1:1080@u:fixture', b'[2001:db8::1]:1080@u:fixture',
                    b'line,127.0.0.1:1080,u,fixture', b'line|127.0.0.1:1080|u|fixture',
                    b'line\t[::1]:1080\tu\tfixture', b'proxy.invalid, 1080, u, fixture',
                    b'proxy.invalid:1080,u,fixture', b'proxy.invalid:1080:u:p@ss:word',
                    b'proxy.invalid:1080', b'\xef\xbb\xbfline(1),proxy.invalid:1080,u,fixture'):
            for path in ('notes.md', 'tests/notes', 'custom_test.go'):
                self.assertTrue(blocked(path, b'header\r\n  ' + row + b' # note\r\n'), path)
        self.assertFalse(blocked('notes.md', b'host:port:user:pass\nsee localhost:1234'))

    def test_mapping_rows_and_renamed_config(self):
        for row in (b'socks5://proxy.invalid:1080', b'101,n,u,fixture',
                    b'101|n|tun101|10.0.101.0/24|u|fixture', b'101\tn\tu\tfixture',
                    b'\xef\xbb\xbf{"admin_pass":"fixture"}',
                    b'{"settings":{"webhook":"https://notify.invalid/","token":"fixture"}}',
                    b'{"settings":{"token":"fixture"}}',
                    b'{"settings":{"enabled":true,"token":"fixture"}}',
                    b'{"checkpoint":"synthetic","events":[]}'):
            for name in ('renamed', 'internal/api/import_test.go', 'script/tests/test_private_files.py'):
                self.assertTrue(blocked(name, row))
        self.assertTrue(blocked('operations.json.audit', b''))
        self.assertFalse(blocked('report.csv', b'101,n,safe'))
        self.assertFalse(blocked('notes.txt', b'101|n|\x00\x03|binary'))

    def test_import_and_config_decoder_parity(self):
        for content in (b'{"ADMIN_PASS":"fixture"}', b'{"Ipsec_Psk":"fixture"}',
                        b'{"addr":"proxy.invalid:1080"}', b'{"nodes":[{"ADDR":"[::1]:001080"}]}',
                        b'{"Text":"proxy.invalid:1080:u:fixture"}',
                        b'{"text":"header\\n252,n,user,fixture"}',
                        b'proxy.invalid:001080:u:fixture', b'proxy.invalid:00065535',
                        b'001,n,u,fixture', b'252,n,u,fixture'):
            self.assertTrue(blocked('renamed', content))
        for content in (b'2026,January,February,March', b'253,n,u,fixture',
                        b'0,n,u,fixture', b'proxy.invalid:65536', b'proxy.invalid:0'):
            self.assertFalse(blocked('report.csv', content))

    def test_json_lines_mapping_labels_and_times(self):
        for raw in (b'101,n,team #1,fixture', b'101|n|tun1|10.0.1.0/24|team #1|fixture',
                    b'{"comment":"hello"}\n{"addr":"proxy.invalid:1080"}',
                    b'{"text":"101,n,team #1,fixture"}', b'{"addr":"12:30"}'):
            self.assertTrue(blocked("renamed", raw))
        self.assertFalse(blocked("notes", b'{"text":"12:30"}'))
        self.assertTrue(blocked("operations.json.audit.required", b""))
        self.assertTrue(blocked("preserved-1.json", b""))
        self.assertTrue(blocked("renamed", b'{"SETTINGS":{"TOKEN":"fixture"}}'))

    def test_unicode_fields_headers_and_duplicate_keys(self):
        for data in ['101\u3000,n,team,fixture', '# export\n{"addr":"test.invalid:1080"}',
                     '{"admin_pass":"fixture","ADMIN_PASS":""}',
                     '{"admin_pass":"fixture","admin_pass":""}',
                     '{"title":"list"}\n\ufeff{"addr":"test.invalid:1080"}']:
            self.assertTrue(blocked("renamed", data.encode("utf-8")))
        self.assertFalse(blocked("notes", b'# header\n{"text":"12:30"}'))

    def test_reads_only_the_staged_version_and_never_prints_secrets(self):
        checker = Path(__file__).resolve().parents[1] / 'check_private_files.py'
        env = {k: v for k, v in os.environ.items() if not k.startswith('GIT_')}
        with tempfile.TemporaryDirectory() as directory:
            def run(*args):
                return subprocess.run(args, cwd=directory, env=env, capture_output=True)
            self.assertEqual(run('git', 'init', '-q').returncode, 0)
            file = Path(directory) / 'renamed file'
            file.write_text('{"admin_pass":"synthetic-secret"}')
            self.assertEqual(run('git', 'add', file.name).returncode, 0)
            file.write_text('safe')
            result = run(sys.executable, checker)
            self.assertEqual(result.returncode, 1)
            self.assertNotIn(b'synthetic-secret', result.stdout + result.stderr)
            self.assertEqual(run('git', 'add', file.name).returncode, 0)
            file.write_text('{"admin_pass":"synthetic-secret"}')
            self.assertEqual(run(sys.executable, checker).returncode, 0)
