# 变更记录

本文件遵循 [Keep a Changelog](https://keepachangelog.com/zh-CN/1.1.0/) 结构，
版本号遵循 [语义化版本](https://semver.org/lang/zh-CN/)。

## [Unreleased]

## [0.1.1] - 2026-12-09

### 修复


## [0.1.0] - 2026-12-09

### 新增

- 模型聚合：`GET /v1/models` 返回所有上游模型的并集，每条带 `x_union_concurrency`（各上游槽位之和）、`x_union_upstreams`、`x_union_inflight`。
- 请求透传：`POST /v1/chat/completions`、`/v1/completions`、`/v1/responses`、`/v1/embeddings`，SSE 逐块刷新，不缓冲。
- 并发调度：按 `(上游, 模型)` 维护槽位池，先挑负载率最低且有空槽的上游，全部占满时按 `queue_timeout_sec` 排队，超时返回 `429 slots_exhausted`。
- 健康检查：定期 `GET /v1/models` 探活，连续两次失败即标记离线并从聚合视图摘除。
- 状态页：内嵌单页，2 秒轮询刷新，展示上游状态、槽位占用、聚合模型并发、最近请求（状态码、首字节耗时、总耗时、字节数）。
- 管理接口：`GET/POST /api/upstreams`、`DELETE /api/upstreams/{id}`、`POST /api/upstreams/{id}/probe`、`POST /api/runtime`、`GET /api/status`、`GET /api/events`（SSE）。
