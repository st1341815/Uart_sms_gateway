#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""在部署机本地把 8081 从明文切成 mTLS（幂等）。

做三件事，每件都可重复执行：
  1. 备份 config.yaml / docker-compose.yml（带时间戳，已备份过就跳过）
  2. config.yaml 的 App.OpenAPI 下补 TLS 三项（已有就不动）
  3. docker-compose.yml 里补 ./certs:/app/certs:ro 挂载（已有就不动）

用法（在部署目录执行）：
    python3 enable_mtls.py [--dir /home/unit3/sms-multi] [--dry-run] [--disable]

--disable 反向操作：把 TLS 三项写成空串（服务端回到 HTTP），不动证书文件。
"""
import argparse
import os
import re
import shutil
import sys
import time

TLS_BLOCK = """    # 2026-12-10 启用 mTLS：证书由 ./certs 提供（compose 里 bind mount 到 /app/certs:ro）
    # 三项任一为空 = 该能力关闭；ClientCAFile 留空则退化成普通 HTTPS（不再要求客户端证书）
    TLS:
      CertFile: "./certs/server.crt"
      KeyFile: "./certs/server.key"
      ClientCAFile: "./certs/ca.pem"
"""

TLS_BLOCK_OFF = """    TLS:
      CertFile: ""
      KeyFile: ""
      ClientCAFile: ""
"""

VOLUME_LINE = "      # mTLS 证书（2026-12-10，只读挂载）\n      - ./certs:/app/certs:ro\n"


def backup(path, stamp):
    bak = f"{path}.bak-pre-mtls-{stamp}"
    if not os.path.exists(bak):
        shutil.copy2(path, bak)
        print(f"  备份 -> {os.path.basename(bak)}")
    return bak


def patch_config(text, disable=False):
    """在 App.OpenAPI 段内注入/改写 TLS。返回 (new_text, changed, note)"""
    lines = text.splitlines(keepends=True)
    out = []
    i = 0
    inside_openapi = False
    openapi_indent = None
    inserted = False
    replaced_range = None

    while i < len(lines):
        line = lines[i]
        stripped = line.strip()
        indent = len(line) - len(line.lstrip())

        # 进入 / 离开 App.OpenAPI
        if re.match(r"^(\s*)OpenAPI:\s*$", line):
            inside_openapi = True
            openapi_indent = indent
        elif inside_openapi and stripped and indent <= openapi_indent and not stripped.startswith("#"):
            inside_openapi = False

        if inside_openapi and re.match(r"^\s*TLS:\s*$", line):
            # 已有 TLS 段：吃掉它下面更深的行，整块替换
            j = i + 1
            while j < len(lines):
                nxt = lines[j]
                if nxt.strip() and (len(nxt) - len(nxt.lstrip())) <= indent and not nxt.strip().startswith("#"):
                    break
                j += 1
            replaced_range = (i, j)
            block = TLS_BLOCK_OFF if disable else TLS_BLOCK
            out.append(block)
            i = j
            inserted = True
            continue

        out.append(line)
        i += 1

    if inserted:
        new = "".join(out)
        return new, True, "已有 TLS 段，已改写"

    if disable:
        return text, False, "没有 TLS 段，已经是关闭状态"

    # 没有 TLS 段：插到 OpenAPI 段最后一个非空配置行之后
    lines = text.splitlines(keepends=True)
    out = []
    inside = False
    base_indent = None
    last_content_idx = None

    for idx, line in enumerate(lines):
        if re.match(r"^(\s*)OpenAPI:\s*$", line):
            inside = True
            base_indent = len(line) - len(line.lstrip())
            last_content_idx = idx
        elif inside:
            if line.strip() and not line.strip().startswith("#"):
                ind = len(line) - len(line.lstrip())
                if ind <= base_indent:
                    inside = False
                else:
                    last_content_idx = idx
        out.append(line)

    if last_content_idx is None:
        return text, False, "找不到 App.OpenAPI 段，跳过（请手工确认）"

    out.insert(last_content_idx + 1, TLS_BLOCK)
    return "".join(out), True, f"在 OpenAPI 段第 {last_content_idx + 1} 行后插入 TLS"


def patch_compose(text):
    """确保 volumes 里有 ./certs:/app/certs:ro"""
    if re.search(r"^\s*-\s*\./certs:/app/certs:ro\s*$", text, re.M):
        return text, False, "已挂载 certs"
    m = re.search(r"^(\s*)-\s*\./config\.yaml:/app/config\.yaml\s*$", text, re.M)
    if not m:
        return text, False, "找不到 config.yaml 挂载行，跳过（请手工确认）"
    pos = m.end()
    if not text[pos:pos + 1] == "\n":
        pos += 1
    else:
        pos += 1
    return text[:pos] + VOLUME_LINE + text[pos:], True, "已插入 certs 挂载"


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--dir", default=".")
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--disable", action="store_true", help="改回明文 HTTP")
    args = ap.parse_args()

    root = os.path.abspath(args.dir)
    cfg = os.path.join(root, "config.yaml")
    cmp_ = None
    for name in ("docker-compose.yml", "docker-compose.yaml", "compose.yaml", "compose.yml"):
        p = os.path.join(root, name)
        if os.path.exists(p):
            cmp_ = p
            break
    if not os.path.exists(cfg) or not cmp_:
        print(f"错误：{root} 下缺 config.yaml 或 compose 文件", file=sys.stderr)
        return 2

    stamp = time.strftime("%Y%m%d-%H%M%S")
    print(f"部署目录: {root}")

    cfg_text = open(cfg, encoding="utf-8").read()
    new_cfg, cfg_changed, cfg_note = patch_config(cfg_text, disable=args.disable)
    print(f"  config.yaml : {cfg_note}")

    cmp_text = open(cmp_, encoding="utf-8").read()
    new_cmp, cmp_changed, cmp_note = patch_compose(cmp_text)
    if args.disable:
        cmp_note = "disable 模式不动挂载"
        cmp_changed = False
    print(f"  {os.path.basename(cmp_)} : {cmp_note}")

    if args.dry_run:
        print("--dry-run：不写文件")
        return 0

    if cfg_changed:
        backup(cfg, stamp)
        open(cfg, "w", encoding="utf-8").write(new_cfg)
    if cmp_changed:
        backup(cmp_, stamp)
        open(cmp_, "w", encoding="utf-8").write(new_cmp)

    # 自检：插入后能不能被 yaml 解析
    try:
        import yaml  # noqa
        yaml.safe_load(open(cfg, encoding="utf-8"))
        yaml.safe_load(open(cmp_, encoding="utf-8"))
        print("  yaml 语法自检: OK")
    except ImportError:
        print("  yaml 语法自检: 跳过（无 pyyaml）")
    except Exception as e:
        print(f"  yaml 语法自检: 失败 -> {e}", file=sys.stderr)
        return 3

    print("完成。下一步：docker compose up -d（要重建容器才带得进新挂载）")
    return 0


if __name__ == "__main__":
    sys.exit(main())
