# 开发指南

## 形态

UnionStudioNode 不是一个单体仓库，而是「内核 + 一个插件」的组合工程：两个子模块以具体提交固定在仓库里，组装器按 `VERSION` 把它们编成一份可直接运行的产品目录。

```mermaid
flowchart LR
  C[客户端] -->|/v1/*| G[router 插件进程 :8082]
  G -->|按 model 选上游| U[上游 OpenAI 兼容服务]
  B[浏览器] -->|页面与 /api| K[内核 :8083]
  K -->|反代 /plugin/router/| G
  K -.生命周期/端口/心跳.-> G
  K --- CFG[(config.json)]
  G --- GD[(data/router)]
```

- 内核（`UnionStudio` 子模块）负责控制台页面、`/api/*`、配置与热加载、日志、通知、下载队列、插件管理、更新、授权、登录会话、反代。
- router 插件（`UnionStudioPlugin` 子模块）负责 `/v1/*`：按模型选上游、并发池与排队、探活、请求日志，以及自己的页面与 `/api/*`。
- 控制台不转发 `/v1`；网关不提供控制台页面。两者是不同进程，各有各的端口。

## 目录

```
cmd/assemble/        组装器：编内核、编插件、拼目录、写配置、写溯源
assembly.json        产品身份与默认监听（product / admin_listen / data_port / shared_dir）
VERSION              版本号唯一来源，组装时注入内核与插件
scripts/build.ps1    组装到 dist/（Windows）
scripts/release.ps1  组装到 dist/windows-amd64 再压 zip
Makefile             POSIX 上的 build / run / test / vet / fmt / clean / submodules
UnionStudio/         内核子模块（cmd/unionstudio、cmd/usbuild、platform/*）
UnionStudioPlugin/   插件子模块（plugins/router）
dist/                组装产物，全部由组装器写
```

`dist/` 的结构：

```
dist/
  bin/unionstudio.exe        内核
  bin/usbuild.exe            插件构建工具
  shared/plugins/router/     插件目录（清单、router.exe、页面）
  config.json                组装器写出的配置
  assembly.json              溯源：这次用的两个子模块提交
  VERSION
  data/<id>/  log/<id>/  tmp/<id>/  config/<id>.json   运行期由内核创建
  logs/  downloads/  uploads/                          运行期由内核创建
```

`dist/`、`bin/`、`*.exe`、`config.json`、`logs/` 都在 `.gitignore` 里，仓库根不该出现可执行文件。

## 组装

`go run ./cmd/assemble -out dist`（或 `pwsh -File scripts/build.ps1`）做五件事：

1. 读 `VERSION` 与 `assembly.json`；缺省填 `UnionStudioNode` / `127.0.0.1:8083` / 数据口 `8082` / `shared` / 插件 `router`，首页默认 `/plugin/router/`。
2. 检查两个子模块都在，并核对插件清单里的 `version` 与 `VERSION` 一致——不一致直接失败，避免「产品版本」与「插件自报版本」各说各话。
3. 清掉 `dist/bin` 与 `dist/shared/plugins/<id>`（上一轮产物），再编内核与 `usbuild`；插件由 `usbuild` 编，插件工程自己不带构建命令。
4. 写 `dist/config.json`：产品名、首页、`admin_listen`、日志（`level: error`，没有总开关）、下载、共享目录、更新、插件选择（`port_data`）。
5. 写 `dist/assembly.json` 与 `dist/VERSION`，记录本次用的两个子模块提交与构建时间。带 `-run` 时随后拉起内核。

`dist/` 下的运行期数据（`data/`、`logs/`、`downloads/`、`uploads/`）不在这几步的清理范围内，重跑组装不会删它们。

## 运行期布局

内核把一个实例的全部数据放在实例根（配置文件所在目录）下，脚本、数据与日志按用途分开，插件拿到的都是绝对路径：

