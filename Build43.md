# Build43 — 云服务商流量用量正式版

> 2026-11-30。构建计划基于 `beta` / `c4403a4`，Step 0 执行基线为 `1abf141`，升级来源为 `v4.1.7`（`c107a1f`）。承接 [Design8](Design8.md)、[Build41](docs/reports/Build/Build41.md) 和 [Build42](docs/reports/Build/Build42.md)，工程约束见 [AGENTS.md](AGENTS.md)。

## 一、构建进度与依赖

| Step | 交付 | 状态 |
| --- | --- | --- |
| 0 | 基线复核、迁移前置核实和测试数据准备 | ☑ 已验收（2026-11-30） |
| 1 | 平台目录和适配器归口 | ☑ 已验收（2026-11-30） |
| 2 | 账号、主机、最新快照和前向迁移 | ☑ 已验收（2026-11-30） |
| 3 | 账号续期、采集周期、手动任务和结果写回 | ☑ 已验收（2026-11-30） |
| 4 | 新管理接口、旧接口兼容及首页数据合同 | ☑ 已验收（2026-12-01） |
| 5 | 管理设置和成员首页 | ☑ 已验收（2026-12-01） |
| 6 | 联合回归、隔离容器升级与回退 | ☑ 已验收（2026-12-01） |
| 7 | 两家真实平台对账和发布验收 | ◐ 搬瓦工候选复验通过，V.PS 已有人工结果，发布验收待完成 |

按 Step 0 → 1 → 2 → 3 → 4 → 5 → 6 → 7 串行执行。每步记录提交或工作树基线、执行命令、结果和未通过项，验收通过后再进入下一步。改动代码的步骤使用下列共同门禁，并执行各步定向检查。

```sh
(cd backend && go build ./... && go vet ./... && go test ./...)
(cd frontend && npm run build)
git diff --check
```

### 历史证据和本轮基线

