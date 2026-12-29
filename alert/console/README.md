# WatchAlert-AIOps 向 Holmes Console 投递告警

该功能默认关闭。它在人工通知聚合前处理允许范围内的逐条告警，独立于普通 Webhook。前端无需填写密钥。未符合范围、未启用恢复通知或处于静默及抑制状态的告警不进入机器入口。投递不调用模型，不修改人工通知的 LastSendTime。

## 部署前提

- 先准备独立的 Console 接收器和运维数据库，验证入库后才应答 HTTP 200。目标固定为 `https://holmes-console-receiver.holmesgpt.svc:9443/integrations/watchalert/events`，证书 SAN 须覆盖该服务名。仅对集群内部试点后端放行。
- 先备份 WatchAlert 数据库，在专用试点故障中心开启恢复通知。保持现有站内组不变。使用已核准的租户、故障中心和规则 ID。测试和人工通知无需使用机器凭据。
- 通过受管部署为后端注入以下设置。证书和机器凭据通过只读文件挂载，不写入通知 URL、页面、审计参数或规则标签。

| 环境变量 | 说明 |
|---|---|
| WA_CONSOLE_ENABLED | 仅 true 启用，缺省关闭。配置无效时记录错误并跳过机器通道 |
| WA_CONSOLE_TENANT | 允许的租户 ID |
| WA_CONSOLE_CENTER | 单个试点故障中心 ID |
| WA_CONSOLE_RULES | 逗号分隔的规则 ID，省略空格，不接受通配符 |
| WA_CONSOLE_CA_FILE | 内部 CA 证书文件路径，启动时加载 |
| WA_CONSOLE_TOKEN_FILE | 与接收器绑定的机器凭据文件路径，每次发送重新读取。推荐 32 字节随机值的十六进制表示 |

## 可靠性和排查

启用并通过配置检查后，后端通过 GORM 建立 `console_outbox` 表。按目的地、租户、故障中心、规则、事件、首次触发时间和方向去重。恢复记录与机器队列同一事务提交，随后只清理缓存中同一故障周期的恢复记录。告警原文、联系人、值班人和查询语句不进入机器消息。仅保留协议需要的事件字段和 namespace、job、node、pod、service 标签。

每条消息通过条件更新领取，租期 30 秒。单请求超时 5 秒。网络失败、HTTP 408、429 或 5xx 最多尝试 6 次，等待时间依次为 5、10、20、40、80 秒，另有轮询调度时间。证书身份异常、重定向和其他非 200 响应不视为成功。成功后清空正文并保留去重记录。接收器使用事件键幂等入库，应答丢失仍可能导致重投。

```sql
SELECT state, result, COUNT(*) AS deliveries, MIN(created_at) AS oldest
FROM console_outbox GROUP BY state, result;

SELECT id, event_id, rule_id, recovered, attempts, result, updated_at
FROM console_outbox WHERE state = 'failed' ORDER BY updated_at DESC LIMIT 30;
```

永久失败先核对身份、接收器和消息有效性。仅在问题已修复、该事件仍在授权范围且接收端幂等生效后，操作员才可按单行 id 将有正文的 failed 记录重置为 pending，并把 attempts、due 置为 0。没有自动批量补发机制。停用时将开关设置为 false 并按受管方式发布，保留历史和待投递记录。进程重启后只领取当前配置允许的待投递记录。范围收窄时同时停用旧实例，核对在途发送。上线前应约定记录保留期和积压告警。

此通道不替代人工通知或对账。数据库不可用且告警已在两次扫描之间恢复时，触发记录可能缺失。静默、丢失或迟到的恢复需用 Console 对账核实。未修改普通 Webhook 的历史 TLS 行为，不要给普通路由配置 Console 机器凭据。

## 测试

- 在仓库根目录执行 `go test -mod=readonly ./alert/... ./internal/cache ./pkg/tools`，包含同规则不同 Pod、错误证书、重定向、503 重试、重启接管、历史写入失败和静默过滤。
- Linux 本地 Docker 可执行 `bash scripts/test-console-delivery.sh`。临时 MySQL 和 Redis 容器使用独立 Unix 套接字并关闭网络，不使用现有数据库。可通过 MYSQL_TEST_IMAGE 和 REDIS_TEST_IMAGE 指定本机镜像。

## 双向 TLS 与 Slack 试点

试点接收进程要求客户端证书和密钥。发送进程需将 console-delivery-client Secret 中的 client.crt 和 client.key 分别只读挂载至 WA_CONSOLE_CLIENT_CERT_FILE 和 WA_CONSOLE_CLIENT_KEY_FILE 指定路径。另从 console-delivery-pilot 挂载 ca.crt 与 token。前两项任一配置不完整时初始化失败。两项都省略时客户端仍支持单向 TLS，但试点接收器会拒绝握手。

Slack 通知路由可使用固定逻辑引用 secret://slack/incoming。只允许 WA_SLACK_TENANT 绑定的租户。WA_SLACK_WEBHOOK_FILE 指向只读挂载的 专用 Slack Secret 的 webhook 字段。测试该引用要求创建通知对象的权限。新版 Slack 发送器只支持标准 hooks.slack.com/services 地址、强制校验 HTTPS、禁用重定向，错误不包含凭据。常驻服务升级并挂载前，旧版不支持该引用。试点对象不关联任何真实通知。仅使用内置测试文案验证过一次。

## 调查结果由 WatchAlert 通知

正向通道开启后，另设 WA_RESULTS_ENABLED=true 才会启动内部端口 9444。POST /integrations/console/results 要求双向 TLS 与专用 Bearer，拒绝与正向投递共用令牌。设置 WA_RESULTS_TOKEN_FILE、WA_RESULTS_CERT_FILE、WA_RESULTS_KEY_FILE、WA_RESULTS_CLIENT_CA_FILE 与 WA_RESULTS_NOTICE。服务端证书应覆盖 watchalert-results.watchalert.svc。仅经受限 ClusterIP 提供，不对外发布。此开关会创建 console_result_receipts 表。

结果只接受已投递周期的 tenantId、rule_id、eventId、first_trigger_time、fingerprint、outcome、summary、recommendation、evidence_ref。只支持单条 Slack 挂载凭据路由。对端无权指定通知对象、执行变更、切换严重级别或更新告警状态。通知记录使用原有 Sender。收据分调查与恢复两个阶段，已发送的相同请求只确认，冲突或发送状态不确定时人工核对。收到 200 可视为下游发送器确认成功，不能证明收件人已读。

WA_RESULTS_DEFER_P2=true 可选启用 P2 首次等待。只对唯一匹配的试点通知对象生效，未收到结果最多等五分钟。P0、P1、其他通知对象和告警升级保持原路径。发送异常或数据库不可用时恢复原通知逻辑。监控恢复和独立复核是不同消息。回退先关等待再关闭结果入口。

在仓库根目录执行 bash scripts/test-result-contract.sh /path/to/holmes-console ，通过隔离 Docker 网络对接 Node 客户端及模拟 Slack。结果调用样例与 PostgreSQL 迁移说明见 Console 仓库 docs/watchalert-results.md。
