# 数据新鲜度工作台（freshness-hub）

一个单文件二进制程序：连接 MySQL / PostgreSQL / SQL Server，勾选要监控的表和时间列并设置阈值，在 Web 看板上实时展示每张表「最新一条数据距现在过了多久」，异常时通过企业微信机器人 / 邮件推送告警。

- Go 单文件，Windows / Linux 通用；内置 Web 工作台页面（看板 + 配置管理），默认只监听 `127.0.0.1:17080`
- 看板 4 列卡片、每秒走秒、顶部 KPI 点击筛选（全部 / 正常 / 延迟 / 超时 / 无数据 / 出错）
- 监控项自定义分组：支持分组增删改、单个/批量分组、看板按组筛选并与 KPI 状态筛选联动
- 每库连接数可配置，默认只占 1 条连接，适合不能随便动连接数的业务库
- 访问口令：查看看板无需口令，进入「配置管理」才需要口令
- 告警推送：企业微信机器人 + SMTP 邮件，支持首次异常 / 状态升级 / 持续异常重复提醒 / 恢复通知
- Windows 托盘运行（无控制台窗口，专属应用图标），支持开机自启动；Linux 支持 systemd
- 配置保存在数据目录的 `config.json`，数据库密码、Webhook Key、SMTP 口令均使用本机密钥加密存储

![监控看板](docs/preview-dashboard.png)

## 功能说明

### 监控看板

- 每张表一张卡片：状态标签、最新数据时间、距今多久（每秒实时走秒）、阈值、检测时间。
- 「距今」按**数据库服务器自身时间**计算（MySQL `NOW()`、PostgreSQL `now()`、SQL Server `GETDATE()`），不受运行机器时钟偏差影响；检测结果按监控项逐项流式刷新。
- 顶部 KPI 标签同时是筛选按钮：点击「正常 / 延迟 / 超时 / 无数据 / 出错」只看对应状态卡片，再点一次或点「全部」恢复；筛选下没有卡片时显示空态提示和「显示全部状态」按钮。
- **分组筛选**（位于 KPI 行下方、卡片列表上方）：
  - 当存在自定义分组或「未分组」监控项时自动显示，标签包含「全部」、各自定义分组（带数量）以及有未分组项时的「未分组」。
  - 点击分组只看该组卡片，并同步把顶部 KPI 的数字统计收敛到当前分组内；在组内再点 KPI 状态标签即可做「分组 × 状态」叠加筛选（切换分组自动回到「全部状态」）。
  - 卡片在查看「全部」分组时也会显示所属分组小标签；分组选择会被当前浏览器会话记住（F5 刷新不丢失），分组被删除后自动回到「全部」。
  - 分组数据随公开的 `GET /api/status` 下发，因此在局域网看板上**按组筛选无需口令**。

![分组筛选](docs/preview-group-filter.png)
- 后台按检测间隔自动检测，页面读取缓存结果；点「立即检测」立刻重查一次。

| 状态 | 条件 |
| --- | --- |
| 正常 | 距今 ≤ 延迟阈值 |
| 延迟 | 延迟阈值 < 距今 ≤ 超时阈值 |
| 超时 | 距今 > 超时阈值 |
| 无数据 | 表为空（`MAX(时间列)` 为 NULL） |
| 查询出错 | 连接失败、表/列不存在、权限不足等，卡片上显示具体错误 |

### 配置管理

![配置管理](docs/preview-config.png)

- **数据库连接**：MySQL / PostgreSQL / SQL Server；支持「测试连接」「选表监控」（选表 → 选时间列 → 填阈值）。
- **监控项**：可改名称、所属分组、延迟阈值、超时阈值，可单独启用 / 停用。

#### 监控项自定义分组

![分组管理](docs/preview-group-manage.png)

分组归属监控项本身（持久化在 `data/config.json` 的 `monitors[].group`），一个监控项属于一个自定义分组，留空即为「未分组」：

1. **分组管理**（监控项面板右上角）：新建分组、重命名、删除分组（最长 40 字，不可重名）。重命名会立即同步组内所有监控项；删除分组只把组内监控项移回「未分组」，**不会删除监控项**，已持久化在 `config.groups` 里但暂时 0 项的分组也会保留。
2. **单个设置**：点监控项「编辑」或在「选表监控 → 添加监控」时，在「所属分组」输入新名称（自动创建分组）或从下拉提示选择已有分组；清空即取消分组。
3. **批量设置**：勾选监控项左侧复选框（支持表头全选），在上方输入或选择目标分组后点「应用到所选」；输入留空点应用则批量取消分组。
4. 分组的新建、重命名、删除、批量调整都属于配置修改，**受访问口令保护**；分组变化无需等慢查询跑完，下一次状态刷新立即生效。
- **检测设置与访问**：检测间隔、单次查询超时、监听地址、访问口令，保存后立即生效。
- **连接池配置**（每个连接单独设置）：最大连接数（1~8，默认 1）、空闲连接数、连接寿命、空闲回收。同一数据库同时最多执行「最大连接数」条查询，其余监控项排队；默认 1 条即完全串行，对业务库压力最小，想加快检测可设 2。

