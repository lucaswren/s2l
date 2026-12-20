"""Validate the managed layout and check the local authenticated API after upgrade."""
from installer_i18n import tr
from http.cookiejar import CookieJar
from http.client import HTTPSConnection, HTTPException
import datetime
import hashlib
import re
import json
import ipaddress
from pathlib import Path
import sys
import ssl
import time
from urllib.parse import urlsplit
from urllib.error import HTTPError
from urllib.request import Request, build_opener, ProxyHandler, HTTPRedirectHandler, HTTPCookieProcessor


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, request, fp, code, msg, headers, new_url):
        return None


class RecoveryPending(ValueError):
    pass


def valid_backup_time(value):
    if value is None:
        return True
    if not isinstance(value, str) or not re.fullmatch(
            r'\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:[.,]\d+)?(?:Z|[+-]\d\d:\d\d)', value, re.ASCII):
        return False
    try:
        # Older Python releases only accept certain fractional precisions.
        seconds = re.sub(r'[.,]\d+', '', value)
        datetime.datetime.fromisoformat(seconds.replace('Z', '+00:00'))
        return True
    except ValueError:
        return False


def unique_fields(pairs):
    result = {}
    for key, value in pairs:
        key = key.lower()
        if key in result:
            raise ValueError("duplicate backup field")
        result[key] = value
    return result


def invalid_constant(value):
    raise ValueError("invalid JSON number")


def check_missing_state(directory):
    # A first installation may have no state. Existing snapshots require
    # explicit recovery before stopping a managed installation for upgrade.
    if (directory / 'state.json').exists():
        return
    backups = directory / 'backups'
    invalid = tr("状态文件缺失，备份无法恢复。请保留原件并人工检查备份目录。")
    if backups.is_symlink():
        raise RecoveryPending(invalid)
    if not backups.exists():
        return
    empty_hash = hashlib.sha256(b'{"nodes":[],"mappings":[]}').hexdigest()
    damaged = False
    try:
        for path in backups.iterdir():
            if re.fullmatch(r'preserved-[0-9]+\.json', path.name):
                raise RecoveryPending(tr("状态文件缺失，发现独立原件，请人工核对后再升级。"))
            if not re.fullmatch(r'backup-[0-9]+-[0-9]+\.json', path.name):
                continue
            if path.is_symlink() or not path.is_file():
                damaged = True
                continue
            try:
                with path.open('rb') as f:
                    raw = f.read((8 << 20) + 1)
                backup = json.loads(raw.decode("utf-8"), object_pairs_hook=unique_fields,
                                    parse_constant=invalid_constant) if len(raw) <= 8 << 20 else None
            except (OSError, ValueError, RecursionError):
                backup = None
            if not isinstance(backup, dict):
                damaged = True
                continue
            # Mirror the Go decoder for known fields. Only a verified empty
            # snapshot can permit an unattended upgrade without state.json.
            version = backup.get("version")
            stamp = backup.get("created_at")
            if type(version) is not int or version != 1 or not valid_backup_time(stamp):
                damaged = True
                continue
            state = backup.get("state")
            if isinstance(state, dict):
                if state.get("nodes") == [] and state.get("mappings") == [] and backup.get("checksum") == empty_hash:
                    continue
                if isinstance(state.get("nodes"), list) and state["nodes"] and isinstance(state.get("mappings"), list):
                    raise RecoveryPending(tr("状态文件缺失，请保留原件并检查备份，确认有效后再恢复。"))
            damaged = True
    except OSError as error:
        raise RecoveryPending(invalid) from error
    if damaged:
        raise RecoveryPending(invalid)


