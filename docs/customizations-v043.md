# v0.4.3 本地改造

基线：上游 `v0.4.3`（`63a24c7b`）。开发分支：`custom/v043`。
原始工作区 `/opt/deeix-chat/source` 保留；本次实现在 `/opt/deeix-chat/v043-custom`。

## 保留的功能

- 管理员一次性代登录链接、用户管理页入口、token 哈希、目标角色限制及创建/消费审计。
- 管理员发放限时余额、限时余额兑换码、0.1–3650 天（含小数）有效期、最早到期优先扣款、到期回收和管理员减余额时同步扣减批次。
- 余额两位小数展示；非零小额显示 `< $0.01`，负的小额显示 `> -$0.01`，避免误显示零。

不迁移已废弃的 sub2api 价格同步脚本；retry/context 修复使用上游实现。

## 限时余额实现

保留兼容现有数据的“账户总余额 + 限时批次 + 余额流水”模型。余额和批次始终在同一事务内变更；统一先锁账户，再锁批次。

- `getOrCreateBillingAccountForUpdate` 统一执行过期处理，覆盖账户读取、发放、充值、兑换、消费、周期超额及预留/追加预留。
- 管理员列表仅清理当前查询用户，不再触发全局回收。后台每分钟扫描，以用户为单位批量处理；启动幂等、可取消、有超时，失败写日志，成功提交后才累计回收数量。
- 管理员发放与兑换共用批次创建函数。已有欠费先抵债，只把未消费部分记为可过期余额，避免到期时二次扣除后续永久充值。
- `RaiseUsageBalanceReservation` 即使所需额度小于已有预留，也重新检查可用余额，防止过期额度绕过校验。
- 管理员发放使用客户端稳定的 `idempotencyKey` 和数据库 `(user_id, ref_no)` 非空唯一索引。同请求重试返回原批次、当前余额；修改金额/时长/管理员/说明但复用 key 时拒绝。
- 内部有效期使用整数秒。订阅 `durationDays` 保持整数；余额兑换码使用独立字段。历史余额兑换码与旧快照仍兼容读取。

保持原有结算语义：预留是预算检查，不延长赠送额度有效期。请求执行中额度到期时，最终结算使用当时仍有效的余额；已发生的真实费用仍完整入账，可能形成欠费。之后的新调用会被余额检查拦截。本次没有引入按批次冻结额度的另一套钱包语义。

新增字段：`billing_expiring_credits.grant_duration_seconds`，仅用于管理员请求幂等校验；旧行默认 0，不修改原金额和到期时间。

## API 调整

管理员发放示例：

```json
{"creditUSD":20,"durationDays":0.1,"idempotencyKey":"client-generated-uuid","description":"活动额度"}
```

余额兑换码创建示例：

```json
{"mode":"usage","creditUSD":20,"balanceDurationDays":0.1}
```

`balanceDurationDays` 不传或为 0 表示永久；订阅兑换码仍传整数 `durationDays`。新版前端已同步。自定义外部调用方需更新旧的余额 `durationDays` 入参；历史数据库无需手工重写。

兑换码及兑换记录响应增加 `balanceDurationSeconds`，记录快照单独保存 `balance_duration_seconds`，不把小数写入订阅天数字段。Swagger 与 TypeScript 契约由源码重新生成。

## 代登录适配范围

保留现有登录行为：只有活跃 superadmin 能生成链接；活跃的非 superadmin 用户才能被代登录；消费时再次检查双方权限。一次性链接默认 10 分钟，范围 1–60 分钟。

链接新 token 放在 URL fragment，页面取出后立即清除地址栏中的票据；仍兼容旧 query 链接。域名使用配置的 `public_web_base_url`，未配置时由浏览器解析相对路径，不信任请求的 forwarded host。

本次按“保留现有管理员代登录”移植普通用户会话语义：链接时效不等于登录后的会话时效。没有额外实现支持专用会话、只读限制或敏感操作拦截；创建/消费审计及 token 对应 session 的关联继续保留。

## HTTP/1.1 实测（2026-09-22）

生产库中的三条 upstream 均指向 `https://sub2api.kfjie.me`。从当前主机直连该地址测试：

| 测试 | 结果 |
| --- | --- |
| TLS 同时提供 h2、http/1.1 | 选择 http/1.1 |
| TLS 只提供 h2 | 握手失败 |
| Go 1.26.8，`ForceAttemptHTTP2=true`，`GODEBUG=http2client=1` | HTTP/1.1，401 |
| 同一 Go 客户端，`GODEBUG=http2client=0` | HTTP/1.1，401 |

请求为无凭据的 `/v1/models` GET，401 是预期认证结果；未调用付费模型。当前直连协议相同，因此无法证明禁用 HTTP/2 对 SSE 稳定性有额外帮助。该探测不验证代理链路、未来服务端配置或长时间 SSE 的稳定性。

Go 源码确认 `http2client=0` 开关确实有效，但它影响整个进程的出站 HTTP 客户端。新版本候选部署默认清空该变量；如果未来复现 HTTP/2 特有的问题再启用。可复现探测：

```bash
cd backend
GODEBUG=http2client=1 go run ../scripts/probe-http-protocol.go https://sub2api.kfjie.me/v1/models
GODEBUG=http2client=0 go run ../scripts/probe-http-protocol.go https://sub2api.kfjie.me/v1/models
```

## 验证与部署

验证包括 Go 全量测试、后端质量检查、计费/认证 race 检测、前端 lint/typecheck/生产构建、API 契约检查。新增回归覆盖幂等发放、回滚、并发回收、追加预留、跨到期结算、周期超额、延迟支付回调、抵债及一次性代登录权限/重放。

改造版在断网容器中操作 SQLite 一致性副本，`/readyz` 返回正常，`/auth/impersonate` 页面可访问。副本迁移后 integrity_check 为 ok，原有 3 条限时余额、13 条代登录 token、4 个兑换码保留；两个账户余额合计仍为 20670172000 nanousd。新增唯一索引正常创建。

正式切换前需对 SQLite 做包含 WAL 的一致性备份，并备份存储文件和配置。回滚使用升级前数据库备份配合旧镜像，不让旧程序直接使用新版迁移后的库。

候选镜像构建和部署合成配置（不启动服务）：

```bash
docker build -t deeix-chat:local-0.4.3-impersonation-expiring .
docker compose -f /opt/deeix-chat/docker-compose.yml -f /opt/deeix-chat/v043-custom/deploy/compose.v043.override.yaml config --quiet
```

`deploy/compose.v043.override.yaml` 仅指定候选镜像并清空 GODEBUG，保留当前卷、端口和网络。正式服务未切换。新版上下文配置、知识库等仍采用 v0.4.3 自身的迁移行为，本次未额外修改业务配置。
