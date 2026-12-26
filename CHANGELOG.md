# 更新记录

版本号规则：主版本.次版本.修订号（语义化版本）。
- 修订号：修 bug / 构建链 / 文案，不改功能与接口
- 次版本：新增功能（新页面、新接口、新 UI 元素），向后兼容
- 主版本：破坏性变更（配置格式、API 协议、数据库结构不兼容）

**每次发版必须同时做四件事**（`scripts/check_version.py` 会检查前三件）：

1. 改 `web/src/lib/version.ts` 的 `APP_VERSION`
2. 改 `internal/version/version.go` 的 `Version` 默认值
3. 在本文件**顶部**加一节 `## [x.y.z] — YYYY-MM-DD`
4. 建 GitHub Release，**标题统一为 `UART SMS Gateway vX.Y.Z`**

> Release 标题只放「项目名 + 版本号」，不要往里塞功能描述——
> 那是正文第一行的事。标题会在 releases 列表里并排显示，长短不一很难扫读。
> （2026-11-04 统一过一次：此前是 `v1.1.8 — 移动端短信中心修复` 这类带副标题的写法。）

> 历史教训：1.1.0 之后连续发了 2 个版本却没改版本号，侧边栏一直显示 v1.1.0，
> 与实际部署的代码对不上（用户发现）。此文件就是为此建立。

---

## [1.14.1] — 2026-12-26

### 修复：首次启动日志里那条误报的「加载自动认领串口失败」

- `fix` `loadDynPortsLocked` 把 `gorm.ErrRecordNotFound` 当成正常情况（首次运行 /
  从未认领过，properties 里就没有 `device_auto_ports` 这条记录）静默返回。
  1.14.0 里它走 `logger.Warn`，升级后第一次启动会打出一条
  `加载自动认领串口失败，回退到配置端口 {"error": "record not found"}`，
  看起来像功能坏了，其实只是还没有任何认领记录。

---

## [1.14.0] — 2026-12-26

### 新增：串口自动发现 —— 模组热插拔 / 换 USB 口后自动接回原卡

**背景**：AirM2M 模组一热插拔，`ttyACM` 编号必漂移，`by-path` 的 USB 端口号也会因为
「插的是哪个物理口」而变。过去这件事只能人手做：宿主机 `ls -l /dev/serial/by-path/`
看新编号 → 改 `config.yaml` 的 `Port` → 重建容器，期间全部卡哑。
2026-12-26 联通卡换口后「宿主机上不存在」的自检告警、以及重插即愈的间歇掉卡，
都走这条人工链路。

- `feat` **`Serial.AutoDetect` 配置块**（默认 `false`，老部署升级后行为完全不变）：
  `Enabled` 总开关、`Probe`（是否允许打开串口读 IMSI/ICCID，不写=开启）、
  `ScanIntervalSeconds`（巡检间隔，不写时空闲 8s / 有待认领 3s）。
- `feat` **`DeviceConfig` 新增 `IMSI` / `ICCID` / `USBSerial` / `AutoDetect`**（全可选）。
  填了 IMSI 或 ICCID 之后，这台设备与 USB 口、`ttyACM` 编号彻底解耦 ——
  插到哪个口都按 SIM 身份认回去。单台设备可写 `AutoDetect: false` 退出。
- `feat` **四级认领**（`internal/service/autodetect_service.go`）：
  ① IMSI → ② ICCID → ③ 模组 udev 序列号 → ④ 上次跑通的 by-path。
  前三项需要探测（打开**空闲**的 `:1.6` 口发一帧 `get_status`，同 `autoDetectPort`
  的协议）；`Probe: false` 时退化为只做 ④。**已在被某个设备占用的口一律跳过**，
  不会打扰在跑的收信。
- `feat` **认领结果落库 `properties.device_auto_ports`**（`map[deviceID]byPath`），
  容器里 `config.yaml` 是只读挂载，所以覆盖层放 DB + 内存：
  优先级 `dynPorts > config.yaml 的 Port`。
- `feat` **认领后立刻重连**：`SerialService` 新增 `SetPort` / `currentPort` /
  `KickReconnect`。`Start()` 的 backoff 睡眠从 `time.Sleep` 改成
  `select { <-wakeReconnect / <-time.After }`，认领到新口时不必干等最长 60 秒。
- `feat` **两个接口**：`GET /api/serial/autodetect`（状态：看到的模组、待认领设备、
  空闲 AT 口、上次认领）、`POST /api/serial/autodetect/scan`（手动触发一轮巡检）。
- `fix` `ApplyAutoClaim` 三层短路，修掉「每轮扫描都重新切一次口」：
  声明端口就在且与认领结果一致 → 直接返回（只是确认身份）；
  已经应用过同一个动态口 → 直接返回（幂等）；
  设备还在旧口上连着且旧口仍在 → 只告警不改连接（配置写错交给自检提示）。
- `fix` `loadDynPortsLocked` 提前到「创建 SerialService」之前调用。
  原先在 `Initialize` 末尾加载，重启后设备会先用 `config.yaml` 里那个已经失效的口
  连一次，要等一轮自动发现才纠正。
- `test` `autodetect_service_test.go`：按 USB 端口聚合模组、IMSI 认领、by-path 兜底、
  `Probe: false` 绝不打开串口、跳过已占用口、`ApplyAutoClaim` 覆盖端口。

---

## [1.13.0] — 2026-12-19

### 永久修复：换 JWT Secret 不再让 AK/SK 与备份凭据永久失效（密钥环 + 启动自愈）

**背景**：JWT Secret 同时是 `api_keys.secret_enc`（AK/SK 的 SK）与
`properties.backup_schedule` 里 S3 `secretEnc` / WebDAV `passwordEnc` 的
AES-256-GCM 派生源（`SHA256(前缀 + JWT Secret)`）。一旦换 JWT Secret
（最典型：手改 config.yaml 后重启），库里这些密文全部解不开且**不可恢复**——
只能逐个重填：API Key 要 Reset Secret（调用方同步换 SK），S3/WebDAV 要重输密钥。
2026-12-10 换密钥后 12-19 备份上传失败、验证码发送的 AK/SK 认证失败，都是这个原因。

- `feat` **密钥环 `data/.keyring`**（0600，与 `.jwt_secret` 同卷；环境变量
  `SMS_KEYRING_FILE` 可覆盖路径）：每次启动把**当前** JWT Secret 写到首位、
  历史值往后排（去重）。文件损坏时告警并以当前 Secret 重建，不阻断启动。
- `feat` **凭据加解密器 `CredCipher`**（`internal/service/cred_cipher.go`）：
  密文格式完全兼容旧版（12 字节 nonce || ciphertext，整体 base64），
  解密按「当前 → 历史」依次尝试，**加密永远只用当前密钥**；
  `APIKeyService` / `SecretBox` 改走它，历史密文无需改格式、无需数据迁移。
- `feat` **启动自愈 `CredMigration`**（`internal/service/cred_migration.go`）：
  发现有历史密钥时扫描 `api_keys.secret_enc` 与 `backup_schedule` 的
  `secretEnc/passwordEnc`：当前密钥能解就跳过；只有历史密钥能解的 → 在内存里解开、
  用当前密钥重加密后 UPDATE 写回（明文不落盘、不打印日志）。
  全部成功 → keyring 剪枝到只剩当前密钥；任何一条解不开 → 保留历史密钥待下次重试，
  并在启动日志里点名是哪个 Key / 哪个备份目标需重填（不阻断启动）。
- `docs` 换 JWT Secret 的正确姿势：照常改 config.yaml 重启即可，旧密钥会在下次启动
  被读出并自愈（前提是 `data/.keyring` 与 `data/.jwt_secret` 都在数据卷里）。
  从备份恢复缺了这两个文件时密文仍解不开，只能重填。
- `test` 新增 `keyring_test.go`（keyring 合并/剪枝、CredCipher 历史密钥解密、
  SecretBox 兼容、CredMigration 重加密+剪枝/失败保留）。

---

## [1.12.0] — 2026-12-19

### 修复：顶栏「未读」永远消不掉 + 短信中心补上未读标识

**根因**：未读数不是消息上的字段，而是「会话已读位点」（`conversation_read_cursors`
的 `last_read_at` / `last_read_id`）与消息 `(created_at, id)` 比出来的。
推进位点的接口只有**安卓客户端**那一套（`/client/v1/conversations/:peer/read`、
`/read-all`）——管理端（网页）从来没暴露过，前端也从不调用，于是位点永远停在
建库时的 seed 值：网页上怎么点，顶栏的未读都不会减。
概览页那个「标记已读」更是个 `<Link to="/messages">` 的假按钮，点了只是跳页。

- 后端：管理端补上两个接口
  `POST /api/messages/conversations/:peer/read`（单会话）与
  `POST /api/messages/conversations/read-all`（全部/单卡），复用
  `ConversationCursorService`，位点只前进不回退，重复调用安全。
  返回标记之后的真实未读数——标记的同时恰好又来新短信时它仍大于 0。
- 后端：`GET /api/messages/conversations/:peer/messages` 的每条消息带上
  `unread`（按位点算，只读字段，不落库）；`device_id` 省略时逐消息用它自己的
  `device_id` 取位点，两张卡互不串味。
- 前端·短信中心：
  - 未读会话：头像右上角红点 + 红色未读条数徽标（>99 显示 99+）+ 号码加粗 + 预览加深；
  - 未读消息：气泡换成品牌色描边、正文提亮，气泡下方挂红色「未读」标签；
  - 打开会话 1.2s 后自动标记已读（延迟是留给「未读标签先被看见一眼」），
    标完只刷会话列表，消息上的未读标记等它自己的 5s 轮询再消；
  - 会话列表头「全部已读 · N」、会话详情菜单「标记此会话已读」，手动兜底；
  - 顶栏读数带与列表共用 `['conversations']` 缓存，标记已读后立即一起刷新。
- 前端·概览页：「标记已读」从假链接改成真按钮（调 read-all 并刷新未读数）。

## [1.11.2] — 2026-12-10

### 变更：注册码默认打码，不再明文铺在页面上

1.11.1 上线后暴露的问题：注册码在页面上**明文**显示，列表和刚生成的大卡片都是。
一张没用掉的码就是一次设备注册资格——路过看一眼、截图发出去、投屏到会议室大屏，
都等于把准入凭证送人，而它本来只该出现在「生成的那一刻，给要注册的那台手机」。

- 页面默认只显示掩码 `rc_a1b2c3••••••••••••••••••`：保留 `rc_` + 6 位，够认出是哪一张，
  其余全部盖住。
