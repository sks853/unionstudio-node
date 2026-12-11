# 插件说明

本期只有插件框架：安装、探测、能力门禁、参数收集、自定义动作试跑、启停与移除都在 US 这一侧落地；US 自身不消费插件，插件本体先在 UnionStudioEngine 侧验证。插件与宿主之间的帧格式、错误码、能力协商以引擎侧协议契约为唯一来源：`../../UnionStudioEngine/docs/plugin-api.md`（只读引用，本文件不复制协议正文）。

## 目录与安装

- 插件包是一个 zip。包里找 `plugin.json`，取层级最浅的那份；同层有多份时按文件名排序取第一份，只解压清单所在目录里的内容。
- 安装后落在 `<配置文件所在目录>/plugins/<id>/`。目录名必须等于清单里的 `id`，不一致会记为未加载原因。
- 已存在同 id 的插件时整体替换目录；已保存的参数与停用状态保留。
- 包内上限：文件数 2000、解压后总大小 512 MiB、清单 1 MiB。安装请求体上限 512 MiB。
- 包内符号链接拒绝安装；条目路径不能是绝对路径、不能带盘符、不能含 `..` 段。打包工具带入的 `.DS_Store`、`._*`、`__MACOSX` 等噪声文件会被跳过。

## 清单字段

清单文件名固定为 `plugin.json`。下表字段以 `internal/plugin/manifest.go` 的解析与校验为准。

| 字段 | 类型 | 必填 | 含义与约束 |
| --- | --- | --- | --- |
| `id` | string | 是 | 插件标识，只能由字母、数字、`_`、`-` 组成，长度 1–64。决定目录名与接口参数 |
| `name` | string | 是 | 界面展示名，不能为空 |
| `version` | string | 否 | 卡片上显示的版本 |
| `description` | string | 否 | 一句话说明 |
| `kind` | string | 否 | `repo-source`（缺省，可调用的来源，要起进程）、`repo-container`（只代表一个页面，只读清单不起进程）、`app`（预留形态，本期不落地）。空值按 `repo-source`；未知值拒绝安装 |
| `container` | string | 否 | 挂到哪个容器，空值按 `hub` |
| `ui.mode` | string | 否 | `declarative`（缺省，清单驱动的声明式界面，本期唯一真正加载的形态）；`custom` 自带界面，能装但本期不加载。其余未知值按 `declarative` 处理 |
| `ui.layout` | string | 否 | 容器用哪个页面渲染，空值按 `hub` |
| `entry` | string | 条件 | 包内可执行文件相对路径。`kind=repo-container` 可省略；其余必填。必须是包内相对路径，不能是绝对路径、不能含 `..`；指向的文件必须真实存在且不是目录 |
| `args` | string[] | 否 | 启动参数，原样传给进程；空项丢弃 |
| `timeout_sec` | int | 否 | 单次调用超时（秒）。缺省 30，夹到 1–600 秒；小于 1 按缺省 30 处理 |
| `capabilities` | string[] | 否 | 插件声明的能力名，归一为小写、去重。调用前按能力门禁 |
| `config` | Field[] | 否 | 需要用户填写的参数面板，见下表 |

### `config` 参数项（Field）

| 字段 | 类型 | 约束 |
| --- | --- | --- |
| `key` | string | 参数名，只能小写字母、数字、`_`，长度 1–64；空键、非法键、重复键丢弃。它同时是环境变量名的一部分 |
| `label` | string | 界面标签，缺省为 `key` |
| `type` | string | `text`（缺省）/ `password` / `number` / `bool` / `select`；未知类型按 `text`。`select` 没有候选项时退回 `text` |
| `placeholder` | string | 输入占位提示 |
| `hint` | string | 辅助说明 |
| `default` | string | 缺省值 |
| `required` | bool | 是否必填 |
| `options` | Option[] | 仅 `select` 使用，每项 `{value, label}`；空值与重复值丢弃，`label` 缺省为 `value` |

## 能力协商与调用

