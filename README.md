# Relay DL

自建的**流式中转下载器**：浏览器把链接交给自己的服务器，服务器用它的带宽去拉取，边下边传回浏览器。服务端默认**不落盘**、零第三方依赖、单二进制，适合低配 Linux VPS。

```
浏览器 ──(1) 提交 URL──▶ 服务端 ──(2) 代拉──▶ 源站
浏览器 ◀─(3) 边下边传─── 服务端 ◀─(4) 数据── 源站
```

## 特性

**基础**
- 流式中转：32KB 缓冲边读边写，不写磁盘；服务端只占十几 MB 内存
- 内嵌网页客户端：粘贴链接自动探测文件名 / 大小 / 是否支持断点续传
- Range 透传：浏览器原生下载可断点续传；`206` / `Content-Range` 原样转发
- 令牌鉴权：`Authorization: Bearer`、`X-Relay-Token` 或 `?token=`
- SSRF 防护：默认拒绝内网 / 回环 / 链路本地 / 保留地址，重定向逐跳校验，拨号时校验解析结果（防 rebinding）
- 并发上限、域名黑白名单、单文件大小上限、可选上游代理

**v1.1 新增**
- **限速**：单连接限速 + 全局总带宽限速（令牌桶），保护小水管 VPS
- **流量配额**：按日 / 按月统计出站流量并设上限，超额拒绝（429），状态落盘重启不丢
- **下载票据**：`POST /api/ticket` 换短时效票据，浏览器原生下载不再把 token 放进 URL
- **防盗链请求头**：按任务附带 Referer / Cookie / User-Agent（`X-Relay-Referer` 等，base64url）
- **服务端任务历史**：按 job 聚合并行分片，记录字节数、状态、耗时；`GET/DELETE /api/history`，多设备可见
- **网页端**：多行输入批量队列（支持目录选择器）、2/4 连接分片并行、断线自动重试 + 手动「继续」续传、设置面板、流量用量显示
- **可选缓存模式**：设置 `RELAY_CACHE_DIR` 后服务端落盘暂存，支持服务端断点续传、失败重试、二次下载秒开、TTL 自动清理

## 目录

```
relay-dl/
├── main.go              配置、路由、鉴权、日志
├── netguard.go          SSRF 防护、域名匹配、HTTP 客户端
├── relay.go             探测 / 流式转发 / 票据 / 历史 / 用量接口
├── ratelimit.go         令牌桶限速
├── usage.go             流量统计与配额
├── history.go           任务历史（按 job 聚合）
├── tickets.go           下载票据、自定义请求头
├── cache.go             可选缓存模式
├── state.go             状态文件读写
├── web.go               内嵌网页入口
├── static/index.html    网页客户端（单文件，无构建）
├── deploy/relay-dl.service
├── dist/                已编译好的二进制
│   ├── relay-dl-linux-amd64
│   ├── relay-dl-linux-arm64
│   └── relay-dl-windows-amd64.exe
└── README.md
```

## 部署（Linux VPS，无 Docker）

### 1. 上传二进制

```bash
sudo mkdir -p /opt/relay-dl
sudo cp relay-dl-linux-amd64 /opt/relay-dl/relay-dl
sudo chmod +x /opt/relay-dl/relay-dl
sudo useradd -r -s /usr/sbin/nologin relaydl 2>/dev/null || true
```

> 不确定架构时先跑 `uname -m`：`x86_64` 用 amd64，`aarch64` 用 arm64。

### 2. 写环境变量文件

```bash
sudo tee /etc/relay-dl.env >/dev/null <<'EOF'
RELAY_LISTEN=127.0.0.1:8080
RELAY_TOKEN=请换成一段足够长的随机字符串
RELAY_MAX_CONCURRENT=8
RELAY_MAX_SIZE_MB=0

# 限速（KB/s，0 = 不限）
# RELAY_SPEED_LIMIT_KBPS=2048
# RELAY_GLOBAL_SPEED_KBPS=8192

# 流量配额（MB，0 = 不限）
# RELAY_DAILY_QUOTA_MB=20480
# RELAY_MONTHLY_QUOTA_MB=512000

# 域名白名单 / 黑名单 / 上游代理
# RELAY_ALLOW_HOSTS=example.com,*.githubusercontent.com
# RELAY_BLOCK_HOSTS=
# RELAY_UPSTREAM_PROXY=socks5://127.0.0.1:1080

# 状态文件（历史 + 流量统计），留空则只保存在内存
RELAY_STATE_FILE=/var/lib/relay-dl/state.json

# 可选：缓存模式（落盘暂存，默认关闭）
# RELAY_CACHE_DIR=/var/lib/relay-dl/cache
# RELAY_CACHE_TTL_MIN=60
# RELAY_CACHE_MAX_MB=2048
EOF
sudo chmod 600 /etc/relay-dl.env
```

生成随机令牌：`openssl rand -hex 24`

