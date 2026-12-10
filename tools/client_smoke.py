#!/usr/bin/env python3
"""客户端准入冒烟：注册 → 账号登录 → 登录态校验。

不需要真机、不需要 Android：用 cryptography 生成 P-256 密钥并手工做
「7 段签名串 + SHA256 + DER 签名」，把服务端的两层闸门完整走一遍。

用法：
    python3 tools/client_smoke.py --base http://127.0.0.1:18091 \
                                 --app-base http://127.0.0.1:18092 \
                                 --admin admin --password TestPass123 \
                                 [--other OtherPass123] [--require-login 0|1]

两层闸门：
  ① 设备签名（ECDSA P-256）—— 证明「这台手机是被授权的客户端」
  ② 账号登录（JWT）        —— 证明「现在操作的人是谁」
"""

import argparse
import base64
import hashlib
import json
import sys
import time
import urllib.error
import urllib.request
import uuid

from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec, utils

PASS, FAIL = [], []


def check(name, ok, detail=""):
    (PASS if ok else FAIL).append((name, detail))
    print(("  ✓ " if ok else "  ✗ ") + name + (("   [" + detail + "]") if detail else ""))


def http(base, method, path, body=None, headers=None, timeout=10):
    """返回 (status, json_or_text, headers)。body 用紧凑 JSON，与签名字节一致。"""
    data = None
    if body is not None:
        data = json.dumps(body, separators=(",", ":")).encode()
    req = urllib.request.Request(base + path, data=data, method=method.upper())
    req.add_header("Content-Type", "application/json")
    for k, v in (headers or {}).items():
        req.add_header(k, v)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as r:
            raw = r.read()
            return r.status, _parse(raw), dict(r.headers)
    except urllib.error.HTTPError as e:
        raw = e.read()
        return e.code, _parse(raw), dict(e.headers or {})


def _parse(raw):
    try:
        return json.loads(raw.decode() or "{}")
    except Exception:
        return raw.decode(errors="replace")


