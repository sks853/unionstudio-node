# 接口说明

组合工程里有两个面，分别由两个进程提供：

| 面 | 谁提供 | 默认地址 | 内容 |
| --- | --- | --- | --- |
| 控制台 | 内核（`unionstudio.exe`） | `127.0.0.1:8083` | 页面、`/api/*`、插件反代 `/plugin/<id>/…` |
| 网关 | router 插件（`router.exe`） | `127.0.0.1:8082` | `/v1/*`、插件自己的页面与 `/api/*` |

控制台地址来自配置 `admin_listen`；网关端口由 router 插件清单声明（`service.ports` 里的 `data`），平台把值注入 `US_PORT_DATA`，插自己在 `127.0.0.1` 上监听。控制台不转发 `/v1`，网关不提供控制台页面。

插件自己的页面与管理接口两处都能到：直连 `127.0.0.1:8082`，或经控制台 `/plugin/router/…` 反代（前缀被剥掉，插件看到的仍是 `/…`）。

## 约定

- 请求与响应都是 JSON（页面、日志下载、插件包上传除外）。
- 错误体两种形状，按面区分：
  - 控制台：`{"error":{"code":"invalid_config","message":"…"}}`，`code` 是给程序判断的枚举。
  - 网关：`{"error":{"type":"concurrency_exhausted","message":"…"}}`。
- 控制台开了登录（`auth.enabled`）之后：页面 302 到 `/login?next=…`；`/api/*` 与 `/plugin/*` 返回 401 `unauthorized`；`/login`、`/assets/*`、`/api/auth/*` 不拦。
- 网关的管理接口（`/api/*`）只允许回环来源调用——控制台反代来自 `127.0.0.1`，所以面板照常可用。远程要调就填管理令牌，用 `Authorization: Bearer <token>`；`/v1/*` 不受这条限制。
- 控制台的写接口按严格 JSON 解码，请求体里出现未知字段直接 400，避免旧前端把过期字段写进配置。

```powershell
curl http://127.0.0.1:8083/api/status      # 控制台
curl http://127.0.0.1:8082/v1/models       # 网关
```

## 控制台（内核）

### 页面与静态资源

| 方法与路径 | 说明 |
| --- | --- |
| `GET /` | 概览页 |
| `GET /p/{id}` | 内置页：`logs` / `settings` / `plugins` |
| `GET /login` | 登录页；未启用登录时跳回首页 |
| `GET /assets/{name}` | 内置样式与脚本 |
| `/plugin/{id}/…` | 反代到插件的 http 端口，见下文 |

### 状态与事件

| 方法与路径 | 说明 |
| --- | --- |
| `GET /api/status` | 运行态快照 |
| `GET /api/events` | SSE：状态变化时推 `data:`，没变化时推 `: ping` 心跳，2 秒一轮 |
| `GET /api/capabilities` | 宿主协议版本与真正注册了的宿主方法表 |
| `GET /api/protected` | 受保护插件清单：`{compiled[], pins[], rejected[]}` |

`GET /api/status` 的字段：

```json
{
  "name": "UnionStudioNode",
  "version": "0.14.2",
  "commit": "96793d9",
  "built": "2026-12-16T02:08:19Z",
  "uptime_sec": 128,
  "config_path": "D:\\…\\dist\\config.json",
  "instance_root": "D:\\…\\dist",
  "shared_dir": "D:\\…\\dist\\shared",
  "log_root": "D:\\…\\dist\\logs",
  "log_level": "error",
  "admin_listen": "127.0.0.1:8083",
  "modules": [],
  "plugins": { "total": 1, "enabled": 1, "protected": 1, "failed": 0, "root": "…\\dist\\shared\\plugins" },
  "landing": { "plugin": "router", "ready": true },
  "downloads": { "total": 0, "running": 0, "…": "…" },
  "protected": { "…": "…" },
  "notifications": { "total": 0, "unread": 0, "error": 0, "warn": 0 },
  "warning": ""
}
```

- `log_root` 是解析后的绝对路径，`log_level` 取日志管理器当前级别（热更新后立即反映）。
- `plugins.failed` 统计「有错误」或「启用了但没加载成功」的插件。
- `landing.ready` 为假时首页指向的插件不可用，侧栏那一项据此置灰。
- `warning` 非空是启动或运行期的整体告警原文。

### 配置

