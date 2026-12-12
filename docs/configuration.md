# 配置说明

配置只有一份文件：工作目录下的 `config.json`。页面上的改动直接写回它，手改它也会被自动加载。

## 文件位置

默认读工作目录的 `config.json`，可用 `-config` 指定别的路径。文件不存在时首次启动自动生成默认配置。

`config.json` 可能含上游密钥，已在 `.gitignore` 里排除。仓库里提供的是 `config.example.json`。

## 完整示例

```json
{
  "listen": "127.0.0.1:8080",
  "admin_listen": "127.0.0.1:8081",
  "queue_timeout_sec": 30,
  "probe_interval_sec": 5,
  "log": {
    "enabled": false,
    "dir": "logs",
    "max_body_bytes": 65536,
    "keep_days": 7
  },
  "recent": {
    "enabled": true,
    "limit": 0
  },
  "upstreams": [
    {
      "id": "a",
      "name": "实例 A",
      "base_url": "http://another-host:8000/v1",
      "api_key": "",
      "concurrency": 0,
      "model_concurrency": { "some-large-model": 2 },
      "disabled_models": ["old-model"],
      "timeout_sec": 0,
      "enabled": true
    }
  ],
  "plugins": [
    {
      "id": "some-source",
      "disabled": false,
      "values": { "token": "" }
    }
  ]
}
```

## 顶层字段

| 字段 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `listen` | string | `127.0.0.1:8080` | 对外服务地址，`host:port` 形式。在设置页或 `POST /api/listen` 改完即时生效，不需要重启。停用对外服务只是运行态，不写这个字段 |
| `admin_listen` | string | `127.0.0.1:8081` | 控制台地址，提供页面与 `/api`。常驻，不受对外服务开关影响，也不能与 `listen` 相同 |
| `queue_timeout_sec` | int | 30 | 并发全满时的最长排队秒数，超时返回 429 |
| `probe_interval_sec` | int | 5 | 探活周期，最小 1 |

两个监听分工：`admin_listen` 上是页面与 `/api`，不转发 `/v1`；`listen` 上是完整服务（`/v1` 与页面）。想把面板给局域网访问，就把 `admin_listen` 改成 `0.0.0.0:8081`，`listen` 继续保持回环。

## 日志

| 字段 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `log.enabled` | bool | false | 是否记录请求与响应正文 |
| `log.dir` | string | `logs` | 日志目录，相对路径按进程工作目录解析 |
| `log.max_body_bytes` | int | 65536 | 单条正文上限，0 表示不截断，上限 16 MiB |
| `log.keep_days` | int | 7 | 保留天数，0 表示不清理 |

按天写 `requests-YYYYMMDD.jsonl`，每条含排队耗时、首字节耗时、总耗时、字节数、状态码、客户端地址与正文。截断方向是分开的：请求保留头部（系统提示与早期消息在前），响应保留尾部（超时与断流的信息在后）。

## 最近请求

| 字段 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `recent.enabled` | bool | true | 是否记录「最近请求」 |
| `recent.limit` | int | 0 | 保留条数。0 表示默认滚动窗口 200 条，上限 20000 |

记录只在内存里，重启即清空。要留存请开请求日志。

## 上游

| 字段 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `id` | string | — | 上游标识，创建后不变 |
| `name` | string | — | 显示名 |
| `base_url` | string | — | 上游地址，需带协议与版本段，如 `http://another-host:8000/v1` |
| `api_key` | string | 空 | 上游密钥，以 `Authorization: Bearer` 转发 |
| `concurrency` | int | 0 | 默认并发额度，0 表示不限 |
| `model_concurrency` | object | 空 | 按模型覆盖额度，键为模型名 |
| `disabled_models` | array | 空 | 排除的模型名，不影响探活，只从聚合视图与 `/v1/models` 里去掉 |
| `timeout_sec` | int | 0 | 单请求总超时，0 表示不限 |
| `enabled` | bool | true | 是否参与调度 |

## 插件

| 字段 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `id` | string | — | 插件标识，与插件目录名、清单 `id` 一致 |
| `disabled` | bool | false | 停用标志；停用只改标志，插件目录与参数都保留 |
| `values` | object | 空 | 清单声明过的参数值，字符串键值；凭据类字段留空表示沿用原值 |

`plugins` 只记插件在这台机器上的选择，插件本体在 `<配置文件所在目录>/plugins/` 目录里。和上游 `api_key` 一样，这些选择存在主配置里，随热加载生效，配置导入导出会一并带上。目录里已经没有对应插件的条目会在界面上标为「目录缺失」，不会被自动删掉。

## 关于 0

`concurrency: 0` 是不限并发，`timeout_sec: 0` 是不限时，`max_body_bytes: 0` 是不截断——都不是"用默认值"的意思。

默认值只在字段缺失时生效。字段写错（并发写成负数、`listen` 不是 `host:port`、`base_url` 缺协议）会直接报错并指出是哪一项，不会被静默兜底成默认值。

## 校验与热加载

程序持续盯着配置文件。读到新内容先校验，通过就换内存并通知各子系统（探活间隔、日志开关、最近请求开关、两个监听地址），不通过就把文件写回上一份合法配置，并在页面顶部说明原因。同一份非法配置反复被拒只记一次日志，不会每秒刷屏。

`listen` 与 `admin_listen` 都是热生效的：手改文件里的地址，程序会在运行中尝试切过去；端口被占用时这次改动只记日志，进程继续在原地址服务。

校验规则：

- `listen`、`admin_listen` 都必须是合法的 `host:port`，端口在 1–65535。
- 两者不能相同。配置文件里写成同一个地址时，启动阶段会把控制台顺延一个端口并记日志，避免面板被对外服务替代。
- `queue_timeout_sec`、`probe_interval_sec` 至少为 1。
- 上游 `id` 非空且在文件内唯一。
- `base_url` 必须能解析成 http 或 https 地址。
- `concurrency`、`timeout_sec` 不能为负数。

## 导入导出

导出文件在配置外面多一层 `_export` 信封，记录产品标识、角色、版本、提交号、导出时间、配置结构版本与当时两个监听地址；`config` 段是原样配置。导入两种文件都接受：带信封的、不带信封的裸配置。

比对规则：`product_id` 不是 `unionstudionode` 直接拒绝；`config_schema` 高于当前支持的版本也拒绝。只允许向下兼容——旧版本导出的文件能进新版本，反过来不行。

`config_schema` 在字段改名、删除或语义变化时加一；只新增可选字段不用动，导入端会忽略不认识的字段。