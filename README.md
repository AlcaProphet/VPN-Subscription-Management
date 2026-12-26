# VPN 订阅管理系统

<p align="center">
  <b>自托管 · 轻量 · 一键部署</b> —— 给团队用的 VPN 订阅分发面板，一个容器搞定全部。
</p>

<p align="center">
  <img src="https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white" alt="Go"/>
  <img src="https://img.shields.io/badge/Vue-3-42b883?logo=vuedotjs&logoColor=white" alt="Vue 3"/>
  <img src="https://img.shields.io/badge/SQLite-嵌入式-003B57" alt="SQLite"/>
  <img src="https://img.shields.io/badge/Docker-单容器-2496ED?logo=docker&logoColor=white" alt="Docker"/>
  <img src="https://img.shields.io/badge/认证-OIDC%20%2B%20本地-8b5cf6" alt="Auth"/>
</p>

> 简单说：把订阅链接「集中管理、一键分发」的网页工具。管理员上传一次订阅配置，成员打开网页点一下「一键导入」，客户端（Clash / v2rayNG / Shadowrocket 等）自动完成配置，再也不用手动复制粘贴。

---

## 目录

- [功能特性](#功能特性)
- [快速开始（一键部署）](#快速开始一键部署)
- [日常使用](#日常使用)
- [备份与升级](#备份与升级)
- [常见问题 FAQ](#常见问题-faq)
- [高级运维](#高级运维)
- [技术栈](#技术栈)
- [本地部署与开发](#本地部署与开发)

---

## 功能特性

### 📦 订阅集中管理

按平台（Clash Verge / v2rayNG / Shadowrocket…）维护订阅池，支持**文件上传**与**文本编辑**两种方式创建订阅，每份保留最多 **5 个历史版本**，可随时预览、切换、回滚。

![订阅管理](docs/screenshots/03-admin-subscriptions.png)

### 🔗 一键导入与长期链接

成员登录主页即可看到分配给自己的订阅，点「**一键导入**」自动唤起客户端，或「**复制链接**」手动粘贴。链接**长期有效**，客户端定时自动拉取最新配置——管理员更新一次，全员即时生效，无需重新登录。

![成员主页](docs/screenshots/02-home.jpg)

### 🔐 认证与权限

- **双认证并存**：本地账号（邮箱 + 密码）与 OIDC 单点登录（Keycloak / Auth0 / 通用 OIDC）
- **用户组分发**：订阅按组分配，还可为「特定用户 + 特定平台」单独上传自定义订阅覆盖
- **独立分享订阅**：不绑定用户的公开链接，适合临时访客，可随时刷新 / 吊销
- **完整访问日志**：记录全部下载请求，保留 90 天自动清理

登录页 | 用户管理
:---:|:---:
![登录页](docs/screenshots/01-login.png) | ![用户管理](docs/screenshots/04-admin-users.png)

### ⚙️ 面板配置中心

认证开关、验证码（reCAPTCHA / Turnstile）、SMTP 邮件、站点名称与 ICON、速率限制、日志级别、公告页脚、**一键备份下载**……全部在面板可视化配置，无需改任何配置文件。

![面板配置](docs/screenshots/05-admin-settings.png)

---

## 快速开始（一键部署）

> ⏱️ 全程大约 5 分钟。前提：已安装 Docker（含 Docker Compose）。

> ⚠️ **首次 Setup 完成并注册管理员之前，不要把服务暴露到公网。** 公网部署请先仅绑定 `127.0.0.1`，完成 Setup 后再开放反代接入。

### 第 1 步：一键启动（ghcr.io 预构建镜像）

新建 `docker-compose.yml`，粘贴以下内容：

```yaml
services:
  vpn-sub:
    image: ghcr.io/alcaprophet/vpnmanagement:latest   # 官方预构建镜像，秒级拉取
    ports:
      - "8080:8080"
    volumes:
      - vpn-data:/data          # 全部数据持久化到数据卷
    restart: unless-stopped

volumes:
  vpn-data:
```

启动：

```bash
docker compose up -d
```

> 极简方式（不想用 compose 时）：`docker run -d --name vpn-sub -p 8080:8080 -v vpn-data:/data ghcr.io/alcaprophet/vpnmanagement:latest`

### 第 2 步：完成首次配置

浏览器访问 **http://服务器IP:8080**（本机则访问 http://localhost:8080），自动进入 Setup 引导，只需 3 步：

**① 选择「快速开始」（推荐，零配置）**

![Setup 第一步](docs/screenshots/06-setup-step1.png)

**② 确认使用本地账号模式**

![Setup 第二步](docs/screenshots/07-setup-confirm.png)

**③ 配置完成，前往登录**

![Setup 第三步](docs/screenshots/08-setup-complete.png)

### 第 3 步：注册管理员账号

点击「前往登录」→ 注册（用户名 / 邮箱 / 密码）→ 完成。**第一个注册的用户自动成为管理员**，请部署者本人立即注册。

---

## 日常使用

### 管理员：上传订阅

1. 右上角「**管理面板**」→「订阅」→「新建订阅」
2. 选择平台 → 上传订阅配置文件（或粘贴文本）→ 分配用户组 → 保存

> 更新配置：编辑该订阅重新上传即可生成新版本，「版本管理」里可随时回滚（最多保留 5 个）。

### 成员：一键导入订阅

1. 打开系统网址 → 登录
2. 找到对应平台的订阅卡片 → 点击「**一键导入**」（自动唤起已安装的客户端），或「**复制链接**」在客户端粘贴导入

### 管理员：配置服务器剩余流量

基础模式下，打开「管理面板 → 面板配置 → 运行与安全 → 服务器剩余流量」。在「主机绑定」点击「添加主机」，选择平台并填写显示名称。Bandwagon 填写 VEID 和 API Key，V.PS 填写 Service ID 并选择已有账号，或新建账号并填写 Refresh Token。同一 V.PS 账号可以绑定多台主机。点击「保存」完成绑定，随后可单独开启主机采集。

- 「启用自动采集」控制后台采集，周期默认 15 分钟，可设为 5–1440 分钟。「成员首页展示」独立控制成员能否看到数据。暂停采集时，首页仍可显示上次成功值和采集时间。
- 「立即采集」提交后台任务，页面会自动更新结果。上游暂时不可用时，检查应用容器到服务商的网络，再重试。凭据被拒绝时，核对实例标识，更新原主机的 API Key 或原 V.PS 账号的 Refresh Token，再对主机执行采集。V.PS 轮换凭据应由一个采集方使用。
- Bandwagon 显示已用、总量和余量，单位为 GiB。V.PS 显示余量，单位为 GB。开启「余量折半」后，页面将余量标为 50% 估算。

---

## 备份与升级

### 整站备份

Production 站点通过「管理面板 → 面板配置 → 数据管理 → 整站备份」生成 `.vpnbackup`。文件包含 SQLite 一致性快照、各版本内容和受管公开资源。手动备份默认使用在线快照和密码加密，可选择维护快照，短暂停止业务请求与后台写入。作业就绪后从同源 HTTPS 入口下载，手动产物自发布起保留 24 小时。

定时备份使用在线快照，可设置五段 Cron、IANA 时区和 1～365 天的保留期。明文包含用户资料、下载 Token 和系统密钥。两种封装都保存定时备份密码的业务密文，能解包且持有站点密钥的人也能读取该密码。加密文件与解锁密码分开保管。

产物和索引位于私有目录 `/data/.backups`（裸机为 `$DATA_DIR/.backups`）。应用身份须能写入，目录权限须为 `0700`。如需独立存储，将预先配置为应用身份所有的目录或数据卷挂载到 `/data/.backups`。默认容器应用身份为 `10001:10001`，自定义身份以实际业务 UID/GID 为准。业务卷至少预留 256 MiB 空间，独立备份卷另预留 128 MiB，并为快照、归档及恢复的阶段峰值留出空间。恢复工作区 `/data/.restore` 必须与业务文件支持同卷改名。

### 迁移与 Setup 恢复

1. 在源站生成并下载 `.vpnbackup`。在空白数据卷上启动目标 Production 容器，配置同源 HTTPS 入口后进入「Setup → 整站恢复」。首次空库和清空后的空库均可恢复。若开窗或提交报告已有数据冲突，核对提示中的业务表或残留目录，处理后重试或改用新的空卷。
2. 从目标 Compose 项目目录，以实际应用身份开窗并取得一次性操作码。默认容器身份的完整命令如下。

   ```bash
   docker compose exec --user 10001:10001 vpn-sub /server restore open
   ```

   窗口有效期为 4 小时，操作码 10 分钟内可用且只能兑换一次。尚未兑换时可用 `restore issue` 换码，已有操作需重新授权时用 `restore reauthorize`，主动关闭窗口用 `restore close`。取消恢复后，部署者可重新开窗，操作者刷新原 Setup 页面即可输入新操作码。裸机用服务用户在相同 `DATA_DIR` 下执行 `./server restore <动作>`。
3. 在目标 HTTPS 入口输入操作码，选择原备份文件，按需输入备份密码及修正站点或回调地址。只有 OIDC 可用时，原管理员需在目标入口完成 OIDC 验证，提供方须登记实际回调地址（含反代前缀）。提交后等待 Setup 显示恢复完成及业务就绪，再用原账号登录。
4. 恢复后，后台任务等待管理员接管。先停用源站原任务或下线源站，再在目标管理端确认接管，核对恢复的备份计划、私有目录、素材池与采集设置。长效下载 Token 随业务迁移，原登录会话需要重新建立。

上传文件上限为 1 GiB，目标会按可用空间下调。反代按实际上传上限放行原始请求体，上传关闭请求缓冲并允许持久传输，下载关闭响应缓冲。应用限制单次上传 3 小时、无进展 30 秒及持续传输最低平均 64 KiB/s。反代及上游网关还应放行相应体积和时限。带外部路径前缀时由可信反代剥离前缀，并覆盖 `X-Forwarded-Prefix` 为实际前缀。Nginx 参数见 [公网 HTTPS 接入](#公网-https-接入可选)。

### 升级

```bash
docker compose pull && docker compose up -d
```

升级前停止旧容器，保存升级前完整数据卷的独立副本并记录旧镜像摘要。若归档目录使用独立挂载，也单独保存该目录。运行正常的旧站可以用原业务卷原地升级，确认登录、分发和业务配置后，从新入口生成 `.vpnbackup`。从 v4.1.7 升级时，前向迁移会将旧的 V.PS 共享凭据迁为一个账号，成员首页展示继承原采集总开关。

从源码部署时，在 Compose 服务中启用 `build: .`，运行以下命令保留现有挂载并复建服务。

```bash
docker compose build vpn-sub
docker compose up -d --force-recreate vpn-sub
```

> `latest` 会随默认分支更新。生产升级前建议先阅读仓库变更记录；需要可复现的版本时，可改用发布版本 tag（例如 `:v3.0.2`）。版本 tag 仍可能被覆盖；如需更严格验证，请记录本次拉取镜像的 digest 并在部署时使用该 digest。当前 GHCR 预构建镜像仅提供 `linux/amd64`，其他架构请本地构建。

### 旧文件、回退与流量追踪恢复

旧 `tar.gz` 和历史数据卷先用对应旧镜像在独立卷恢复。对自己保存的旧整库归档，按原版备份方式解包到空卷，保留 `contents/`、`public/` 和版本符号链接，将归档中的 `app.db` 改名为 `app-prod.db`，核对应用身份的读写权限。已有完整历史卷副本可直接以对应旧镜像运行。核对旧站登录和下载后，再升级这一恢复卷并生成新版备份。新版 Setup 只受理 `.vpnbackup` 格式。

旧 `.enc` 只覆盖旧版配置级数据。账号、业务文件和下载数据需要来自原站、旧整库或完整数据卷副本。旧 JSON 导出已经替换的签名密钥字节无法从该文件还原。

回退时停止新站，以升级前完整副本复建独立卷并挂载给记录的旧镜像。随后核对健康检查、原账号登录和下载。回退恢复到副本时点，已前向迁移或已用新版 Setup 恢复的卷应保留给新版。若 V.PS 在副本时点之后已轮换 Refresh Token，请在旧版界面重新绑定有效凭据。

若只需恢复流量追踪，优先通过原记录更换凭据或解除绑定后重新添加。面板一键清空与应急重新初始化会删除业务数据并停止原定时备份计划，均保留私有备份文件和历史索引。部署者可从私有目录取回归档用于 Setup 恢复。

---

## 常见问题 FAQ

**Q：成员看不到订阅？**
订阅需与用户所属的用户组关联；若平台订阅「未分配」，请联系管理员在「订阅」页分配用户组。

**Q：能对外开放分享链接吗？**
可以。「管理面板」→「分享」创建独立分享订阅，链接不绑定用户，支持随时刷新 / 吊销。

**Q：客户端导入后订阅不更新？**
订阅链接长期有效，Clash 等客户端会按自身策略定时拉取，也可手动「更新订阅」。

**Q：想换服务器 / 迁移？**
通过「面板配置 → 数据管理 → 整站备份」下载 `.vpnbackup`，再按 [迁移与 Setup 恢复](#迁移与-setup-恢复) 在新服务器恢复。

---

## 高级运维

### 公网 HTTPS 接入（可选）

OIDC、HTTPS 备份下载及 Setup 恢复使用 HTTPS 入口。将容器端口绑定到回环地址，由外部 Nginx 反向代理承接 TLS：

```yaml
# docker-compose.yml
ports:
  - "127.0.0.1:8080:8080"
```

```nginx
# Nginx 配置示例
server {
    listen 443 ssl;
    server_name vpn.example.com;
    ssl_certificate     /path/to/fullchain.pem;
    ssl_certificate_key /path/to/privkey.pem;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $http_host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Host $http_host;
        proxy_set_header X-Forwarded-Prefix "";
        client_max_body_size 1g;
        client_body_timeout 60s;
        proxy_request_buffering off;
        proxy_buffering off;
        proxy_send_timeout 300s;
        proxy_read_timeout 300s;
        send_timeout 300s;
    }
}
```

### 环境变量

| 变量 | 默认值 | 说明 |
|------|--------|------|
| `APP_MODE` | `prod` | `dev` / `prod`（决定数据库文件与功能差异） |
| `LOG_LEVEL` | `info` | `debug` / `info` / `warn` / `error` |
| `LOG_FORMAT` | `console` | `console` / `json` |
| `PORT` | `8080` | 监听端口 |
| `DATA_DIR` | 裸机 `./data`、容器 `/data` | 业务数据、同卷恢复工作区及默认私有备份目录 |
| `TRUST_PROXY` | `auto` | `auto` / `on` / `off` / `cidr`，真实客户端 IP 解析策略 |
| `TRUST_PROXY_CIDRS` | 空 | 仅在 `TRUST_PROXY=cidr` 时生效，逗号分隔可信反代 CIDR（自动包含回环） |
| `RESET_ADMIN_PASSWORD` | — | 应急恢复：管理员密码救援 |

### 高级模式（Xray 对接）

高级模式用于把面板用户/独立账号实时推送到自建 Xray 实例，并在订阅下载时动态渲染节点凭据。启用前请确认 Xray 服务器满足：

- 已开放 **Xray gRPC API**（`api` 配置项，通常监听 `127.0.0.1:10085` 或独立端口）；
- 已开启 **流量统计**（`policy.stats` 中的 `userUplink` / `userDownlink`）；
- 管理端到 Xray 的 TCP 端口在防火墙上放行，并按部署环境配置 **IP 白名单**（不要直接暴露公网 gRPC）；
- 建议规模为 **1~5 台 Xray 实例**，更多实例请评估 SQLite/同步模型；
- 关闭高级模式（OFF）会触发清空并尝试从 Xray 侧移除账号；不可达实例的残留账号需人工通过实例对账清理。

启用路径：`管理面板 → Xray 实例 → 开始初始化`。关闭路径：`面板设置 → 高级模式`，需输入确认词 `DISABLE`。

### 应急恢复（管理员密码救援）

忘记管理员密码时，在 `docker-compose.yml` 中设置 `RESET_ADMIN_PASSWORD: "1"`，执行 `docker compose up -d --force-recreate` 应用配置，操作码见容器日志：

```bash
docker compose logs vpn-sub | grep 操作码
```

重置完成后移除该变量，再执行 `docker compose up -d --force-recreate` 恢复正常服务。应急「重新初始化」会清空业务库，库损坏时清理 SQLite 文件并在重启后建空库。两个路径均保留 `/data/.backups` 的文件和索引。启动时优先处理持久恢复切换记录。若站点报告切换状态待确认，按服务日志检查恢复记录，保留卷以供核对。

### 数据存储

默认持久化数据存放在 Docker 数据卷 `vpn-data` 中，复建容器时继续使用原卷。备份可在面板「整站备份」生成，也可为私有归档目录配置独立挂载。

需要直接存放在宿主机目录时，可将服务的挂载改为 `./vpn-data:/data`。镜像入口会在挂载完成后准备目录，随后以非 root 身份启动业务服务。普通用户拥有的目录采用其 UID/GID，root 拥有的目录将目录自身交给镜像的 `app` 用户，其默认 UID/GID 固定为 `10001:10001`。空的旧 `100:101` 目录也会自动纠正为该默认身份。宿主机按本地账号表显示数值 UID/GID 对应的名称，镜像中的 `app` 名称只在容器内定义。用户可继续通过 Compose `user` 指定非 root 身份。更换镜像后使用 `docker compose up -d` 应用启动入口。

入口会检查目录的实际写入能力和当前运行模式的 SQLite 文件权限。已有文件的属主与权限冲突需要部署者处理，日志会指出原因。只读挂载需要提供可写存储。目录可写且数据库缺失时，服务自动建库并进入 Setup。已有命名卷切换为宿主机目录时，需先迁移原数据。实现设计与本地验收见 [Design6](docs/reports/Design/Design6.md) 和 [Build39](docs/reports/Build/Build39.md)。

---

## 技术栈

- **后端**：Go 1.26 + Gin + SQLite（纯 Go 零 CGO 驱动，嵌入式存储，无需外部数据库）
- **前端**：Vue 3 + Vite + Ant Design Vue + Tailwind CSS
- **部署**：单容器（API + 前端页面 + 静态资源一体），多阶段构建，非 root 运行，数据卷持久化
- **CI/CD**：GitHub Actions 自动构建并推送 Docker 镜像（打 `v*` 标签触发）

---

## 本地部署与开发

### 从源码构建

```bash
git clone https://github.com/AlcaProphet/VPN-Subscription-Management.git
cd VPN-Subscription-Management
docker compose up -d --build
```

> 首次构建需要几分钟（前端打包 + 后端静态编译）；日常使用建议直接用预构建镜像（见快速开始）。

### 局域网直连部署

适合家庭 / 公司内网：compose 中 `ports` 保持 `"8080:8080"` 直接暴露即可，浏览器访问 `http://服务器IP:8080`。

> ⚠️ 直连模式凭据为明文传输，**仅限可信内网**；公网请使用预构建镜像 + 反向代理（见高级运维）。

> 🔒 **安全边界提示**
> - OIDC 授权回调承载登录凭据，公网部署必须由 HTTPS 反代接入，不得公网 HTTP 直连启用 OIDC。
> - 根目录 `docker-compose.yml` 为 Dev/全接口暴露示例，仅限个人本机或可信内网测试；公网或真实数据必须使用 `docker-compose.yml.example` 的 Production 配置。
> - 平台 scheme 会唤起本机客户端，只应配置可信客户端 scheme，不要配置来源不明的 scheme。
> - 规则素材池 URL 同步为管理员配置的服务端拉取；在共享/云环境部署时应自行限制出网目标，系统当前不默认拦截私网地址。
> - 运行日志包含客户端 IP，请按当地合规要求管理日志留存。

### 本地开发

- 后端：`cd backend && go run ./cmd/server`（内嵌前端产物，仅 API）
- 前端：`cd frontend && npm run dev`（Vite dev server 代理 `/api` 到 `127.0.0.1:8080`）

构建验证：

| 场景 | 命令 |
|------|------|
| 后端编译 / 检查 / 测试 | `cd backend && go build ./... && go vet ./... && go test ./...` |
| 前端构建 | `cd frontend && npm run build` |

---

## 许可证

本项目基于 MIT License 开源，详情见仓库 LICENSE 文件。
