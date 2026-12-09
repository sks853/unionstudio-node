# 变更记录

本文件遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/) 结构，
版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

## [Unreleased]

## [0.2.2] - 2026-12-09

### 新增

- 「进行中」面板：请求一进入网关就登记，实时显示模型、命中上游、路径、已运行时长与已回写字节，结束后才转入「最近请求」。此前长耗时的流式推理在结束前完全不可见。

### 变更

- `requests_total` 改为「已开始」，新增 `requests_done` 表示已完成；`/api/status` 新增 `inflight` 数组。

## [0.2.1] - 2026-12-09

### 变更

- 去除所有与特定产品绑定的措辞与地址：代码注释、页面文案、变更记录、示例配置一律改为「上游实例」等中性表述，示例地址换成中性的内网占位。
- 示例配置中的设备名与 IP 改为占位值，不携带任何实际部署信息。

## [0.2.0] - 2026-12-09

### 新增

- 配置热加载：配置文件被外部修改后 1 秒内自动生效，不再需要重启。
- 配置回滚：外部改动不合法（语法错误、取值越界、上游非法）时拒绝应用，并自动把文件写回上一份合法配置，同时在页面顶部提示原因。
- 配置接口：`GET /api/config` 读取完整配置，`POST /api/config` 部分更新并立即落盘；`listen` 改动会提示需要重启。
- 请求日志：`log.enabled` 开关。开启时按天写 `requests-YYYYMMDD.jsonl`，每条含排队耗时、首字节耗时、总耗时、字节数、状态码、客户端地址以及完整的请求体和响应体（按 `log.max_body_bytes` 截断）；关闭时完全不采集正文、不产生磁盘 IO。
- 日志保留：`log.keep_days` 自动清理过期日志文件。
- 最近请求面板开关：`recent.enabled` 关闭后既不记录也不下发，页面整块隐藏。
- 最近请求保留条数：`recent.limit`，0 表示默认滚动窗口（200 条），上限 20000；单次 `/api/status` 最多下发 200 条，避免高频请求拖死页面。

### 变更

- 配置结构升级：新增 `log` 与 `recent` 两段；老配置文件加载时自动补默认值。
- 首次启动时若配置文件不存在，会直接生成一份默认配置。
- 移除 `POST /api/runtime`，其能力并入 `POST /api/config`。
- 请求记录新增 `queue_ms` 字段。

## [0.1.1] - 2026-12-09

### 修复

- 修正上游路径拼接：`base_url` 已带 `/v1` 时，透传路径不再产生 `/v1/v1/responses` 这类重复版本段，真实上游此前会返回 `Unexpected endpoint or method`。

## [0.1.0] - 2026-12-09

### 新增

- 上游注册表：增删改上游实例（`base_url`、`api_key`、槽位数、启用开关），改动即时落盘并热生效。
- 模型聚合：`GET /v1/models` 返回所有上游模型的并集，每条带 `x_union_concurrency`（各上游槽位之和）、`x_union_upstreams`、`x_union_inflight`。
- 请求透传：`POST /v1/chat/completions`、`/v1/completions`、`/v1/responses`、`/v1/embeddings`，SSE 逐块刷新，不缓冲。
- 并发调度：按 `(上游, 模型)` 维护槽位池，先挑负载率最低且有空槽的上游，全部占满时按 `queue_timeout_sec` 排队，超时返回 `429 slots_exhausted`。
- 健康检查：定期 `GET /v1/models` 探活，连续两次失败即标记离线并从聚合视图摘除。
- 状态页：内嵌单页，2 秒轮询刷新，展示上游状态、槽位占用、聚合模型并发、最近请求（状态码、首字节耗时、总耗时、字节数）。
- 管理接口：`GET/POST /api/upstreams`、`DELETE /api/upstreams/{id}`、`POST /api/upstreams/{id}/probe`、`POST /api/runtime`、`GET /api/status`、`GET /api/events`（SSE）。
