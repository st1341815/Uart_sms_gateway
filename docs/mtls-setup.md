# 独立端口开 TLS / mTLS

目标是让 `8081`（`App.OpenAPI.ListenAddr`）从「公网上的一个 HTTP 接口」变成
「只接受带证书客户端」的端点。三个档位，按需选：

| 配置 | 效果 | 谁能连 |
|---|---|---|
| `TLS` 三项全空 | 纯 HTTP（默认，旧行为） | 任何人，靠 `/client/v1` 的 ECDSA 签名挡 |
| `CertFile` + `KeyFile` | HTTPS | 任何人（浏览器/curl 都能握手），但仍要签名才能调接口 |
| 再加 `ClientCAFile` | **mTLS** | 只有装了客户端证书的客户端，握手阶段就拦 |

推荐直接上第三档。下面是从零到能用的最短路径。

---

## 1. 生成一套证书

```bash
mkdir -p certs && cd certs

# --- CA（十年有效，之后复用；CA 私钥 ca.key 只留在这台机器上，不要进仓库）---
openssl ecparam -name prime256v1 -genkey -noout -out ca.key
openssl req -x509 -new -key ca.key -sha256 -days 3650 -subj "/CN=uartsms-ca" -out ca.pem

# --- 服务端证书 ---
# SAN 必须包含手机实际访问的地址，否则 OkHttp 会报证书不匹配。
# 内网直连写 IP，走反代/域名写 DNS。
openssl ecparam -name prime256v1 -genkey -noout -out server.key
openssl req -new -key server.key -subj "/CN=uartsms" -out server.csr
printf "subjectAltName=IP:192.168.11.21,DNS:sms.example.com\n" > san.ext
openssl x509 -req -in server.csr -CA ca.pem -CAkey ca.key -CAcreateserial \
  -days 825 -sha256 -extfile san.ext -out server.crt

# --- 客户端证书（打进 APK）---
openssl ecparam -name prime256v1 -genkey -noout -out client.key
openssl req -new -key client.key -subj "/CN=android-app" -out client.csr
printf "extendedKeyUsage=clientAuth\n" > client.ext
openssl x509 -req -in client.csr -CA ca.pem -CAkey ca.key -CAcreateserial \
  -days 3650 -sha256 -extfile client.ext -out client.crt

# --- 打成 PKCS12，口令必须与 App 里的 CERT_PASSWORD 一致（当前是 uartsms）---
openssl pkcs12 -export -in client.crt -inkey client.key -certfile ca.pem \
  -name client -passout pass:uartsms -out client.p12
```

> `extendedKeyUsage=clientAuth` 别漏。没有 EKU 的证书在严格校验下会被当成
> 「用途不明」拒掉，表现是握手失败但日志看不出原因。

---

## 2. 部署服务端

```bash
# 证书放到部署目录（bind mount 进容器）
scp certs/{server.crt,server.key,ca.pem} s21:/home/unit3/sms-multi/certs/
ssh s21 'chmod 600 /home/unit3/sms-multi/certs/server.key'
```

`docker-compose.yml` 加一行挂载：

```yaml
    volumes:
      - ./data:/app/data
      - ./certs:/app/certs:ro      # 新增
```

`config.yaml`：

```yaml
App:
  OpenAPI:
    ListenAddr: "0.0.0.0:8081"
    TLS:
      CertFile: "./certs/server.crt"
      KeyFile: "./certs/server.key"
      ClientCAFile: "./certs/ca.pem"

    # 可选但强烈建议：主端口不再挂客户端接口，隔离在应用层也成立
    # 前提是所有手机的服务器地址都已经改成 8081
    ExposeClientOnMainPort: false
```

```bash
ssh s21 'cd /home/unit3/sms-multi && docker compose up -d'
ssh s21 'docker logs --tail 20 sms-multi | grep -i "独立端口"'
# 期望：开放接口独立端口已启动 {"addr":"0.0.0.0:8081","scheme":"https","mtls":true,...}
```

**证书配错时这个端口不会起来**（fail closed），日志会写
`独立端口 TLS 配置不可用，该端口不启用（不会降级为明文）`。
这是有意为之：静默降级成明文比直接不开更危险。

---

## 3. 打 mTLS 版 APK

```bash
cd uartsms-android-client/android
mkdir -p app/src/main/assets
cp /path/to/certs/client.p12 app/src/main/assets/
cp /path/to/certs/ca.pem     app/src/main/assets/
export GRADLE_USER_HOME=/vol1/@appshare/octop-native/data/.gradle
/tmp/gradle-8.11.1/bin/gradle assembleDebug --offline
```

装到手机后，设置页「传输」那行会显示 **HTTPS + 客户端证书（mTLS）**。
显示的是「HTTPS / HTTP（无客户端证书）」说明 assets 没打进去，或者 p12 口令不对
（口令错时 App 不崩，只在 logcat 里打一条 `TlsSupport: 加载客户端证书失败`，
然后按无证书处理——所以一定看设置页那行确认）。

手机上的服务器地址填 `https://192.168.11.21:8081`。
**必须写 `https://`**，写成 `http://` 或省略协议头会按 http 连，握手直接失败。

---

## 4. 验收