- 每张码两个按钮：**复制**（剪贴板里是完整码，不必先显示）和 **显示 / 隐藏**。
  点「显示」后 15 秒自动重新打码——页面开着忘了关，码就一直明晃晃挂着。
- 去掉打码状态下的 `select-all`：否则鼠标一划，复制走的是一串圆点。
- 后端：给静态资源补缓存头。`index.html` 与 SPA 回退页一律 `no-cache, no-store, must-revalidate`，
  `/assets/*`（文件名带内容 hash）`immutable` 一年。
  起因正是 1.11.1 部署完浏览器还拿着缓存里的旧 index.html，页面显示的仍是「最近 50 条」。

### 仓库脱敏（本轮发版附带）

仓库是 public 的，但示例配置、文档与历史记录里散落着一批**本机真值**。此次一并换成占位值，
不再在仓库里保留原值——包括本文件此前用来「记录脱敏过程」的对照表，那张表把真值又公开了一遍，
属于自己给自己挖的坑：

- 真实手机号（含「号码填错」那条教训记录）→ 示例号；
- SIM 卡别名里的号码尾号 → 中性别名；
- 主板与 USB 端口拓扑（能反推具体机型/插口）→ 通用示例；
- 内网网段、部署机用户名与目录 → 占位路径。

`config.yaml` 本身从未进过仓库（`.gitignore` 挡着），`config.example.yaml` 里的密码哈希与
JWT Secret 也已是 `***REDACTED***` / 空值。此次清的是「散落在文档与注释里的真值」。
FIXES-2026-11-01.md 里 P0-2 那条待办（「示例/文档里有真实手机号、内网 IP、设备名已进 public 仓库」）
至此关闭。

同一轮还清了两处不在本文件里、但在同一仓库的同类残留：

- `README.md` 的发版环境变量表：`REMOTE_HOST` / `REMOTE_DIR` / `CONTAINER` / `IMAGE_REPO`
  的默认值原本直接写着真实主机别名与家目录路径，现改为中性占位值
  （`sms-host` / `/opt/sms-gateway` / `sms-gateway`）；`scripts/release.sh`、
  `scripts/build-release.sh` 的默认值与注释同步，`.deploy-cfg/disable_main_port.py`
  的配置路径改为读 `CONFIG_PATH` 环境变量。
  **副作用**：部署机不是 `sms-host` 时，发版前要
  `export REMOTE_HOST=<你的别名> REMOTE_DIR=<你的目录>`，否则会连不上（报错即停，不会误操作）。
- 测试夹具里的真实设备默认名（`device_display_name_test.go` 12 处、`serial_service.go`
  一处注释）换成 `移动 A 卡`，测试逻辑与断言不变。

### 已知边界

打码只挡「屏幕上的泄露」。接口 `GET /api/clients/register-codes` 仍然返回完整码——
复制和撤回都要用它，能登进管理台的人在 DevTools 里照样看得到。
真要接口层也不下发，得把注册码的标识从「码本身」换成独立 ID，属于破坏性改动，另行发版。

脱敏同理：本轮只清**当前文件树**。`git log -p` 翻旧 commit 仍能看到被替换掉的原值——
想让历史也干净，需要 `git filter-repo --replace-text` 重写全部历史并强推，
那会改写所有 commit hash、让已发布的 tag 与 Release 指向失效、所有 clone 需要重新拉。
不是必须做的事，但要知道「清了」和「查不到」是两回事。

### 测试

- 前端 `tsc -b` + `vite build` 通过；`go vet ./internal/...` 通过。
- 线上实拍：生成一张码 → 页面显示掩码、接口返回完整码 → 点「显示」出明文 → 「复制」可用。

## [1.11.1] — 2026-12-10

### 变更：「安卓设备」页不再列注册码台账

原来那块「注册码 · 最近 50 条」把**已使用**和**已过期**的码一起铺在页面上。
问题不是难看，是误导：那些码既不能再拿去注册，也没法撤回（撤回只对未使用的码有意义），
留在页面上唯一效果是让人以为「这里还有一堆能用的」。

- 前端：区块改名为「待使用的注册码」，只渲染仍可用的码；一条都没有时**整块不渲染**，
  页面上不留空壳。保留每张码的「撤回」按钮——撤回本来就只对可用码有效。
  刚生成的那张码只出现在顶部一次性大卡片里（`pendingCodes` 按 code 排除），列表不再重复铺一遍。
- 后端：`GET /api/clients/register-codes` 默认只返回 `used_at = 0 且 expires_at > now` 的码
  （走 repo 新增的 `ListUsable`）；需要完整台账排查时加 `?include=all`，行为回到最近 50 条。
- 数据库**不删历史码**：`register_codes` 里的 `used_at` / `used_by` 是「哪台设备由谁授权」的
  审计线索，删了就没人说得清某台手机当初是怎么进来的。

### 测试

- `TestListUsable_OnlyReturnsUsable`：可用 / 已使用 / 已过期三张码，只有可用那张被返回；
  过期后集合为空且返回**空切片而非 nil**（前端拿 null 会炸）。

---

## [1.11.0] — 2026-12-10

### 新增：系统日志在线查看（`/logs`）

在这之前，想看服务端日志只有一条路：ssh 进部署机 `tail -f /opt/sms-gateway/logs/sms.log`。
手机上没有终端，等于「在外面就查不了」。这次把它做成管理台里的一个页面。

- 后端 `GET /api/logs`：按级别（多选）与关键字过滤，返回解析后的结构化条目
  （时间 / 级别 / 调用位置 / 消息 / 字段），最新在前；`GET /api/logs/download` 下载原始文件。
- **反向按块读文件尾部**，单次上限 4 MB、最多 2000 行：几百 MB 的日志文件也不会被整个读进内存，
  「读不完全」会在界面上明说，而不是悄悄只给一半。
- **只读**。没有删除、清空、轮转按钮——日志只有一份，界面上放个删按钮迟早会误点。
  也不做内存 ring buffer：重启即丢的日志，恰恰在最需要它的时候没有。
- 日志路径只从 `config.yaml` 的 `log.filename` 读，前端不能传路径，避免变成任意文件读取。
- 前端页面：级别 chips、关键字搜索（350ms 防抖，命中高亮）、条数选择、5s 自动刷新开关、
  字段明细可展开、下载原文件。

### 修复：长标识把列表挤成两行

- 「安卓设备」页的设备标识（`dev_` + UUID，40 字符）和开放接口页的 AccessKey（`ak_` + 32 位）
  此前用 `break-all` 完整平铺，一行会被折成两三行，行高一撑，一屏看不了几台设备。
  改为**短显示 + 点击复制 + title 放完整值**（`shortId()`）。
- 设备行另加一个「设备标识」小标签：`dev_` 前缀长得像凭据，容易被误读成「这里怎么把 API Key 显示了」。
  它只是设备标识，不是凭证——设备认证靠手机 Keystore 里的私钥签名。
- 列表接口本身从不返回 Secret（`SecretEnc` 的 json tag 是 `-`），Secret 只在创建/重置的一次性响应里出现。

### 测试

- `internal/service/log_service_test.go`：行解析（含字段带 tab 的边界）、级别/关键字过滤与顺序、
  反向读跨块时丢弃半行、配置路径解析与回退。
- `internal/handler/log_handler_test.go`：列表 200 与 JSON 形状、关键字命中字段区、
  下载内容与原文件逐字节一致、文件不存在时列表 `exists=false` 而下载 404。

---

## [1.10.0] — 2026-12-10

**解除「收件方必须是 11 位大陆手机号」的限制。** 原来的 `^1[3-9]\d{9}$` 是错的假设——
真实对接的收件方里有企业短信通道的 106 长号、运营商服务号（95588 / 10086 这类 5 位短号）、
固话、以及境外号码。把「号码就是手机」硬编码进网关，等于逼调用方在业务侧先加工一遍号码，
出错只会更多，而且这类号码被拒时只回一句「手机号格式非法」，排查时看不出是规则拦的。

### 变更

- **收件号码规则统一放宽为 `^\+?\d{5,25}$`**（5-25 位数字，可带 `+` 国际前缀），
  开放接口 `/openapi/v1/sms/send` 与客户端通道 `POST /client/v1/messages` 共用同一正则
  （`recipientRe`，替代原 `phoneRe`）。
- 错误文案改口径：「手机号不能为空」→「收件号码不能为空」，
  「手机号格式非法（需为 11 位中国大陆手机号）」→「收件号码格式非法（5-25 位数字，可带 + 国际前缀）」。
  错误码 `INVALID_PHONE` 保持不变，避免已在对接的调用方按码判断的逻辑失效。
- `normalizePhone` 收紧 `+86` 剥离条件：**必须剥完正好是 11 位且 `1[3-9]` 开头**才剥，
  并额外支持 `0086` 写法。原实现无条件 `TrimPrefix("+86")`，外加按 `len==13 && 前缀86`
  统剥前两位——后者会把 `8612345678901` 这类恰好以 86 开头的长号改错，
  号码错一位就发给别人了。
- `maskPhone` 改为通用脱敏：11 位手机仍保留前三后四（`138****8000`），
  长号 / 境外号保留前后各 4 位，短号保留首尾各 1 位。
  原实现 `len != 11 就原样返回`，会让 106 长号和境外号明文落进日志与发送记录列表。

### 移动端

- 校验同步放宽（`recipientRe`），错误提示改为「号码格式不对（5-25 位数字，可带 + 国际前缀）」。
- 收件输入框长度上限 20 → 26，占位文案改为「号码，如 13800138000、106903… 或 +1415…」。
- `Formatters.maskPhone` 与服务端同规则，截图分享时长号不再明文。
- 会话接口路径里的号码做 URL 编码（`+` 在路径中不再有被当空格的歧义）。

### 测试

- `TestNormalizePhone` 补非手机号、国际号、`0086`、平台长号与「不该被剥的 86 开头长号」用例。
- 新增 `TestRecipientRe`：放行手机 / 106 长号 / 服务号 / 固话 / E.164，仍挡空、字母、超 25 位。
- `TestMaskPhone` 补长号、境外号、短号脱敏用例。

---

## [1.9.1] — 2026-12-10

**撤销 1.9.0 引入的 TLS / mTLS**。这套能力最终没有被采用——既然不打算用它，
就不该把 300 行证书加载、fail-closed 逻辑和一份部署文档留在仓库里等人维护。

### 移除