| 方法与路径 | 说明 |
| --- | --- |
| `GET /api/config` | 完整配置，账号段打码 |
| `POST /api/config` | 整份替换并落盘；`auth` 段沿用本机已有值，未知字段 400 |
| `GET /api/config/export` | 附件下载，`unionstudio-<版本>-config-<时间戳>.json` |
| `POST /api/config/import` | 整体替换：导出文件或裸配置 |
| `POST /api/restart` | 回 `{ok:true}` 后 150 毫秒重启 |
| `POST /api/stop` | 回 `{ok:true}` 后 150 毫秒退出 |

`POST /api/config` 成功返回 `{"ok":true}`；受保护插件的 `disabled` 会被强制改回并出现在 `ignored` 数组里。配置非法返回 400 `config_invalid`，`message` 指出是哪一项。

`POST /api/config/import` 的失败情形：

| 状态码 | `code` | 原因 |
| --- | --- | --- |
| 400 | `bad_json` | 不是合法 JSON，或没有 `config` 段 |
| 400 | `wrong_product` | `export.product_id` 不是本产品 |
| 400 | `config_invalid` | 字段取值非法，`message` 指明 |

失败不改磁盘、也不改内存。`schema` 只作记录，不据此拦截。

重启与停止：进程没注入对应能力时返回 409 `no_restart` / `no_stop`。

### 插件

| 方法与路径 | 请求 | 说明 |
| --- | --- | --- |
| `GET /api/plugins` | 无 | `{root, items[]}` |
| `POST /api/plugins/rescan` | 无 | 重新扫描并探测，回 `{ok, items[]}`，上限 90 秒 |
| `POST /api/plugins/install` | `multipart/form-data`，字段 `file`（`.usp`） | 装或升级，回安装结果 |
| `POST /api/plugins/install-path` | `{"path":"D:\\…\\x.usp"}` | 从本机路径安装，不经过上传 |
| `POST /api/plugins/{id}/upgrade` | `multipart/form-data`，字段 `file` | 用包升级，失败整体回滚 |
| `POST /api/plugins/{id}/toggle` | `{"enabled":true}` | 启停 |
| `POST /api/plugins/{id}/config` | `{"values":{"port_data":"8082"}}` | 保存参数，回 `{ok, plugin}` |
| `POST /api/plugins/{id}/op` | `{"op":"动作名", …}` | 调一次性插件；先过授权 |
| `POST /api/plugins/{id}/service` | `{"action":"start\|stop\|restart"}` | 常驻插件启停，回 `ServiceStatus` |
| `DELETE /api/plugins/{id}` | 无 | 卸载并删目录 |

`items[]` 每项字段（来自插件清单加运行态）：`id`、`name`、`version`、`description`、`kind`、`container`、`ui_mode`、`ui_layout`、`enabled`、`loaded`、`capable`、`offline`、`offline_msg`、`error`、`entry`、`dir`、`timeout_sec`、`checked_at`、`fields`（声明加当前值，凭据只给末四位）、`protected`、`protected_note`、`license_required`、`license_features`、`protocol_version`、`mode`、`service`（只有常驻插件有）、`mounts`、`shared`、`instance`、`notices`、`progress`。

`service` 是常驻插件的运行态：`state`、`pid`、`started_at`、`uptime_sec`、`restarts`、`last_error`、`last_heartbeat`、`healthy`、`connections`、`jobs`、`ports`。

错误映射：

| 状态码 | `code` | 语义 |
| --- | --- | --- |
| 400 | `bad_json` / `bad_params` / `missing_enabled` | 请求不合法 |
| 403 | `protected` | 受保护插件，不可启停或卸载 |
| 403 | `license_required` | 未授权，响应体另带 `license` |
| 404 | `unknown_plugin` | 没有这个插件 |
| 409 | `not_available` | 能力不匹配、未加载或容器形态不接受动作 |
| 501 | `plugins_off` | 本次装配没有插件管理器 |
| 500 | `plugin_failed` | 插件进程没给出可用响应 |

### 下载队列

| 方法与路径 | 说明 |
| --- | --- |
| `GET /api/downloads` | `{root, items[]}` |
| `POST /api/downloads` | `{url, dest, name, sha256, size}`，回任务对象 |
| `POST /api/downloads/{id}/cancel` | 取消，409 `cancel_failed` |
| `DELETE /api/downloads/{id}` | 移除记录；`?file=1` 连文件一起删 |

### 日志与通知

