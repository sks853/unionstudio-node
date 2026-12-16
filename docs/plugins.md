# 插件

组合工程里只挂一个插件：`router`（路由网关，`UnionStudioPlugin/plugins/router`）。插件框架本身在内核里，安装、探测、能力门禁、参数收集、启停与卸载都在内核侧完成，本文件只讲这个组合里的用法。

## 插件从哪来

- 源码在子模块 `UnionStudioPlugin`，按提交固定；组装时 `usbuild` 把 `plugins/<id>` 编成一份插件目录（清单 + 可执行 + 页面），放进 `dist/shared/plugins/<id>`。
- 改插件只改子模块，不碰内核；换挂哪个插件改 `assembly.json` 的 `plugin_id` 与 `landing`。
- 版本必须对齐：`VERSION` 与插件清单 `version` 不一致时组装直接失败，避免产品版本与插件自报版本各说各话。

## 清单

`plugin.json` 最小可用的样子（就是 router 的）：

```json
{
  "id": "router",
  "name": "路由网关",
  "version": "0.14.3",
  "description": "OpenAI 兼容的多上游聚合网关",
  "kind": "service",
  "entry": "router.exe",
  "ui": { "mode": "custom" },
  "capabilities": ["gateway", "openai"],
  "service": {
    "ports": [{ "name": "data", "label": "对外端口", "default": 8082 }],
    "heartbeat_sec": 15
  }
}
```

| 字段 | 说明 |
| --- | --- |
| `id` | 唯一标识，必须等于插件目录名 |
| `kind` | `oneshot`（一次调用一个进程）或 `service`（常驻，内核分配端口并反代） |
| `entry` | 入口可执行文件名，相对插件目录 |
| `ui.mode` | `declarative`（清单驱动）或 `custom`（自带页面，`/plugin/<id>/`） |
| `capabilities` | 可被调用的动作白名单；调用未声明的动作回 400 |
| `config` | 参数面板字段；`values` 存在 `config.json` 的 `plugins[]` 里 |
| `service.ports` | 常驻插件声明的端口，值由内核注入环境变量 `US_PORT_<NAME 大写>` |

清单全部字段、帧格式、错误码、能力协商以[插件协议](../UnionStudio/docs/plugin-api.md)为唯一来源，这里不复制协议正文。

## 安装与放置

- 包是 `.usp`（zip 容器）：取层级最浅的 `plugin.json`，只解压它所在目录；平铺包也认。
- 落在 `<shared_dir>/plugins/<id>/`，同 id 整体替换，已保存的参数与停用状态保留。
- 上限：文件数 2000、解压后 512 MiB、清单 1 MiB；拒绝符号链接、绝对路径、`..` 段。
- 页面入口是 `/plugin/<id>/`；地址栏直接访问时若是文档请求，会被 307 引回壳内，避免出现两套界面。

## 这个组合里的 router

- 常驻服务，自带页面；网关端口取 `plugins[].values.port_data`（组装默认 8082）。
- 能力 `gateway`、`openai`；`/v1/models`、`/v1/chat/completions` 在网关端口上直接对外，不经控制台。
- 停用后导航项消失、首页回落；重启沿用端口；卸载会删掉 `dist/shared/plugins/router` 整个目录。