### 3. 安装 systemd 服务

```bash
sudo cp deploy/relay-dl.service /etc/systemd/system/relay-dl.service
sudo systemctl daemon-reload
sudo systemctl enable --now relay-dl
sudo systemctl status relay-dl --no-pager
curl http://127.0.0.1:8080/healthz
```

unit 里带 `StateDirectory=relay-dl`，会自动创建 `/var/lib/relay-dl`（属主 relaydl），状态文件与缓存都放这里。

### 4. 两种对外方式

**A. 直接暴露端口（最省事）**

把 `RELAY_LISTEN` 改成 `:8080`，防火墙放行，然后访问 `http://服务器IP:8080`。

**B. 反代 + HTTPS（推荐）**

HTTPS 下 Chrome / Edge 才允许网页把下载流直接写入你选定的文件（`showSaveFilePicker`，页面内进度条），批量下载也才能用目录选择器。

Caddy：

```
dl.example.com {
    reverse_proxy 127.0.0.1:8080 {
        flush_interval -1
    }
}
```

Nginx：

```nginx
server {
    listen 443 ssl http2;
    server_name dl.example.com;
    # ssl_certificate ...;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_buffering off;          # 关键：不要缓冲流
        proxy_request_buffering off;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
    }
}
```

> 反代务必关闭响应缓冲，否则「边下边传」会变成「服务端先攒满再给你」。

## 环境变量

| 变量 | 默认 | 说明 |
|---|---|---|
| `RELAY_LISTEN` | `:8080` | 监听地址；反代时建议 `127.0.0.1:8080` |
| `RELAY_TOKEN` | 空 | 访问令牌；留空则启动时随机生成并打印在日志里（重启会变） |
| `RELAY_MAX_CONCURRENT` | `8` | 同时进行的转发连接数上限，超出返回 429 |
| `RELAY_MAX_SIZE_MB` | `0` | 单文件大小上限（MB），0 = 不限；对 200 全量响应生效 |
| `RELAY_SPEED_LIMIT_KBPS` | `0` | 每个连接的回传限速（KB/s），0 = 不限 |
| `RELAY_GLOBAL_SPEED_KBPS` | `0` | 所有连接合计的回传限速（KB/s），0 = 不限 |
| `RELAY_DAILY_QUOTA_MB` | `0` | 每日出站流量配额（MB），0 = 不限；按服务端本地日期重置 |
| `RELAY_MONTHLY_QUOTA_MB` | `0` | 每月出站流量配额（MB），0 = 不限 |
| `RELAY_ALLOW_HOSTS` | 空 | 允许的域名，逗号分隔，支持 `*.example.com`；空 = 全部允许 |
| `RELAY_BLOCK_HOSTS` | 空 | 禁止的域名，逗号分隔，优先级高于白名单 |
| `RELAY_UPSTREAM_PROXY` | 空 | 服务端出站代理，支持 `http://` `https://` `socks5://` |
| `RELAY_UA` | 浏览器 UA | 回源时使用的默认 User-Agent |
| `RELAY_ALLOW_PRIVATE` | `false` | 允许访问内网地址；**仅内网自用或测试时开启** |
| `RELAY_STATE_FILE` | `relay-dl-state.json` | 状态文件（流量统计 + 任务历史）；留空 = 仅内存 |
| `RELAY_CACHE_DIR` | 空 | 缓存目录；**设置后开启缓存模式**（服务端落盘） |
| `RELAY_CACHE_TTL_MIN` | `60` | 缓存保留分钟数，到期自动清理 |
| `RELAY_CACHE_MAX_MB` | `2048` | 缓存目录总大小上限，超出按最旧文件清理 |

## 使用

1. 打开 `http(s)://你的地址:端口/`
2. 展开「设置」，填入 `RELAY_TOKEN` 并保存（只存在本机浏览器）
3. 粘贴直链：
   - **单条**：自动探测文件信息 → 点「下载」→ 选择保存位置 → 流式写入并显示进度
   - **多条**（每行一个）：点「下载」→ 选择保存目录 → 按队列依次下载，进度卡片下方显示队列状态
4. 网络抖动时前端会自动用 `Range` 从断点续传（最多重试 3 次）；仍失败会显示「继续」按钮，点一下从已下载位置接着下
5. 需要断点续传/由浏览器接管时，点「交给浏览器下载」

设置面板里还可以填 **Referer / Cookie / User-Agent**（解决防盗链直链 403，只保存在本机浏览器），以及**并行连接数**（1 / 2 / 4，仅对支持 Range 且大于 4MB 的文件生效，4 连接会占用 4 个服务端并发名额）。

命令行直接用：