### 访问口令与局域网访问

- 默认监听 `127.0.0.1:17080`，仅本机可访问；在「检测设置与访问 → 监听地址」改为 `0.0.0.0:17080` 并保存即可通过本机 IP 在局域网访问（需在系统防火墙放行端口）。
- 设置访问口令后：**看板查看（页面 + `GET /api/status`）无需口令**；进入「配置管理」或点「立即检测」时弹出登录框，验证后才可修改配置、测试连接、发送测试消息等。未设置口令时不做校验。
- 口令以 HMAC-SHA256 形式存放在配置里，不存明文；登录态是 30 天有效的 HttpOnly Cookie。

### 告警推送配置

![告警推送配置](docs/preview-alert.png)

在「配置管理 → 告警推送配置」里设置，保存后立即生效，无需重启：

- **企业微信机器人**：填群机器人 Webhook 里的 `key=` 后面那段（也可直接粘贴完整 Webhook 地址，自动提取 key）。支持「发送测试」。
- **邮件（SMTP）**：SMTP 服务器、端口（465 为隐式 TLS，587/25 自动尝试 STARTTLS）、账号、口令/授权码、发件人、收件人（逗号分隔，可多个）；内网自签证书可勾选「跳过 TLS 证书校验」。支持「发送测试」。
- **触发条件**：总开关；延迟 / 超时 / 无数据 / 查询出错 四类状态可分别勾选；可开启「恢复通知」；「持续异常重复提醒」按分钟设置（默认 120，0 表示只提醒一次）。
- 每轮检测结束后汇总评估：首次发现异常、状态升级（如延迟→超时）、持续异常到重复提醒间隔、恢复正常时各推送一次；同一轮的多项变化合并成一条消息；推送失败时下一轮检测自动重试。
- Webhook Key 与 SMTP 口令以 AES-256-GCM 加密存放在 `config.json`，页面只显示掩码（如 `****9415`）。

## 快速开始

### Windows

```powershell
# 前台运行（托盘模式，无控制台窗口）
.\freshness-hub-windows-amd64.exe run

# 命令行管理开机自启动（写入 HKCU\...\Run，无需管理员）
.\freshness-hub-windows-amd64.exe autostart on
.\freshness-hub-windows-amd64.exe autostart off

# 安装 / 卸载为 Windows 服务（需管理员身份运行）
.\freshness-hub-windows-amd64.exe install
.\freshness-hub-windows-amd64.exe uninstall
```

- 默认以托盘方式运行：右键托盘图标可「打开看板」「开机自启动」「退出」；双击托盘图标打开看板。
- 启动后浏览器访问 `http://127.0.0.1:17080`。

### Linux

```bash
chmod +x freshness-hub-linux-amd64

# 前台运行
./freshness-hub-linux-amd64 run

# 安装为 systemd 服务（需 root）
sudo ./freshness-hub-linux-amd64 install
sudo ./freshness-hub-linux-amd64 uninstall
```

### 命令行参数

| 参数 | 说明 | 默认值 |
| --- | --- | --- |
| `-data` | 数据目录（`config.json`、`secret.key`、日志） | 程序所在目录的 `data/` |
| `-addr` | 监听地址（仅本次启动有效，优先于配置） | 取配置里的 `127.0.0.1:17080` |
| `-version` | 显示版本号 | — |

> 要让监听地址持久生效，请在「配置管理 → 检测设置与访问」里修改并保存（保存后立即热切换，无需重启）。

## 使用流程

1. 打开 `http://127.0.0.1:17080`，切到「配置管理」（启用口令后需先验证）。
2. 点「+ 新增连接」：选数据库类型，填主机、端口、数据库名、用户名、密码，可先「测试连接」再保存。建议使用只读账号；业务库压力敏感时连接数保持默认 1。
3. 在连接那一行点「选表监控」：左侧选择表，右侧选择一个日期时间类型的列，填写延迟阈值与超时阈值（分钟），点「添加监控」。
4. 回到「监控看板」：每张表一张卡片，点击顶部 KPI 可按状态快速筛选；设置了分组后还可在 KPI 下方的分组栏按组筛选并与 KPI 叠加。
5. 需要告警时，在「告警推送配置」里填企业微信 Key / SMTP，点「发送测试」确认收到，再「保存告警设置」并勾选「启用告警推送」。

