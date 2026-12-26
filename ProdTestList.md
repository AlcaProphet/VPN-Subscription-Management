# ProdTestList.md — 当前人工核验清单

> 本文件跟踪基础模式待执行或待复验的 Production、浏览器和真实客户端人工项目。详细过程与证据见对应 Build／Issue。

## 当前人工核验项目

### 整站备份与 Setup 恢复

2026-12-26 使用电脑插件和 Chrome 访客会话完成以下模拟用户核验。测试使用独立 Production 目标、专用数据卷、合成账号与隔离 Keycloak realm。 [Build44 Step 16 证据](Build44.md#619-step-16-执行记录2026-12-26)

- [x] **PT-B44-01 模拟通过**　在线明文及维护加密包下载、同一产物重试、定时计划、首次空库和普通清空后的 Setup 恢复通过，旧私有备份及索引经过字节校验。
- [x] **PT-B44-02 模拟通过**　原本地管理员和普通成员登录通过。OIDC-only 目标使用真实 Keycloak，验证带前缀的 HTTPS 推导回调和显式根回调、绑定拒绝与通过、恢复就绪和正式登录。原订阅、分享及公开安装包字节一致。
- [x] **PT-B44-03 模拟通过**　源容器停机后在管理端接管，目标恢复执行 Cron 并保留已有私有备份。v4.1.7 旧包拒绝、取消及同一浏览器重新开窗复验通过。外部后台联动替身、升级及回退证据见 Build44。 [历史 R29-01](docs/reports/Issue/Issue15.md#r29-01-setup-新库导入被错误要求同时输入-import-和-disable)
- [ ] **用户部署环境确认**　使用实际部署入口、经授权的外部提供方测试身份和任务配置复核回调、恢复及接管。 [Build44 Step 16 发布门槛](Build44.md#step-16--人工核验发布门槛和专项收口)

### 历史结果

2026-11-24 用户确认基础模式服务器剩余流量的首版与多主机扩展均通过真实平台验收，搬瓦工和 V.PS 运行正常，无异常。[Build41 Step 7](docs/reports/Build/Build41.md#step-7--真实平台与出网验收) · [Build42 Step 2](docs/reports/Build/Build42.md#step-2--两家真实平台与目标容器)

Build32 Step 21 正式浏览器与 API 验收、Step 22 隔离候选 smoke 已通过。R34 双产物视觉复核已完成。[Build32.md](docs/reports/Build/Build32.md) · [Issue19.md](docs/reports/Issue/Issue19.md) · [Issue20.md](docs/reports/Issue/Issue20.md)

2026-10-24 用户豁免了 **PT-B32-17-02（TrustTunnel HTTP/2、QUIC 与复用模式）** 和 **PT-B32-18-02（OpenVPN 用户名密码、证书与组合认证）**。两项真实连接均未执行。[Build32 Step 22](docs/reports/Build/Build32.md#step-22联合门禁隔离-smoke-与归档)

Xray 人工核验见 [XrayRelated1.md](XrayRelated1.md)。当前发布记录见 [TODOLIST.md](TODOLIST.md#当前基线)。

## 变更记录

- 2026-12-26 登记 PT-B44-01～03 模拟用户结果和真实 Keycloak 验证，保留用户部署环境确认项。
- 2026-12-24 登记 Build44 整站备份及新 Setup 恢复的人工核验项，保留旧 R29-01 追溯入口。
- 2026-11-24 登记用户确认的 Build41／Build42 真实平台验收结果。
- 2026-11-12 清理已完成项目及重复执行记录，保留验收和用户豁免的证据入口。