| 方法与路径 | 说明 |
| --- | --- |
| `GET /api/logs` | 视图：`dir`、`level`、`max_size_mb`、`keep_days`、`ring`、`source`、`file`、`truncated`、`comps[]`、`files[]`、`entries[]` |
| `POST /api/logs/clear` | 清空日志文件 |
| `GET /api/notifications` | `?unread=1`、`?level=`、`?limit=`；回 `{items, total, unread, error, warn, limit}` |
| `POST /api/notifications/read` | 全部标记已读，回 `changed` |
| `POST /api/notifications/{id}/read` | 单条已读，回 `unread` |
| `DELETE /api/notifications/{id}` | 删除单条 |
| `POST /api/notifications/clear` | 清空，回 `removed` |

`GET /api/logs` 的查询参数：`limit`（默认 200，最多 2000）、`level`（`debug`/`info`/`warn`/`error`，空或非法时回落当前级别）、`comp`（组件名）、`file`（读历史文件，只接受本目录下的合法日志名，否则 400 `bad_file`）。没装配日志管理器时 501 `logs_off`。

### 账号

| 方法与路径 | 说明 |
| --- | --- |
| `GET /api/auth` | `{enabled, user, has_password, session_ttl_sec}` |
| `POST /api/auth` | `{enabled, user, password, session_ttl_sec}`；`password` 为空表示不改 |
| `POST /api/auth/login` | `{user, password}`，成功下发会话 cookie；未启用登录时直接回 `{ok, enabled:false}` |
| `POST /api/auth/logout` | 清会话 |
| `GET /api/auth/me` | `{enabled, authed, user}`，未登录也是 200 |

密码至少 6 位，不足返回 400 `weak_password`；登录失败 401 `bad_credentials`。

### 授权

| 方法与路径 | 说明 |
| --- | --- |
| `GET /api/licenses` | `{items[], file, enabled}`；每项是授权状态加插件 `name`/`version` |
| `POST /api/licenses/{id}` | 填授权码 |
| `DELETE /api/licenses/{id}` | 清除授权码 |

状态字段：`id`、`kind`、`required`、`authorized`、`reason`、`expires`、`holder`、`features`、`missing`。

### 本机文件

| 方法与路径 | 说明 |
| --- | --- |
| `GET /api/fs` | 列目录：`path`、`mode=file\|dir\|both`、`ext=zip,7z`、`hidden=1`、`limit`（≤20000） |
| `POST /api/fs/op` | `{op, path, name, to, scope}`；给了 `scope` 就只允许落在该目录下 |
| `POST /api/fs/upload` | multipart 字段 `files`，单个上限 2 GiB，落到 `<实例>/uploads/<日期-时分-随机>/<原名>` |

### 更新

| 方法与路径 | 说明 |
| --- | --- |
| `GET /api/update` | 当前快照，界面轮询它画进度 |
| `POST /api/update/check` | 拉清单；源不可用时 409 `check_failed`，同时回 `state` |
| `POST /api/update/download` | `{version?}`，交下载队列 |
| `POST /api/update/verify` | `{version?}`，校验大小、sha256 与签名 |
| `POST /api/update/apply` | `{version?}`，替换可执行文件后重启，回 `{ok, restarting:true}` |
| `POST /api/update/cancel` | 取消安装包下载 |

没配置更新源时统一 409 `not_available`。

## 反代 `/plugin/<id>/`

`/plugin/router/…` 转给该插件的 http 端口，`/plugin/router` 前缀被剥掉，插件看到的是 `/…`。每次请求带控制台当前语言（请求头 `X-UnionStudio-Lang`）。

| 状态码 | `code` | 情形 |
| --- | --- | --- |
| 403 | `license_required` | 插件未授权 |
| 404 | `not_found` | 路径里没有插件 id |
| 502 | `plugin_down` | 插件没在运行或没有 http 端口 |

## 网关（router 插件）

插件自己的接口在 8082 上，同样可以从 `/plugin/router/…` 调到。

### 管理接口

| 方法与路径 | 说明 |
| --- | --- |
| `GET /` | 插件页面 |
| `GET /api/status` | 运行态：`{gateway, product, version, listen, config_path, config_error, config_at, log}` |
| `GET /api/settings` | 运行参数 |
| `POST /api/settings` | 保存运行参数 |
| `GET /api/upstreams` | `{upstreams[], path}`，密钥换成 `api_key_set` |
| `POST /api/upstreams` | 新建或按字段合并，回 `{ok, id}`，随后严格探活一次 |
| `DELETE /api/upstreams/{id}` | 删除并清运行态与并发池 |
| `POST /api/upstreams/{id}/probe` | 立即探活，回该上游的运行态 |
| `POST /api/probe-models` | `{base_url, api_key}`，只探不存，回 `{models[]}`；失败 502 `probe_failed` |

