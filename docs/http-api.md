# 接口

组合里有两个面，各由自己的进程提供：

| 面 | 谁提供 | 地址 | 内容 |
| --- | --- | --- | --- |
| 控制台 | 内核 `unionstudio.exe` | `admin_listen`（默认 `127.0.0.1:8083`） | 页面、`/api/*`、插件反代 `/plugin/<id>/…` |
| 网关 | router 插件 `router.exe` | 插件端口（默认 `127.0.0.1:8082`） | `/v1/*`、网关页自己的 `/api/*` |

控制台不转发 `/v1`；网关不提供控制台页面。插件页面既可直连网关端口，也可走控制台反代 `/plugin/router/…`（前缀剥掉再转给插件）。

内核接口的表在[内核接口文档](../UnionStudio/docs/http-api.md)，那里是唯一权威；本文件只列这个组合实际用到的部分与组合特有的行为。

## 控制台

### 页面

| 路径 | 说明 |
| --- | --- |
| `/` | 307 到首页。本产品 `product.landing=/plugin/router/`，实际落到 `/p/gateway?plugin=router` |
| `/p/gateway?plugin=<id>` | 壳内的插件页：导航、侧栏、顶栏都在，插件内容在 iframe 里 |
| `/p/plugins` | 插件池 |
| `/p/logs` | 日志 |
| `/p/settings` | 设置（控制台、访问授权、日志、下载四块） |
| `/p/login`、`/p/logout` | 登录、登出（开了访问授权时才有意义） |

首页四级回落：`product.landing` 指向的插件页 → 第一个自带界面的插件页 → 没有可渲染的插件就隐藏首页 → 日志页。

### 插件页的两种入口

`/plugin/router/` 在地址栏直接打开时是**文档请求**（`Sec-Fetch-Dest: document`），内核回 307 到 `/p/gateway?plugin=router`，让页面长在壳里；同一个地址被 iframe 或接口调用时原样 200 透传。这样插件页永远只有一套外观。

### 插件接口

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/plugins` | 插件池与运行态（字段表见内核文档） |
| POST | `/api/plugins/rescan` | 重扫插件目录 |
| POST | `/api/plugins/install` | 上传 `.usp` 安装 |
| POST | `/api/plugins/install-path` | 从本机路径安装 |
| POST | `/api/plugins/{id}/upgrade` | 升级到新包 |
| POST | `/api/plugins/{id}/toggle` | 启用 / 停用 |
| POST | `/api/plugins/{id}/config` | 写参数值 |
| POST | `/api/plugins/{id}/service` | 启动 / 停止 / 重启常驻服务 |
| POST | `/api/plugins/{id}/op` | 调插件声明的能力：`{op, args, timeout_sec}` |
| DELETE | `/api/plugins/{id}` | 卸载 |
| GET | `/api/capabilities` | 内核协议版本与已接的平台方法表 |

`op` 只放行插件 `capabilities` 里声明过的动作；`describe` 恒允许；能力为空时 `search` 放行。

### 其余内核接口

`/api/state`、`/api/settings`、`/api/auth*`、`/api/licenses*`、`/api/logs`、`/api/logs/clear`、`/api/fs`、`/api/fs/op`、`/api/fs/upload`、`/api/notifications*`、`/api/update/*` 都在内核文档里，路径与字段以那份为准。

## 网关

```http
GET  /v1/models
POST /v1/chat/completions
```

上游为空时：

```json
{"data":[],"object":"list"}
```

网关页自己的管理接口（上游增删改、聚合模型、并发与排队）挂在网关端口上，路径以插件页面调用为准；也可以走 `/plugin/router/api/…` 从控制台反代进入。

## 错误

内核侧失败返回非 2xx 与 `{"error":{"code":"...","message":"..."}}`；插件侧沿用同一形状。网关在上游不可用或排队超限时回 502 / 429，响应体里给出上游名与原因。