## 安全说明

- 默认只监听 `127.0.0.1`。改为 `0.0.0.0` 暴露到局域网时，建议同时设置访问口令。
- 只执行预置的元数据查询和 `SELECT MAX(时间列)`，不接受外部传入任意 SQL；表名、列名在拼接前做标识符转义。
- 数据库密码、企业微信 Webhook Key、SMTP 口令均以 AES-256-GCM 加密存放在 `data/config.json`，密钥为数据目录下的 `secret.key`。迁移或备份时请把 `data/` 整个目录一起带走，并妥善保管 `secret.key`。
- 日志与配置中不记录明文口令；页面接口返回的密钥均为掩码。

## 接口一览（页面内部使用）

| 方法 | 路径 | 说明 | 口令 |
| --- | --- | --- | --- |
| GET | `/api/status` | 看板状态（含服务端时间、`groups` 与每项 `group`） | 公开 |
| POST | `/api/check` | 立即检测一次 | 需要 |
| GET/POST | `/api/connections` | 连接列表 / 新增或修改连接 | 需要 |
| POST | `/api/connections/test` | 测试连接 | 需要 |
| DELETE | `/api/connections/{id}` | 删除连接（连带其监控项） | 需要 |
| GET | `/api/connections/{id}/tables` | 列出库中的表 | 需要 |
| GET | `/api/connections/{id}/columns?schema=&table=` | 列出表的时间列 | 需要 |
| GET/POST | `/api/monitors` | 监控项列表 / 新增（可带 `group`） | 需要 |
| PUT/DELETE | `/api/monitors/{id}` | 修改名称/阈值/启停/`group`（`""` 取消分组）/ 删除 | 需要 |
| POST | `/api/monitors/batch-group` | 批量设置分组：`{"ids":[...],"group":"..."}`（空组名=未分组） | 需要 |
| GET/POST | `/api/groups` | 分组列表 / 新建分组 `{"name":"..."}` | 需要 |
| PUT/DELETE | `/api/groups/{name}` | 重命名分组 `{"name":"新名"}`（同步组内监控项）/ 删除分组（监控项移回未分组） | 需要 |
| GET/PUT | `/api/settings` | 检测设置、监听地址、访问口令、告警推送配置 | 需要 |
| POST | `/api/alerts/test` | 发送告警测试消息（`{"channel":"wecom"\|"email"\|"all"}`） | 需要 |
| GET | `/api/auth` | 查询是否需要口令及当前是否已登录 | 公开 |
| POST | `/api/login` / `/api/logout` | 登录 / 退出 | 公开 |

## 目录结构

```
freshness-hub/
├── main.go              入口与子命令（run / autostart / install / uninstall / version）、监听热切换
├── config.go            配置读写、密码/密钥加解密、设置与告警配置更新
├── db.go                MySQL / PostgreSQL / SQL Server 连接与元数据查询
├── checker.go           定时检测、结果缓存、逐项流式更新
├── alert.go             状态变化评估与告警推送（企业微信机器人 / SMTP 邮件）
├── alert_test.go        告警链路单元测试（本地假 SMTP + 模拟企业微信接口）
├── group_test.go        自定义分组单元测试（持久化重读、批量/重命名/删除、口令保护与公开 status）
├── api.go               HTTP API、静态资源、口令中间件
├── tray_windows.go      Windows 托盘、自启动、嵌入应用图标
├── service_windows.go   Windows 服务安装/卸载
├── service_linux.go     Linux systemd 安装/卸载
├── app_other.go         非 Windows 平台占位实现
├── web/                 内嵌前端（index.html / app.js / style.css）
├── assets/app.ico       多尺寸应用图标（嵌入 exe 与托盘）
├── tools/mkico/         PNG → 多尺寸 ICO 打包工具
├── scripts/             构建、图标资源生成、测试脚本
├── docs/                预览截图
└── dist/                构建输出（不纳入版本库）
```

## 从源码构建

构建依赖 Go 1.21+；以下脚本在 WSL / Linux 下使用本地 Go 工具链与模块缓存离线构建：

```bash
# 运行测试（go vet + 单元测试）
bash scripts/test-wsl.sh

# 生成图标：PNG → app.ico → Windows 资源文件 rsrc_windows_amd64.syso
bash scripts/make-ico.sh
bash scripts/make-rsrc.sh

# 编译 Linux 与 Windows（windows 版 -H=windowsgui，无控制台窗口）
bash scripts/build-wsl.sh
```

输出位于 `dist/freshness-hub-windows-amd64.exe` 与 `dist/freshness-hub-linux-amd64`。`rsrc_windows_amd64.syso` 已随仓库提供；修改图标后重新执行 `make-ico.sh` 与 `make-rsrc.sh` 即可。