```bash
# 没证书：握手必须失败（000 = 连 TLS 都没握上，这是正确结果）
curl -s -o /dev/null -w '%{http_code}\n' --cacert ca.pem https://192.168.11.21:8081/health
# 期望 000

# 带证书：200
curl -s --cacert ca.pem --cert client.crt --key client.key \
     https://192.168.11.21:8081/health
# 期望 {"status":"ok"}

# 主端口不该再暴露客户端接口（配了 ExposeClientOnMainPort: false 时）
curl -s -o /dev/null -w '%{http_code}\n' http://192.168.11.21:8080/client/v1/devices
# 期望 404（之前是 401）
```

App 侧：注册 → 登录 → 发一条短信 → 列表回显，与服务端日志
`客户端发送短信 {client_device_id:...}` 对上。

---

## 5. 回滚

改证书配置只影响独立端口，回滚不需要换镜像：

```yaml
App:
  OpenAPI:
    TLS:
      CertFile: ""
      KeyFile: ""
      ClientCAFile: ""
```

`docker compose restart`，端口立刻回到 HTTP。此时手机要同时换回不带证书的 APK
（或者把地址改回 `http://`，同一个 App 在无证书模式下也能连 HTTP）。
**两边必须一致**：服务端开 mTLS 而 App 没带证书 → 连不上；反之 App 带证书连 HTTP
则正常（证书只是没用到）。

---

## 6. 之后会碰到的三个问题

**多台手机**：所有手机共用同一张 `client.p12`（它就是打进 APK 的）。
设备之间的身份区分靠的是注册时各自生成的 Keystore 私钥，不是这张证书。
所以「吊销某一台手机」仍然是在管理台删设备，不是换证书。

**证书过期**：客户端证书签了 10 年，但服务端 `ca.pem` 换了之后所有旧 APK 立刻失效。
换 CA = 换客户端证书 = 必须重发 APK。所以 CA 私钥要备份，别随手重生成。

**这张证书挡得住谁**：挡住扫描器、浏览器、随手 curl 的脚本——它们连 TCP 之上的
TLS 握手都完不成。挡不住能反编译 APK 的人：p12 和口令都在包里，挖出来就能模拟。
要做到「只认我这份二进制」，需要 Play Integrity（硬件背书的完整性证明），
国内设备没有 GMS，这条路走不通。当前这层就是上限。

---

## 7. 已落地实例（s21，2026-12-10）

不是计划，是已经跑起来的状态，回滚/续期时照这个核。

| 项 | 值 |
|---|---|
| 主机 | `192.168.11.21`（s21），部署目录 `/home/unit3/sms-multi` |
| 镜像 | `smstext-multi-device:1.9.0`，`network_mode: host` |
| 证书目录 | `/home/unit3/sms-multi/certs/`（`ca.pem` `server.crt` `server.key`，root:root，key 600） |
| 挂载 | compose 里 `./certs:/app/certs:ro` |
| config | `App.OpenAPI.TLS.{CertFile,KeyFile,ClientCAFile}` 指向 `./certs/*` |
| server.crt SAN | `IP:192.168.11.21, DNS:1.2ii.cn`，有效期至 **2029-03-14** |
| CA | `CN=uartsms-ca`，SHA256 `9E:1A:64:A9:C4:E8:23:E1:...:2D:5E:54`，至 **2036-12-07** |
| 启用方式 | `python3 enable_mtls.py --dir .` → `docker compose up -d`（幂等，带 `*.bak-pre-mtls-*` 备份） |

启动日志的判定行：

```
INFO internal/openapi_server.go:94 开放接口独立端口已启动
     {"addr":"0.0.0.0:8081","scheme":"https","mtls":true,"trusted_proxy":""}
```

验收实测（从局域网另一台机器）：

| 请求 | 结果 |
|---|---|
| `https://192.168.11.21:8081/health` 无客户端证书 | `000`（exit 56，握手 reset） |
| `http://192.168.11.21:8081/health` 明文 | `400`（`client sent an HTTP request to an HTTPS server`） |
| 带 `client.p12` 的证书 + `--cacert ca.pem` | `200` `{"status":"ok"}` |
| `http://192.168.11.21:8080/health` 主端口 | `200`（不受影响） |
| `http://192.168.11.21:8080/client/v1/devices` | `401`（`ExposeClientOnMainPort` 仍为默认 true，主端口未摘客户端接口） |

### ⚠️ 这套 CA 的私钥已经丢了

`s21` 上只有 `ca.pem`（证书），`ca.key` 在打包 APK 后被删掉了。后果：

- 不能签新的客户端证书，也不能续 `server.crt`（2029-03-14 到期）
- 已打进 APK 的 `client.p12` 仍能用，因为验证只需要 `ca.pem`
- **到期或需要换证书时只有一条路**：重新生成整套 CA → 重打 APK → 所有手机换包

所以下次动这套证书时，第一件事是把 `ca.key` 备份到离线位置（不进仓库、不进 APK）。
如果不想承担「到期重发」的代价，可以趁手机数量还少现在重做一套并备份 `ca.key`——
代价是所有已装的 mtls APK 作废。

### 回滚

```bash
ssh s21 'cd /home/unit3/sms-multi
  cp config.yaml.bak-pre-mtls-20261210-073337 config.yaml
  cp docker-compose.yml.bak-pre-mtls-20261210-073337 docker-compose.yml
  docker compose up -d'
```

回滚后 8081 变回明文 HTTP，同一个 `mtls` APK 连不上（要换回普通包，或把地址改成 `http://`）。