class Client:
    """一台模拟安卓设备：私钥在「Keystore」里，只上传公钥。"""

    def __init__(self, base):
        self.base = base
        self.key = ec.generate_private_key(ec.SECP256R1())
        self.public_pem = self.key.public_key().public_bytes(
            serialization.Encoding.PEM,
            serialization.PublicFormat.SubjectPublicKeyInfo,
        ).decode()
        self.device_id = None
        self.token = None

    def _sign_headers(self, method, path, body):
        ts = str(int(time.time() * 1000))
        nonce = uuid.uuid4().hex
        body_sha = hashlib.sha256(body if body is not None else b"").hexdigest()
        sts = "\n".join([method.upper(), path, "", body_sha, ts, nonce, self.device_id])
        digest = hashlib.sha256(sts.encode()).digest()
        # ⚠️ 必须 Prehashed：服务端做的是 sha256(签名串) → VerifyASN1(digest)。
        # 直接用 ECDSA(SHA256) 会再哈希一次，变成 sha256(sha256(串))，
        # 表现为「格式都对、就是 BAD_SIGNATURE」，极容易误判成服务端 bug。
        sig = self.key.sign(digest, ec.ECDSA(utils.Prehashed(hashes.SHA256())))
        return {
            "X-Device-Id": self.device_id,
            "X-Timestamp": ts,
            "X-Nonce": nonce,
            "X-Signature": base64.b64encode(sig).decode(),
        }

    def call(self, method, path, body=None, with_token=False, extra_headers=None):
        data = None
        if body is not None:
            data = json.dumps(body, separators=(",", ":")).encode()
        headers = self._sign_headers(method, path, data)
        if with_token and self.token:
            headers["Authorization"] = "Bearer " + self.token
        headers.update(extra_headers or {})
        req = urllib.request.Request(self.base + path, data=data, method=method.upper())
        req.add_header("Content-Type", "application/json")
        for k, v in headers.items():
            req.add_header(k, v)
        try:
            with urllib.request.urlopen(req, timeout=10) as r:
                return r.status, _parse(r.read()), dict(r.headers)
        except urllib.error.HTTPError as e:
            return e.code, _parse(e.read()), dict(e.headers or {})


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--base", required=True, help="管理端口，如 http://127.0.0.1:18091")
    ap.add_argument("--app-base", required=True, help="App 专用端口，如 http://127.0.0.1:18092")
    ap.add_argument("--admin", default="admin")
    ap.add_argument("--password", required=True)
    ap.add_argument("--other", default="", help="第二个账号密码，用于验证设备归属校验")
    ap.add_argument("--require-login", default="0", choices=["0", "1"],
                    help="服务端 RequireLogin 的期望值，决定断言哪一组行为")
    a = ap.parse_args()
    require_login = a.require_login == "1"

    print("\n[1] 管理台登录，拿 JWT")
    st, js, _ = http(a.base, "POST", "/api/login", {"username": a.admin, "password": a.password})
    check("管理台 /api/login 200", st == 200, f"status={st}")
    admin_token = (js or {}).get("token")
    check("拿到管理 JWT", bool(admin_token))
    if not admin_token:
        summary()
        return 1
    ah = {"Authorization": "Bearer " + admin_token}

    print("\n[2] 生成一次性注册码（管理端接口，8080/8081 上应为 404）")
    st, js, _ = http(a.app_base, "GET", "/api/clients/register-codes", headers=ah)
    check("App 端口上 /api/* 隔离（404）", st == 404, f"status={st}")

    st, js, _ = http(a.base, "POST", "/api/clients/register-codes",
                     {"note": "smoke"}, headers=ah)
    # 返回体是 {"code": {"code": "rc_..", ...}, "expiresAt": ...} —— 外层 code 是对象，
    # 不是字符串（管理端沿用这个结构，客户端侧别按扁平结构解析）。
    code = ((js or {}).get("code") or {}).get("code") if isinstance(js, dict) else None
    check("生成注册码", st == 201 and bool(code), f"status={st} code={code}")

    print("\n[3] 设备注册（免签名入口）→ 走 App 端口")
    c = Client(a.app_base)
    fp = hashlib.sha256(b"uart-sms-v1|SMOKE|com.uartsms.app|deadbeef").hexdigest()
    st, js, _ = http(a.app_base, "POST", "/client/v1/register", {
        "code": code, "fingerprint": fp, "model": "SmokeTest", "osVersion": "15",
        "appVersion": "1.0.0-smoke", "publicKey": c.public_pem,
    })
    data = (js or {}).get("data") or {}
    c.device_id = data.get("deviceId")
    check("注册成功并拿到 deviceId", st == 200 and bool(c.device_id), f"status={st} id={c.device_id}")
    check("注册返回归属账号", data.get("username") == a.admin, f"username={data.get('username')}")
    if not c.device_id:
        summary()
        return 1

    print("\n[4] 账号登录（第一层设备签名 + 账号密码）")
    st, js, _ = c.call("POST", "/client/v1/login", {"username": a.admin, "password": a.password})
    c.token = ((js or {}).get("data") or {}).get("token")
    check("登录 200 且返回 token", st == 200 and bool(c.token), f"status={st}")
    check("登录返回 username", ((js or {}).get("data") or {}).get("username") == a.admin)
    check("登录返回 expiresAt", bool(((js or {}).get("data") or {}).get("expiresAt")))

    print("\n[5] 密码错误 / 账号-设备归属校验")
    st, js, _ = c.call("POST", "/client/v1/login", {"username": a.admin, "password": "wrong-pass-xyz"})
    check("错密码 → 401 INVALID_CREDENTIALS",
          st == 401 and (js or {}).get("code") == "INVALID_CREDENTIALS", f"status={st} code={(js or {}).get('code')}")

    if a.other:
        st, js, _ = c.call("POST", "/client/v1/login", {"username": "someoneelse", "password": a.other})
        check("归属不符 → 403 DEVICE_OWNER_MISMATCH",
              st == 403 and (js or {}).get("code") == "DEVICE_OWNER_MISMATCH",
              f"status={st} code={(js or {}).get('code')}")

    print("\n[6] 无签名直连登录（模拟公网裸爆破）")
    st, js, _ = http(a.app_base, "POST", "/client/v1/login", {"username": a.admin, "password": a.password})
    check("无签名 → 401 MISSING_AUTH",
          st == 401 and (js or {}).get("code") == "MISSING_AUTH", f"status={st}")

    print("\n[7] 业务接口的登录态行为（RequireLogin=%s）" % a.require_login)
    st, js, _ = c.call("GET", "/client/v1/me")
    if require_login:
        check("不带 token → 401 MISSING_TOKEN",
              st == 401 and (js or {}).get("code") == "MISSING_TOKEN", f"status={st} code={(js or {}).get('code')}")
        st, js, _ = c.call("GET", "/client/v1/me", with_token=True)
        check("带 token → 200", st == 200, f"status={st}")
        st, js, _ = c.call("GET", "/client/v1/me", extra_headers={"Authorization": "Bearer bad.token.here"})
        check("坏 token → 401 TOKEN_INVALID",
              st == 401 and (js or {}).get("code") == "TOKEN_INVALID", f"status={st} code={(js or {}).get('code')}")
    else:
        check("不带 token → 200（兼容旧 App）", st == 200, f"status={st}")
        st, js, _ = c.call("GET", "/client/v1/me", with_token=True)
        check("带 token → 200", st == 200, f"status={st}")
        st, js, _ = c.call("GET", "/client/v1/me", extra_headers={"Authorization": "Bearer bad.token.here"})
        check("坏 token 即使不强制也 401（不静默放行）",
              st == 401 and (js or {}).get("code") == "TOKEN_INVALID", f"status={st} code={(js or {}).get('code')}")

    print("\n[8] 签发 token 可用于业务接口")
    st, js, _ = c.call("GET", "/client/v1/devices", with_token=True)
    check("带 token 拉设备列表 200", st == 200, f"status={st}")

    return summary()


def summary():
    print("\n" + "-" * 56)
    print(f"通过 {len(PASS)} / 失败 {len(FAIL)}")
    for name, detail in FAIL:
        print("  ✗ " + name + ("   [" + detail + "]"))
    print("-" * 56)
    return 0 if not FAIL else 1


if __name__ == "__main__":
    sys.exit(main())
