# UnionStudio

把多台上游推理服务聚合成一个 OpenAI 兼容端点：对外只暴露一个地址，内部按模型与负载挑一台最闲的实例转发，顺带做探活、并发控制和请求日志。

## 它做什么

- **聚合**：所有上游的模型合并成一份清单，`GET /v1/models` 一次列全，同名模型自动归并。
- **择优**：请求进来按「模型可用 + 当前负载最低」选实例；并发额度为 0 表示不限，排序时只比在飞数。
- **探活**：按 `probe_interval_sec` 定期查上游，失联的自动从池里摘掉，恢复后自动加回来。
- **并发**：可为每个上游设默认额度、按模型单独覆盖；全满时最多排队 `queue_timeout_sec` 秒，超时返回 429。
- **排除**：编辑上游时可排除某些模型，排除项不影响探活，但不再出现在聚合视图和 `/v1/models` 里。
- **日志**：按请求记录正文（可关、可限长、可设保留天数），页面里能按时间翻。
- **管理页**：内置单页界面，含概览、上游、聚合视图、日志、设置五块，支持七种界面语言，可导出当前配置为 JSON。

## 环境要求

- Go 1.24 或更高版本，无第三方依赖，离线可构建。
- 上游需是 OpenAI 兼容的服务（`/v1/models`、`/v1/chat/completions`）。

## 构建与运行

Windows：

```powershell
pwsh -File scripts/build.ps1
./bin/unionstudio.exe -listen localhost:8080
```

POSIX：

```sh
make build
./bin/unionstudio
```

开发时直接 `go run ./cmd/unionstudio`，或用 `make run`。

## 配置

首次运行前把 `config.example.json` 复制成 `config.json`，按自己环境填写。程序只读这一份文件，页面上改的配置也会写回它。

| 字段 | 说明 |
| --- | --- |
| `listen` | 监听地址，默认 `localhost:8080` |
| `queue_timeout_sec` | 并发全满时的最长排队秒数，超时返回 429 |
| `probe_interval_sec` | 探活间隔秒数 |
| `log.enabled` | 是否记录请求正文，默认关 |
| `log.dir` | 日志目录，相对路径按进程工作目录解析 |
| `log.max_body_bytes` | 单条正文上限，0 表示不截断 |
| `log.keep_days` | 日志保留天数，0 表示不清理 |
| `recent.enabled` | 是否记录「最近使用」 |
| `recent.limit` | 保留条数，0 表示用默认滚动窗口 |
| `upstreams[].base_url` | 上游地址，需带协议与版本段，形如 `http://localhost:8000/v1` |
| `upstreams[].api_key` | 上游密钥，没有就留空 |
| `upstreams[].concurrency` | 默认并发额度，0 表示不限 |
| `upstreams[].model_concurrency` | 按模型覆盖额度，键是模型名 |
| `upstreams[].disabled_models` | 要排除的模型名 |
| `upstreams[].timeout_sec` | 单请求读超时，0 表示不限 |
| `upstreams[].enabled` | 是否参与调度 |

## 目录结构

```
cmd/unionstudio/     程序入口
internal/router/     上游选择与并发准入
internal/store/      配置读写与校验
internal/server/     HTTP 路由、代理转发、管理接口、页面渲染
internal/web/        页面模板与渲染
internal/journal/    请求日志
internal/relaunch/   自重启
scripts/             构建与发布脚本
```

## 接口

- `GET /v1/models`、`GET /v1/models/{id}`：聚合后的模型清单与详情。
- `POST /v1/chat/completions` 等：按上游原样转发，路径与请求体不变。
- `GET /api/status`、`GET /api/events`：状态快照与事件流。
- `GET|POST /api/config`、`GET /api/config/export`：读取、改写、导出配置。
- `GET|POST /api/upstreams`、`DELETE /api/upstreams/{id}`、`POST /api/upstreams/{id}/probe`：上游增删改查与手动探活。
- `POST /api/restart`：重启进程。

## 版本

版本号唯一来源是根目录的 `VERSION`，构建时注入二进制，`-version` 输出必须与之一致。每个版本的改动记在 [CHANGELOG.md](CHANGELOG.md)。

## 许可

[MIT](LICENSE)