- 扫描后对可调用插件起一次进程发 `describe` 探测，拿到展示名、版本与能力清单。探测时长上限 15 秒；启停、改参数、装完之后立即探测的上限 8 秒；同时探测的插件最多 8 路。
- 调用前门禁：`describe` 恒允许；其余动作必须在插件报告的能力清单里；能力清单为空时，`search` 放行。未声明的动作返回 400。
- 一次调用起一个进程：stdin 写一行 JSON 请求帧，stdout 逐行读取，进程退出即结束。整次调用（含插件发起的全部宿主调用）共用一个超时，反复回调宿主不能续期。
- 请求帧固定字段：`v`、`op`、`query`、`page`、`size`、`repo`、`file`、`owner`、`args`；其余字段原样塞进 `args`，平台不解释含义。
- 响应判定：带 `ok` 字段的一行是最终响应；`ok=true` 为成功，`ok=false` 为业务失败，`error` 是说明。只有 `error` 没有 `ok`、且不含 `level`/`time`/`ts`/`msg` 日志键的老写法也认作最终响应。空行、非 JSON 行、日志行跳过，不计入响应。
- 单行输出上限 16 MiB，单次调用 stdout 总量上限 64 MiB，stderr 只保留前 64 KiB 作为错误摘要。

### 宿主回调白名单

插件在 stdout 输出带非空 `host` 字段的一行即视为宿主调用。US 只回应白名单内的方法：

| 方法 | 本期状态 |
| --- | --- |
| `log.write` | 已接：写日志，凭据类字段打码 |
| `notify` | 已接：发通知，每分钟上限 10 条，内存保留最近 20 条；超限回 `RATE_LIMITED` |
| `progress.report` | 已接：上报进度，只做展示，不参与调度 |
| `config.get` | 已接：只返回清单声明过的参数值 |
| `secret.get` | 已接：按 `key` 取清单声明过的凭据；未声明返回 `NOT_FOUND` |
| `download.enqueue` / `download.status` / `download.list` / `download.cancel` | 白名单内，但本期没有下载队列，一律回 `UNSUPPORTED`，不假装成功 |

不在白名单里的方法回 `UNSUPPORTED`。

### 离线与冷却

- 离线标记只由插件响应里的 `offline=true` 触发；普通业务错误不算离线。
- 进入离线后冷却 20 秒，期间面板显示离线；离线消息取响应的 `error`，为空时显示「插件报告连不上上游」。后续成功响应会清除离线状态。

## 参数

- `config` 声明的参数由界面收集值，保存到主配置里。
- 凭据类参数（参数名包含 `token`、`key`、`apikey`、`secret`、`password`、`passwd`、`credential`、`auth`，小写匹配）界面只显示末四位：`***` 加末四位，长度不超过 4 位只给 `***`；日志落盘同样打码。
- 注入进程的环境变量：每个参数一项 `HUB_CFG_<KEY>`（`KEY` 为大写参数名）；另有一份整包 JSON 的 `HUB_CONFIG`；清单里声明了 `token` 项时再给一份 `HUB_TOKEN`。只输出清单声明过的键，配置里遗留的其它键不外泄。
- 保存参数时：空值表示沿用原值；凭据类字段原样回传打码值也表示沿用原值。界面不回显密钥。

## 状态与限制

- **停用**：只改配置标志，插件目录与参数都保留。停用后不探测、不可调用。
- **启用**：恢复探测与调用。
- **移除**：先摘配置再删目录；删除不会越界到插件目录之外。
- `kind=repo-container` 的插件装入即算 loaded，但它不起进程，任何自定义动作都返回 501（`plugin_no_process`）。
- `ui.mode=custom` 的插件能安装，但本期不加载，未加载原因为「ui.mode=custom 本期不加载」。
- 插件卡片上的「试运行动作」打开自定义动作弹层：填动作名与 JSON 参数（原样传给插件），走 `POST /api/plugins/{id}/op`。容器形态不接受自定义动作。
- 协议帧格式、错误码、宿主能力的完整定义见引擎侧 `docs/plugin-api.md`；本文件只描述 US 这一侧的落地行为。