def preflight(path):
    path = Path(path)
    if path.is_symlink() or path.parent.is_symlink():
        raise ValueError(tr("不支持符号链接安装目录或配置；请使用手动升级流程"))
    config = json.loads(path.read_text(encoding="utf-8"))
    if not isinstance(config, dict):
        raise ValueError(tr("配置须为 JSON 对象"))
    expected = {
        "data_dir": "/opt/s2l/data",
        "chap_secrets": "/etc/ppp/chap-secrets",
        "xl2tpd_conf": "/etc/xl2tpd/xl2tpd.conf",
        "ppp_options": "/etc/ppp/options.xl2tpd",
    }
    for key, target in expected.items():
        value = config.get(key, "./data" if key == "data_dir" else target)
        actual = Path(value)
        if not actual.is_absolute():
            actual = Path("/opt/s2l") / actual
        if str(actual.resolve()) != target:
            raise ValueError(tr("自定义文件路径不支持自动升级；请使用手动升级流程"))
    host, port = config.get("listen", "127.0.0.1:8080").rsplit(":", 1)
    host = host.strip("[]")
    if not 1 <= int(port) <= 65535:
        raise ValueError(tr("管理端口无效"))
    if host not in ("", "localhost"):
        address = ipaddress.ip_address(host)
        if not (address.is_loopback or address.is_unspecified):
            raise ValueError(tr("非本机监听部署须使用手动升级流程"))
    check_missing_state(path.parent / "data")
    return config


def locally_ready(status, expected_ids=None, auto_restore=True):
    if not isinstance(status, dict) or status.get("recovery_pending") or status.get("startup_complete") is not True:
        return False
    health, mappings, pids = status.get("upstream_health"), status.get("mappings"), status.get("singbox_pids")
    if not isinstance(health, dict) or not isinstance(mappings, list) or not isinstance(pids, dict):
        return False
    if not auto_restore:
        return True
    current = {m.get("id"): m for m in mappings if isinstance(m, dict)}
    required = expected_ids if expected_ids is not None else [m.get("id") for m in mappings if isinstance(m, dict) and m.get("status") == "running"]
    for mapping_id in required:
        m, h = current.get(mapping_id, {}), health.get(mapping_id, {})
        if m.get("status") != "running" or not isinstance(h, dict) or h.get("local_state") != "healthy" or not isinstance(pids.get(m.get("tun_name")), int) or pids.get(m.get("tun_name"), 0) <= 0:
            return False
    return True


def check_https(config, certificate, attempts=30, delay=1):
    address = urlsplit(config.get('public_url', ''))
    if address.scheme != 'https' or not address.hostname:
        raise ValueError(tr('HTTPS 管理地址无效'))
    expected = ssl.PEM_cert_to_DER_cert(Path(certificate).read_text(encoding='ascii'))
    # The certificate is self-signed for the public IP, while the probe must stay
    # on loopback. Pin its exact bytes rather than disabling identity checks.
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
    context.check_hostname = False
    context.verify_mode = ssl.CERT_NONE
    last = 'listener not ready'
    for attempt in range(attempts):
        connection = HTTPSConnection('127.0.0.1', address.port or 443, context=context, timeout=2)
        try:
            connection.connect()
            if connection.sock.getpeercert(binary_form=True) != expected:
                raise ValueError(tr('HTTPS 监听证书尚未更新'))
            connection.request('GET', '/api/auth/status', headers={'Host': address.netloc})
            response = connection.getresponse()
            body = response.read(4096)
            if response.status != 200:
                raise ValueError(tr('HTTPS 后端返回 HTTP {status}').format(status=response.status))
            status = json.loads(body)
            if not isinstance(status, dict) or not isinstance(status.get('authenticated'), bool) or not isinstance(status.get('enabled'), bool):
                raise ValueError(tr('HTTPS 后端响应无效'))
            return
        except (OSError, ValueError, HTTPException) as error:
            last = str(error)
        finally:
            connection.close()
        if attempt + 1 < attempts:
            time.sleep(delay)
    raise ValueError(tr('本机 HTTPS 验证失败: ') + last)


# Older servers ignore the readiness header. Their full status includes all health samples, sessions and mapping metadata.
MAX_STATUS_BYTES = 16 * 1024 * 1024


