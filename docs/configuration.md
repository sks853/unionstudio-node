# 配置

配置有两层：仓库根的 `assembly.json` 是**组装参数**，`dist/config.json` 是**产物配置**。组装时由前者生成后者，运行期的改动写在后者。

## assembly.json

| 字段 | 类型 | 缺省 | 说明 |
| --- | --- | --- | --- |
| `product` | string | `UnionStudioNode` | 产品名，写进内核 `product.name` |
| `admin_listen` | string | `127.0.0.1:8083` | 控制台监听 |
| `data_port` | number | `8082` | 网关端口，作为 `plugins[0].values.port_data` 注入 |
| `shared_dir` | string | `shared` | 插件与共享数据根，相对 `dist` |
| `plugin_id` | string | `router` | 组合里挂的那个插件；目录是 `UnionStudioPlugin/plugins/<id>` |
| `landing` | string | `/plugin/<plugin_id>/` | 首页指向的插件页 |
| `tab` | string | 空 | 浏览器标签文字 |
| `icon` | string | 空 | 浏览器标签图标，`data:` URI 或站内路径 |

改监听、换插件、换标签与图标都改这里，改完重新组装。这几项以 `assembly.json` 为准：临时改 `dist/config.json` 能立刻生效，但下次组装会整份重写，不会留下。

## dist/config.json

| 字段 | 说明 |
| --- | --- |
| `admin_listen` | 控制台监听；页面「设置 → 控制台」改的就是它 |
| `product.name` / `product.tab` / `product.icon` | 产品身份，壳子照抄 |
| `product.landing` | 首页指向；空则按插件顺序回落 |
| `log` | `{dir, max_size_mb, keep_days, level}`；没有总开关，`level` 决定下限 |
| `download` | `{dir, parallel}` |
| `shared_dir` | 插件与共享数据根 |
| `update` | `{feed_url, channel, auto_check, check_interval_hours}`；`feed_url` 为空即不检查更新 |
| `plugins[]` | 安装与选择：`{id, values}`；`values` 是插件清单声明过的参数值 |

插件参数按清单声明存成字符串键值：`values.port_data` 就是网关端口。凭据类字段在页面上写入，落盘后接口只回末四位。

## 文件位置

内核默认读工作目录的 `config.json`，`-config` 可指定别的路径；文件不存在时写一份默认值。`config.json` 可能含凭据，已在 `.gitignore` 里排除，也不会被组装器复制。

## 运行期数据

`dist` 下这些目录归运行期所有，重新组装不动它们：

```
data/          缓存与插件运行态
logs/          日志
downloads/     下载
shared/plugins/  插件目录（组装会重写其中被组合挂载的那一个）
```

`instance.lock` 保证同一实例只有一个进程；`session.key` 是登录会话密钥，删掉会让已登录的会话失效。