```bash
curl -H "Authorization: Bearer <token>" \
  "http://server:8080/api/fetch?url=https%3A%2F%2Fexample.com%2Ffile.zip" \
  -o file.zip

# 带防盗链请求头（值为 base64url，无填充）
curl -H "Authorization: Bearer <token>" \
  -H "X-Relay-Referer: $(printf 'https://example.com/page' | base64 | tr '+/' '-_' | tr -d '=')" \
  "http://server:8080/api/fetch?url=..." -o file.zip
```

接口一览：

| 接口 | 鉴权 | 说明 |
|---|---|---|
| `GET /` | 否 | 网页客户端 |
| `GET /healthz` | 否 | 健康检查，返回 `ok` |
| `GET /api/info` | 否 | 是否需要令牌、并发上限、是否缓存模式 |
| `GET /api/probe?url=...` | 是 | 探测文件名 / 大小 / 类型 / 是否支持 Range |
| `GET /api/fetch?url=...` | 是 | 流式转发；支持 `Range`、`If-Range`；可带 `X-Relay-Job` 聚合历史 |
| `GET /api/fetch?ticket=...` | 票据 | 用下载票据换取下载，票据 10 分钟内可重复使用（便于浏览器续传） |
| `POST /api/ticket` | 是 | `{url, referer, cookie, ua}` → `{ticket, expires_in}` |
| `GET /api/history` | 是 | 最近 200 条任务（按 job 聚合），含字节数、状态、耗时 |
| `DELETE /api/history` | 是 | 清空历史 |
| `GET /api/usage` | 是 | 今日 / 本月已用流量与配额 |

自定义请求头（`/api/probe`、`/api/fetch` 均支持）：`X-Relay-Referer`、`X-Relay-Cookie`、`X-Relay-UA`，值为 UTF-8 字符串的 **base64url（无填充）**，每个最长 8KB。

## 缓存模式（可选）

默认是纯流式、不落盘。设置 `RELAY_CACHE_DIR` 后：

- 每个 URL 只回源一次，后台单连接下载到 `<key>.bin`，同时边下边写给所有请求方
- 下载中断后保留 `.part` 进度，下次请求自动带 `Range` 续传，最多重试 5 次
- 下载完成后二次请求直接从磁盘返回（支持 `Range` / 206）
- 后台每 5 分钟按 TTL 和总大小上限清理旧文件
- 元数据存 `<key>.json`，重启后可识别已完成 / 未完成状态

注意：缓存 key 包含 URL 与 Referer/Cookie/UA 的哈希；缓存会占用磁盘，按 VPS 磁盘大小设置 `RELAY_CACHE_MAX_MB`。

## 浏览器兼容

| 环境 | 行为 |
|---|---|
| Chrome / Edge，HTTPS 或 localhost | 单文件：选保存位置 → 流式写盘 + 进度/速度/续传；多文件：选目录 → 队列下载 |
| 其他浏览器 / HTTP 访问 | ≤200MB 内存中接收并显示进度；更大的自动交给浏览器原生下载（支持断点续传） |
| 无目录选择器的浏览器做批量 | 逐个交给浏览器原生下载 |

## 安全提醒

- **不要做成开放代理**：务必设置强 `RELAY_TOKEN`；只给可信的人用
- 公网暴露时建议配 `RELAY_ALLOW_HOSTS` 白名单、限速和流量配额，并开启 HTTPS
- 默认封禁内网地址防 SSRF；`RELAY_ALLOW_PRIVATE=true` 会让服务端可访问你的内网，慎用
- 日志只记录来源 IP、路径、状态码、耗时，不记录查询参数（避免令牌进日志）；浏览器原生下载改用短时效票据，token 不进 URL
- 自定义 Cookie 仅保存在本机浏览器，并只发送给目标源站（跨域重定向时 Go 会自动去掉 Cookie）
- 只下载你有权获取的内容，遵守目标站点条款与当地法律

## 已知限制

- 只支持 HTTP/HTTPS 直链，不支持 BT / 磁力 / 需要登录的站点
- 并行分片仅在前端做，源站不支持 Range 时会自动退回单连接
- 浏览器端「继续」续传依赖当前页面会话（文件句柄保存在内存里）；刷新页面后需要重新选择文件
- 缓存模式为单连接回源，不缓存多线程加速；多客户端同时请求同一 URL 时共享同一个下载任务
- 服务端要承担两份带宽（源站下行 + 给客户端上行），按流量计费的云服务器注意成本
- `RELAY_MAX_SIZE_MB` 对 chunked（未知长度）响应只能尽力而为；配额对未知长度的单次传输在达到上限时中断
- 服务端不落盘模式下，服务端重启 / 断线无法从服务端续传（浏览器端 Range 可续）

## 构建

需要 **Go 1.27.5** 或更新版本（`go.mod` 已声明；本机 Go 较旧时会通过 `GOTOOLCHAIN` 自动拉取对应工具链，国内可先执行 `go env -w GOPROXY=https://goproxy.cn,direct`）。

```bash
go vet ./...
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/relay-dl-linux-amd64 .
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o dist/relay-dl-linux-arm64 .
```