- `remove` `App.OpenAPI.TLS.{CertFile,KeyFile,ClientCAFile}` 三项配置，
  连同 `config.TLSConfig`、`buildTLSConfig`、`ServeTLS` 分支一并删掉。

  独立端口（`App.OpenAPI.ListenAddr`）**本身保留**：它的隔离价值来自
  「只挂 `/openapi/*` + `/client/v1/*`，不挂管理台 SPA、不挂 `/api/*`」，
  与传输层加不加密无关。8081 现在回到纯 HTTP，和 1.8.0 的行为一致。
- `remove` `scripts/enable_mtls.py`、`docs/mtls-setup.md`、
  `buildTLSConfig` 的 4 组测试（普通 TLS / mTLS / 证书缺失 / CA 非 PEM）。
- `remove` 部署机上的 `certs/` 与 compose 的 `./certs:/app/certs:ro` 挂载
  （证书移走备份为 `certs.removed-20261210-075022/`，其 CA 私钥在打包 APK 时已丢弃，
  本就无法续签，留着只会成为「以为还能用」的幻觉）。

### 变更

- `change` 独立端口启动行不再打印 `scheme` / `mtls` 字段，
  现在是 `{"addr": "0.0.0.0:8081", "trusted_proxy": ""}`。
- `test` 换掉证书测试，改成 `buildIPExtractor` 的 9 组用例（可信反代、伪造头必须忽略、
  RemoteAddr 无端口、配置带空格等）。来源 IP 是 AK/SK 白名单和「同 IP 登录失败次数」
  的唯一输入，这条规则错一处，两类防护同时失效。

### 兼容

旧 `config.yaml` 里残留的 `TLS:` 段会被 JSON 解码静默忽略，不影响启动——
升级到 1.9.1 不需要先改配置就能跑起来。

### 验收（部署机，2026-12-10）

| 项 | 结果 |
|---|---|
| 镜像 | `sms-gateway:1.9.1`，Up (healthy) |
| 8081 明文 `/health` | `200` `{"status":"ok"}` |
| `https://…:8081/health` | `000`（不再有 TLS 层） |
| 8080 主端口 | `200`，行为不变 |
| 设备自检 | `devices: 3, modules: 3, unconfigured: 0, error: 0` |
| 各卡状态 | 全部 `online` |
| 客户端 v1.0.4 端到端 | 模拟器连 8081 注册，返回业务码 `CODE_INVALID`（链路通到业务层） |
| `ExposeClientOnMainPort: false` 已启用 | 8080 `/client/v1/devices` → **404**（改前是 401）；8081 同路径 → 401 |
| 隔离复核 | 8081 上 `/` 与 `/api/*` 均 404，管理台与 JWT 接口只在 8080 |
| 回滚点 | 部署机上的 `sms-gateway:prev` = 1.9.0；配置备份 `config.yaml.bak-<时间戳>` |

---

## [1.9.0] — 2026-12-10

**把「公网上的一个 HTTP 接口」收成一个只认证书的端点**，顺带补掉三个真实的攻击面。

### 新增

- `feat` 独立端口支持 **TLS / mTLS**：`App.OpenAPI.TLS.{CertFile,KeyFile,ClientCAFile}`。
  三项全空 = 纯 HTTP（旧行为，升级不破坏已有部署）；给前两项 = HTTPS；
  再加 `ClientCAFile` = 双向 TLS——**没有客户端证书的连接在握手阶段就被拒**，
  根本走不到 `/client/v1` 的 ECDSA 鉴权层。
  - 配了 TLS 却加载失败时该端口**不启用**（fail closed），绝不静默降级成明文：
    静默降级是这类改动最容易埋的雷，运维以为在跑 HTTPS，公网上其实是裸的。
  - `MinVersion = TLS 1.2`，不再兼容 TLS 1.0/1.1。
- `feat` `App.OpenAPI.ExposeClientOnMainPort`（未配置 = true，旧行为）：
  设为 false 后主端口不再挂 `/client/v1`，客户端只能走独立端口。
  在此之前主端口同时承载管理台 SPA、`/api/*` 的 JWT 管理接口和全部客户端接口，
  两个入口一套权限——独立端口的隔离只剩「只映射它」这一层网络管控。
- `feat` 安卓客户端 v1.0.3：assets 里放 `client.p12` / `ca.pem` 即自动走 mTLS，
  一份代码同时支持明文 / HTTPS / mTLS 三种部署；设置页新增「传输」一行，
  装错包时的表现是「TLS 握手失败」，先看这一行能省一轮排查。

### 安全

- `fix` **注册码失败对外不可区分**。此前「不存在 / 已用 / 过期」返回三个不同的码
  （`CODE_NOT_FOUND` / `CODE_USED` / `CODE_EXPIRED`），等于给了攻击者一个判别器：
  能测出某个码是否存在过，把爆破从「穷举码」降级成「验证码 + 试错」。
  现在统一 `CODE_INVALID` / 「注册码无效或已过期」，真实原因只写入服务端日志
  （码值截断到前 8 位）。
- `test` 新增用例锁住「三种失败返回完全相同的 code / message / HTTP 状态」。
  这条约束很容易在后续维护里为了「提示更友好」被改回去，所以用测试钉死。
- `test` 新增 `buildTLSConfig` 的 4 组用例：普通 TLS、mTLS、证书缺失、CA 不是 PEM。

### 已知边界（写出来是为了不再往上加复杂度）

客户端证书是**打进 APK 的共享凭据**，能反编译的人可以把它连密码一起挖出来。
它挡住的是扫描器、浏览器、随手 curl 的脚本；挡不住有备而来的逆向者。
真正的「只认我这份二进制」需要 Play Integrity 这类硬件背书的完整性证明，
国内设备没有 GMS，此路不通。这一层做到这里为止。

### 未做（需要运维侧配合，不在本版代码范围）

- 公网只映射独立端口、主端口绑内网：改路由/防火墙。
- `RequireLogin` 仍默认 false。App 1.0.2 起已强制登录页，确认每台手机都登过之后
  可以改 true 并 `docker compose restart`。

## [1.8.0] — 2026-12-10

**客户端第二层闸门：账号登录**。设备签名回答「这台手机是不是我们授权的客户端」，
但回答不了「现在操作的人是谁」——手机借人、被捡到、App 落到别人手里，签名照样通过。
本版补上用户身份层，并把两层职责写进协议文档。

- 新接口 `POST /client/v1/login`：**要求设备签名、不要求 token**（否则永远登不上），
  用户名密码换 JWT，复用管理台那套 `AccountService.Login`（bcrypt + `login_guard` 限流）
- 设备归属校验：注册码由某账号生成 → 设备归属该账号；登录时 `设备归属 ≠ 登录账号`
  直接 `403 DEVICE_OWNER_MISMATCH`。归属为空的历史设备放行（不阻断老机器）
- 新中间件 `ClientUserAuth`：解析 `Authorization: Bearer`，把 username 放进 context；
  token 无效一律 401，**不因「开关没开」而静默放行**
- 配置项 `App.OpenAPI.RequireLogin`（默认 `false`）：
  - `false` —— 只验设备签名，带了 token 才校验（老 App 无登录页，升级服务端不能把人锁在门外）
  - `true` —— 除 `/register`、`/login` 外都要求有效 token
- 协议文档 `docs/安卓客户端接入协议.md` 新增 §6「账号登录（第二层闸门）」：
  接口、归属校验、开关语义、token 过期的两种处理、首次使用完整时序；
  错误码表补 `INVALID_CREDENTIALS` / `DEVICE_OWNER_MISMATCH` / `MISSING_TOKEN` /
  `TOKEN_MALFORMED` / `TOKEN_INVALID` / `TOO_MANY_ATTEMPTS`（原 §6-§10 顺延为 §7-§11）
- 新增 `tools/client_smoke.py`：纯 Python 冒烟脚本，跑完「管理台登录 → 发注册码 →
  设备注册 → 账号登录 → 业务接口」全链路，两种 `RequireLogin` 模式各 16 项断言
  - 里面有两条踩坑注释值得留：注册码响应是 `{"code": {"code": "rc_.."}}` 双层结构；
    Python 侧签名必须 `ec.ECDSA(utils.Prehashed(SHA256))`，否则会多哈希一次变成
    `sha256(sha256(串))`，表现为「格式全对但永远 BAD_SIGNATURE」

## [1.7.0] — 2026-12-10

**客户端不再共用 `/openapi` 的 AK/SK**，改成「一次性注册码 + 设备密钥对签名」。
理由：SK 存在 App 里能被 root 提取，而 Keystore 私钥提取不出；服务端只存公钥，
库被拖走也冒充不了任何设备。

- 新表 `client_devices` / `register_codes`（纯增量，AutoMigrate 自动处理，已纳入备份表清单
  —— `client_devices` 必须和 `api_keys` 一起搬，否则恢复后设备能验签却没有可用 Key）
- 注册码：`rc_` + 24 位十六进制，5 分钟有效、一次性、可在管理台撤回
- 设备：ECDSA P-256 公钥（`-----BEGIN PUBLIC KEY-----`）+ 指纹唯一；吊销后需重新注册
- 管理端接口（JWT）：`GET/POST /api/clients/register-codes`、`DELETE /api/clients/:id`、
  `POST /api/clients/:id/revoke`
- 客户端接口：`POST /client/v1/register`（免认证，凭注册码）、`GET /client/v1/me`（验签）
- 客户端发短信：`POST /client/v1/messages` + `GET /client/v1/devices` / `GET /client/v1/templates`
  - 选卡：显式 `deviceId` > 唯一一张卡 > 唯一在线卡，多卡在线时不自动挑（挑错卡=扣错钱）
  - 手机号限流与 `/openapi` 共用同一套计数（查 `api_send_logs`），换入口不能翻倍
  - `api_send_logs` 新增 `client_device_id` 列，两条通道共用一张审计表
- 客户端读历史：`GET /client/v1/conversations`（会话列表，按 **「短信卡 + 对方号码」** 分组）、
  `GET /client/v1/conversations/:peer/messages?deviceId=&limit=`（单会话消息，取最近 N 条、时间正序返回，limit 上限 200）
  - 分组带上 `deviceId`：同一号码可能同时跟国内卡、境外卡有往来，只按号码合并会把两条独立的通信线搅在一起
  - 只取最近 N 条而不是最早 N 条——手机端打开会话要看到的是刚聊的，不是三个月前的第一句
  - ⚠️ 可见性仍是**单用户假设**：任何已注册客户端可看全部卡的会话；做多人必须加归属字段并在查询层过滤
