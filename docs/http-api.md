# 接口说明

分两类：`/api/*` 是管理接口，页面用的，也可以脚本直接调；`/v1/*` 是对客户端的 OpenAI 兼容入口。

## 通用约定

- 请求与响应都是 JSON，`Content-Type: application/json`。
- 管理接口不做鉴权，只应监听在回环地址或可信网络里。
- 出错时返回非 2xx，响应体固定为：

```json
{ "error": { "type": "invalid_config", "message": "listen 不是合法的 host:port" } }
```

`type` 是给程序判断的枚举，`message` 是给人看的说明。

## 快速自检

```powershell
curl http://127.0.0.1:8080/api/status
curl http://127.0.0.1:8080/v1/models
```

## 管理接口

| 方法与路径 | 用途 |
| --- | --- |
| `GET /api/status` | 状态快照：上游、聚合模型、在飞请求、最近请求、运行时长 |
| `GET /api/events` | SSE 事件流，首帧立即下发，之后按周期推送 |
| `GET /api/config` | 读取完整配置 |
| `POST /api/config` | 部分更新并立即落盘，只改请求里出现的字段 |
| `GET /api/config/export` | 导出配置为文件下载 |
| `POST /api/config/import` | 导入配置，整体替换并立即重新探活 |
| `GET /api/upstreams` | 列出上游（含运行态） |
| `POST /api/upstreams` | 新增或更新上游，按字段合并 |
| `DELETE /api/upstreams/{id}` | 删除上游，同时清理运行态与并发池 |
| `POST /api/upstreams/{id}/probe` | 立即探活一次 |
| `POST /api/probe-models` | 按地址与密钥预览模型列表，不落配置 |
| `POST /api/listen` | 切换监听地址，或停止 / 恢复对外监听 |
| `POST /api/restart` | 先应答再重启 |
| `POST /api/stop` | 先应答再停止进程 |

### `GET /api/status`

```json
{
  "version": "0.7.5",
  "listen": "127.0.0.1:8080",
  "uptime_sec": 128,
  "requests_total": 0,
  "requests_done": 0,
  "recent_enabled": true,
  "recent_limit": 0,
  "upstreams": [],
  "models": [],
  "inflight": [],
  "recent": [],
  "log": { "enabled": false, "dir": "logs", "written": 0, "dropped": 0, "bytes": 0 },
  "config_path": "config.json",
  "config_error": "",
  "config_error_at": "0001-01-01T00:00:00Z",
  "listening": true,
  "paused": false
}
```

几处容易读错的字段：

- `upstreams[].healthy` 是探活结果，`last_error` 是最近一次失败原因，`latency_ms` 是探活耗时。
- `upstreams[].lost_models` 是配置里指向过、但上游当前不再提供的模型。
- `models[].routes` 是这个模型在每台上游上的并发额度与在飞数。
- `inflight` 只含进行中的请求，`recent` 只含已完成的，两者都不进磁盘。
- `config_error` 非空表示上次读文件时校验失败、配置已回滚，内容就是拒绝原因。
- `listening` 表示此刻是否有对外监听；`paused` 表示已按开关停下、只剩回环上的控制页。两者都只反映运行态，不进配置文件。

### `GET /api/events`

`text/event-stream`。连接建立后立刻推一帧，之后每 2 秒推一次状态快照，内容与 `/api/status` 相同。客户端断开即停止推送。

### `GET /api/config`

```json
{ "path": "config.json", "config": { "...": "完整配置" } }
```

### `POST /api/config`

只改请求里出现的字段，其余保持原样。字段用指针接收，所以"传了 0"和"没传"是两件事。

```json
{ "listen": "127.0.0.1:8081", "queue_timeout_sec": 60 }
```

支持 `listen`、`queue_timeout_sec`、`probe_interval_sec`、`log.*`、`recent.*`。`listen` 是热生效的：请求里带了新地址就先切监听，切成功才落盘，失败返回 409 `listen_failed`，配置保持原样。响应里的 `listen` 是切完之后实际绑定的地址，`restart_required` 恒为 `false`。

显式传空字符串或 0 会被拒绝，而不是悄悄换成默认值。

### `POST /api/listen`

三件事共用这个入口：换监听地址、停止对外监听、恢复对外监听。进程在任何一种情况下都不退出。

**换地址**

```json
{ "listen": "127.0.0.1:8081" }
```

```json
{ "ok": true, "listen": "127.0.0.1:8081", "previous": "127.0.0.1:8080" }
```

顺序是先在新地址上起监听、成功后再写配置文件。新地址绑不上（端口被占、地址不可用）时返回 409 `listen_failed`，旧监听与配置文件都不动。`listen` 为空返回 400 `invalid_listen`。切到新地址后原来的页面地址就失效了，要用新地址访问。

**停止对外监听**

```json
{ "on": false }
```

```json
{ "ok": true, "listening": false, "pausing": true, "control": "127.0.0.1:8080" }
```

停止后原来的地址不再对外服务，同一端口上只在回环地址留一个控制页，用来说明当前状态并提供重新开启的按钮。配置文件不动，所以重启进程会照配置恢复监听。应答先返回、切换随后完成，调用方拿到 `control` 就该去那个地址看。

**恢复对外监听**

```json
{ "on": true }
```

