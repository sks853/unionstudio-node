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
curl http://127.0.0.1:8081/api/status
curl http://127.0.0.1:8080/v1/models
```

两个地址分工不同：`8081` 是控制台（管理接口与页面，常驻），`8080` 是对外服务（`/v1` 与页面，可开关）。下文示例沿用这一对地址，实际以配置文件里的 `admin_listen`、`listen` 为准。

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
| `GET /api/plugins` | 列出全部插件（含运行态） |
| `POST /api/plugins/rescan` | 重新扫描插件目录并逐个探测 |
| `POST /api/plugins/install` | 安装或升级插件包（multipart 上传，可多文件） |
| `POST /api/plugins/{id}/toggle` | 启用或停用插件 |
| `POST /api/plugins/{id}/config` | 保存插件参数 |
| `POST /api/plugins/{id}/op` | 试运行一个插件动作（自定义动作入口） |
| `DELETE /api/plugins/{id}` | 移除插件并删除目录 |
| `POST /api/listen` | 换对外服务地址，或关掉 / 打开对外服务 |
| `POST /api/restart` | 先应答再重启 |
| `POST /api/stop` | 先应答再停止进程 |

### `GET /api/status`

```json
{
  "version": "0.7.6",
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
  "admin_listen": "127.0.0.1:8081",
  "admin_listening": true
}
```

几处容易读错的字段：

- `upstreams[].healthy` 是探活结果，`last_error` 是最近一次失败原因，`latency_ms` 是探活耗时。
- `upstreams[].lost_models` 是配置里指向过、但上游当前不再提供的模型。
- `models[].routes` 是这个模型在每台上游上的并发额度与在飞数。
- `inflight` 只含进行中的请求，`recent` 只含已完成的，两者都不进磁盘。
- `config_error` 非空表示上次读文件时校验失败、配置已回滚，内容就是拒绝原因。
- `listen` 与 `listening` 说的是对外服务：关掉开关后 `listen` 是空串、`listening` 为 `false`。
- `admin_listen` 与 `admin_listening` 说的是控制台，常驻，不受开关影响。这四项都只反映运行态，不进配置文件。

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

支持 `listen`、`admin_listen`、`queue_timeout_sec`、`probe_interval_sec`、`log.*`、`recent.*`。

`listen` 与 `admin_listen` 都是热生效的：请求里带了新地址就先切监听，切成功才落盘，失败返回 409（`listen_failed` / `admin_listen_failed`），配置与旧监听保持原样。两者不能是同一个地址，同址直接返回 400 `invalid_config`。响应里的 `listen`、`admin_listen` 是切完之后实际绑定的地址，`restart_required` 恒为 `false`。

对外服务已经关掉时改 `listen` 只写配置、不会顺手把它打开；改 `admin_listen` 则会立刻换面板端口，调用方要改用新地址。

```json
{ "ok": true, "listen": "127.0.0.1:8080", "admin_listen": "127.0.0.1:8081", "restart_required": false }
```

显式传空字符串或 0 会被拒绝，而不是悄悄换成默认值。

### `POST /api/listen`

三件事共用这个入口：换地址、关掉对外服务、重新打开对外服务。三者都不影响控制台，进程也不退出。

**换地址**

```json
{ "listen": "127.0.0.1:8090" }
```

```json
{ "ok": true, "listen": "127.0.0.1:8090", "previous": "127.0.0.1:8080" }
```

顺序是先在新地址上起监听、成功后再写配置文件。新地址绑不上（端口被占、地址不可用）时返回 409 `listen_failed`，旧监听与配置都不动。`listen` 为空返回 400 `invalid_listen`；和控制台地址相同则直接 400 `invalid_listen`，因为两个监听必须分开。切到新地址后旧地址上的页面就失效了，要用新地址访问。

对外服务处于关闭状态时发这个请求，只会把地址写进配置（应答 `{ "ok": true, "listen": "", "saved": "127.0.0.1:8090", "listening": false }`），开关仍然是关的，下次打开时用这个新地址。

**关闭对外服务**

```json
{ "on": false }
```

```json
{ "ok": true, "listening": false, "admin_listen": "127.0.0.1:8081" }
```

只关对外服务那一条监听，控制台照常在线，页面不会跳走。配置不动，所以重启进程会按配置恢复。应答先返回、关闭随后完成（约 150 毫秒后），所以刚拿到应答时原地址可能还在收尾。

**重新打开**

```json
{ "on": true }
```

```json
{ "ok": true, "listen": "127.0.0.1:8080", "listening": true }
```

按配置文件里的 `listen` 重新监听；如果那个地址恰好和控制台撞了，会顺延一个端口，避免把控制台顶掉。本来就在监听时再发一次只回当前地址，不产生动作。起不来返回 409 `listen_failed`。

### `GET /api/config/export`

返回附件下载，文件名形如 `unionstudionode-0.7.6-config-20261211-152030.json`。内容见[配置说明](configuration.md#导入导出)。`_export.listen` 与 `_export.admin_listen` 是导出那一刻实际在用的两个地址。

### `POST /api/config/import`

请求体是导出文件的原始内容（带 `_export` 信封），或一份裸配置。

```json
{ "ok": true, "upstreams": 0, "listen": "127.0.0.1:8080", "admin_listen": "127.0.0.1:8081", "need_restart": false }
```

导入的 `listen` 与当前不同时会顺带切过去；`admin_listen` 不同则换控制台端口。`need_restart` 只在这类切换失败时为 `true`，此时进程仍留在原地址。对外服务本来就关着时，导入只写地址、不把它打开。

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

### 插件

除安装接口外，请求与响应都是 JSON。各写操作的成功响应都带整份插件列表，界面做完动作直接重绘，不必再补一次 `GET /api/plugins`。

统一载荷：

```json
{
  "dir": "plugins",
  "plugins": [
    {
      "id": "some-source",
      "name": "示例来源",
      "version": "0.1.0",
      "description": "一句话说明",
      "kind": "repo-source",
      "container": "hub",
      "ui_mode": "declarative",
      "ui_layout": "hub",
      "enabled": true,
      "loaded": true,
      "capable": ["search", "files"],
      "offline": false,
      "offline_msg": "",
      "error": "",
      "entry": "plugin.bin",
      "dir": "plugins/some-source",
      "timeout_sec": 30,
      "checked_at": "2026-12-12T08:00:00Z",
      "fields": [],
      "notices": [],
      "progress": null
    }
  ]
}
```

`plugins[]` 每项字段：`id`、`name`、`version`、`description`、`kind`、`container`、`ui_mode`、`ui_layout`、`enabled`、`loaded`、`capable`、`offline`、`offline_msg`、`error`、`entry`、`dir`、`timeout_sec`、`checked_at`、`fields`（参数声明加当前值，凭据类只给末四位）、`notices`、`progress`。

| 方法与路径 | 请求体 | 成功响应 |
| --- | --- | --- |
| `GET /api/plugins` | 无 | 200，统一载荷 `{dir, plugins[]}` |
| `POST /api/plugins/rescan` | 无 | 200，`{ok: true, dir, plugins[]}` |
| `POST /api/plugins/install` | `multipart/form-data`，字段名 `file`，可多个文件 | 200，`{ok: true, results[], dir, plugins[]}` |
| `POST /api/plugins/{id}/toggle` | `{ "disabled": false }`，bool 必填 | 200，`{ok: true, id, enabled, dir, plugins[]}` |
| `POST /api/plugins/{id}/config` | `{ "values": { "key": "value" } }`，字符串键值 | 200，`{ok: true, id, dir, plugins[]}` |
| `POST /api/plugins/{id}/op` | `{ "op": "动作名", ... }`，固定字段 `query`/`page`/`size`/`repo`/`file`/`owner`，其余原样进 `args` | 200，`{ok: true, data}`；插件给了 `data` 就回 `data`，否则回整份响应 |
| `DELETE /api/plugins/{id}` | 无 | 200，`{ok: true, id, dir, plugins[]}` |

安装接口 `results[]` 每项：`file`（上传文件名，仅展示）、`ok`、`error`（失败原因）、`id`、`name`、`version`；某个包失败只影响它自己。上传体积上限 512 MiB；不是合法表单、没收到文件返回 400。

错误状态码：

| 状态码 | `type` | 语义 |
| --- | --- | --- |
| 400 | `bad_request` / `bad_form` / `no_file` / `bad_json` | 请求本身不合法：缺 `op`、参数无法序列化、未声明该能力、表单解析失败、没收到文件、不是合法 JSON |
| 404 | `plugin_not_found` | 没有这个插件 |
| 409 | `plugin_not_loaded` | 插件未加载：清单不可用、已停用、探测失败或未探测；容器形态之外的不可调用情形也走这里 |
| 501 | `plugin_no_process` / `plugins_unsupported` | `kind=repo-container` 不起进程，不接受动作；或当前进程未注入插件管理器 |
| 502 | `plugin_failed` | 插件进程没给出可用响应，或响应 `ok=false`；`message` 带插件返回的错误说明 |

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
      "owned_by": "unionstudionode",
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

### 控制台端口上的 `/v1`

控制台只提供页面与 `/api`，不转发推理请求。往控制台地址发 `/v1/*` 会得到：

| 状态码 | `type` | 情形 |
| --- | --- | --- |
| 404 | `v1_not_here` | 对外服务在跑，`message` 里给出应当调用的地址 |
| 503 | `service_stopped` | 对外服务已关，面板仍然可用 |

这样做是为了让"关掉"真的是关掉：只有控制台那条监听还活着，`/v1` 请求打不进来。

## 错误码

| 状态码 | 场景 |
| --- | --- |
| 400 | 配置非法，响应里指出具体字段；对外服务与控制台同址也走这里 |
| 404 | 模型或上游不存在；控制台端口上的 `/v1`（`v1_not_here`） |
| 409 | 重启已经在进行中，或新监听地址绑不上（`listen_failed` / `admin_listen_failed`） |
| 413 | 请求体超过 128 MiB |
| 429 | 并发排队超时，`type` 为 `concurrency_exhausted` |
| 501 | 当前进程没注入重启/停止/监听控制；或插件为容器形态、未注入插件管理器（`plugin_no_process` / `plugins_unsupported`） |
| 502 | 上游不可用或探活失败；插件调用失败或插件返回 `ok=false`（`plugin_failed`） |
| 503 | 控制台端口上的 `/v1` 且对外服务已关（`service_stopped`） |