- 未读状态：新表 `conversation_read_cursors`（「短信卡 + 对方号码」→ 已读到哪条），
  `GET /client/v1/conversations` 的 `unreadCount` 从「恒为 0」变成真实值
  - 位点存 `(last_read_at, last_read_id)` 复合而非逐条打标记：短信不可变，「读到哪」是单调标量，
    一次 UPDATE 换 N 条写入；带 id 是因为补发重试和串口批量回执会在同一毫秒落多条，
    只比时间会把后半批漏成未读
  - 位点**只前进不回退**（UPSERT ... WHERE 更前进），重复/乱序调用不会把已读变回未读，可安全重试
  - 位点不绑 `client_device`：换手机、重装 App 会重新注册拿到新设备 id，
    绑设备的话已读状态全丢——换个手机红点全回来，用户只会认为「这 App 乱标未读」
  - 未读只数 `incoming`；自己发出去的不需要读
- 标记已读：`POST /client/v1/conversations/:peer/read`（`messageId` 省略 = 读到最新）、
  `POST /client/v1/conversations/read-all`（批量 UPSERT，不是逐会话往返）
- 启动时幂等补历史位点（`INSERT OR IGNORE`）：不 seed 的话升级后几百个老会话全变红点，
  真正的新未读反而看不见。失败不阻断启动
- **会话列表从「全表物化 + 内存分组」改成单条 SQL 聚合**。旧实现
  `Find(&messages)` 把整表拉进 Go 再 map 分组，3 万条短信就是几十 MB 结构体 + 一次大 GC，
  而结果只有几百个会话；现在用 `ROW_NUMBER()` 窗口函数一次取齐「会话 + 最后一条消息 + 未读数」，
  顺手删掉了 O(n²) 的手写冒泡排序
  - `COALESCE(device_id,'')`：`DeviceID` 列允许 NULL（字段引入前的历史数据），
    SQLite 里 `NULL <> ''` 为 NULL（假），不 COALESCE 会让这些老会话整条消失
  - 最后一条消息不能用 `MAX(created_at)` 回表 JOIN —— 同毫秒多条会等值命中多行，把会话数翻倍
- 实时通道：`GET /client/v1/events`（SSE），短信落库即推，支持 `Last-Event-ID` 断线补齐
  - 选 SSE 不选 WebSocket：只有单向下行（发短信是独立 POST），WS 的握手升级、掩码分帧、
    心跳清理全要自己写，而断线续传是 SSE 协议白送的
  - 推送挂在 `TextMessageService.Save` 的输出侧：一个 hook 点覆盖收信、发信、补发三条路径，
    且**先落库再推送**——反过来的话客户端收到通知去查库会查不到
  - 慢客户端**直接丢弃**并在下一帧补发 `reset`：发布发生在短信入库主路径上，
    绝不能让一条卡住的手机把入库堵住。宁可让它全量重拉，也不能阻塞
  - 断线补齐按 `(created_at, id)` 复合定位（event id 就是 message id），
    超过 200 条或断点消息被删 → 只发 `reset`，不发半截
  - 心跳用注释帧（`: keep-alive`）而非事件：发成事件会让不认识该类型的客户端去处理空载荷
  - 单帧写超时 15s（`http.ResponseController`），清掉半开连接；响应自动带 `X-Accel-Buffering: no`
  - **不做设备上下线事件**：现有代码没有设备状态变更的 hook 点，
    要做得先在 DeviceManager 里补状态回调，留给需要的时候再说
  - ⚠️ SSE 不解决 Android 后台通知：Doze 与厂商清理会掐掉息屏后的长连接，服务端无法阻止。
    定位是「前台时实时」，后台靠回到前台重连补拉 + 系统通知需接 FCM/厂商推送
- 管理台「安卓设备」页面（`/android`，侧栏在「开放接口」之后）：
  - 设备列表（型号 / 系统 / App 版本 / 设备 ID / 归属账号 / 最后活跃 / IP），可吊销、可删除；
    吊销保留审计（下次请求即 401），删除是物理删除（给测试机用）
  - 注册码列表最近 50 条，推导状态「可用 / 已使用 / 已过期」，可撤回
  - 生成后高亮区一次性显示完整注册码。**本版没有二维码**（要引 npm 依赖，先保证能用）
- 签名协议文档：`docs/安卓客户端接入协议.md`

---

## [1.6.4] — 2026-11-30

**定时备份 + 远端存储**。备份不再只能手动下载到本地：可以按 cron 自动跑，跑完直接推到
S3 兼容存储或 WebDAV 目录，本地只留 pre-restore 兜底。

- **定时**：5 段 cron（默认每天 03:00），可选「备份包含配置文件」，可设保留份数（默认 7）。
  一次导出、多目标上传——同一份快照推给所有启用的目标，不重复做 VACUUM。
- **S3 兼容**：AWS S3 / MinIO / 阿里云 OSS / 腾讯云 COS / 自建 oneoss 都走同一套 SigV4。
  支持自定义 endpoint（带不带 scheme 都行）、Region、路径风格（MinIO 必开）、目录前缀。
  Bucket 不存在会自动创建；「测试连接」会真写一个探针对象再删掉，避免只验到读权限。
- **WebDAV**：Nextcloud / 群晖 / 坚果云 / 自建都行，填根 URL + 账号密码 + 子目录即可。
- **远端管理**：每个目标可单独测试、查看远端备份列表、直接下载、从远端恢复（同样要二次输入密码）、删除。
- **执行记录**：最近 50 次（定时 + 手动）的成功/失败与每个目标的结果都留档，失败原因直接显示在页面上。

**凭据安全**：S3 SecretKey / WebDAV 密码用 AES-256-GCM 加密后存 properties 表，
密钥由 JWT Secret 派生（与开放接口的 AK/SK 同一套派生方式）——properties 表会进备份包，
明文落库等于把对象存储钥匙一起备份出去。副作用：换了 JWT Secret 后凭据解不开，页面会提示重填。

**依赖锁定**：minio-go 锁 v7.0.95（v7.4.x 要求 go 1.26，项目还在 1.25），WebDAV 用 studio-b12/gowebdav v0.13.0。

## [1.6.3] — 2026-11-30

**整机备份与恢复**。之前换卡、换机器、误删数据只能人肉 `cp app.db`；现在「备份恢复」页一键导出/导入——
一个 zip 里装 `meta.json` + `database/app.db` + 可选的 `config.yaml`。

- **导出**：用 SQLite 的 `VACUUM INTO` 生成一致性快照（不能直接拷 .db，运行中拷会拿到写了一半的页），
  连同 7 张表（properties / text_messages / scheduled_tasks / user_credentials / api_keys /
  sms_templates / api_send_logs）的行数写进 `meta.json`。
- **预检**：上传后先只看不动——解析元信息、比对表清单、列出可恢复表与警告（版本不一致、含敏感配置等）。
- **恢复**：`ATTACH` 备份库 + 单事务 `DELETE`/`INSERT`，失败整体回滚；恢复前自动落一份
  `pre-restore-*.zip`（保留最近 10 份）当后悔药。要求二次输入当前账号密码。
- **配置恢复**：只替换 `config.yaml` 的 `App:` 段（用户、JWT、串口设备、OIDC），
  `database` / `log` / `server` 段与注释原样保留——恢复配置不该顺手把部署参数一起改掉。
- 恢复数据库后主动清空 `PropertyService` 内存缓存，否则界面仍显示恢复前的通知渠道配置。

**两个必须记住的坑**：全局 `BodyLimit("64K")` 会把 512MB 的备份上传拦成一个没有线索的 413，
备份路由要 `Skipper` 掉；导入按「当前表 ∩ 备份表」的列交集拼 INSERT，
否则旧版本备份（少列）用 `SELECT *` 会列数不匹配直接失败。

**与单设备版（forwarder）互通**：备份包标识同为 `uart_sms_forwarder`、格式版本 1，恢复时按表取交集；
gateway 的备份恢复到 forwarder 会丢那 4 张多设备专有表，属预期。

## [1.6.2] — 2026-11-10

**浅色主题下有字落在自己底色的反面**：消息页头像、自己发的气泡、登录页侧栏，
前景色都被写死成 `text-white`。深色下 `surface-3` 是 `#10141a`，白字没事；
切到浅色后同一个 token 变成 `#f4f6f8`，于是「会话列表只剩色块、发出的消息只有气泡没有字」。
根因不是某个 class 写错，而是**底色 token 与前景色没有成对给**——改主题时只换了底、没换字。

- `fix` `Messages.tsx` 的 `AVATAR_TONES` 改为「底色 + 前景色」成对：
  `bg-brand text-brand-fg`（深色亮琥珀配深字、浅色压暗琥珀配白字）与
  `bg-surface-3 text-fg`（深色深底浅字、浅色浅底深字），两处调用点写死的 `text-white` 一并删掉。
- `fix` `Messages.tsx` 自己消息的气泡 `bg-surface-3 text-white` → `bg-surface-3 text-fg`，
  并补 `border-line-soft`：浅色下 `surface-3` 与气泡外的 `canvas` 只差几个色阶，没边框分不清气泡边界。
- `fix` `Login.tsx` 左侧视觉区 `<section>` 去掉 `text-white`（内部元素各自有 `text-fg-2` / `text-fg-3`），
  标题 `<h1>` 显式补 `text-fg`——它此前完全依赖父级继承，父级一改就跟着变白。
- `docs` 实测对比度（WCAG，正文 14px 需 4.5:1）：浅色正文 16.76:1、次要文字 5.64:1；
  深色正文 15.57:1、次要文字 6.16:1，两套主题均过 AA。
- `fix` 上一节那句「属预期」当场被自己打脸：`bg-err` 上写死的 `text-white`
  在深色下只有 **3.35:1**（`--err` = `#f85149` 是亮红），够 18px+ 大字，不够 14px 正文。
  根因与前几处同源——**底色 token 与前景色没有成对给**。新增 `--err-fg`：
  深色 `#12151a`（5.46:1）、浅色 `#ffffff`（5.90:1）。同一对颜色在两个主题里正好相反，
  这正是必须做成 token、不能写死的理由。
- `fix` `button.tsx` 的 `text-white` → `text-err-fg`，**并删掉 `dark:bg-destructive/60`**：
  60% 叠加把底色压成 `#9f3d3b`，深字放上去只剩 2.79:1，比不改还差——换成深字就必须同时去掉这层压暗。
  代价是深色下危险按钮从半透明暗红变实色亮红，视觉重量上升；危险操作本就该跳出来而不是藏在背景里，接受。
- `fix` `SmsResetPasswordCard.tsx` 按钮同步改 `text-err-fg hover:bg-err/90`，
  loading 圈 `border-white/40 border-t-white` → `border-err-fg/40 border-t-err-fg`（否则暗红底上一个白圈飘着）。
