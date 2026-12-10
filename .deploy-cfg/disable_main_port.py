import os, shutil, datetime
cfg = os.environ.get('CONFIG_PATH', '/opt/sms-gateway/config.yaml')
ts = datetime.datetime.now().strftime('%Y%m%d-%H%M%S')
lines = open(cfg, encoding='utf-8').read().splitlines(keepends=True)

out, i, done = [], 0, False
while i < len(lines):
    ln = lines[i]
    out.append(ln)
    if ln.strip().startswith('TrustedProxy:') and ln.startswith('    ') and not done:
        out.append('    # 客户端只走独立端口（2026-12-10）：主端口不再挂 /client/v1\n')
        out.append('    ExposeClientOnMainPort: false\n')
        done = True
    i += 1

if not done:
    print('  ❌ 未找到 OpenAPI.TrustedProxy，配置结构与预期不符，未改动')
    raise SystemExit(1)

shutil.copy2(cfg, cfg + '.bak-mainport-' + ts)
open(cfg, 'w', encoding='utf-8').write(''.join(out))
print('  ✅ 已插入 ExposeClientOnMainPort: false')
s = open(cfg, encoding='utf-8').read()
for k in ['ListenAddr', 'TrustedProxy', 'ExposeClientOnMainPort', 'Serial:', 'Devices:', 'sms1', 'sms2', 'sms3']:
    print(f'  {k:24} {"✓" if k in s else "❌ 缺失"}')
print('  备份:', os.path.basename(cfg) + '.bak-mainport-' + ts)