- Build42 的真实 V.PS 验收覆盖同一账号下的两个 Service ID。用户确认了两家真实平台运行正常，详细对账和轮换日志未随确认提供。[Build42 Step 2](docs/reports/Build/Build42.md#step-2--两家真实平台与目标容器)
- 构建前研究使用项目的迁移器和加密服务演练了候选 SQL。两条临时库路径核对了 34 张非追踪表、签名密钥、SMTP 密文解密和持久化文件样本。独立核验在 `af2274f` 复跑了后端 6 个相关包的竞态测试和前端 77 项定向测试，并确认 `0003` 可存在「有 V.PS 主机但无共享凭据」和「只有 V.PS 共享凭据」两种旧库状态。Step 2 和 Step 6 对正式迁移及候选镜像重新验收。[Design8 §7.5](Design8.md#75-隔离验证)

## 二、实施合同

| 项目 | 本轮验收口径 |
| --- | --- |
| 范围 | 基础模式内置 Bandwagon 和 V.PS，支持多主机、多个 V.PS 账号、逐台操作和首页展示。每台只保留一份最近成功快照及最近尝试状态。历史曲线、告警、新增真实服务商和高级模式留在首期范围外。 |
| 新主机 | **默认停用。** 保存主机或在同一流程保存 V.PS 账号及首台主机后，管理员另行启用主机。站点采集已开启时，启用主机触发首采。首次采集失败保留绑定，可在原记录修正。迁移主机保留原启停状态。 |
| 站点开关 | 采集与首页展示独立。新站点两者默认关闭，升级时首页展示继承原采集总开关。展示关闭时首页无追踪数据。采集暂停而展示开启时显示暂停状态，有成功值时展示原数值及原采集时间。停用主机从成员首页移除。 |
| 立即采集 | **受理后展示排队或采集中，页面自动更新到对应任务的结果。** 管理员可继续操作页面。浏览器等待受理响应和后台任务执行各有生命周期，采集状态读取使用站内数据。 |
| 自动采集 | 站点级整分钟，范围 5–1440，默认 15。开启期间改变周期，从保存成功重新计时。相同值保存、单改首页展示和首页读取均无额外出站触发。 |
| 流量口径 | 搬瓦工倍率为 1 时读取已用、总量和余量，以 GiB 展示。V.PS 以 GB 展示 `limit.data_combined` 余量。零值有效。折半只作用于显示余量，并标为估算，原始样本和采集时间保留。 |
| 升级 | 默认前向迁移保留绑定、密文、修订和设置。仅重置追踪是独立恢复路径。用户、系统配置、订阅、规则和其他持久化数据必须通过完整保留校验。 |
| 发布验收 | **两个不同真实 V.PS 账号各自完成续期和采集验证，作为发布条件。** 模拟双账号可用于工程验收。两家平台均需在候选容器与面板对账。 |

Step 0 已将新主机默认停用、立即采集异步受理和双真实 V.PS 账号发布门槛同步到设计及关联流程。25 秒保留为 `v4.1.7` 页面同步等待参数。[Design8 §三](Design8.md#三添加主机与管理凭据) · [Design8 §6.3](Design8.md#63-周期保存与接口兼容) · [Design8 §八](Design8.md#八验收目标)

### 影响范围与处理

| 范围 | 构建落点 |
| --- | --- |
| 平台定义和固定出站协议 | 以 `backend/internal/providertraffic/` 的内置定义为来源，保留两家固定 HTTPS 协议，再由管理端投影表单元数据。 |
| SQLite、备份、覆盖导入、整站清空 | 追加迁移，复用写事务和功能设置根清理。分别验证旧版结构、正式结构、配置导出边界和整库备份。 |
| Go 调度和站内接口 | 以账号隔离续期，以主机和修订约束发布。复用会话、管理员、模式、退出和 `no-store` 接线。旧写入口集中处理刷新要求。 |
| Vue 设置与首页 | 复用「运行与安全」与现有首页卡片位置。校验自动更新、草稿保护、手机布局和成员权限。用原用户流量卡、Xray 配额、订阅和规则下载用例回归隔离边界。 |

## 三、分步构建

### Step 0 — 基线、证据与环境

- **目标**　固定方案输入、旧版升级来源和可复用的验收材料。
- **前置条件**　开始代码实施前明确本轮授权与范围。以当前提交核对本计划的文件入口及迁移末尾编号。
- **产出文件与操作**　在本文件追加基线记录，并将三项已确认决策同步到 [Design8](Design8.md)。准备空库、`v4.1.7` 合成业务库和隔离出站方案，核对旧路由、基线测试、镜像版本与两组真实账号的授权来源。V.PS Service ID 唯一范围优先用官方规格或可授权核验的脱敏证据确认。证据不足时记录现有唯一约束及其对账号绑定的影响，在 Step 2 冻结约束前确认处理方式。V.PS 已用量、总量和稳定上游账号标识继续作为研究项。
- **参考流程**　核对提交和迁移链 → 复跑当前测试 → 确定升级样本与外部证据 → 标出待确认项及影响步骤。
- **验收标准**　基线结果可追溯，旧版镜像与测试数据版本可辨认。真实账号未就绪时明确记录 Step 7 的前置条件。记录仅含脱敏的字段含义和样本结论。
- **验证命令**

  ```sh
  git status --short --branch
  git rev-parse HEAD
  git rev-parse 'v4.1.7^{commit}'
  (cd backend && go test -race -count=1 ./internal/providertraffic ./internal/store ./internal/server ./internal/backup ./internal/config ./internal/dataclear)
  (cd frontend && npm test -- home-view settings-view provider-traffic)
  node scripts/check-md-links.mjs Build43.md Design8.md
  ```

### Step 1 — 内置平台目录与现有协议

- **目标**　集中平台标识、显示顺序、实例校验、凭据归属、指标能力及适配器选择，维持两家已上线的采集行为。
- **前置条件**　Step 0 通过。核对现有 `providerIndex`、固定并发槽位和重复的标签来源。
- **产出文件与操作**　调整 [采集器](backend/internal/providertraffic/collector.go)、[存储服务](backend/internal/providertraffic/service.go) 与 [路由](backend/internal/server/provider_traffic.go) 中的平台选择。适配器沿用 [KiwiVM](backend/internal/providertraffic/kiwivm.go) 与 [V.PS](backend/internal/providertraffic/vps.go) 客户端。为后续投影准备有序、只读的平台元数据。前端在 Step 5 切换元数据来源。
- **参考流程**　`目录按平台 ID 取定义 → 校验实例与凭据形态 → 选择适配器与平台槽位 → 统一返回标准样本或受控失败类别`。管理员只输入平台所需的实例和凭据，出站地址由适配器固定。
- **验收标准**　两家请求形态、并发上限、顺序及未知平台校验有回归覆盖。保留 HTTPS、拒绝重定向、单次 8 秒和 256 KiB 限读。新增采用已有凭据形态的测试适配器，只需补定义和适配器即可经过通用分流及校验。
- **验证命令**　共同门禁及 `(cd backend && go test -race -count=1 ./internal/providertraffic ./internal/server)`。

### Step 2 — 前向迁移、账号关系和快照存储

- **目标**　落库站点设置、多个账号、主机绑定和最新快照，使旧库可以安全升级。
- **前置条件**　Step 1 通过，当前迁移末尾已复核。用户已确认 V.PS Service ID 在全平台唯一，主机表沿用 `UNIQUE (provider, instance_id)`。
- **产出文件与操作**　在迁移链追加 [0004_provider_traffic_usage.sql](backend/migrations/0004_provider_traffic_usage.sql)，调整 [存储服务](backend/internal/providertraffic/service.go) 和相关测试。同步现行应用的读写查询，保持本步完成后旧站内入口可运行。历史 `0003` 合同测试固定在 `0001–0003`，正式合同覆盖新链。复核 [配置覆盖](https://github.com/AlcaProphet/VPN-Subscription-Management/blob/a8ae50f484c1742fefd2d8581b23a5a1e1fcfa0b/backend/internal/config/export.go#L796)、[清空](backend/internal/dataclear/dataclear.go#L65) 和 [整库备份](https://github.com/AlcaProphet/VPN-Subscription-Management/blob/a8ae50f484c1742fefd2d8581b23a5a1e1fcfa0b/backend/internal/backup/backup.go#L31) 的真实入口。
- **参考流程**　`旧表改名 → 创建设置、账号、主机、快照 → 复制设置、原密文和主机 → 删除旧子表与旧根表 → 同事务登记版本`。新建 V.PS 账号及首台主机使用一次 `TxImmediate`。同设置、同平台账号外键约束归属，快照按主机和当前绑定修订读取。迁移保留旧共享凭据对应的账号，即使目前没有主机。旧库只有主机时保留绑定并标记待补凭据。
- **验收标准**　空库与真实 `0001–0003` 链均可打开，含两家绑定、仅 V.PS 凭据及缺凭据旧库。迁移前后原密文可解密，主机 ID、开关、折半和编辑修订保留。失败注入时结构、数据和版本一起回滚，重试及重复打开幂等。同一 V.PS Service ID 在同账号和跨账号重复绑定时均被拒绝。新建账号并添加首台主机时遇到此冲突，两项写入一起回滚。有关联主机的账号不可单独删除，删除主机级联清除快照，删除设置根只清理追踪表。快照测试区分零值、无成功样本与上次成功，配置覆盖失败仍保留原数据。
- **验证命令**　共同门禁及以下命令。

  ```sh
  (cd backend && go test -race -count=1 ./internal/providertraffic ./internal/store ./internal/backup ./internal/config ./internal/dataclear)
  (cd backend && go run ./cmd/errgate)
  ```

### Step 3 — 调度、V.PS 续期与手动任务

- **目标**　采集由服务生命周期接管，账号续期隔离，手动任务可异步跟踪，结果安全落库。
- **前置条件**　Step 2 通过，账号凭据和主机绑定可按 ID、修订读取，正式库支持最新快照。
- **产出文件与操作**　调整 [collector.go](backend/internal/providertraffic/collector.go)、[service.go](backend/internal/providertraffic/service.go)、[token.go](backend/internal/providertraffic/token.go) 和采集回归。调度循环读取新周期并重排，自动、首轮与手动入口复用主机采集链。提供管理端可读取的任务状态，包含排队、采集中和终态，并关联本次任务与提交时的主机编辑修订。
- **参考流程**

  ```text
  受理前校验基础模式、两级开关、主机及编辑修订
  → 交给服务上下文，登记任务状态并返回受理
  → 复核当前绑定，按账号续期，先加密提交轮换结果
  → 使用平台出站槽查询资源
  → 在短事务复核模式、开关、主机及账号修订，提交结果后发布任务终态
  ```

  同账号等待令牌时不占用平台出站槽，发起续期和资源请求时应用上游并发限制。账号凭据提交以账号 ID 和凭据修订更新，沿用独立 5 秒上限。人工换证只推进目标账号和它的主机修订，清除对应旧快照。改名和折半调整复用当前样本与时间。
- **验收标准**　用可控时钟检查改周期、同值、旧计时器和暂停，覆盖 5、15、1440 分钟及越界输入。模拟双账号并发，其中一个账号失败、换证或移除时另一账号继续采集。同账号复用有效续期，向另一账号重复提交相同的当前 Refresh Token 时提示使用已有账号。覆盖首采失败、重启读回、零余量、旧成功值保留、绑定变动、排队期间冲突、模式或开关切换、服务退出及请求取消。受理后关闭本次 HTTP 请求或离开设置页，采集仍可按服务状态完成。
- **验证命令**　共同门禁及 `(cd backend && go test -race -count=1 ./internal/providertraffic ./internal/store)`。对调度、修订和续期竞态回归追加 `-count=10` 定向运行。

### Step 4 — 站内接口、权限与旧版兼容

- **目标**　发布正式版读写接口与手动任务状态，旧页面能够按原读合同读取并收到刷新要求。
- **前置条件**　Step 3 通过，服务层能以修订受理任务并返回已提交的状态。
- **产出文件与操作**　调整 [管理与首页路由](backend/internal/server/provider_traffic.go)、[主机接口](backend/internal/server/provider_traffic_hosts.go)、[服务装配](backend/internal/server/server.go)、[请求限制](backend/internal/server/hardening.go) 和 HTTP 回归。新版管理写入使用独立路径，统一接入会话、管理员、模式校验和 `no-store`。成功受理返回任务标识及当前状态，管理员读取任务结果须关联原主机与修订。上游失败通过任务状态呈现。
- **参考流程**　旧写路径在鉴权后统一返回 `409` 和刷新提示，包括原始按平台路径、总开关、Build42 主机及账号路径和立即采集。保留现有两个 GET 的兼容字段，另增正式版状态及最近成功快照。旧首页 `list/total` 沿用原采集关闭时的空列表语义，正式版暂停数据由新增字段读取。关闭首页展示时两种投影均无追踪数据。旧单账号字段仅投影迁移账号。
- **验收标准**　逐条复验旧写含合法载荷和过期修订时都无业务写入、无任务受理、无上游请求。旧版页面成功、失败、等待和停采均可解析。新旧首页访问覆盖未登录、禁用用户、基础模式、Setup 和应急态。普通成员只能读取允许的首页投影，账号、实例 ID、详细诊断、修订和凭据状态只在管理员授权后返回。对新增路由验证 `401`、`403`、`409`、`413` 与 `no-store`，响应及日志中检查凭据和原始上游错误。手动任务读写回归覆盖重复点击和配置变化后的迟到响应。
- **验证命令**　共同门禁及 `(cd backend && go test -race -count=1 ./internal/server ./internal/providertraffic)`。

#### 正式版接口合同

新版管理路径以下表中的 `/v2` 为相对路径，挂在 `/api/admin/settings/provider-traffic` 下。除采集受理返回 HTTP `202` 外，成功响应返回 HTTP `200`，沿用 `{code: 0, data: ...}`。

| 方法及相对路径 | 请求与返回 |
| --- | --- |
| `PUT /v2` | 提交 `enabled`、`home_enabled` 和整分钟 `interval_minutes`，返回已提交设置。 |
| `POST /v2/hosts/:provider` | 提交 `name`、`instance_id`、`half_remaining`，搬瓦工提交 `credential`，V.PS 提交已有的 `account_id`。返回设置，新主机以停用状态保存。 |
| `PUT /v2/hosts/:provider/:host` | 提交主机字段、`enabled` 和当前 `revision`。同一搬瓦工实例省略凭据时保留原值。V.PS 省略 `account_id` 时保留当前关联。 |
| `DELETE /v2/hosts/:provider/:host` | 提交 `{revision}`，返回解绑后的设置。 |
| `POST /v2/accounts/vps` | 提交账号 `name`、`credential` 及 `host` 对象。`host` 包含 `name`、`instance_id`、`half_remaining`，该账号和首台停用主机一起提交。 |
| `PUT /v2/accounts/vps/:account` | 提交账号 `name`、当前 `revision`，换证时附 `credential`。返回设置。 |
| `DELETE /v2/accounts/vps/:account` | 提交 `{revision}`，仍有主机绑定时返回 `409`，删除成功返回设置。 |
| `POST /v2/hosts/:provider/:host/refresh` | 提交 `{revision}`。受理后返回 `id`、`host_id`、`provider`、`revision` 和 `status`。同一主机、同一修订的在途任务可复用。 |
| `GET /v2/hosts/:provider/:host/refresh/:task?revision=…` | 按任务标识、平台、主机及受理时的修订读取，任一项不匹配时返回 `404`。状态为 `queued`、`running`、`succeeded`、`failed` 或 `discarded`。成功时附已提交的 `result` 和 `latest_success`。失败时附安全结果提示。 |

管理端 GET 沿用原路径和 `providers`、`hosts[].result`、`vps_account`，增补 `home_enabled`、`interval_minutes`、`min_interval_minutes`、`max_interval_minutes`、`catalog` 和 `accounts`。主机增补 `account_id`、`status`、`attempted_at`、`error_category`、`latest_success`。`vps_account` 只显示迁移账号的凭据状态与旧式修订。

成员首页 GET 沿用 `/api/home/provider-traffic`。原 `list/total` 在采集暂停时为空。新增 `usage` 含平台名称、主机显示字段、最近状态、`paused` 和 `latest_success`。关闭首页展示时，两组列表均为空。`latest_success` 有样本时含 `remaining`、`unit`、`sampled_at`，在支持的平台还包含 `used`、`total`。折半仅作用于展示余量。

### Step 5 — 管理设置与成员首页

- **目标**　提供统一绑定入口、账号管理、独立开关、采集诊断和成员首页展示。
- **前置条件**　Step 4 通过，接口字段、任务状态和旧版兼容投影已有测试。
- **产出文件与操作**　调整 [API 类型](frontend/src/api/providerTraffic.ts)、[管理设置](frontend/src/components/settings/ProviderTrafficSettings.vue)、[首页卡片](frontend/src/components/ProviderTrafficCard.vue)、[设置页](frontend/src/views/admin/SettingsView.vue)、[首页](frontend/src/views/HomeView.vue) 和相关测试。管理端使用服务端平台目录生成表单。账号相关操作及刷新合并沿用草稿保护。
- **参考流程**　`添加主机 → 选平台与凭据来源 → 保存 → 管理员启用 → 等待首采 → 显示结果或在原记录修正`。立即采集受理后按任务标识读取站内状态，用当前主机和修订关联结果。后台状态更新只合并服务端状态与已提交数据，页面退出时清理本页定时读取。首页保留每分钟站内刷新，可独立于管理端任务读取运行。
- **验收标准**　在站点采集总开关开启时保存新主机，确认保存后仍停用且无出站，启用后看到首次结果而无需离页或手动刷新。两条 V.PS 账号绑定路径均可操作。排队、采集中和终态能自动显示，其他表单可继续编辑，周期与账号、主机草稿完整保留。验证手机宽度下分组、单位、折半说明、零值、原采集时间、首次失败、有旧值的刷新失败、暂停和隐藏等状态，成员首页与现有用户流量卡和订阅区可独立使用。
- **验证命令**　共同门禁及以下命令。

  ```sh
  (cd frontend && npm test -- home-view settings-view provider-traffic)
  (cd frontend && npm test)
  ```

### Step 6 — 联合回归、隔离容器、升级与回退

- **目标**　用正式迁移和候选镜像核验完整数据保留，以及旧版本回退和追踪功能单独恢复。
- **前置条件**　Step 5 通过。有可辨认的 `v4.1.7` 镜像或对应源码构建镜像、候选镜像、独立测试卷和合成数据。测试卷之外的回滚时点及窗口按实际部署授权执行。
- **产出文件与操作**　在本文件记录候选镜像标识、版本、验证命令、对照结果及隔离浏览器证据。按最终行为补充 [README](README.md) 的管理配置、故障恢复和回退说明。用整库备份及停写后的数据副本分别演练默认升级、追踪功能独立重置和旧版恢复。
- **参考流程**　`v4.1.7 建立合成业务与追踪数据 → 暂停业务写入并做整库备份 → 同一隔离卷换候选镜像 → 核对迁移和数据 → 对副本执行仅重置追踪 → 另用升级前备份恢复旧版`。升级失败先确认事务回滚。全站清空、应急重新初始化及配置覆盖仍按各自真实用途独立回归。
- **验收标准**　两条升级路径均核对非追踪表结构与行、签名密钥、认证、SMTP 解密、用户与分组、订阅规则、用户流量及 `contents/`、`public/` 文件。核验完整性、外键、版本、重启、备份可恢复和本地下载回归。旧版拒绝直接读取新库，恢复升级前备份后旧版可启动。明确回退后的修改以备份时点为界，V.PS 若已经轮换可能需要重绑。隔离容器覆盖空库 Setup、旧库升级、浏览器双开关、旧页面提示、草稿和两家模拟平台。逐项记录结果，再进入真实平台验收。
- **验证命令**　共同门禁、前后端全量、竞态及候选镜像检查。浏览器与副本演练另记录具体容器、卷名和时点。

  ```sh
  (cd backend && go test -race -count=1 ./internal/providertraffic ./internal/server ./internal/store ./internal/backup ./internal/config ./internal/dataclear)
  (cd backend && go run ./cmd/errgate)
  (cd frontend && npm test)
  node scripts/check-md-links.mjs Build43.md Design8.md README.md
  docker build -t vpn-sub:build43-local .
  docker image inspect vpn-sub:build43-local --format '{{.Id}}'
  ```

  下列命令使用独立测试卷启动候选镜像。等待服务完成启动后检查 `/health`，再打开映射端口完成空库 Setup 检查。升级和回退使用从旧版备份恢复的其他独立卷。

  ```sh
  build43_smoke="vpn-build43-smoke-$(date +%s)"
  docker volume create "$build43_smoke"
  docker run -d --name "$build43_smoke" -p 127.0.0.1::8080 -e APP_MODE=prod \
    -v "$build43_smoke:/data" vpn-sub:build43-local
  docker port "$build43_smoke" 8080/tcp
  docker exec "$build43_smoke" wget -qO- http://127.0.0.1:8080/health
  ```

### Step 7 — 两家真实平台、双 V.PS 账号与发布验收

- **目标**　在候选镜像和目标出网环境验证真实计量与轮换，确认发布条件。
- **前置条件**　Step 6 通过。具备授权的搬瓦工实例和两个不同的真实 V.PS 账号，每个 V.PS 账号至少有一个可对账的 Service ID。用于本轮轮换的凭据各只有一个活跃采集方。
- **产出文件与操作**　在本文件记录镜像标识、测试日期、两个脱敏账号代称、平台字段与面板对账、两账号各自续期和同卷重启结果。由授权人员在管理页填写凭据，证据使用脱敏结果。构建辅助数据的缺口或未完成项在本步逐项记录。
- **参考流程**　`启用并采集搬瓦工 → 核对配额、已用、余量和单位 → 分别启用 V.PS A、B → 验证各自续期后查各自资源 → 同卷重启 → 逐台再次采集并对账`。同账号多主机可用的情况下同时复核共享续期，账号隔离的失败和换证路径以 Step 3 的可控回归为基础。
- **验收标准**　两家余量与面板口径一致，搬瓦工已用和总量按约定单位对账，折半精度及标识正确。两个真实 V.PS 账号分别完成有效续期、采集及重启后复采，结果与账号绑定一致。有且仅有一个真实 V.PS 账号可用时，将模拟结果记为工程通过，正式验收保持待完成。验收通过后，发布、打标签、推送及部署按各自授权办理。
- **验证命令与检查**　在目标容器使用站内 UI 触发并查看每项结果。下列命令中的容器名替换为已授权的隔离候选容器，执行前记录并确认数据卷。重启完成后检查 `/health`，再复采两账号。

  ```sh
  build43_target='填写已授权的候选容器名'
  docker inspect "$build43_target" --format '{{.Image}} {{range .Mounts}}{{.Destination}}={{.Name}} {{end}}'
  docker port "$build43_target" 8080/tcp
  docker restart "$build43_target"
  docker exec "$build43_target" wget -qO- http://127.0.0.1:8080/health
  ```

## 四、验收记录与变更记录

各 Step 通过后记录日期、执行基线、结果、证据位置和遗留项。真实平台、回退及本地模拟各自记录实际结果。构建与验收全部完成后，按仓库约定归档本文件。

### Step 0 验收记录（2026-11-30）

| 检查 | 结果 |
| --- | --- |
| 提交与范围 | 开始时 `beta`、`origin/beta` 同为 `1abf141c2273ea4eff695c2363048ab5c42e751c`，工作区干净。`v4.1.7` 解析为 `c107a1ff3405a6f0bd9722a67cdb8f201e906ec9`。`git diff --exit-code v4.1.7..1abf141 -- backend frontend Dockerfile .github` 通过。Step 0 更新本构建记录及 Design8。 |
| 迁移链 | 旧标签和当前基线均为 `0001_initial_schema.sql` → `0002_provider_traffic.sql` → `0003_provider_traffic_hosts.sql`。Step 2 候选编号为 `0004`。[迁移目录](backend/migrations/) |
| 后端基线 | 按 Step 0 命令以 Go 1.26.4 运行六个包的 `-race -count=1`，`providertraffic`、`store`、`server`、`backup`、`config`、`dataclear` 均通过。 |
| 前端基线 | `npm test -- home-view settings-view provider-traffic` 通过，4 个测试文件、77 项用例。 |
| 文档检查 | `node scripts/check-md-links.mjs Build43.md Design8.md` 检查 77 个仓库内链接，均有效。`git diff --check` 通过。 |
| 旧版发布镜像 | `gh run view 45315837893` 确认工作流成功且提交为 `c107a1f`。`docker buildx imagetools inspect ghcr.io/alcaprophet/vpnmanagement:v4.1.7` 确认 OCI 索引摘要 `sha256:2d6fa10e5f6e5b56986e6ea6d0416afb8dc227659bc954a6faf7eb0e0335b51d`，唯一可运行清单为 `linux/amd64`，摘要 `sha256:d8c9b1f0e3c0b4cc661a6c49937f6905fc9945a5a819a37e11440e87900026ab`。本机 Docker daemon 未运行，容器执行安排在 Step 6，使用 AMD64 环境或以对应源码构建适配当前架构的旧镜像。[v4.1.7 发布工作流](https://github.com/AlcaProphet/VPN-Subscription-Management/actions/runs/45315837893) |

旧版路由已核对。下表管理路径相对 `/api/admin/settings/provider-traffic`，`/` 表示该路径本身。首页经会话校验，管理组叠加管理员校验，两组都先设置 `no-store`。后端基线通过现有 HTTP 测试覆盖的权限、模式、主机与旧入口合同。[路由注册](backend/internal/server/provider_traffic.go#L53) · [路由测试](backend/internal/server/provider_traffic_test.go#L310)

| 用途 | 方法与旧路径 |
| --- | --- |
| 首页与管理读取 | `GET /api/home/provider-traffic`、管理 `GET /` |
| 站点与旧按平台写入 | `PUT /`、`PUT` / `DELETE /:provider`、`POST /:provider/refresh` |
| 多主机写入 | `POST /hosts/:provider`、`PUT` / `DELETE /hosts/:provider/:host`、`POST /hosts/:provider/:host/refresh` |
| 共享账号写入 | `PUT` / `DELETE /accounts/vps` |

**隔离样本。** 从 `git archive v4.1.7 backend` 导出源码，以旧版迁移器、配置加密、流量设置、版本和备份服务构造样本。样本、生成器和验证脚本保存在本机 `~/Library/Caches/vpn-sub-build43/step0-c107a1f.yBkZDPJ2/`，生成器为 `backend/cmd/build43fixture/main.go`，验证脚本为 `verify_samples.py`。样本均为合成数据。以下路径相对于该目录。

| 样本 | 数据与检查 |
| --- | --- |
| `samples/empty-data/` | 无 SQLite 文件的空目录，供空库和 Setup 验收。 |
| `samples/v4.1.7-data/` | 使用 `app-prod.db` 和 `0001–0003`。含本地管理员、已分组成员、签名密钥、加密 SMTP 配置、用户用量、订阅、规则、下载令牌和公开资源。追踪已开启，包含一台搬瓦工、一个共享 V.PS 账号及两台启停不同的 V.PS 主机，覆盖折半和双修订。 |
| `samples/v4.1.7-backup.tar.gz` | 旧版整库备份，SHA-256 为 `ebf1ccf7885bdd07e5bd86bd20012173b23b85607b094e2d42cdebf982055a04`。展开到隔离目录后将归档内的 `app.db` 改名为 `app-prod.db`。恢复副本与原库的 37 张表及其结构逐项一致，3 个文件和版本指针一致。原库与恢复副本均通过 SQLite 完整性、外键、角色和分组对应的密码核验，以及 SMTP 和两家合成凭据解密。 |
| `samples/v4.1.7-vps-account-only/` 与 `samples/v4.1.7-vps-hosts-without-credential/` | 从旧库复制并只调整 V.PS 追踪状态。分别验证仅有共享凭据，以及有两台 V.PS 主机但无共享凭据。两份均通过迁移版本、SQLite 完整性及外键检查。 |

样本验收命令在上述材料目录运行。`seed` 需要尚未创建的目标目录，验证脚本从 `samples/` 读取旧库，并使用新的目标目录展开备份。

```sh
(cd backend && go build -o ../build43fixture ./cmd/build43fixture)
./build43fixture seed "$PWD/samples"
./build43fixture verify "$PWD/samples/v4.1.7-data"
python3 verify_samples.py "$PWD/restored-v4.1.7-baseline"
shasum -a 256 samples/v4.1.7-backup.tar.gz
```

**隔离出站方案。** Go 基线复用注入的 `http.RoundTripper` 和采集替身，覆盖两家固定请求及轮换链，在进程内返回样本。[上游测试传输](backend/internal/providertraffic/upstream_test.go#L27) · [续期回归](backend/internal/providertraffic/collector_vps_test.go#L239)

Step 6 使用独立数据卷。只需数据库操作的容器使用 `--network none`。需采集及浏览器访问时，将应用、HTTPS 模拟服务及测试客户端接入同一个 `docker network create --internal` 网络。模拟服务使用 `api.64clouds.com` 和 `vps.hosting` 网络别名，应用容器只读挂载测试 CA 并通过 `SSL_CERT_FILE` 信任它，清除容器代理变量。按原方法和路径模拟 KiwiVM 服务信息、V.PS Token 续期及资源读取，为两个模拟账号分别维护轮换状态。以停止模拟服务后采集失败作为隔离负对照。仅使用合成数据，保留每轮请求计数、受控结果和站内状态。容器和浏览器验收在 Step 6 执行。

**Step 2 唯一约束已确认。** 2026-11-30 用户确认 V.PS Service ID 在全平台唯一。Step 2 沿用 `0003` 的 `UNIQUE (provider, instance_id)`，同一 Service ID 只能绑定一次，换用另一个站内 V.PS 账号仍受该约束。恢复副本已实测旧版约束拒绝重复 Service ID，跨账号场景由 Step 2 回归。V.PS 已用量、总量及稳定上游账号标识继续作为研究项。[旧版唯一约束](backend/migrations/0003_provider_traffic_hosts.sql)

**Step 7 授权待确认。** 授权来源目前为 Build42 中用户对历史实测的确认，V.PS 证据范围是同一账号下的两个 Service ID。本轮尚无授权记录可确认目标搬瓦工实例和两个不同的真实 V.PS 账号。Step 7 开始前由账号持有人确认实例与操作权限，并为每个 V.PS 账号准备一台可对账实例及独占的轮换凭据。届时由授权人员在候选容器的管理页输入凭据，验收只记录脱敏账号代称和结果。[Build42 历史验收](docs/reports/Build/Build42.md#step-2--两家真实平台与目标容器)

### Step 1 验收记录（2026-11-30）

| 检查 | 结果 |
| --- | --- |
| 提交与范围 | 执行基线为 `beta` / `5fa1936ecc7beb35148dd9ecc3feea2cf3147caf`，开始时工作树干净。本步交付在本地工作树。 |
| 平台目录 | 平台 ID、标签、实例校验、凭据归属、指标能力及适配器归入同一目录，服务与路由复用目录校验。元数据按搬瓦工、V.PS 顺序返回副本，旧设置、主机和首页读取继续使用原接口结构。[内置平台目录](backend/internal/providertraffic/catalog.go) · [目录回归](backend/internal/providertraffic/catalog_test.go) |
| 采集与协议 | 两家各自最多执行两条并行采集链。回归验证固定 HTTPS 请求形态、拒绝重定向、单次 8 秒及 256 KiB 限读，以及 V.PS 轮换凭据先入库再查资源。KiwiVM 适配器样本含 GiB 已用量、总量和余量，V.PS 样本含 GB 余量。旧接口继续投影余量。[并发回归](backend/internal/providertraffic/collector_hosts_test.go) · [KiwiVM 回归](backend/internal/providertraffic/kiwivm_test.go) · [V.PS 回归](backend/internal/providertraffic/vps_test.go) · [请求限制回归](backend/internal/providertraffic/upstream_test.go) |
| 扩展与未知平台 | 合成平台只添加平台定义和适配器，复用实例校验、主机凭据、并发槽位和自动采集。临时测试库仅在写入合成主机时绕过历史 `0003` 的固定平台约束。未知平台在服务和 HTTP 路径均拒绝。[合成平台回归](backend/internal/providertraffic/catalog_test.go) · [HTTP 回归](backend/internal/server/provider_traffic_test.go) |
| 验证 | `go build ./...`、`go vet ./...`、`go test ./...`、`go test -race -count=1 ./internal/providertraffic ./internal/server` 和 `go run ./cmd/errgate` 通过。前端 `npm run build` 通过，Vite 报告一个超过 600 kB 的产物分块。定向前端 4 个文件、77 项测试通过。文档 87 个仓库内链接及 `git diff --check` 通过。 |
| 后续验收 | Step 2 实施前向迁移，Step 3 按账号隔离续期，Step 4 投影目录，Step 5 接入前端，Step 7 对真实平台复验。 |

### Step 2 验收记录（2026-11-30）

| 检查 | 结果 |
| --- | --- |
| 提交与范围 | 执行基线为 `beta` / `375d7d19ca0f0ff2515a57edd280a37de44ae7d2`，开始时工作树干净。交付在本地工作树。现行 HTTP 入口通过新版表结构读写，V.PS 按主机关联账号读取凭据，轮换按账号 ID 和凭据修订写入。[存储服务](backend/internal/providertraffic/service.go) |
| 迁移与回滚 | 空库、两家绑定、仅共享凭据、已有 V.PS 主机但无凭据、旧版整库备份恢复副本均完成正式迁移及重开。历史合同固定在 `0001–0003`。在登记版本 4 时注入故障，确认旧结构、数据和版本一同回滚，移除注入后重试成功。SQLite 完整性和外键检查通过。[正式迁移](backend/migrations/0004_provider_traffic_usage.sql) · [迁移测试](backend/internal/store/provider_traffic_usage_test.go) |
| v4.1.7 数据对照 | 本地证据目录为 `~/Library/Caches/vpn-sub-build43/step2-375d7d1.w7JcmDlu/`。使用 `migrate_and_verify.go` 通过仓库 Go 迁移器及加密服务验收，`verify.py` 对比隔离副本。四份旧库的 34 张非追踪表结构及行数据、3 个文件及内容版本链接均一致。签名密钥、SMTP 与两家已有凭据的解密结果相同，主机 ID、顺序、启停、折半、绑定修订和编辑修订保留，首页开关继承原采集开关。 |
| 账号约束与快照 | 新账号和首台停用主机在一次事务保存。相同 Service ID 在同账号和跨账号的重复绑定均被拒绝，重复实例导致新账号和主机一起回滚。有关联主机的账号拒绝删除。快照区分未采集、首次失败和已成功的零值。后续失败、改名和折半保留上次成功值及时间。换绑清除旧快照，旧修订写入被拒绝。[数据层回归](backend/internal/providertraffic/usage_test.go) |
| 导入、清空与备份 | v1/v2 配置覆盖成功时级联清理账号、主机和快照，注入事务失败时保留原值。配置导出排除追踪数据。整站 RESET 通过实际迁移链覆盖全部追踪表。整库备份恢复后原签名密钥可解密主机和账号凭据，零值快照及采集时间保留。[覆盖测试](https://github.com/AlcaProphet/VPN-Subscription-Management/blob/a8ae50f484c1742fefd2d8581b23a5a1e1fcfa0b/backend/internal/config/provider_traffic_import_test.go) · [清空测试](backend/internal/dataclear/dataclear_test.go) · [备份测试](backend/internal/backup/backup_test.go) |
| 验证 | Go 1.26.4 的 `go build ./...`、`go vet ./...`、`go test ./...`、Step 2 五个包的 `-race -count=1` 和 `go run ./cmd/errgate` 均通过，另通过 `go test -race -count=1 ./internal/server -run ProviderTraffic`。前端 `npm run build` 与 77 项定向测试通过，Vite 报告一个超过 600 kB 的产物分块。文档链接及 `git diff --check` 通过。 |
| 后续验收 | Step 3 接入采集链结果写回及按账号隔离调度，Step 6 进行候选容器升级及回退，Step 7 进行真实平台对账和发布验收。 |

### Step 3 验收记录（2026-11-30）

| 检查 | 结果 |
| --- | --- |
| 提交与范围 | 执行基线为 `beta` / `7a1af44b32f200ce7fbd9043e6a819c59204a785`，开始时工作树干净，交付在本地工作树。沿用现有应用的采集服务启停入口。正式设置写入、任务受理和结果查询已在服务层就绪。 |
| 周期与首采 | 可控时钟验证默认 15 分钟、最小 5 分钟、最大 1440 分钟，拒绝 4 和 1441。改周期从提交成功重新计时，旧计时事件、同值保存和单独切换首页不增加出站请求。暂停停止计时，恢复立即安排首轮。新建主机停用，另行启用触发首采，缺凭据的迁移主机可以停用并保留账号关联。[调度回归](backend/internal/providertraffic/schedule_test.go) · [迁移主机回归](backend/internal/providertraffic/usage_test.go) |
| V.PS 账号 | 两个合成账号并行。同账号两台主机复用有效续期，等待账号锁期间不占平台槽。一个账号续期失败、换证或移除时，另一个账号仍能查询并复用自己的 Access Token。续期密文按账号 ID 和凭据修订提交，使用独立 5 秒提交上限。重复填写其他账号当前 Refresh Token 会提示使用已有账号。人工换证只推进目标账号及其主机的修订并清除对应快照。[续期](backend/internal/providertraffic/token.go) · [双账号回归](backend/internal/providertraffic/accounts_collection_test.go) |
| 任务与快照 | 任务按 ID、主机和受理时的编辑修订查询，覆盖排队、采集中、成功、失败和丢弃。同主机同修订的在途任务可复用，进程内保留最近 256 条终态。取消受理请求后，已受理任务继续完成。排队时发生编辑冲突、暂停恢复、切换模式或停止服务，旧任务终止。快照提交后才发布任务结果。回归覆盖首次失败、零值和完整指标、快照写入故障、失败保留旧样本、重开库读回及独立首页开关。[任务回归](backend/internal/providertraffic/task_test.go) · [快照提交](backend/internal/providertraffic/snapshot.go) |
| 验证 | `go build ./...`、`go vet ./...`、`go test ./...`、`go test -race -count=1 ./internal/providertraffic ./internal/store ./internal/server ./internal/backup` 和 `go run ./cmd/errgate` 通过。以 `go test -race -count=10 ./internal/providertraffic -run 'TestCollector(Schedule\|Async\|VPS\|Manual\|.*Publication\|AdvancedMode\|Total\|ConfigTrigger)'` 复跑调度、手动任务、续期及修订相关回归，通过。前端 `npm run build` 和 77 项定向测试通过，Vite 报告一个超过 600 kB 的产物分块。文档链接与 `git diff --check` 通过。 |
| 后续验收 | Step 4 接入正式版 HTTP 读写及旧接口兼容，Step 5 接入管理设置和首页，Step 6 核验隔离容器与升级回退，Step 7 验收两家真实平台和双 V.PS 账号。 |

### Step 2 和 Step 3 复核（2026-11-30）

复核基线为 `beta` / `3ce5d13`。Step 2 使用当前 Go 迁移器复跑空库和四份隔离旧库样本，覆盖双平台绑定、旧版整库备份恢复、仅 V.PS 凭据及 V.PS 主机缺凭据。所有样本迁移、重开、版本登记、SQLite 完整性和外键检查通过。四份旧库均保留 34 张非追踪表及其数据、原密钥和可解密凭据、主机顺序和修订、三个持久化文件及版本链接。新副本位于 `~/Library/Caches/vpn-sub-build43/review-steps2-3.z1u1V5lf/`。

| Step 3 问题 | 修复及回归 |
| --- | --- |
| 启动在首轮调度初始化前返回，首个设置请求可能先提交，随后首轮读取同一设置并重排周期。 | 启动在设置锁内安排首轮和下一次周期后返回，出站收集仍在后台执行。回归在 `Start` 返回时直接核对初始截止时间，再检查保存周期、同值、旧计时事件和暂停。修复前复现截止时间为空。[调度回归](backend/internal/providertraffic/schedule_test.go) |
| 账号缓存从主机关联推断账号是否存在。解绑最后一台主机后，仍存在的账号重新绑定时会额外续期。 | 读取设置时一并获得包括无主机账号在内的凭据修订。仅账号删除或凭据修订变化时，因设置变更清理对应的缓存。回归经过解绑、自动周期和重新绑定，验证两次资源查询只做一次续期，修复前实测两次续期。[账号回归](backend/internal/providertraffic/accounts_collection_test.go) |

修复后，共同门禁和 `go run ./cmd/errgate` 通过。`providertraffic`、`store`、`backup`、`config`、`dataclear`、`server` 的 `-race -count=1` 均通过。调度、手动任务、V.PS 续期及修订相关用例通过 `-race -count=10`。前端四个定向套件共 77 项测试通过，构建仍报告一个超过 600 kB 的分块。Step 2 和 Step 3 本地复核通过。

### Step 4 验收记录（2026-12-01）

| 检查 | 结果 |
| --- | --- |
| 提交与范围 | 执行基线为 `beta` / `a6e34562456311559bc61bcb122c06ac68b16e0a`，开始时工作树干净，交付位于本地工作树。正式写入使用 `/v2`，原有两个 GET 提供增量投影。[正式版接口合同](#正式版接口合同) |
| 旧入口 | 逐条复验 10 条方法与路径组合。游客与成员收到 `401`／`403`，管理员提供合法载荷或过期修订均收到 `409` 和刷新提示。数据库设置、绑定修订及快照一致，未受理任务，模拟上游请求数为零。迁移账号投影保留，旧等待、成功零值及失败字段可读。[HTTP 回归](backend/internal/server/provider_traffic_test.go) |
| 正式管理 | 双开关、周期边界、新主机默认停用、V.PS 账号与首台主机的原子写入、使用已有账号、换绑、账号换证修订及删除的 HTTP 验证通过。覆盖实时角色、停用会话、基础模式、Setup、高级模式、应急态、两类 `413` 和 `no-store`。合成凭据、密文及原始上游错误未出现在响应或日志。 |
| 任务和首页 | 合成 KiwiVM 请求覆盖 `202`、任务排队与运行、重复点击去重、原修订查询、请求取消后继续采集、上游拒绝凭据、成功零值及配置变化后丢弃迟到结果。失败和暂停时正式首页保留上次成功值及原采集时间。关闭展示和停用主机后，兼容与正式首页均移除对应数据。成员首页未返回管理诊断、账号、实例 ID、修订或凭据状态。 |
| 验证 | `go build ./...`、`go vet ./...`、`go test ./...`、`go run ./cmd/errgate` 和 `go test -race -count=1 ./internal/server ./internal/providertraffic` 通过。旧写入口和任务时序用例追加 `go test -race ./internal/server -run '^TestProviderTraffic(TasksAndHomeSnapshots\|LegacyWritesAreInert)$' -count=10`，通过。前端 `npm run build` 和 `npm test -- --run` 通过，53 个文件共 526 项。Vite 报告一个 641.89 kB 分块（gzip 后 211.10 kB）。文档链接检查和 `git diff --check` 通过。 |
| 后续验收 | Step 5 接入管理设置与成员首页。浏览器、隔离容器和真实平台验证按后续步骤记录。 |

### Step 5 验收记录（2026-12-01）

| 检查 | 结果 |
| --- | --- |
| 基线与范围 | `beta` / `a6e34562456311559bc61bcb122c06ac68b16e0a`，以含 Step 4 未提交后端实现及验收记录的工作树为起点。本步交付设置页、成员首页、前端回归与文档。 |
| 管理端浏览器 | Chrome 连接临时 SQLite、真实站内 HTTP 路由和模拟上游。自动采集开启时，通过统一入口保存搬瓦工主机、新建 V.PS 账号及首台主机、为另一台 V.PS 主机选择已有账号。三台均保存为停用，两家模拟上游请求数均为 0。另行启用后自动显示首次成功或失败。模拟搬瓦工首采期间提交立即采集，界面依次显示排队、采集中和更新失败。周期、账号和另一台主机的草稿及父页未保存提示均保留。 |
| 轮询与草稿 | 管理端有首采等待或手动任务时每 1.5 秒读取站内状态，其余时间每 15 秒更新。任务读取绑定平台、主机和受理修订，终态后读取已提交的设置快照，离开设置页取消在途读取。回归验证换证后修订冲突保留主机草稿、解除绑定与删除账号的确认、迟到响应和站内冲突。成员首页继续每分钟独立读取。 |
| 成员首页与手机 | 390 px Chrome 分别操作管理设置并查看成员首页，目视核对两张卡片，检查无横向溢出。验证平台分组、GiB 和 GB、合法零值、折半标识、搬瓦工已用与总量、首次失败、保留原时间的刷新失败与暂停，以及关闭展示后隐藏。用户流量卡和规则仍可访问。关联订阅卡、用户流量卡独立性及每分钟刷新另有 [首页回归](frontend/tests/home-view.spec.ts) 和 [组件回归](frontend/tests/provider-traffic.spec.ts)。 |
| 验证 | 后端 `go build ./...`、`go vet ./...`、`go test ./...` 通过，`go test -race -count=1 ./internal/server ./internal/providertraffic` 及账号与任务 HTTP 定向复验通过。前端定向 50 项、全量 53 个文件 499 项通过，`npm run build` 通过，Vite 仍提示一个 641.89 kB 分块。文档链接检查及 `git diff --check` 通过。 |
| 后续验收 | Step 6 负责隔离容器联合回归、升级和回退，Step 7 负责真实平台对账及发布门禁。 |

### Step 4 和 Step 5 复核修复（2026-12-01）

本次基线为 `beta` / `2ca65fb`。

| 步骤 | 修复与复验 |
| --- | --- |
| Step 4 | 任务查询统一匹配任务 ID、平台、主机和提交时的修订。已知或未知平台不匹配均返回 `404`，缺少或传入空白修订返回 `400`。新增 HTTP 用例复验未知平台的 `404` 与 `no-store`，后端定向、全量、编译、静态检查、竞态测试和 `errgate` 均通过。[HTTP 回归](backend/internal/server/provider_traffic_test.go) |
| Step 5 | 主机行诊断随最新设置快照更新。手动任务失败、丢弃或失效时显示一次提示，任务查询暂时失败时在主机行显示重试状态。回归覆盖同一修订下失败原因更新、随后成功、终态未写入新快照及草稿保留。前端定向 53 项、全量 53 个文件共 502 项通过。隔离 Chrome 用真实站内 HTTP 路由、临时 SQLite 和模拟上游复验另一请求成功后原页面清除凭据提示，周期、账号和主机草稿保留，并通过 390 px 首页与设置页检查。[前端回归](frontend/tests/provider-traffic.spec.ts) |

前端构建、文档链接检查和 `git diff --check` 通过。Vite 仍报告一个 641.89 kB 分块。

### Step 6 验收记录（2026-12-01）

基线为 `beta` / `1e27ad34bb50c15a9af9713d9e3d7e14a69d7eae`。候选镜像 `vpn-sub:build43-local` 为 `linux/arm64`，镜像 ID 为 `sha256:a9ad2d27b7d9e57e74ea0679ed11c9b5394cfe2722f67396c8c90fb65f9c4694`。旧版使用 v4.1.7（`c107a1f`）的 GHCR `linux/amd64` 发布清单 `sha256:d8c9b1f0e3c0b4cc661a6c49937f6905fc9945a5a819a37e11440e87900026ab`，在 ARM64 本机 Docker 中以 AMD64 兼容模式运行。候选容器使用 `APP_MODE=prod`，PID 1 的 UID/GID 为 `10001:10001`。

| 检查 | 结果 |
| --- | --- |
| 联合门禁 | `go build ./...`、`go vet ./...`、`go test ./...`（另以 `-count=1` 复跑）、Step 6 所列 6 个后端包的 `-race -count=1`、`go run ./cmd/errgate` 全部通过。前端 `npm run build` 通过，`npm test` 通过 53 个文件、502 项。Vite 保留一个 641.89 kB 分块提示。 |
| 停写备份与默认升级 | 用合成旧库样本启动 `vpn-b43-s6-old`，通过真实管理端备份入口下载整库备份。2026-12-01 09:30（UTC+8）停止旧容器，在 `vpn-b43-s6-upgrade` 同卷以 `--network none` 启动候选并完成 `0003 → 0004`。三台主机的 ID、实例标识、开关、折半和两类修订保留。原搬瓦工密文保留，旧 V.PS 密文及修订归入一个迁移账号，两台 V.PS 主机关联该账号。首页展示继承原总开关，采集周期为 15 分钟。 |
| 仅重置追踪后升级 | 独立卷 `vpn-b43-s6-reset` 从升级前整库备份恢复，在停写副本执行 `PRAGMA foreign_keys=ON; BEGIN IMMEDIATE; DELETE FROM provider_traffic_settings; COMMIT;` 并启动候选。四张追踪表为空，采集和首页展示默认关闭。重启、管理员与分组成员认证、下载和公开资源复验均通过。 |
| 两条路径的数据对照 | 检查 34 张非追踪表（含 SQLite 自增序列表）的结构及记录、签名密钥、SMTP 密文解密、用户、分组、订阅、规则、用户用量。旧版和候选均在启动时更新 `system_config.app_mode` 的 `updated_at`，`prod` 值保持一致，其余非追踪记录逐行相同。`contents/` 和 `public/` 的 3 个文件逐字节相同，2 个版本符号链接指向一致。SQLite 完整性及外键检查均通过。 |
| 迁移失败与重试 | 在 `vpn-b43-s6-conflict` 合成副本加入同名表以触发 0004 执行失败，旧追踪结构、绑定与密文保持一致，迁移版本仍为 0003。去除测试冲突后，`vpn-b43-s6-retry` 重启并完成 0004，非追踪数据、文件和原密文解密再次通过。 |
| 旧版回退 | `vpn-b43-s6-refusal` 让发布镜像读取独立 0004 副本，日志确认版本 4 超出支持范围 3，进入应急模式，`/health` 返回 503。库表与文件比较一致。另从面板归档解包到 `vpn-b43-s6-rollback`，将 `app.db` 改名为 `app-prod.db` 后挂载 v4.1.7。旧版正常启动，认证、分组、订阅与规则 Token 下载、公开资源均可用。写入恢复至备份时点，期间已轮换的 V.PS Refresh Token 可能需要重新绑定。 |
| 其他恢复入口 | 分别在合成副本演练面板 `IMPORT → DISABLE` 配置覆盖、面板 `RESET` 一键清空和应急重新初始化。覆盖导入异步任务成功，原账号与内容文件可用，追踪数据被清理。一键清空和应急重初始化均清除追踪、用户与内容文件。一键清空后旧会话失效，站点回到未配置状态。 |
| 空卷与旧页面 | `vpn-b43-s6-smoke` 通过生产空库 Setup、首位管理员注册与双开关默认关闭检查。隔离 Chromium 加载实际发布镜像的旧版管理页，再将其旧写请求转发到候选容器，收到 `409` 与 `no-store`，页面显示刷新提示，采集设置和绑定修订保持一致。 |
| 浏览器与下载 | 390 px 下复验管理页与成员首页。展示关闭时可手动采集，暂停采集后保留最近成功值和时间。V.PS 两条绑定路径均通过，保存为停用且没有新出站请求，启用新主机后自动首采。手动采集返回 `202`，页面从采集中自动更新到成功，周期、账号名称和主机名称草稿仍在。成员首页原用户流量与订阅卡可用，成员访问管理 API 返回 403。候选、重置卷和恢复后的旧版均通过订阅、规则下载原内容与 `no-store` 检查，无效 Token 返回 404，公开资源可读。 |
| 两家模拟出站与重启 | `vpn-b43-s6-isolated` 为 Docker 内部网络。候选、HTTPS 模拟和 Chromium 测试客户端在同网，候选通过只读挂载的测试 CA 信任模拟服务，容器代理变量为空。搬瓦工样本为总量 100 GiB、已用 25 GiB、剩余 75 GiB。V.PS A 余量 125 GB，折半显示 62.50 GB，B 显示 0.00 GB。候选在开启采集时同卷重启，A、B 各用已经轮换的凭据再续期一次，并分别读取各自的 Service ID。暂停后再次同卷重启，三条成功样本的读数与采集时间完全一致。停止模拟服务后手动采集失败，原成功值与时间仍保留。 |
| 候选备份与新版追踪重置 | 通过候选管理端下载整库归档，在 `vpn-b43-s6-candidate-backup` 以相同候选镜像恢复启动。三条最新成功样本的读数、单位与采集时间保持一致，非追踪表及文件按上述口径复验。另在 0004 离线副本删除追踪根设置，四张追踪表清空，34 张非追踪表的结构和记录、3 个文件及 2 个版本符号链接保持一致。 |

测试证据保存在本机 `~/Library/Caches/vpn-sub-build43/step6-1e27ad3.6r5CBDDH/`。旧版面板备份 `baseline-old-admin-backup.tar.gz` 的 SHA-256 为 `9ed1bf2a4a8c5511e74dc157f0e23cb37c9d499fa0b4421c4a321cb2c32591ed`，候选面板备份 `candidate-admin-backup.tar.gz` 的 SHA-256 为 `c5bd5d5c1c2fd755532792fd63fafe4b0f19c10c776018c9e8fa512ce5f099a8`。浏览器截图包括 `setup-complete.png`、`old-page-refresh.png`、`home-paused-390.png`、`home-usage-390.png` 和 `settings-task-390.png`。

验证使用 Step 6 原有命令。补充验证在证据目录执行 `bash volumes.sh swap`、`bash recovery.sh`、`python3 compare.py v3-stopped v4-offline migration`、`./verify-secrets v3-stopped v4-offline reset-migrated old-backup-expanded conflict-after retry-after`、`node ops.cjs downloads app`（另对 `reset`、`rollback` 执行）和 `bash after-browser.sh`。浏览器用例见同目录 `browser.cjs` 和 `legacy.cjs`。文档链接检查通过 123 个链接，`git diff --check` 通过。管理配置、备份和回退操作见 [README 的备份与升级](README.md#备份与升级)。

本步通过本地工程验收。Step 7 待在目标环境对账搬瓦工和两个不同真实 V.PS 账号，并复核续期与同卷重启后的复采。发布、推送和部署由 Step 7 之后的授权执行。

### Step 7 单主机验收记录（2026-12-01）

用户确认可用范围为搬瓦工和 V.PS 各一个账号、各一台主机，并确认功能测试通过、可以使用。用户随后确认已测试 V.PS，要求暂停重复测试，以免影响当前生产环境。本轮在隔离候选容器完成搬瓦工复验，V.PS 采用用户已有的人工结果。两家面板的逐项读数未随确认提供，精确对账无可复核的面板证据。真实多主机和双 V.PS 账号验证待具备对应资源后补验，发布仍以本步规定的两个真实 V.PS 账号结果为条件。

| 检查 | 结果 |
| --- | --- |
| 执行基线 | `beta` / `fcabad5`。与 Step 6 的构建基线 `1e27ad3` 之间只有 `Build43.md` 和 `README.md` 变化，沿用已验收的 `linux/arm64` 候选镜像 `vpn-sub:build43-local`，ID 为 `sha256:a9ad2d27b7d9e57e74ea0679ed11c9b5394cfe2722f67396c8c90fb65f9c4694`。 |
| 隔离环境 | `vpn-b43-s7-single` 容器以生产模式启动，`/data` 挂载同名新建试验卷，站点仅映射至 `127.0.0.1:18437`。`/health` 正常，业务进程以 `10001:10001` 运行。空卷 Setup、临时管理员登录、浏览器打开两家平台的管理界面均通过，两项开关默认关闭。SQLite `quick_check` 通过，外键无异常。 |
| 真实出网预检 | 在候选容器的网络命名空间内，`api.64clouds.com` 与 `vps.hosting` 均通过 TLS 1.3 握手和证书校验。 |
| 工程复验 | 在 `backend/` 执行 `go test -race -count=1 ./internal/providertraffic ./internal/server ./internal/store -run 'ProviderTraffic\|CollectorVPS\|CollectorRestart\|KiwiVM\|VPS'`，三个包通过。双账号模拟容器证据见 Step 6。 |
| 搬瓦工 | 在隔离候选容器观察到一台已绑定的真实主机采集成功。候选显示总量、已用、余量，单位为 GiB，余量与 `max(0, 总量 − 已用)` 一致。浏览器验证折半比例、两位小数及「估算可用余量（50%）」标识；折半保留原已用、总量和采集时间，验证后恢复原设置。 |
| 搬瓦工同卷重启和手动复采 | 确认候选容器没有启用 V.PS 后重启 `vpn-b43-s7-single`。重启前后的容器、镜像、数据卷和搬瓦工绑定一致，`/health` 恢复正常，自动首采进入新的成功时间。随后在管理页点击「立即采集」，收到 `202`，任务成功，管理页自动更新，首页同步显示新结果。手动复采时间为 2026-12-01 09:52:22（UTC+8）。 |
| V.PS A | 用户确认此前已测试可用。本次隔离候选容器没有 V.PS 绑定，未触发真实 V.PS 请求或续期。用户未提供此前测试的逐项读数、续期及同卷重启证据，相关正式验收待补。 |
| UI 反馈 | 用户反馈 UI 结构需要调整，先继续 Step 7。具体 UI 调整另行确认。 |

### Step 7 管理界面反馈修复（2026-12-01）

- 主机绑定为空时显示「未启动，待添加」。有主机时只渲染已绑定的平台分组，已配置的 V.PS 账号独立管理。平台目录统一提供 Bandwagon 显示名，管理端与成员首页共用。新增和编辑字段显示「显示名称」，平台与账号相关下拉框统一使用 `AppSelect`。新增按钮显示「保存」，主机保存后默认停用。
- 后端 `go build ./...`、`go vet ./...`、`go test ./...` 和前端 `npm run build`、`npm test` 通过。前端 53 个测试文件、502 项测试通过。使用同一候选镜像在临时空卷完成 Chrome 921、1103 和 390 px 验收，覆盖空状态、Bandwagon 保存、V.PS 两条绑定路径及四个选择器。三条合成绑定保存后均为停用，未发起云平台采集。截图与验证脚本位于本机 `~/Library/Caches/vpn-sub-build43/ui-feedback.9r6lOnfX/`。
- 本地 `vpn-b43-s7-single` 已使用 `vpn-sub:build43-ui-local` 重建。镜像 ID 为 `sha256:0aa09cb1ae951708a857613d19f4fef3ae21b4e3a9bd6f38f59dea3ee96c7524`。沿用原数据卷与 `127.0.0.1:18437`，`/health` 和设置页响应正常，业务进程仍以 `10001:10001` 运行。SQLite 完整性、外键检查及重建前后的流量数据对比均通过，保留两条已停用的 Bandwagon 绑定。

### Step 7 候选镜像依赖修复（2026-12-01）

- `beta` 的首次远端构建在依赖审计阶段发现 `cross-spawn` 严重漏洞。前端锁定版本升级为 `7.1.2`，全依赖 `npm audit --audit-level=high` 通过，生产依赖审计为 0 项。`@vue/test-utils` 的格式化依赖链仍有 4 项中危告警，当前范围内的更新试验未清除告警，继续由待办跟踪。前端构建与 53 个文件的 502 项测试通过。[首次构建](https://github.com/AlcaProphet/VPN-Subscription-Management/actions/runs/46605515901) · [安全公告](https://github.com/advisories/GHSA-ghv9-86vm-4v8m) · [待办](TODOLIST.md)
- 后端最低 Go 版本调整为 `1.26.11`，更新 `brotli`、`compress`、`quic-go`、`x/net`、`x/crypto`、gRPC 和 Xray 模块至修复版本。适配更新后的 VLESS 用户列表字段，保留旧 Xray 实例的 Shadowsocks 枚举编码。`go build`、`go vet`、`go test` 和 `errgate` 通过，`govulncheck` 对 `linux/amd64`、`CGO_ENABLED=0` 的服务入口复扫为 0 项。SQLite 驱动继续使用已验收的版本，其内嵌 SQLite `3.53.3` 的后续升级需复核迁移与备份回退。[Xray 公告](https://pkg.go.dev/vuln/GO-2026-6651) · [SQLite 上游公告](https://www.sqlite.org/cves.html)
- Alpine 生产阶段安装 `3.24` 分支的系统补丁，隔离容器确认 OpenSSL `3.5.9-r2`、zlib `1.4-r0` 和 CA 文件可用。现有六个 Actions 主版本指向各自最新稳定版本。候选构建使用 `v4.1.8-beta.1`，Step 7 的真实平台发布验收继续待完成。[Alpine 安全数据库](https://secdb.alpinelinux.org/v3.24/main.json)

### 变更记录

| 版本 | 日期 | 说明 |
| --- | --- | --- |
| v1.0 | 2026-11-30 | 根据 Design8、构建前研究和用户确认，建立 Step 0～7 的构建与发布验收计划。 |
| v1.1 | 2026-11-30 | Step 0 基线验收通过，保留旧版样本与备份，记录隔离出站和 Step 2、Step 7 的前置核实项。 |
| v1.2 | 2026-11-30 | 用户确认 V.PS Service ID 在全平台唯一，明确 Step 2 唯一约束和跨账号重复绑定验收。 |
| v1.3 | 2026-11-30 | Step 1 本地验收通过，记录平台目录、适配分流、请求合同和兼容性证据。 |
| v1.4 | 2026-11-30 | Step 2 本地验收通过，记录正式迁移、账号与快照、配置覆盖、清空和备份证据。 |
| v1.5 | 2026-11-30 | Step 3 本地验收通过，记录调度、账号续期、手动任务及快照回写。 |
| v1.6 | 2026-11-30 | 复核 Step 2 的前向迁移，修复 Step 3 的启动调度顺序和无主机 V.PS 账号缓存。 |
| v1.7 | 2026-12-01 | Step 4 本地验收通过，记录正式版 HTTP 合同、旧写拦截与首页兼容投影。 |
| v1.8 | 2026-12-01 | Step 5 本地验收通过，记录正式版管理设置、成员首页和隔离浏览器验证。 |
| v1.9 | 2026-12-01 | 复核并修复 Step 4 任务查询返回码和 Step 5 主机诊断残留。 |
| v1.10 | 2026-12-01 | Step 6 联合门禁、隔离浏览器、整库升级、追踪重置及 v4.1.7 回退验收通过。 |
| v1.11 | 2026-12-01 | 启动 Step 7 单主机验收，记录真实出网预检及工程复验结果。 |
| v1.12 | 2026-12-01 | 记录搬瓦工真实折半和同卷重启复采、V.PS 已有人工测试及 UI 反馈，保留双账号发布验收待办。 |
| v1.13 | 2026-12-01 | 修复主机绑定界面反馈，完成 Chrome 验收并保留原数据卷重建本地测试容器。 |
| v1.14 | 2026-12-01 | 修复候选构建依赖审计阻塞，复核 Go、Alpine 和 Actions，记录候选标签及本地验证。 |