- `docs` 全仓库 `text-white` 归零（仅剩 `Messages.tsx` 里一条记录本次决策的历史注释）。
  实测：深色 `#f85149`+`#12151a` = 5.46:1、hover 叠底 `#e24c46` = 4.67:1；
  浅色 `#c0281c`+`#fff` = 5.90:1，两套主题均过 AA。

## [1.6.1] — 2026-11-10

**名字改了，通知里还是旧的**：1.6.0 动手做「设备自定义名称」（落 `properties`
表的覆盖层）时，界面、设备选择器、状态卡片都走了新名字，唯独推送没跟上——
新短信、来电、SIM 上下线、补发失败回执里给出去的 `{{device_name}}` 仍是
`config.yaml` 里的开机默认名。因为容器内该文件是只读挂载，界面改名根本写不回去，
于是「明明改了名，webhook 里还是配置里那个默认名」。

- `fix` `SerialService` 新增 `displayName()`，统一按
  **DB 自定义名 > config 的 Name > 设备 ID** 三级回退取值。
- `fix` 5 处推送 + 2 处日志全部改用 `displayName()`：
  `serial_handlers_sms.go`（新短信 / 转发失败）、`serial_handlers_call.go`（来电）、
  `serial_handlers_sim.go`（SIM 上下线）、`serial_pending.go`（补发与补发失败）。
- `fix` `DeviceManager.Initialize` 给每台设备注入名称解析器
  （`SetDisplayNameResolver`），改名立即生效、无需重启；注入时特意走
  `dm.displayName`（只碰 `nameMu`）而不是 `GetDeviceDisplayName`（要 `RLock dm.mu`，
  而此时正持写锁）。
- `test` 新增 `internal/service/device_display_name_test.go`：覆盖三级优先级、
  改名后 `displayName()` 立刻跟随、config 快照不被篡改，并用源码扫描做护栏，
  防止以后再把 `s.deviceConfig.Name` 写回推送点。

## [1.6.0] — 2026-11-09

**新卡自检答了「宿主机上多了一张卡」，这一版接着答「这张卡是哪张」**：新增 L1 模组探测——
对未被任何配置引用的端口发一次 `get_status`，实测出 AT 口、运营商、号码与信号，
并把结论直接写成能粘进 `config.yaml` 的片段。

- `feat` 新增 `internal/service/probe_service.go`（L1）：对自检报告里未被配置的模组，
  按 `:1.6 → :1.2 → :1.4 → 其余按号` 的顺序逐口试探——谁回 `status_response` 谁就是 AT 口。
  命中后给出运营商（IMSI 前 5 位 PLMN）、号码、ICCID、CSQ/RSRP、Lua 版本，
  以及带实测设备名的 Devices 片段（ID 从 USB 端口派生，撞号自动顺延为 `usb01_2`）。
- `feat` 三条安全约束，每条都对应一次真实事故场景：① 已配置端口一律拒绝探测——
  在跑的卡被 probe 会打成「重连中」，掉线期间的短信只能进补发队列；
  ② 同端口 30 秒冷却 + 全局串行——连点按钮会在同一 UART 上开两个 fd，读到交错数据；
  ③ 容器 `/dev` 里没有的节点直接跳过并说明原因，不白等满 2 秒超时。
- `feat` 新增 `POST /api/serial/probe`（`internal/handler/probe_handler.go`）：
  「卡不回话」是**正常业务结论**，走 200 + `success=false` + 逐口 `tried` 明细供排查；
  只有端口不存在（404）、已配置或已有探测在跑（409）、冷却中（429）才用 4xx，
  否则前端会把「这张卡没上电」误报成接口坏了。
- `feat` 自检卡片里的未配置模组新增「探测 AT 口」按钮：探测时转圈、结果就地展开
  （一句话结论 + 下一步 + 逐口试探记录），成功后多给一个「复制探测到的 config 片段」按钮——
  比自检给的片段多了实测的运营商与号码作设备名，加卡后不用再自己起名。
- `refactor` 运营商推断抽成 `operatorFromIMSI`（`internal/service/oper.go`），
  状态帧处理与探测共用同一份映射：两处各写一份，早晚出现「界面显示中国移动、
  探测结果显示 46000」，用户会以为插了两张卡。
- `fix` 探测失败不再被当成异常：`probeOnce` 用 `(nil, nil)` 表达「口能开但卡不回话」，
  与「连 open 都失败」分开，两种故障的下一步提示完全不同。
- `test` 新增 `probe_service_test.go`（14 个测试函数）：试探顺序与兜底命中、已配置拒绝、
  冷却与并发拒绝、容器内缺节点、切帧（噪声/半包/老固件裸 JSON）、命令帧格式、
  串口必关、ID 冲突顺延。为此把 `SelfCheckRunner` / `DeviceRegistry` / `PortOpener`
  三处依赖收成可注入接口——真实串口在 CI 与开发机上都不存在。

## [1.5.0] — 2026-11-09

**加卡之后不再靠人肉 `docker exec` 排查**：新增设备自检（L0 一致性体检），
只读比对「宿主机 by-path ↔ 容器 /dev ↔ config.yaml」，把「为什么看不到新卡」变成界面上一句结论。

- `feat` 新增 `internal/service/selfcheck_service.go`：扫描 /dev/serial/by-path 与
  /sys/class/tty，按物理 USB 端口（`usb-<bus>:<port>`）聚合成「模组」——三个 AirM2M
  模组 VID/PID/SerialNumber 完全相同，by-id 不可用，端口号是唯一能区分的依据。
  与 `config.yaml` 的 Devices 交叉比对，分出 `ok / not_mapped / missing_on_host /
  node_only / disabled / auto / invalid` 七种设备状态，外加「未被任何配置引用」的新模组。
- `feat` 新增 `GET /api/serial/selfcheck`（`internal/handler/selfcheck_handler.go`）：
  设备名走 `GetDeviceDisplayName`，保证体检结论里的名字和界面上一致。
- `feat` `SerialControl` 页新增「设备自检」卡片：问题按 error/warn 平铺、正常项可折叠、
  60 秒自动复检；发现未配置模组时直接给出**可复制的 `docker-compose.yml` devices 片段
  与 `config.yaml` Devices 片段**，不用手抄 by-path。
- `feat` 启动时跑一次自检并写日志（只读，不打开串口，不会和在跑的收发抢设备），
  加卡后重启容器即可在 `docker logs` 里看到结论。
- `fix` 复制按钮兼容内网 http 环境：非安全上下文下 `navigator.clipboard` 不可用，
  用 `execCommand` 兜底，否则这个功能在用户真实部署里是死的。
- `docs` 新增 `docs/新卡自检方案.md`：现状约束（config 只读挂载、容器 devices 创建时固定、
  /sys 与 /dev/serial 可见宿主机全部节点）、L0/L1/L2 能力分层、L1 的两种宿主机改法与取舍。

## [1.4.3] — 2026-11-06

**顶栏信号读数不再自相矛盾**：4G 用 RSRP 显示真实电平，CSQ 换算只作兜底，
并修掉了 `−-91dBm` 这种双负号和「无信号时显示 +85dBm」的荒谬读数。

- `fix` 顶栏 `主卡` 读数出现两个负号（`−-91dBm`）：渲染时手写了 `−` 前缀，
  而换算结果本身已带负号。改为只显示绝对值。
- `fix` CSQ 缺失/未知（`undefined`、0、99）时旧逻辑按 99 兜底，换算出
  `-113 + 198 = +85`，于是「没信号」被画成「+85dBm」。现在无效即显示 `—`。
- `feat` **优先显示 RSRP**：4G 下 `RSRP` 才是真实信号质量指标，顶栏数字改为
  RSRP（有则用），小字标注来源 `dBm RSRP`；无 RSRP 时回退 CSQ 换算并标 `dBm≈`
  表示估算值。CSQ 原始值（`11/31`）与百分比照旧保留。
- `feat` 后端 `DeviceStatus` 透传 `rsrp` 字段；`normalizeRsrp` 过滤掉模组未上报的
  占位值（Lua 侧 `mobile.rsrp()` 兜底 `-140`、未初始化为 `0`），避免把 -140dBm
  当成实测电平画出来。
- `docs` 顶栏信号逻辑集中到一处并注明口径：RSRP 有效区间 `(-140, -44) dBm`，
  CSQ 换算 `RSSI = -113 + 2×CSQ` 出自 3GPP 27.007（2G 口径，仅作近似）。

## [1.4.1] — 2026-11-06

**构建提速**：`Dockerfile.multi` 挂上 BuildKit 编译缓存，改代码后重新构建从
约 2 分钟降到几十秒。

- `build` `go mod download` 与 `go build` 两层都加了 `--mount=type=cache`
  （`/go/pkg/mod` + `/root/.cache/go-build`），缓存跨 build 持久化在构建机上。
- 起因：1.4.0 那次构建实测约 2 分钟，其中 `modernc.org/sqlite`（纯 Go 移植的 SQLite）
  单个包编译就要 1~2 分钟，而 BuildKit 在此期间**零输出**——看起来跟卡死一样，
  排查时确实误判过一次「任务卡住」。
- 缓存只影响编译速度，产物仍由 builder 阶段 `COPY` 出去，最终镜像里不含缓存目录。
- 未引入 `# syntax=docker/dockerfile:1`：那会额外拉取 docker/dockerfile 前端镜像，
  在受限网络里多一个失败点；Docker 内置前端已支持 cache mount。

## [1.4.0] — 2026-11-06

**卡掉线时不再让短信石沉大海**：离线期间提交的短信自动排队，卡恢复后补发；
掉线后长时间等不到上线消息时，主动补报一次真实状态。

- `feat` **离线补发队列**。提交发送时若「串口未连接 / 开了飞行模式 / 卡未注册」，
  短信不再直接判 `failed`，而是落库为 `pending` 并记下补发截止时间。
  卡恢复注册后由后台自动补发（每轮最多 5 条，条间留 2 秒间隔）。
  判「能不能发」只看这三个硬条件，不拿信号强度做门槛——信号弱不等于发不出去。
- `feat` **补发有效期 60 分钟**。超期未发出的 `pending` 会被判 `failed` 并推送一条
  汇总通知。不让离线一整夜的短信在第二天早上突然发出去——那时内容早已失效。
- `feat` **掉线兜底状态上报**。掉线通知送达后开始计时，**65 分钟**内若上线通知
  仍未送达，强制推一次「此刻真实的卡状态」（已恢复 / 仍在掉线，附持续时间）。
  留 5 分钟余量是为了让正常的成对通知先有机会发出，不制造重复消息。
  上线通知一旦送达即撤销该计时——成对闭环了就不必再补。
