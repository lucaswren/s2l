#!/usr/bin/env python3
"""Check Git index blobs only. Never print node values or credential contents."""
import fnmatch
import hashlib
import json
import os
from pathlib import PurePosixPath
import re
import subprocess
import sys


PRIVATE_NAMES = (
    'config.json', 'config.local*.json', 'state.json*', 'backup-*.json',
    'chap-secrets', 'ipsec.secrets', '.env', '.env.*', '*.pem', '*.key',
    '*.zip', '*.tgz', '*.tar.gz', '*.pcap*', '*.log', 'nodes*.json', 'mappings*.json',
    'nodes*.txt', 'nodes*.csv', 'mappings*.txt', 'mappings*.csv',
    'health-history.json', 'operations.json', 'operations.json.audit', 'operations.json.audit.required', 'preserved-*.json', 'sing-box.json',
)
PRIVATE_DIRS = {'data', 'tmp', 'bin', 'backups', 'exports', '.test-tmp'}
HOST = rb'(?:\[[0-9A-Za-z:.%_-]+\]|[\w.\x80-\xff-]+)'
# Match the decimal value accepted by the importer, including leading zeros.
PORT = rb'\+?0*(?:[1-9]\d{0,3}|[1-5]\d{4}|6[0-4]\d{3}|65[0-4]\d{2}|655[0-2]\d|6553[0-5])(?!\d)'
ENDPOINT = HOST + rb':' + PORT
PORT_VALUE = re.compile(PORT)
TABLE_ID = re.compile(rb'\+?0*(?:[1-9]\d?|1\d\d|2[0-4]\d|25[0-2])')
PROXY_URI = re.compile(rb'(?i)socks(?:5h?)?://(?:[^\s/"<>]*@)?' + ENDPOINT)
NODE_ROW = re.compile(
    rb'(?:' + ENDPOINT + rb'(?:@[^:]*:|:[^:]*:|$)'
    + rb'|[^:]*:.*@' + ENDPOINT + rb'$)')
ADDRESS = re.compile(ENDPOINT)
HOSTNAME = re.compile(HOST)


def trim_field(raw):
    if raw.isascii():
        return raw.strip()
    return raw.decode("utf-8", "surrogateescape").strip().encode("utf-8", "surrogateescape")


def node_line(line):
    if not line.isascii():
        line = line.decode("utf-8", "surrogateescape").strip().encode("utf-8", "surrogateescape")
    line = line.removeprefix(b'\xef\xbb\xbf').strip()
    # Mapping usernames and passwords may contain a literal space and '#'.
    for sep in (b',', b'|', b'\t'):
        if sep not in line:
            continue
        fields = [trim_field(part) for part in line.split(sep, 6)]
        # Mapping imports use table,node,user,password or include TUN and subnet.
        if len(fields) in (4, 6) and TABLE_ID.fullmatch(fields[0]) and all(fields[1:]):
            if (len(fields) == 4 or b'/' in fields[3]) and all(part.decode("utf-8", "surrogateescape").isprintable() for part in fields):
                return True
    line = line.partition(b' #')[0].strip()
    if NODE_ROW.match(line):
        return True
    for sep in (b',', b'|', b'\t'):
        if sep not in line:
            continue
        fields = [trim_field(part) for part in line.split(sep, 6)]
        named = ADDRESS.fullmatch(fields[1]) and not (b'{' in fields[0] and b':' in fields[0])
        if len(fields) <= 4 and (named or ADDRESS.fullmatch(fields[0])):
            return True
        if len(fields) == 4 and HOSTNAME.fullmatch(fields[0]) and PORT_VALUE.fullmatch(fields[1]):
            return True
    return False


KEY = re.compile(rb'-----BEGIN (?:[A-Z0-9 ]+ )?PRIVATE KEY-----')


