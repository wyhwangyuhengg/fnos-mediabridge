# MediaBridge 媒体直连

> 飞牛 fnOS（fpk）应用：把 NAS 上的媒体目录，变成一个公网可直接串流的地址。

一个应用里做四件事：用**只读 WebDAV** 暴露指定媒体目录；用 **STUN 隧道**（natmap）拿到公网 IP:端口；用 **NAT-PMP / PCP** 向上级网关申请固定映射以打通双层 NAT；再把本地媒体增量生成 **`.strm`** 供媒体库串流。全部自带 Web 管理界面，装完默认就能用。

**项目主页**：<https://github.com/wyhwangyuhengg/fnos-mediabridge>　·　[Releases](../../releases)　·　[Issues](../../issues)　·　应用商店的「作者 / 分发者」链接同样指向本仓库。

## 功能

| 功能 | 说明 |
| --- | --- |
| 只读 WebDAV | 指定目录以 WebDAV 暴露，支持 Basic 认证、浏览器目录索引、只读拦截（PUT/DELETE 返回 403），可选 HTTP + HTTPS 双端口与自定义证书 / 自动自签证书 |
| STUN 隧道 | 基于 natmap，TCP/UDP、保活间隔、独立打洞端口、内置端口转发（可直接转发到 WebDAV 端口）、多隧道并行、映射变化时执行自定义触发脚本 |
| 端口映射 | NAT-PMP / PCP 向上级网关申请映射，UPnP IGD 回查网关真实规则，自动避开被占用端口并保证外部端口 ≠ 打洞端口，租期自动续租 |
| STRM 生成 | 以 WebDAV 媒体目录为唯一来源，按原目录结构生成 `.strm`；主机可选 STUN 外部 IP 或固定域名，端口可选随 STUN 变化自动重写或固定端口，协议可选 http/https；目录增量自动生成/删除 |
| 公网直连（1.4.0） | 概览页直接展示可访问的公网地址并支持一键开启/关闭；全新安装默认已开启 |

## 快速开始

1. 到 [Releases](../../releases) 下载 `mediabridge_1.4.0_x86.fpk`，在飞牛应用中心手动安装（x86_64，fnOS ≥ 1.1.8）。
2. 安装向导只有 2 步：填**媒体目录**，确认**端口与管理密码**（一般保持默认即可）。
3. 打开应用图标 → 「概览」→「公网直连」卡片，直接看到公网访问地址，例如 `http://183.221.93.175:9965/dav/`，点「复制」即可用于播放器、Infuse、Emby/Jellyfin 等。
4. 不想暴露公网时，在同一卡片点「关闭公网直连」即可。

> STUN 分配的公网端口会随运营商映射变化，**以概览页显示的当前地址为准**；配合固定域名与触发脚本可自动更新 DNS 或推送通知。

## 工作原理

```
媒体目录 ──> WebDAV（只读，内网端口）
                 ▲
                 │ 内置端口转发 -t/-p
                 │
            natmap 打洞端口 ◄── STUN 服务器（获取公网 IP:端口并保持保活）
                 ▲
                 │ 网关外部端口 ──> 本机打洞端口（NAT-PMP / PCP 映射）
                 │
              公网入口
                 │
                 └──> 映射变化时重写 .strm 基址 / 执行触发脚本
```

- natmap 用「独立打洞端口」向 STUN 服务器发起连接并保活，拿到公网映射；内置端口转发把入站流量送到 WebDAV 端口。
- 双层 NAT（光猫 + 路由）下，仅靠打洞无法把公网端口引进本机：应用通过 NAT-PMP / PCP 向上级网关申请一条固定映射，并通过 UPnP IGD 回查网关上真正生效的规则（就是 Lucky 展示的「随机分配到的中间层端口」）。
- 自动申请时会从网关回查表里挑一个空闲外部端口，且**不与打洞端口相同**——内外同端口在 miniupnpd 上无法稳定固定 SNAT，STUN 刷新后就会断。
- `.strm` 内容只有一行 URL；STUN 映射变化、目录新增/删除媒体文件时增量更新，避免媒体库反复全量重扫。

## 配置：简易 / 高级

界面右上角可切换模式，默认**简易模式**，只保留必要字段（媒体目录、认证、端口、主机来源等）。证书、网关规则回查、隧道明细、转发参数、扩展名、扫描间隔等专家项收进**高级模式**；隐藏字段的已保存值不会被覆盖。

概览页提供「一键公网直连」，服务端直接改配置，无需逐页设置。端口映射页的开关默认开启，网关地址留空会自动读取 `/proc/net/route`，协议默认 `auto`（先 NAT-PMP，失败再 PCP）。

## 前提条件

- 运营商 NAT 需为 **NAT1（全锥型）**，且有公网 IPv4（`100.64.0.0/10` 内网地址无法打洞）。
- 双层 NAT 时上级网关需开启 NAT-PMP 或 PCP（如 iStoreOS 的 miniupnpd）。
- 应用以 root 运行以便端口复用与执行触发脚本；正式上架请使用官方 `fnpack build` 重新打包。
- 使用 HTTPS / `.strm` 的 https 协议时，需要在「STUN 隧道 → 转发目标端口」选择「WebDAV HTTPS 端口」。

## 触发脚本

natmap 建立或更新映射时调用，参数为 `$1..$6`（公网地址、公网端口、IP4P、本地绑定端口、协议、内网地址），另有 `MEDIABRIDGE_PUBLIC_ADDR` / `_PUBLIC_PORT` / `_WEBDAV_URL` / `_VAR` 等环境变量。可用于更新 DDNS、推送微信/企业微信通知、配置防火墙 DNAT 等。

## 构建

```bash
./build.sh
```

产出 `mediabridge_1.4.0_x86.fpk`。脚本会：交叉编译 Linux amd64 静态 Go 二进制 → 组装 `app/`（bin + ui）→ 校验包结构与向导 JSON → 计算 `manifest.checksum = MD5(app.tgz)` → 打包 `.fpk`。需要 bash、curl、python、tar、Go（无 Go 时自动下载 1.27.5）与 natmap 官方二进制。

仓库内不存放二进制产物：两个图标以 `.b64` 文本保存，构建时自动还原；`fpk/app/` 与 `*.fpk` 由 `.gitignore` 排除。推送带发布工作流或源码的提交时，GitHub Actions 会自动重新构建并发布 Release。

## 目录结构

```
src/                     Go 源码（config / webdav / certs / tunnel / portmap / gatewaymap / strm / api / ui）
fpk/                     fnOS 打包骨架（manifest、cmd 生命周期脚本、wizard、config/privilege、resource）
.github/workflows/       自动构建与发布 Release
build.sh                 一键构建
RELEASE_NOTES.md         版本发布说明
```

## 致谢

- [heiher/natmap](https://github.com/heiher/natmap) — STUN 打洞与端口保活
- [golang.org/x/net/webdav](https://pkg.go.dev/golang.org/x/net/webdav) — WebDAV 服务端
- 飞牛 fnOS 的 fpk 应用规范

## 许可证

[MIT](LICENSE) © 2026 WangYuHeng
