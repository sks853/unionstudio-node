# 开发

## 形态

UnionStudioNode 不是单体仓库，而是「内核 + 一个插件」的组合工程：两个子模块按具体提交固定在仓库里，`cmd/assemble` 把它们编成一份可直接运行的产品目录。

```mermaid
flowchart LR
  C[客户端] -->|/v1/*| G[router 插件进程 :8082]
  G -->|按 model 选上游| U[上游 OpenAI 兼容服务]
  B[浏览器] -->|页面与 /api| K[内核 :8083]
  K -->|反代 /plugin/router/| G
```

## 仓库

```
cmd/assemble/           组装器：编译、拼目录、写配置
UnionStudio/            子模块：内核（平台 + 控制台）
UnionStudioPlugin/      子模块：插件源码，plugins/router 是网关
scripts/build.ps1       组装入口（Windows）
Makefile                组装入口（POSIX）
assembly.json           组装参数
dist/                   产物：bin、config.json、shared/plugins、logs、downloads
```

本仓库自己几乎没有业务代码：内核与插件都在子模块里，这里只负责把两者按版本、按路径对齐后拼起来。

## 组装做了什么

`go run ./cmd/assemble -out dist`：

1. 读 `VERSION` 与 `assembly.json`，取插件清单里的 `version`，两者不一致直接失败。
2. 用内核源码编译 `dist/bin/unionstudio.exe`，把产品版本、内核提交、构建时间注入二进制；同时编出 `usbuild`。
3. 用 `usbuild` 把 `plugins/<plugin_id>` 建成插件目录，放到 `dist/shared/plugins/<id>`。
4. 生成 `dist/config.json`：产品名、首页、标签与图标、监听、日志、下载、插件选择一次写全。
5. 写 `dist/assembly.json` 与 `dist/VERSION` 作为溯源。
6. 加 `-run` 时组装完直接拉起。

重跑前会清掉 `dist/bin` 和本次挂载的插件目录；`data`、`logs`、`downloads` 等运行期数据不动。

## 常用命令

```powershell
pwsh -File scripts/build.ps1          # 组装到 dist
pwsh -File scripts/build.ps1 -Run     # 组装并启动
```

POSIX 用 `make build` / `make run`；`make submodules` 按 `.gitmodules` 拉子模块。

只改插件时不必整轮组装：`usbuild -dir UnionStudioPlugin/plugins/router -out dist/shared/plugins/router`，然后在插件页点重启。

## 子模块与版本

- 子模块钉在具体提交上，组装只认工作区里这一份，不会去拉远端最新。
- 子模块落后于同级目录 `../UnionStudio` 时，组装会打印提示，但不拦住构建——发行版可能就要钉着旧提交。
- 升级内核：在子模块里 `fetch` 后切到目标提交，在组合仓库 `git add UnionStudio` 提交指针，再组装。插件同理。
- 插件清单 `version` 必须跟着 `VERSION` 同步，否则组装报「版本不一致」。

## 配置改动落在哪

- 监听、首页、标签、图标、插件选择：改 `assembly.json`，重新组装。
- 运行期可调的（日志级别、下载并发、授权开关、插件参数）：改 `dist/config.json` 或走设置页，组装不覆盖这些字段之外的运行期数据。
- 直接改 `dist/config.json` 里的 `admin_listen`、`product.*`、`plugins[].values` 会在下次组装时被重写，别在那里长期维护。

## 排障

- **组装报「子模块不存在」**：`git submodule update --init --recursive`。
- **版本不一致**：插件 `plugin.json` 的 `version` 与 `VERSION` 改成一致。
- **页面 502**：插件进程没起。插件页看状态，或 `POST /api/plugins/router/service` 重启。
- **首页空白**：`product.landing` 指向的插件没在跑，且没有别的插件页可退——内核会直接给日志页。
- **网关端口占用**：改 `assembly.json` 的 `data_port` 重新组装，改后在插件页重启。