- `feat` 前端新增两个状态标识：`⏳ 待补发`（pending）、`? 结果未知`（unknown）。
  之前 unknown 在界面里什么都不显示，看不出「发出去了但没回执」。
- `fix` 进程重启时把卡在 `sending` 的补发记录退回 `pending`，避免中途崩溃导致
  记录永久卡死（既不再补发，也不会超期判失败）。
- `refactor` 状态迁移全部用「带前置条件的一条 UPDATE」实现（CAS 语义）。
  补发由「SIM 上线事件」和「后台巡检」两条路径触发，先查后改会重复发送。

> 已知边界：补发队列按设备隔离，补发只在该设备自己的后台巡检里跑；
> 上报「已送达」以通知渠道调用成功为准，单渠道失败时无法回退重试。

## [1.3.1] — 2026-11-06

**修掉一个会让告警静默的 bug**：掉线后很快恢复时，上线通知被掉线的冷却窗口吞掉。

- `fix` 上下线通知改为**按方向各自计时**。1.3.0 里两者共用一个
  `lastSimNotifyAt`，实测「飞行模式开关一次」的往返只有 **21 秒**
  （日志里两条相邻记录，间隔 21 秒），
  而冷却窗口是 90 秒 —— 上线通知落进同一个窗口直接被丢弃。
  掉线后很快恢复恰恰是最该完整成对的场景（一次中断的始末），
  共用计时器等于只报开头不报结束。
- `fix` 冷却窗口 90 秒 → 20 秒。模块重连抖动通常只持续数秒，20 秒足以压住；
  同时不会误伤真实的快速往返。
- `fix` 冷却跳过的日志由 `Debug` 提升到 `Info`。生产日志级别是 info，
  原先这一行看不见，只能靠现象反推原因。

## [1.3.0] — 2026-11-06

**SIM 卡上下线可以推送了**：卡注册上线/掉线时走「通知渠道」发一条通知，并给了一个总开关。

- `feat` 新增 SIM 上下线通知。判定条件是 `mobile.is_registered && mobile.sim_ready` ——
  只看 `is_registered` 不够：卡没插好时模块可能沿用上一次的注册状态，只有 `sim_ready`
  才代表「卡在位且可用」。每个状态帧（10 秒一次）与上一次比对，**只在翻转时**推送。
- `feat` 串口断开时补发一次掉线通知。状态帧只在设备在线时才有，设备整机掉电 /
  USB 松脱 / 卡被停机时上行是静默的，只靠状态帧会漏掉最常见的一类掉线。
- `feat` 通知内容：运营商、号码、ICCID（只露后 4 位）、CSQ 信号、是否漫游、时间。
  若掉线是由串口断开触发的，则写明「原因: 设备串口连接已断开」，不编造运营商与信号。
- `feat` 新增开关 `sim_status_notify`（property），放在「通知渠道」页顶部，
  **切换即时生效**，不与渠道的「保存配置」按钮绑定 —— 用户想关掉告警时，
  不该还要再点一次保存才能确认生效。配置缺失时按「开启」处理，避免老库升级后告警被静默。
- `fix` 防抖两处：同一设备 90 秒冷却；首个状态帧只建立基线不推送。
  否则模块重连会让状态帧反复翻转刷屏，服务重启也会误报一条「SIM 卡上线」。

## [1.2.5] — 2026-11-05

**计划任务页与全站视觉对齐**：修正页头、字号、颜色三处偏差，另修掉一个深色主题 bug。

- `fix`（bug）`ScheduledTasksConfig.tsx` 卡片头写死了
  `bg-gradient-to-br from-white to-surface/30` —— 全站唯一一处 `from-white`。
  浅色主题下看不出来，**深色主题下卡片头会从纯白渐变到深色，非常刺眼**。
  改为 `bg-surface-2`。
- `fix` 手写页头换成统一 `PageHeader`：原为 `text-2xl`（24px），且
  `bg-gradient-to-r from-brand to-brand bg-clip-text text-transparent` 首尾同色、
  渐变实际无效，还带着「打印/高对比度模式下文字消失」的风险。
  替换后统一为 22px + `tracking-[-0.02em]`，与其余 6 个页面一致。
- `fix` 字号回到全站基准。实测全站主力档位是 `text-xs`(12px) 77 处 +
  `text-sm`(14px) 46 处，`text-[10px]`/`[11px]` 等自定义 px 只是零星微调。
  真正的偏差只有三处大档：
  - 卡片标题 `text-base`(16px) → `text-sm`(14px)（全站 `CardTitle` 以 `text-sm` 为主）
  - 弹窗标题 `text-xl`(20px) → 组件默认 `text-lg`(18px)（其余 3 处 `<DialogTitle>` 均不带字号）
  - 页面标题 24px → 22px（由第一项 `PageHeader` 接管）
- `fix` 硬编码绿/红改成语义 token：`text-green-600` / `bg-green-50` /
  `text-red-600` / `bg-red-50` / `bg-green-500` →
  `text-ok` / `bg-ok/10` / `text-err` / `bg-err/10` / `bg-ok`；
  悬停态 `hover:bg-green-50 hover:border-green-300 hover:text-green-700` →
  `hover:bg-ok/10 hover:border-ok/40 hover:text-ok`，删除按钮 `hover:bg-red-700` →
  `hover:bg-err/90`，必填星号与内容提示统一到 `text-err`。
- `chore` `w-N h-N` → `size-N`（8 处），间隔天数与手机号改用 `.num`
  （等宽 + `tabular-nums`，数字不跳动）。

## [1.2.4] — 2026-11-05

**概览页手机端横向溢出的真正根因**：裸 `grid` 的隐式 track 宽度是 `auto`。

- `fix`（根因）`Dashboard.tsx` 双栏容器的 className 是
  `grid ... lg:grid-cols-[minmax(0,1fr)_380px]` —— **只在 `lg` 断点声明了列模板**。
  `<1024px` 时它是一个没有 `grid-template-columns` 的裸 `grid`，退化成
  **隐式单列、track 宽度 `auto`**，而 `auto` 由内容 max-content 决定，不会被压缩。
  `min-w-0` 只能约束容器自身，管不到 track 的 `auto` 尺寸 —— 所以之前几轮
  加 `min-w-0`、改 `minmax(0,1fr)`（都只写在 `lg` 里）全部无效。
  实测该容器在 390px 视口下被撑到 **852px**，`scrollWidth` 达 864。
- `fix` 补上 `grid-cols-1`（Tailwind 展开为 `repeat(1, minmax(0,1fr))`），
  track 才真正可收缩。修复后 390px 下 `scrollWidth` 由 864 → 390。
- `docs` 在该元素上方留了注释，说明「裸 grid 必须显式写 grid-cols-1」，
  避免以后有人把 `grid-cols-1` 当成冗余删掉。

> 为什么只有概览页出问题：其他页面根容器用的是 `flex`，flex 子项可被 `min-w-0`
> 收缩；只有概览页在手机断点用了裸 `grid`。

验证：CDP 设备模拟 320 / 360 / 390 / 414 / 430px 五档，注入长设备名 /
长运营商 / `+86` 号码 / 超长短信内容等极端数据后，
`scrollWidth` 全部等于视口宽，溢出元素 0 个。

## [1.2.3] — 2026-11-05

手机端概览页不再溢出：去掉两处硬约束，设备矩阵在窄屏改为卡片式。

- `fix`（根因）`index.css` 的 `html { min-width: 320px }` 与 `body { min-width: 320px }`
  是最直接的元凶：一旦有效 CSS 宽度低于 320px（小屏设备、系统字体放大、
  浏览器缩放），页面就被钉死在 320px 无法收缩，只能横向溢出。两处均已删除。
- `fix`（根因）`1fr` 默认 `min-width` 是 `auto` 而非 `0`，会被 `<input>` 的固有宽度
  撑破栅格。快捷发送改为 `minmax(0,1fr)`，主栅格补 `min-w-0`。
- `fix`（掩盖问题的兜底已撤）先前给 `app-content` 加的 `overflow-x-clip` 会把
  超宽内容直接裁掉，`scrollWidth` 反而看起来正常，等于把 bug 藏起来了。已移除。
- `refactor`（设备矩阵）窄屏从「7 列表格压成 3 列」改为**卡片式两行**：
  第一行 状态点 + 设备名 + 网络制式 + 最后活动，第二行 运营商 + 本机号码 + 信号。
  不再依赖任何固定列宽，窄到 280px 依然成立；桌面 ≥640px 仍是七列表格行。

验证：CDP 设备模拟 280 / 320 / 360 / 390 / 414 / 430px 六档，
`documentElement.scrollWidth` 全部等于视口宽，溢出元素 0 个。

## [1.2.2] — 2026-11-05

把顶栏那个「用户首字母头像」从装饰元素改成真正的账号菜单。

- `feat`（顶栏）头像改为按钮 + 下拉菜单，收纳三项：当前账号（完整用户名）、
  账号安全、退出登录。点击外部或按 `Esc` 关闭，补了 `aria-haspopup` /
  `aria-expanded` / `aria-label`，键盘可达。
- `fix`（可用性）此前该头像是个裸 `div`：没有 `onClick`、没有 `title`、没有 `role`，
  点击毫无反应，但位置上又完全符合「点头像出用户菜单」的惯例，属于典型的死元素。
  而真正的「退出登录」埋在侧边栏抽屉里、「账号安全」收在 rail 底部齿轮里。
  移动端最别扭：抽屉默认收起，要退出得先开抽屉，眼前那个头像却点不动。
- `refactor` 复用既有 `handleLogout`，不动后端与接口。

## [1.2.1] — 2026-11-05

概览页两处布局细节修复，不改接口、不改功能。

- `fix`（设备矩阵）列宽从固定 px 改为弹性 `fr` 分配：串口 / 运营商 / 本机号码 / 信号 / 最后活动
  按内容比例伸缩。运营商中文名与 11 位号码统一 `whitespace-nowrap`，不再折行挤成两行；
  串口 by-path 路径过长时 `truncate` + `title` 保留全值。
- `fix`（移动端）整体栅格补 `min-w-0`，快捷发送的 `1fr` 改为 `minmax(0,1fr)`。
  **根因**：`1fr` 的默认 `min-width` 是 `auto`，会被 input 的固有宽度撑破，
  这是窄屏横向溢出的真正来源，只加 `overflow` 掩盖不掉。