`GET /api/status` 的 `gateway` 段：`version`、`listen`、`uptime_sec`、`requests_total`、`requests_done`、`recent_enabled`、`recent_limit`、`upstreams[]`、`models[]`、`inflight[]`、`recent[]`。

- `upstreams[]`：配置字段加 `healthy`、`models`、`lost_models`（配置过但上游当前不再提供）、`inflight`（按模型的在飞数）、`last_error`、`latency_ms`、`api_key_set`。
- `models[]`：`id`、`concurrency`（各上游额度之和，0 表示不限）、`inflight`、`routes[]`。
- `inflight[]` 只含进行中的请求，`recent[]` 只含已完成的，两者都不进磁盘。
- `log` 段：`enabled`、`dir`、`file`、`max_body_bytes`、`keep_days`、`written`、`dropped`、`bytes`。

`GET /api/settings` 的字段：`bind`、`admin_token_set`、`queue_timeout_sec`、`log_enabled`、`log_max_body_bytes`、`log_keep_days`、`recent_limit`、`config_path`。`recent_limit` 为 0 时显示真正生效的默认条数（200）。

`POST /api/settings` 只改请求里出现的字段：`bind`、`admin_token`（空串表示保持原令牌）、`clear_admin_token`（显式清空）、`queue_timeout_sec`、`log_enabled`、`log_max_body_bytes`、`log_keep_days`、`recent_limit`。

`POST /api/upstreams` 的字段：`id`（必填）、`name`、`base_url`、`api_key`、`clear_api_key`、`concurrency`（0..64，0 表示不限）、`model_concurrency`（按模型的额度）、`disabled_models`（整体覆盖）、`timeout_sec`、`enabled`。`api_key` 传空串表示沿用原值，要清空用 `clear_api_key`。

这些管理接口按来源限权：回环直接放行；非回环来源没配管理令牌时 403 `admin_forbidden`，令牌不对时 401 `admin_token_required`。

### 数据面

| 方法与路径 | 说明 |
| --- | --- |
| `GET /v1/models` | 聚合模型清单 |
| `GET /v1/models/{id}` | 单模型详情，另带 `x_union`（各上游额度与在飞数） |
| `ANY /v1/…` | 按 `model` 选上游、排队、原样转发 |
| `OPTIONS /v1/…` | CORS 预检，允许 `Authorization` 与 `Content-Type` |

`GET /v1/models` 的形状：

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

`x_union_*` 是扩展字段，标准 OpenAI 客户端会忽略。

转发规则：从请求体里取 `model`（GET 等没有正文的请求可用 `?model=`）。路径不变、请求体不变、请求头除 hop-by-hop 与 `Host` 之外都保留，`Authorization` 换成上游密钥；流式响应逐块转发并立即刷新。网关不校验客户端 API Key——鉴权由部署方在自己前面那层做。

| 状态码 | `type` | 情形 |
| --- | --- | --- |
| 400 | `missing_model` | 请求里取不到 `model` |
| 400 | `bad_path` | 路径映射不到上游 |
| 413 | `body_too_large` | 请求体超过 128 MiB |
| 429 | `concurrency_exhausted` | 该模型所有上游并发在 `queue_timeout_sec` 内没空出（默认 30 秒） |
| 503 | `no_upstream` | 没有上游能提供该模型 |
| 502 | `upstream_failed` | 上游连不上或返回不可用 |

## 错误码汇总

| 状态码 | 场景 |
| --- | --- |
| 400 | 字段非法、未知字段、正文不是 JSON |
| 401 | 控制台未登录（`unauthorized`）；网关管理令牌不对（`admin_token_required`） |
| 403 | 受保护插件、未授权插件；网关非回环来源且没配令牌 |
| 404 | 插件、模型、上游、通知不存在 |
| 409 | 重启已在进行、能力未装配、更新源不可用、并发状态不允许 |
| 413 | 请求体超过上限 |
| 429 | 网关并发排队超时 |
| 500 | 服务端自身出错；`plugin_failed` 也走这里 |
| 501 | 本次装配没装插件管理器、日志管理器、登录模块或授权模块 |
| 502 | 插件没在运行、上游不可用、探活失败 |
| 503 | 网关没有可提供该模型的上游 |