# WatchAlert-AIOps

[WatchAlert-AIOps](https://github.com/mysStack/WatchAlert-AIOps) 是 mysStack 基于 [opsre/WatchAlert](https://github.com/opsre/WatchAlert) 维护的分支版本，用于集中管理告警、值班与故障调查。

## 版本说明

- **已提供**　沿用上游告警与值班能力，提供 WatchAlert-AIOps 登录页、页面标题和导航标识的 [Helm 部署配置](deploy/helmchart/README.md)。
- **计划接入**　将触发和恢复事件交给 Holmes Console，由 HolmesGPT 执行只读调查。自动处理和变更审批尚未上线。
- **兼容性**　沿用 WatchAlert API、规则 JSON 格式与 Helm Chart 名称。独立的 Web 镜像来自上游。

## 定制版开发与验证

`custom` 从上游 `v3.10.0` 建立，包含 API Key 属主校验修复 #272。新功能与修复从 `custom` 分支开发。生产环境仍需单独发布。分支推送只测试和构建，符合 `vX.Y.Z-aiops.N` 格式且指向 `custom` 历史的版本标签才会触发 GHCR 镜像发布。

- **告警恢复**　查询失败、指标截断或多数据源部分失败会暂停整条规则的恢复判断，清除已累计的正常时间。成功的空向量保留上游行为，支持 `up == 0` 等过滤式查询。
- **日志预览**　通过当前租户和数据源详情读取权限查询。VictoriaLogs 使用页面传入的分钟数，缺省 15 分钟。
- **日志计数**　原始查询触及样本上限时，在同一时间范围追加服务端计数。支持以 `| stats count()` 或 `| stats count() as hits` 结尾的单值查询。分组统计仍按结果行数判断。
- **前端**　[WatchAlert-AIOps-web](https://github.com/mysStack/WatchAlert-AIOps-web) 单独维护。

```bash
go test -mod=readonly ./alert/... ./api ./internal/middleware ./pkg/provider ./pkg/oidc ./pkg/tools
CGO_ENABLED=0 go build -mod=readonly -o /tmp/w8t ./cmd
# Linux 本地 Docker，使用独立的临时日志库和 800 条合成日志
bash scripts/test-victorialogs.sh
```

## 上游功能概览

🌐 **统一可观测性**

- 统一接入 Metrics、Logs、Traces 和 Kubernetes Events，覆盖 Prometheus、Loki、Elasticsearch、VictoriaLogs、ClickHouse、阿里云 SLS、Jaeger、AWS CloudWatch 等数据源
- 在同一套告警规则与故障中心中关联多类观测数据，减少工具切换和信息割裂

🎯 **灵活的告警检测**

- 支持 PromQL、日志查询、Trace 状态、CloudWatch 指标和 Kubernetes 事件等多种检测方式
- 可配置评估周期、持续时间、告警等级、恢复条件和 Recording Rule，满足不同业务的监控需求

🧠 **AI 辅助分析**

- 结合告警规则、查询语句和事件内容生成分析结果，辅助判断异常原因
- 提供排查建议与修复思路，并支持深度分析，让告警信息更容易理解和处理

🚨 **完整的告警生命周期**

- 通过故障中心统一管理告警，支持分组聚合、去重、静默、认领、评论和历史追踪
- 支持多级告警升级、重复通知、超时处理和责任人转接，推动告警从发现到恢复闭环

🕰️ **值班与通知协同**

- 支持轮班排班、值班日历、节假日调整和交接，告警通知自动匹配当班责任人
- 支持飞书、钉钉、企业微信、邮件、Slack、Webhook、短信和电话等通知方式，并提供可自定义的通知模板

📡 **主动探测与故障发现**

- 支持 HTTP、TCP、ICMP 和 SSL 拨测，将可用性与延迟指标写入监控数据源
- 通过主动探测及时发现服务不可达、证书异常和网络连接问题

🔐 **多租户与权限管理**

- 支持多租户隔离、角色权限、API Key 和审计日志，适合团队协作与多环境管理
- 支持 LDAP 和 OIDC 等企业级身份接入，降低统一运维管理成本

## 📚 上游文档

- [功能介绍](https://cairry.github.io/docs/)
- [快速部署](https://cairry.github.io/docs/install/docker.html)


## 🎉 上游界面预览
| ![Login](assets/login.png) | ![Home](assets/home.png)            |
|:--------------------------:|------------------------------|
|    ![rule](assets/rule.png)     | ![faultcenter](assets/faultcenter.png)  |
|   ![topology](assets/explor.png)    | ![duty](assets/duty.png)           |
|  ![probe](assets/probe.png)   | ![datasource](assets/datasource.png)|
|   ![tenant](assets/tenant.png)      | ![notity](assets/notify.png)             |

## 🧑‍💻 上游社区
- 搜索微信号 `Cairry8`，备注 `WatchAlert 入群`

## 🏆 赞助上游项目
- [前往查看](./sponsors-alternative.md)
- 欢迎通过项目顶部的 "**Sponsor**" 按钮支持我们！

## 🎸 支持上游项目
- 如果你觉得 WatchAlert 还不错，可以通过 Star 来表示你的喜欢
- 在公司或个人项目中使用 WatchAlert，并帮忙推广给伙伴使用