- `fix`（布局）`app-content` 加 `overflow-x-clip` 兜底，杜绝窄屏横向滚动条。
- `chy` 前端产物同步进 `web/embed_dir`（`go:embed` 的输入目录）。

验证：CDP 设备模拟 320 / 360 / 390px 三档实测，`documentElement.scrollWidth` 均等于视口宽。

## [1.2.0] — 2026-11-05

UI 全面重构：从「模板化白底后台」换成方案 A「NOC 驾驶舱」，并补上深浅双主题。

- `feat` 新增深/亮双主题（token 化）：`index.css` 用一套语义变量（canvas / surface / line /
  fg / brand / ok / warn / err / info），深色为默认值，JS 未执行时也不会闪白
- `feat` 新增三态主题切换 `<ThemeToggle/>`（亮色 / 跟随系统 / 深色），挂在顶栏读数带右端；
  接 `next-themes`（项目早就装了但一直没用），`defaultTheme="dark"`、`storageKey="uartsms-theme"`
- `refactor` `Layout` 从 248px 深蓝侧栏改为 56px 图标 rail（hover 出中文名）+ 顶部读数带
  （在线 / 今日 / 未读 / 主卡 / 异常），版本号移到 rail 底部竖排，仍指向 GitHub 仓库
- `refactor` `Dashboard` 改为设备矩阵表（状态灯 · 串口 · 运营商 · 号码 · 信号柱 · 最后活动）
  + 未读短信 + 快捷发送三段式；去掉 4 张等宽 KPI 卡片
- `refactor` 7 个页面全部清理硬编码颜色类（`bg-[#0b2a55]`、`text-emerald-600`、`rounded-2xl`…），
  统一走语义 token，暗色下不再漏白
- `fix` 接口示例代码块（`<pre>`）固定为深色 —— 这是「机器输出」，跟随主题反而难读
- `feat` 账号安全页底部显示 `v{APP_VERSION} · 仓库地址`，排障时可直接报版本

> 取舍：亮色的琥珀强调色压暗到 `#A05E00`（深色是 `#E9A227`），因为亮琥珀压白底只有 2.1:1，
> 不可用；两套色值同色相不同明度，切换时「品牌感」不变。

---

## [1.1.9] — 2026-11-04

账号安全页新增「短信重置密码」：一键生成随机新口令，用本机的 SIM 卡发到管理员手机上。
面向「人在外面、只能用手机操作」的场景——新密码直接躺在短信里，不用再去翻服务器配置。

- `feat` 新增 `POST /api/auth/password-reset/sms`：生成 16 位随机口令（`crypto/rand`，
  含大小写 + 数字）→ 通过指定设备发短信 → 成功后才覆盖数据库里的口令。
- `feat` 新增 `GET/PUT /api/auth/password-reset/phone`：安全手机号落到 `properties` 表
  （键 `password_reset_phone`）。**不能放 `config.yaml`**——容器内它是只读挂载，
  程序写不回去，改了也不即时生效。首次使用的号码在重置成功后自动记住。
- `feat` 前端账号安全页新增「短信重置密码」卡片：手机号 + 发送设备 + 二次确认弹窗。
  重置成功后清 token 并跳登录页（旧口令已失效）。
- `impl` `CredentialService` 抽出 `persistPassword`，并新增 `ResetPassword`（不校验旧口令）。
  普通改密仍走 `ChangePassword`——那条路必须校验旧口令，不能混用。
- `impl` 发送能力抽成 `SMSSender` 接口，让「发送失败时口令不变」这条承诺可被单元测试覆盖
  （真机发短信没法在测试里跑）。`*DeviceManager` 天然满足该接口。

**为什么坚持「先发短信、后落库」**：反过来写的话，一旦短信发不出去
（设备离线 / 卡欠费 / 号码填错），旧口令已经被覆盖，用户就被彻底锁在门外了。
当前实现里发送失败 = 口令保持原样，错误信息也明确写「密码未修改」。

**其它防护**：
- 同一账号 60 秒冷却期，防误点和脚本刷话费（设备层另有 `sendRateLimiters`）。
- 强制显式指定发送设备，不给「默认设备」兜底——多卡场景下随机挑一张可能挑到境外漫游卡，
  一条短信就是一条国际资费（与 `DeviceManager.SendSMS` 既有的立场一致）。
- 完整手机号不返回前端、不写日志，只回显 `138****8000` 形式；新口令不进日志、只走短信。
- 口令字符集剔除了 `0/O/1/l/I`——这串字符要从手机屏幕手抄到电脑上，一次看错就是一次登录失败。

**测试**：`password_gen_test.go`（长度 / 必含三类 / 无歧义字符 / 不重复）、
`password_reset_test.go`（成功路径改密生效、**发送失败不改密**、设备离线/不存在/号码非法/
缺设备/冷却期各拒绝一次、号码归一化与持久化、脱敏规则）。

## [1.1.8] — 2026-11-04

手机端短信中心修 bug：进页面就被锁在默认会话里，切换号卡的入口消失。

**根因**：`selectedConvKey` 在用户没点选过时会回落到 `conversations[0]`
（`peerSelection ?? conversations[0]`）。桌面端这是有意的「自动选中第一条」，
但移动端是「列表 / 详情」二选一布局，列表显隐由 `selectedPeer` 控制
（选中即 `hidden`）。于是进入页面就直接落到详情、列表被隐藏；
而返回按钮执行的是 `setPeerSelection(null)`，随即又被回落逻辑选回第一条，
**返回变成空操作**，用户被永久困在同一个会话里，看不到按号卡分组的列表。

- `fix` 自动回落改为**仅桌面端生效**：`peerSelection ?? (isDesktop && conversations[0] ? ... : null)`。
  移动端以「未选中」为初始态，先展示分组列表；点会话进详情、点返回回列表，
  可以自由在各号卡之间切换。
- `feat` 会话详情头部补上**当前所属的卡**（名称 + 在线状态点 + 消息数）。
  多卡共用一个界面，移动端切进详情后列表已隐藏，没有其他位置能看出正在用哪张卡通信。
- `impl` 新增 `web/src/lib/use-media-query.ts`：用 `useSyncExternalStore` 订阅
  `matchMedia`，而不是 `useState + useEffect`。两个原因——`matchMedia` 是外部可变源，
  订阅式读取语义才对，且不会出现首帧渲染错误值再纠正的闪烁；
  同时避开 `react-hooks/set-state-in-effect`（effect 内同步 setState 会级联渲染）。

**验证**：建了带 2 张卡 / 3 个会话（含两卡同号）的测试库，用 CDP 手机视口 390×844 实测。
修复前：初始 `list=none, detail=flex`，点返回后仍 `list=none, detail=flex`（卡住）。
修复后：初始 `list=flex(356px), detail=none`，点会话 → 详情、点返回 → 列表恢复，
可在卡1/卡2 会话间来回切换。

## [1.1.7] — 2026-11-03

短信中心：分组支持折叠，号码多时不用一路滚下去。

- `feat` 会话列表的主题分组头（按 SIM 卡/设备分组那一行）改为可点击按钮，
  点一下折叠/展开该组；左侧 `ChevronDown` 图标折叠时旋转 -90° 指右，
  150ms 过渡。带 `aria-expanded`，读屏能判断状态。
- `feat` 搜索框下方新增「N 个号码 · M 个会话」统计，右侧「全部折叠 / 全部展开」
  按钮联动所有分组（分组数 ≤1 时隐藏，省得白占一行）。
- `feat` 折叠后分组头下方显示「已折叠 N 个会话」，避免列表突然空一块让人以为没加载。
- `impl` 折叠状态用 `Set<string>` 存「已折叠的设备 ID」，默认空集 = 全部展开。
  `deviceId` 可能是空串（历史数据 / 已删设备），统一经 `groupKeyOf()` 映射成
  `__unknown__`，避免和真实 ID 撞键。
- `impl` 刻意**不做持久化**（不写 localStorage）：折叠是临时浏览状态，刷新恢复
  全展开更符合直觉；也不因折叠而清掉 `peerSelection`（正在读的会话不该被折叠动作打断）。
- `build` 版本号 bump 至 1.1.7（`web/src/lib/version.ts` + `internal/version/version.go`）。

---

## [1.1.6] — 2026-11-03

修 1.1.5 引入的「本机号码永远显示 —」：前后端字段命名不一致。

- `fix` 后端 `DeviceStatus` 的 JSON tag 是蛇形（`phone_number` / `is_roaming`），
  前端类型声明的是驼峰（`phoneNumber` / `isRoaming`），而 `apiClient` 是裸 `fetch`
  **不做任何字段名转换** → `device.phoneNumber` 永远 `undefined`，界面固定显示「—」。
  连带 `openPhoneDialog` 预填值也恒为空串，不输内容直接保存会误走「清除补录」分支，
  表现为「点补录就提示已清除」。
- `fix` 在 API 层统一映射：`getAllDevicesStatus` / `getDeviceStatus` 把后端原始
  响应经 `normalizeDeviceStatus` 转成前端驼峰结构；`setDevicePhoneNumber` 的返回值
  同步兼容 `phone_number` / `phoneNumber` 两种写法。
  改一处，串口控制 / 短信中心 / 仪表盘三个页面一起生效。
- `chore` 清空 `properties.device_phone_numbers` 的历史手工补录值：此前补录把 sms1 的号码
  打错了一位（与 SIM 实读值不一致），sms2（境外卡）又沿用了上一张卡的号码，
  结果两张卡的「本机号码」都不对。现在两张卡都回到「SIM 卡自动读取」，
  读不到时再手工补录。
- `build` 版本号 bump 至 1.1.6（`web/src/lib/version.ts` + `internal/version/version.go`）。

---

## [1.1.5] — 2026-11-03

多卡场景两处体验修正：本机号码可读/可补录，短信中心按卡分开看。

**1. 串口控制页的本机号码**

- `feat` 新增 `PUT /api/devices/:id/phone-number`：手工补录本机号码。
  背景是 `mobile.number(0)` 底层走 AT+CNUM 读 SIM 卡的 EF_MSISDN 字段——
  国内三大运营商会写，多数境外卡/漫游卡不写，返回空串不是 bug、改 Lua 也绕不过。
  所以给一条兜底路径：DB 覆盖号 > SIM MSISDN。
- `feat` 号码存 `properties` 表（`ID = device_phone_numbers`，值 `map[deviceID]number`），
  启动加载为覆盖层；`GetAllStatus` / `GetDeviceStatus` 都走 `displayPhoneNumber`，
  保证列表页与详情页一致。校验只允许数字、`+`、`-`、空格，按字符计长 ≤32；
  提交空串 = 清除补录、回退 SIM 读取值。先落库成功再更新内存，避免「重启后变回空」。
