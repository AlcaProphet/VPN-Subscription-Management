# ProdTestList.md — 当前人工核验清单

> 本文件跟踪基础模式待执行或待复验的 Production、浏览器和真实客户端人工项目。详细过程与证据见对应 Build／Issue。

## 当前人工核验项目

### 整站备份与 Setup 恢复

以下项目等待 Build44 联合验收后的人工核验，使用独立 Production 目标与专用数据卷。 [Build44 Step 16](Build44.md#step-16--人工核验发布门槛和专项收口)

- [ ] **PT-B44-01** 从管理端下载明文及加密 `.vpnbackup`，核对手动任务、下载重试与可选定时计划。分别在首次空库和清空后空库通过 Setup 完成恢复，确认私有备份和历史索引仍在。
- [ ] **PT-B44-02** 以原本地管理员和 OIDC-only 管理员分别走通对应登录流程。按实际入口核对 HTTPS、回调地址、恢复就绪及重新登录，复验原订阅、分享和公开文件。
- [ ] **PT-B44-03** 核对旧站任务已经停用，再通过管理端确认接管，检查目标定时计划、备份目录和外部集成。使用已知旧包验证新版 Setup 拒绝并可取消。旧配置导入双确认词问题见归档。 [R29-01](docs/reports/Issue/Issue15.md#r29-01-setup-新库导入被错误要求同时输入-import-和-disable)

### 历史结果

2026-11-24 用户确认基础模式服务器剩余流量的首版与多主机扩展均通过真实平台验收，搬瓦工和 V.PS 运行正常，无异常。[Build41 Step 7](docs/reports/Build/Build41.md#step-7--真实平台与出网验收) · [Build42 Step 2](docs/reports/Build/Build42.md#step-2--两家真实平台与目标容器)

Build32 Step 21 正式浏览器与 API 验收、Step 22 隔离候选 smoke 已通过。R34 双产物视觉复核已完成。[Build32.md](docs/reports/Build/Build32.md) · [Issue19.md](docs/reports/Issue/Issue19.md) · [Issue20.md](docs/reports/Issue/Issue20.md)

2026-10-24 用户豁免了 **PT-B32-17-02（TrustTunnel HTTP/2、QUIC 与复用模式）** 和 **PT-B32-18-02（OpenVPN 用户名密码、证书与组合认证）**。两项真实连接均未执行。[Build32 Step 22](docs/reports/Build/Build32.md#step-22联合门禁隔离-smoke-与归档)

Xray 人工核验见 [XrayRelated1.md](XrayRelated1.md)。当前发布记录见 [TODOLIST.md](TODOLIST.md#当前基线)。

## 变更记录

- 2026-12-24 登记 Build44 整站备份及新 Setup 恢复的人工核验项，保留旧 R29-01 追溯入口。
- 2026-11-24 登记用户确认的 Build41／Build42 真实平台验收结果。
- 2026-11-12 清理已完成项目及重复执行记录，保留验收和用户豁免的证据入口。