def check_health(config, attempts=120, delay=1, expected_ids=None):
    listen = config.get("listen", "127.0.0.1:8080")
    host, port = listen.rsplit(":", 1)
    host = host.strip("[]")
    if host in ("", "0.0.0.0", "localhost"):
        host = "127.0.0.1"
    elif host == "::":
        host = "::1"
    if ":" in host:
        host = f"[{host}]"
    base_url = f"http://{host}:{int(port)}"
    request = Request(base_url + "/api/status", headers={"X-S2L-Status": "readiness"})
    user, password = config.get("admin_user", ""), config.get("admin_pass", "")
    cookies = CookieJar()
    opener = build_opener(ProxyHandler({}), NoRedirect(), HTTPCookieProcessor(cookies))
    logged_in = not (user and password)
    oversized = False
    try:
        for attempt in range(attempts):
            try:
                if not logged_in:
                    login = Request(base_url + "/api/auth/login",
                                    data=json.dumps({"username": user, "password": password}).encode(),
                                    headers={"Content-Type": "application/json"})
                    with opener.open(login, timeout=2) as response:
                        result = json.loads(response.read(4096))
                    if not isinstance(result, dict) or result.get("authenticated") is not True or not any(
                            cookie.name == "s2l_session" for cookie in cookies):
                        raise ValueError(tr("登录验证失败"))
                    logged_in = True
                with opener.open(request, timeout=2) as response:
                    payload = response.read(MAX_STATUS_BYTES + 1)
                if len(payload) > MAX_STATUS_BYTES:
                    oversized = True
                    break
                status = json.loads(payload)
                if isinstance(status, dict) and status.get("recovery_pending"):
                    raise RecoveryPending(tr("状态文件缺失，请先检查备份并恢复配置"))
                if locally_ready(status, expected_ids, config.get("auto_restore", True) is not False):
                    return
            except HTTPError as error:
                if error.code == 401:
                    logged_in = not (user and password)
                    cookies.clear()
                error.close()
            except RecoveryPending:
                raise
            except (OSError, ValueError):
                pass
            if attempt + 1 < attempts:
                time.sleep(delay)
    finally:
        if user and password and any(cookie.name == "s2l_session" for cookie in cookies):
            try:
                logout = Request(base_url + "/api/auth/logout", data=b"{}",
                                 headers={"Content-Type": "application/json"})
                with opener.open(logout, timeout=2):
                    pass
            except HTTPError as error:
                error.close()
            except OSError:
                pass

    if oversized:
        raise ValueError(tr("本机状态响应超过大小限制"))
    raise ValueError(tr("新服务的本机 API 验证失败；请检查服务日志"))


if __name__ == "__main__":
    try:
        # HTTPS setup also supports existing installations with custom data paths.
        config = json.loads(Path(sys.argv[2]).read_text(encoding='utf-8')) if sys.argv[1] in ('https', 'ready') else preflight(sys.argv[2])
        if sys.argv[1] in ("health", "ready"):
            expected = None
            if len(sys.argv) > 3:
                state_path = Path(sys.argv[3])
                old_state = json.loads(state_path.read_text(encoding="utf-8")) if state_path.exists() else {"mappings": []}
                expected = [m["id"] for m in old_state["mappings"] if m.get("status") == "running"]
            check_health(config, expected_ids=expected)
        elif sys.argv[1] == "https":
            check_https(config, sys.argv[3])
        elif sys.argv[1] != "preflight":
            raise ValueError(tr("未知验证模式"))
    except RecoveryPending as error:
        print(error, file=sys.stderr)
        sys.exit(1)
    except (OSError, ValueError, TypeError, IndexError):
        # Never expose the config, URL credentials or authentication headers.
        print(tr("[ERROR] 安装路径/配置验证或本机 API 检查失败；自定义部署请使用手动升级流程。"), file=sys.stderr)
        sys.exit(1)