只能在控制页上调：控制页的 `POST /api/listen` 带 `{ "on": true }` 时按配置文件里的 `listen` 恢复，应答 `{ "ok": true, "resuming": true }`，随后页面跳到恢复后的地址。已经处于监听状态时再发 `{ "on": true }` 只会回一行当前地址，不产生任何动作。

### `GET /api/config/export`

返回附件下载，文件名形如 `unionstudio-0.7.5-config-20261211-152030.json`。内容见[配置说明](configuration.md#导入导出)。`_export.listen` 是导出那一刻实际在用的监听地址。

### `POST /api/config/import`

请求体是导出文件的原始内容（带 `_export` 信封），或一份裸配置。

```json
{ "ok": true, "upstreams": 0, "listen": "127.0.0.1:8080", "need_restart": false }
```

导入的 `listen` 与当前不同时会顺带切过去；`need_restart` 只在这次切换失败时为 `true`，此时进程仍留在原地址。

失败情形：

| 状态码 | `type` | 原因 |
| --- | --- | --- |
| 400 | `bad_json` | 不是合法 JSON，或既没有 `config` 段也不是一份配置 |
| 400 | `wrong_product` | 文件来自其他产品 |
| 400 | `schema_too_new` | 配置结构版本高于当前支持的版本 |
| 400 | `invalid_config` | 字段取值非法，`message` 指出是哪一项 |

任何失败都不会改动磁盘文件，内存里的配置也保持不变。

### 上游

`GET /api/upstreams` 返回 `{ "upstreams": [...], "path": "config.json" }`，每项是配置字段加运行态（`healthy`、`models`、`latency_ms`、`last_error`、`last_probe`、`inflight`）。

`POST /api/upstreams` 新建或更新。`id` 必填，其余字段只覆盖传了的：

```json
{
  "id": "a",
  "name": "实例 A",
  "base_url": "http://another-host:8000/v1",
  "api_key": "",
  "concurrency": 0,
  "disabled_models": [],
  "enabled": true
}
```

`api_key` 传空表示沿用原值——编辑时页面不回显密钥，空值不能当成"清空密钥"。要真正清空，传一个空格以外的显式值并在页面上另行处理。`disabled_models` 传了就整体覆盖，空数组表示全部恢复。

返回 `{ "ok": true, "id": "a" }`，随后异步触发一次探活。

`DELETE /api/upstreams/{id}` 返回 `{ "ok": true, "id": "a" }`，同时清掉该上游的运行态与并发池。

`POST /api/upstreams/{id}/probe` 同步探活，返回该上游的最新运行态；上游不存在返回 404。

`POST /api/probe-models` 只探不存，用于新建上游时预览模型列表：

```json
{ "base_url": "http://another-host:8000/v1", "api_key": "" }
```

返回 `{ "models": ["m1", "m2"] }`；拉取失败返回 502 `probe_failed`。

### 重启与停止

`POST /api/restart` 返回 `{ "ok": true, "inflight": 0, "delay_sec": 5 }`，随后拉起看护进程、父进程退出。连点只有第一次生效，第二次返回 409 `already_restarting`。重启后的新实例仍用当前实际监听地址，页面上换过的端口也算数。

只是改端口不需要重启，用 `POST /api/listen`。

`POST /api/stop` 返回 `{ "ok": true, "inflight": 0 }`，随后进程按正常退出路径结束。两者都是先回响应再动作，避免浏览器只看到连接被重置。

## 推理接口

| 方法与路径 | 说明 |
| --- | --- |
| `GET /v1/models` | 聚合模型清单 |
| `GET /v1/models/{id}` | 单模型详情 |
| `POST /v1/chat/completions` | 原样转发 |
| `POST /v1/completions` | 原样转发 |
| `POST /v1/responses` | 原样转发 |
| `POST /v1/embeddings` | 原样转发 |
| `GET` 其他 `/v1/*` | 原样转发 |

### `GET /v1/models`

```json
{
  "object": "list",
  "data": [
    {
      "id": "some-model",
      "object": "model",
      "created": 1765432100,
      "owned_by": "unionstudio",
      "x_union_concurrency": 0,
      "x_union_upstreams": ["a", "b"],
      "x_union_inflight": 1
    }
  ]
}
```

`x_union_*` 是扩展字段，标准 OpenAI 客户端会忽略它们。`x_union_concurrency` 为 0 表示不限；`x_union_upstreams` 是能提供这个模型的上游 ID。

### `GET /v1/models/{id}`

同上，另加一个 `x_union` 对象，内含每个上游的并发额度与在飞数。模型不存在返回 404。

### 转发

`/v1` 下的其他请求按 `model` 字段选上游，原样转发：路径不变、请求体不变、请求头除 hop-by-hop 之外都保留。流式响应逐块转发并立即刷新，不攒包。上游返回什么状态码就回什么状态码。

网关不校验客户端的 API Key。

## 错误码

| 状态码 | 场景 |
| --- | --- |
| 400 | 配置非法，响应里指出具体字段 |
| 404 | 模型或上游不存在 |
| 409 | 重启已经在进行中，或新监听地址绑不上（`listen_failed`），或已在停止态却要求开启（`listen_paused`） |
| 413 | 请求体超过 128 MiB |
| 429 | 并发排队超时，`type` 为 `concurrency_exhausted` |
| 501 | 当前进程没注入重启/停止/监听控制 |
| 502 | 上游不可用或探活失败 |
| 503 | 已停止对外监听（`listen_paused`），此时除控制页外一律拒绝 |