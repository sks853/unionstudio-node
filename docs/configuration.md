# 配置说明

配置只有一份文件：工作目录下的 `config.json`。页面上的改动直接写回它，手改它也会被自动加载。

## 文件位置

默认读工作目录的 `config.json`，可用 `-config` 指定别的路径。文件不存在时首次启动自动生成默认配置。

`config.json` 可能含凭据，已在 `.gitignore` 里排除。组合工程不带样例文件：默认值来自内核 `platform/config`，本仓库能改的是组装参数 `assembly.json`，产物在 `dist/config.json`。

## 完整示例

```json
{
  "admin_listen": "127.0.0.1:8083",
  "product": {
    "name": "UnionStudioNode",
    "landing": ""
  },
  "log": {
    "dir": "logs",
    "max_size_mb": 0,
    "keep_days": 7,
    "level": "error"
  },
  "download": {
    "dir": "downloads",
    "parallel": 2
  },
  "auth": {
    "enabled": false
  },
  "shared_dir": "D:\\workspace\\HDM\\code\\go\\.unionstudio",
  "update": {
    "feed_url": "",
    "channel": "stable",
    "auto_check": false,
    "check_interval_hours": 24
  },
  "plugins": [
    {
      "id": "router",
      "values": { "port_data": "8082" }
    }
  ]
}
```

## 顶层字段

| 字段 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `admin_listen` | string | `127.0.0.1:8083` | 控制台地址，页面、`/api`、插件反代与产品路由都挂在它上面。平台只有这一个监听，不存在第二个对外入口。组合工程写入 8083，内核缺省是 `127.0.0.1:8081` |
| `lang` | string | 空 | 这台实例的界面语言（`zh` / `en` / …）。它是插件能读到的唯一语言来源；留空表示还没选过，按请求协商 |
| `product` | object | 空 | 产品身份：`name`（显示名）与 `landing`（首页）。由组装工程写入，内核按默认值兜底 |
| `log` | object | 见「日志」 | 日志落盘行为 |
| `download` | object | 见「下载」 | 通用下载队列 |
| `auth` | object | 见「访问控制」 | 控制台登录验证，默认关闭 |
| `shared_dir` | string | 见「共享目录」 | 跨实例共享数据根，不能为空 |
| `update` | object | 见「更新」 | 更新检查 |
| `plugins` | array | `[]` | 本机插件选择，见「插件」 |

## 日志

| 字段 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `log.level` | string | `error` | 最低记录级别：`debug` / `info` / `warn` / `error`，只记这一级及以上；写错一个词按 `error` |
| `log.dir` | string | `logs` | 日志目录，相对路径按实例根解析；不能为空 |
| `log.max_size_mb` | int | 0 | 单个日志文件上限，0..1024；0 表示不限制 |
| `log.keep_days` | int | 7 | 保留天数，0..3650；0 表示不清理 |

没有"总开关"：日志按级别记录，`error` 及以上一律落盘，所以也不存在关掉日志的配置项。文件按天写 `unionstudio-YYYYMMDD.jsonl`，超过上限即滚动。

## 下载

| 字段 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `download.dir` | string | `downloads` | 落盘根目录，相对实例根；插件只能写它之下的相对路径 |
| `download.parallel` | int | 2 | 同时下载数，0..16；0 按 2 处理 |

## 访问控制

| 字段 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `auth.enabled` | bool | false | 是否要求登录；能力在，默认不启用 |
| `auth.user` | string | 空 | 用户名；开启时必填 |
| `auth.pass_hash` / `auth.salt` | string | 空 | 密码只以「盐 + 迭代哈希」落盘；接口读出来时一律打码，只回「是否已设密码」 |
| `auth.session_ttl_sec` | int | 43200 | 会话有效期，缺省 12 小时 |

## 共享目录

共享根是唯一不落在实例根下的目录：同一插件在多个实例里看到同一份数据。

- 启动时环境变量 `US_SHARED_DIR` 非空则优先采用。
- 未设置时缺省为 `<用户主目录>/.unionstudio/shared`。
- 支持 `~` 与 `~/` 展开；相对路径按实例根解析。
- 配置里显式填写绝对路径可固定到具体位置。

## 更新