def sensitive_json(value):
    if isinstance(value, list):
        return any(sensitive_json(v) for v in value)
    if not isinstance(value, dict):
        return False
    # Go's JSON decoder accepts case-insensitive field names.
    value = {key.casefold(): item for key, item in value.items()}
    addr = value.get('addr')
    if isinstance(addr, str) and ADDRESS.fullmatch(addr.strip().encode('utf-8', 'replace')):
        return True
    if value.get('egress') == 'wan' and value.get('wan_interface'):
        return True
    text = value.get('text')
    if isinstance(text, str):
        for row in text.splitlines():
            raw = row.encode('utf-8', 'replace')
            # A lone clock time in generic text has no explicit node context.
            if re.fullmatch(rb'(?:[01]?\d|2[0-3]):[0-5]\d', raw.strip()):
                continue
            if PROXY_URI.search(raw) or node_line(raw):
                return True
    if {'nodes', 'mappings'} <= value.keys() or 'l2tp_pass' in value:
        return True
    if 'addr' in value and any(k in value for k in ('username', 'password', 'egress')):
        return True
    if any(value.get(k) for k in ('admin_pass', 'ipsec_psk', 'webhook')):
        return True
    if isinstance(value.get('settings'), dict) and any(
            key.casefold() == 'token' and item for key, item in value['settings'].items()):
        return True
    if value.get('token') and ('enabled' in value or 'webhook' in value):
        return True
    if {'checkpoint', 'events'} <= value.keys():
        return True
    return any(sensitive_json(v) for v in value.values())


def json_sensitive(raw):
    # Inspect each occurrence before the JSON decoder can overwrite it.
    found = False

    def inspect(pairs):
        nonlocal found
        obj = {}
        for key, value in pairs:
            key = key.casefold()
            if key in obj and sensitive_json(obj):
                found = True
            obj[key] = value
        if sensitive_json(obj):
            found = True
        return obj

    try:
        json.loads(raw, object_pairs_hook=inspect)
    except (ValueError, UnicodeError, RecursionError):
        pass
    return found


def blocked(name, content):
    path = PurePosixPath(name.lower())
    if PRIVATE_DIRS.intersection(path.parts[:-1]):
        return True
    if path.name != '.env.example' and any(fnmatch.fnmatchcase(path.name, pat) for pat in PRIVATE_NAMES):
        return True
    if KEY.search(content):
        return True
    content = content.removeprefix(b'\xef\xbb\xbf')
    if content.lstrip().startswith((b'{', b'[')) and json_sensitive(content):
        return True
    # JSON Lines may have a human-readable header or a BOM per exported row.
    for row in content.splitlines():
        row = row.lstrip().removeprefix(b'\xef\xbb\xbf').lstrip()
        if row.startswith((b'{', b'[')) and json_sensitive(row):
            return True
    matches = (row.strip() for row in content.splitlines()
               if PROXY_URI.search(row) or node_line(row))
    if name not in FIXTURE_DIGESTS:
        return any(matches)
    matches = list(matches)
    if not matches:
        return False
    # Pin only the reviewed synthetic lines, never whole files or directories.
    expected = FIXTURE_DIGESTS.get(name)
    return expected is None or hashlib.sha256(b'\n'.join(matches)).hexdigest() != expected


FIXTURE_DIGESTS = {
    'internal/api/import_test.go': '44d4d841f577c23ec3d15515c4fe7e4c69a09d65a4c7386dd36b2f3939cca0ab',
    'script/tests/test_private_files.py': '07b86e2f6e4fbfc1998d9361c09e89b1d2526b4a369e17923ebf5122e771aa42',
}


def git(*args):
    return subprocess.check_output(['git', *args])


def main():
    if sys.argv[1:] == ['--all']:
        names = git('ls-files', '-z')
    elif not sys.argv[1:]:
        names = git('diff', '--cached', '--name-only', '--diff-filter=ACMRT', '-z')
    else:
        raise SystemExit('usage: check_private_files.py [--all]')
    failures = 0
    for raw in names.split(b'\0'):
        if not raw:
            continue
        name = os.fsdecode(raw)
        if blocked(name, git('cat-file', 'blob', ':' + name)):
            print('Possible private gateway data in index:', repr(name), file=sys.stderr)
            failures += 1
    if failures:
        print('Remove private files from the index before committing.', file=sys.stderr)
    return int(bool(failures))


if __name__ == '__main__':
    sys.exit(main())