- `feat` 前端本机号码卡片右上角加铅笔按钮（hover/键盘聚焦显现），弹窗内补录，
  并 invalidate `allDevicesStatus` / `devices` 让短信中心的卡头一起刷新。

**2. 短信中心按卡分组**

- `feat` `Conversation` 新增 `deviceId`，会话唯一键从「对方号码」改为
  「设备 + 对方号码」：同一号码可能同时和两张卡有往来，只按号码聚合会把两条
  独立的通信线搅在一起。
- `feat` `GET /messages/conversations/:peer/messages` 与
  `DELETE /messages/conversations/:peer` 支持可选 `device_id`：
  带上只作用于该卡，不带维持旧行为（所有卡合并 / 全删）。
- `feat` 前端会话列表按设备分组，组头显示卡名 + 本机号码 + 在线状态 + 会话数，
  分组顺序跟 `devices` 配置顺序一致，历史数据（`deviceId` 为空）落「未标记设备」。
- `fix` 发送设备未手选时回落到「当前会话所属的卡」（`effectiveSendDeviceId`）——
  打开哪张卡的会话、回复就从哪张卡发出，避免忘选而回错卡产生国际资费；
  手选仍优先，切换会话不会覆盖用户的选择。
- `build` 版本号 bump 至 1.1.5（`web/src/lib/version.ts` + `internal/version/version.go`）。

---

## [1.1.4] — 2026-11-03

串口控制页支持修改 SIM 卡名称（界面上显示的「联通 A 卡」这类别名）。

- `feat` 新增 `PUT /api/devices/:id/name`，修改设备显示名称；`DeviceManager.RenameDevice`
  校验非空、按**字符**计长（≤32，中文不会被算成 3 倍），先落库成功再更新内存，
  避免「界面显示新名、重启后变回旧名」。
- `feat` 名称存 `properties` 表（`ID = device_names`，值 `map[deviceID]name`），
  启动时加载为覆盖层。**没有走 config.yaml**：容器内它是只读挂载，程序写不回去。
  优先级：DB 覆盖名 > `config.yaml` 的 `Name` > 设备 ID。
- `feat` 前端 `SerialControl` 设备卡片加铅笔按钮（桌面端 hover/键盘聚焦显现，
  触屏常显），弹窗内改名即时生效，并 invalidate `allDevicesStatus` 让消息页
  的设备下拉一起刷新。
- `fix` `GET /api/devices` 的 `name` 字段改走 `GetDeviceDisplayName`，
  此前直接读 `config.DeviceConfig.Name`，会导致列表页显示旧名。
- `build` 版本号 bump 至 1.1.4（`web/src/lib/version.ts` + `internal/version/version.go`）。

---

## [未发布]

构建链瘦身：CI 不再容器内重复构建前端，镜像默认只出 amd64。

- `build` `Dockerfile.multi` 新增 `WEB_PREBUILT`（默认 `1`）：直接 `go:embed`
  CI 已产出的 `web/embed_dir`，容器内不再 `apk add git nodejs npm` + `npm ci`。
  本地无预构建产物时传 `--build-arg WEB_PREBUILT=0` 走旧路径。
- `ci` `release.yml` 新增 `env.IMAGE_PLATFORMS`（默认 `linux/amd64`），
  需要 `linux/arm64` 时改一个变量即可（arm64 阶段走 QEMU，耗时数倍）。
- `ci` buildx builder 改为「有注册就复用、没有才创建」；act_runner 作业容器
  `~/.docker/buildx` 不持久需重建时，只删容器、保留 `*_state` 卷，
  使 buildkit 缓存跨版本复用（此前每版 `rm` + `create` 全丢缓存）。
- `docs` `docs/gitea-release.md`、`README.md` 同步镜像架构口径与踩坑记录。
- `build` **发版脚本增加串口硬校验**（2026-12-10 事故驱动）：`scripts/release.sh`
  预检要求远端 `docker-compose.yml` 含 `/dev/serial:/dev/serial:ro`，缺了直接 `die`；
  部署后把 `config.yaml` 里每个 `Devices[].Port` 拿进容器 `test -e` 逐个穿一遍，
  有一个不可访问就判发版失败。
  起因：1.11.1 升级时手工 `docker run` 重建容器漏了挂载与 `devices`，
  镜像对、`/health` 返回 200，但三张卡全部报「串口在宿主机上不存在」——
  服务是活的，功能是死的。**有 compose 就永远 `docker compose up -d`，别手搓 `docker run`。**

---

## [1.4.2] — 2026-11-06

**发版从「手敲十几条命令」变成一条命令**，Release 顺带挂上二进制包。

- `feat` 新增 `scripts/release.sh`（Makefile 入口 `make release`），把构建 → 部署 →
  健康验证 → 打 tag → 推送 → 建 Release 固化成 10 个阶段：预检、前端构建、
  源码同步、远端 `docker build`、打回滚点后切镜像、轮询 `/health` 验证（失败自动
  回滚）、打 tag、生成发布包、推送并上传附件、清理。`--dry-run` 能完整演练十步
  而不产生任何副作用。
- `feat` Release 现在挂 `linux/amd64` 二进制包与 `SHA256SUMS.txt`。二进制不是重新
  交叉编译的，而是从刚构建好的镜像里 `docker cp` 出来的——发布包与线上跑的可执行
  文件字节一致，构建机也不需要装 Go（部署机实测没有 `go`）。
- `fix` `.gitignore` 漏了 `bin/`，交叉编译的中间产物会出现在 `git status` 里，
  有误提交 23 MB 二进制的风险。
- `docs` README 第 6 节重写：10 阶段表、参数表、环境变量表，并记下两个本机坑
  ——OpenSSH 不读 `$HOME/.ssh/config`；工作区不干净时拒绝发版的原因。

## [1.1.3] — 2026-11-03

补齐版本号治理，防止再出现「显示的版本 ≠ 实际代码」。

- `feat` 新增 `CHANGELOG.md`（本文件），回溯记录 1.0.0 → 1.1.3 全部版本
- `feat` `scripts/check_version.py` 升级：除前后端一致性外，
  还检查 **CHANGELOG 里有当前版本号的一节**（漏写记录 = 检查失败）
- `feat` 新增 `--bump x.y.z`：一条命令同时改前端 `APP_VERSION`、
  后端 `Version` 默认值、并在 CHANGELOG 插入占位节，三者不会再各改各的
- `feat` `--print`：给 `make version` 用，构建脚本可读当前版本号

## [1.1.2] — 2026-11-03

侧边栏版本号变成 GitHub 仓库入口。

- `feat` 版本号补回 `UART SMS Gateway` 全称，并链接到 GitHub 仓库
  （`target=_blank` + `rel="noopener noreferrer"`；仓库地址抽到 `APP_REPO_URL`）
- 提交：`09c826c`

## [1.1.1] — 2026-11-03

修侧边栏布局溢出。

- `fix` 版本号与「退出登录」并排时把按钮挤出 248px 侧栏 → 改为上下两行，
  版本号独占一行居中；文本临时缩为 `vX.Y.Z`（1.1.2 起恢复全称，一行放得下）
- 提交：`a9f06a3`

## [1.1.0] — 2026-11-03

侧边栏终于显示真实版本号。

- `feat` 原来读后端 `/api/version`，而 `internal/version.Version` 默认是 `dev`，
  只有 make/CI 用 `-ldflags` 注入才有值 —— Dockerfile 走的是裸 `go build`，
  所以 Docker 部署的实例侧边栏永远是 `DEV`。改为前端构建期常量
  `web/src/lib/version.ts:APP_VERSION`，后端默认值同步改掉
- `feat` 新增 `scripts/check_version.py`（比对前后端版本号）+ `make check-version`，
  并挂到 `build-web` / `build-server` / `build-servers` 前置与 CI 第一步
- 提交：`2258149`

## [1.0.3] — 2026-11-03

构建链在国内网络可用。

- `build` `Dockerfile.multi` 的 `GOPROXY` / npm registry 改成 build-arg，
  默认走 `goproxy.cn` / `npmmirror`（部署机上 `proxy.golang.org` 直接 EOF，
  导致 `go mod download` 失败、镜像构建挂掉）
- 提交：`db43696`

## [1.0.2] — 2026-11-03

构建可复现 + 补实测记录。

- `fix` **前端构建不可复现**：Tailwind v4 自动扫描项目目录（只跳过 `.gitignore`），
  把入库的 `web/embed_dir` 当源码再扫，CSS 从 72 kB 涨到 84 kB（历史上到 105 kB）。
  `index.css` 加 `@source not "../embed_dir"` / `"../dist"`
- `fix` **日志注入**：`zap.String("scheme", parts[0])` 里 `parts[0]` 客户端可控，
  可塞 `\r\n` 污染日志 → 改 `zap.Bool("bearer_scheme", ...)`
- `docs` `FIXES-2026-11-01.md` 补「端到端实测」20 项；README 补「安全加固记录」
  （哪些报告建议采纳、哪些判断错误未采纳）
- 提交：`dc8a9d2`、`131a22b`、`0bae1d4`、`f4e0fe5`

## [1.0.1] — 2026-11-03

第三方安全评估报告的修复批次。

- `P0` **JWT Secret 换钥炸弹**：`Secret` 留空时每次启动生成随机 uuid，而它同时
  是 AK/SK 密文的派生源 → 重启一次库里所有 `SecretEnc` 永久解不开。
  改为生成 32 字节随机值落盘 `data/.jwt_secret`（0600）复用
- `P0` 真实手机号 / 内网 IP / 部署路径从仓库移除（示例值替换）
- `P1` JWT 中间件不再打印 `Authorization` 原文
- `P1` 登录接口新增限流（IP+账号 5 次 / IP 跨账号 20 次 → 锁 5 分钟，429 + `Retry-After`）
- `P1` Dockerfile / Makefile 强制 `dist → embed_dir`，并把 `prepare-embed` 设为前置依赖
- `P2` `BodyLimit 64K`、`ReadHeaderTimeout 10s`、`IdleTimeout 60s`、
  `/openapi` 前端路由 404 修复、AK 枚举统一「认证失败」、SQLite WAL 示例、
  新增 CI（`go vet` + `go test` + 前端 lint + build）
- 提交：`a2de051`

## [1.0.0] — 2026-11-02

首个正式发布版：多设备内核 + AK/SK 开放接口 + 账号安全页 + UI 重做。

- 详见 `RELEASE_v1.0.0.md`