| 位置 | 内容 | 谁写 |
| --- | --- | --- |
| `<实例>/config/<id>.json` | 插件参数的键值（凭据打码后交给界面） | 内核 |
| `<实例>/data/<id>/` | 插件的持久数据 | 插件 |
| `<实例>/log/<id>/` | 插件的请求级日志 | 插件 |
| `<实例>/tmp/<id>/` | 插件的临时文件 | 插件 |
| `<共享根>/<id>/` | 跨实例共享的数据 | 插件 |
| `<共享根>/plugins/` | 全局插件池，只读 | 内核 |

插件进程拿到的环境变量：`US_TMP_DIR`、`US_DATA_DIR`、`US_LOG_DIR`、`US_SHARED_DIR`、`US_CONFIG_FILE`、`US_PLUGINS_DIR`、`US_PRODUCT_NAME`、`US_LANG`，以及每个声明端口的 `US_PORT_<NAME>`（router 的是 `US_PORT_DATA`）。

## 进程模型

- `kind: oneshot`：一次调用一个进程，平台发一帧、插件回一帧，进程退出；超过清单里的 `timeout_sec` 记超时，拿到最终响应后再给 2 秒自行退出的时间，超时强杀。
- `kind: service`：内核托管生命周期。启动时注入端口与目录、读握手帧、等声明的 http 端口真的监听起来（每个最多 5 秒），之后按 `service.heartbeat_sec`（默认 15 秒）判断心跳，超时算未响应；进程退出后按策略重启，页面上的启停与重启走 `POST /api/plugins/{id}/service`。
- 端口一律由配置里的 `port_<name>` 决定，内核在保存与启动时各检一次占用，插件只负责读，不自选端口。
- 插件的 http 端口默认绑 `127.0.0.1`（插件清单与设置里的 `bind`），只让本机访问；写成 `0.0.0.0` 时端口直接对外，此时 `/v1` 可不经控制台直连，属本机自担的选择。控制台侧的入口始终是 `/plugin/<id>/` 反代，反代每次请求带上控制台当前语言（`X-UnionStudio-Lang`）。

## 改代码

两个子模块各自有独立的提交历史，主仓库只记它们的指针。

- 改内核：在 `UnionStudio/` 里改、测、提交；回到主仓库 `git add UnionStudio` 更新指针。
- 改插件：在 `UnionStudioPlugin/` 里改、测、提交；同样回主仓库更新指针。
- 两边都改了就先各提交，再一起更新两个指针。

子模块用 `git submodule update --init --recursive --depth 1` 拉到锁定的提交；组装只认工作区里这一份，不会去拉远端最新，所以「新内核 + 旧插件」这种错配在源码层面就不成立。

本地跑起来：

```powershell
go run ./cmd/assemble -run          # 组装后直接启动
# 控制台 http://127.0.0.1:8083/    网关 http://127.0.0.1:8082/v1
```

插件页面的直连地址是 `127.0.0.1:8082`，经控制台的反代地址是 `127.0.0.1:8083/plugin/router/`，两者等价。

只改插件时不必重跑组装：`usbuild -dir UnionStudioPlugin/plugins/router -out dist/shared/plugins/router` 就能把新插件放进产物，随后在页面上重启插件。`usbuild` 会先看工程里有没有 `main`：自带 `main` 的工程用它，不带的按清单 `kind` 注入入口。

## 测试

```powershell
go test ./...      # 本仓库只有组装器
go vet ./...
gofmt -l .
```

内核与插件的测试在各自子模块里跑：`cd UnionStudio && go test ./platform/...`、`cd UnionStudioPlugin && go test ./plugins/router/...`。插件目录本身不可单独编译，必须借 `usbuild`。

## 排障

- **组装报「版本不一致」**：插件清单的 `version` 与 `VERSION` 不同步，改一处即可。
- **组装报「UnionStudio 子模块不存在」**：`git submodule update --init --recursive`。
- **插件编译报 `main redeclared`**：工程里自带 `main`，同时又走了入口注入；内置 router 自带 `main`，构建器检测到就不再注入，自写插件按其中一种写。
- **页面打不开但进程在**：控制台地址可能被改过，`/api/status` 的 `admin_listen` 是实际值。
- **`/v1` 打不进**：网关是插件，先看 `/api/plugins` 里 router 的 `service.state` 与 `ports`，再看端口有没有被别的进程占。