| 字段 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `feed_url` | string | `""` | 更新清单地址；为空表示本机不检查更新。非空时必须 `https://`，除非打开 `allow_insecure` |
| `channel` | string | `stable` | 通道；目前只使用 `stable`，字段保留 |
| `auto_check` | bool | false | 是否按间隔自动检查；只更新状态提示，不自动安装 |
| `check_interval_hours` | int | 24 | 检查间隔，1..168 小时 |
| `allow_insecure` | bool | false | 允许 `http://` 与自签证书的更新源；界面必须标注风险 |
| `allow_downgrade` | bool | false | 默认拒绝降级；只有配置里放行且界面上二次确认后才允许装更旧版本，降级同样验签 |

## 插件

| 字段 | 类型 | 默认 | 说明 |
| --- | --- | --- | --- |
| `id` | string | — | 插件标识，与插件目录名、清单 `id` 一致 |
| `disabled` | bool | false | 停用标志；停用只改标志，插件目录与参数都保留 |
| `values` | object | 空 | 清单声明过的参数值，字符串键值；凭据类字段留空表示沿用原值 |

`plugins` 只记插件在这台机器上的选择，插件本体在 `<配置文件所在目录>/plugins/` 目录里。这些选择随热加载生效，配置导入导出会一并带上。目录里已经没有对应插件的条目会在界面上标为「目录缺失」，不会被自动删掉。

## 插件侧参数（不在本文件里）

上游列表、排队超时、探活周期、最近请求条数与请求正文记录，都归 router 插件自己管：它们在插件的设置面板里改，存在插件自己的数据目录里，不写进主配置。内核从 0.9 之后删掉了 `listen`、`upstreams`、`queue_timeout_sec`、`probe_interval_sec`、`recent`、`log.enabled`、`log.max_body_bytes` 这些字段，残留的旧字段会被忽略。

## 关于 0

`max_size_mb: 0` 是不限制文件大小，`keep_days: 0` 是不清理，`download.parallel: 0` 是"按 2 处理"——前两个不是"用默认值"的意思。

默认值只在字段缺失时生效。字段写错会直接报错并指出是哪一项，不会被静默兜底成默认值。

## 校验与热加载

程序持续盯着配置文件。读到新内容先校验，通过就换内存并通知各子系统（日志级别与目录、下载并发、插件选择、控制台监听地址），不通过就把文件写回上一份合法配置，并在页面顶部说明原因。同一份非法配置反复被拒只记一次日志，不会每秒刷屏。

`admin_listen` 是热生效的：手改文件里的地址，程序会在运行中尝试切过去；端口被占用时这次改动只记日志，进程继续在原地址服务。

校验规则：

- `admin_listen` 必须是合法的 `host:port`，端口在 1–65535。
- `log.dir` 不能为空；`log.level` 只能是 `debug` / `info` / `warn` / `error`；`max_size_mb` 0..1024；`keep_days` 0..3650。
- `download.dir` 不能为空；`download.parallel` 0..16。
- `shared_dir` 不能为空。
- `auth.enabled` 为真时 `auth.user` 不能为空且必须已设过密码；会话时长在 60 秒..30 天之间。
- `update.feed_url` 非 https 时必须显式打开 `allow_insecure`；`check_interval_hours` 1..168。
- `plugins[]` 条目 `id` 非空、≤64 字符且互不重复。

## 导入导出

导出文件在配置外面多一层 `export` 信封，记录产品名与标识、版本、提交号、构建时间、配置结构版本（`schema`）与导出时间；`config` 段是原样配置，`auth` 段已打码。导入两种文件都接受：带信封的、不带信封的裸配置（必须含 `config` 段或本身就是配置）。

比对规则：`product_id` 非空且不是 `unionstudionode` 时直接拒绝；`schema` 只作记录，导入端不据此拦截，旧版本导出的文件能进新版本，反过来也能进，不认识的字段忽略。导入一律沿用本机已有的 `auth`，不会被文件内容洗空密码。

`schema`（即 `config.SchemaVersion`）在字段改名、删除或语义变化时加一；只新增可选字段不用动。当前是 2：删掉 `upstreams` / `queue_timeout_sec` / `probe_interval_sec` / `recent` 时从 1 升到了 2。