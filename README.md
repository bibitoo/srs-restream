# SRS 流媒体容器（含第三方转推 / 混流 / 录像）

以 [SRS](https://github.com/ossrs/srs) 为底座的单容器方案：保留 SRS 的 RTMP / HTTP-FLV / HLS / 统计 API 能力，
额外增加了一套 **推流设置** 能力——把本地流按需转推到第三方平台，单流直接转推、多流先混流再转推，
同时支持自动录制与在线回放。

```
                     ┌──────────────────────── 容器 srs-restream ────────────────────────┐
   OBS / 手机 / SDK  │                                                                  │
   rtmp://ip:1935 ───┼──►  SRS  ──┬──► HTTP-FLV / HLS 播放（8080）                        │
                     │  (1935)   │                                                       │
                     │           └──► HTTP API（1985）──┐                                   │
                     │                               │ 查询流状态 / 推流上下线回调         │
   Web 控制台  ───────┼──► srs-control（1986）◄────────┘                                   │
   /api 接口          │      │                                                            │
                     │      ├── ffmpeg 混流编码（多路 → 1 路，写回本地 mix/<任务ID>）        │
                     │      ├── ffmpeg 中继（-c copy，每个第三方平台一个进程）              │
                     │      └── ffmpeg 录制（流 → /data/recordings/*.mp4）                  │
                     └──────────────────────────────────────────────────────────────────┘
                                          │                     │
                             rtmp://平台A/...          rtmp://平台B/...
```

## 功能

| 能力 | 说明 |
| --- | --- |
| 推流接收 | SRS 原生：`rtmp://<ip>:1935/<app>/<stream>`，支持 OBS、ffmpeg、浏览器 SDK 等 |
| 播放 | SRS 原生：HTTP-FLV（低延迟）、HLS（`/live/xxx.m3u8`）、内置播放器页 `/players/` |
| 推流地址管理 | REST API + 控制台增删改查第三方 RTMP/RTMPS 推流地址，密钥在界面上打码显示 |
| 单流转推 | 源为单路时 `-c copy` 直接转推，**不转码、几乎不占 CPU**，多个平台各起一个轻量中继 |
| 混流转推 | 源为多路时先按「布局」合成一路（可转码到指定分辨率/帧率/码率），再转推到各平台；**只编码一次**，多个平台共用 |
| 混流布局 | 上下分屏、左右分屏、宫格、画中画（方窗）、圆窗口（圆形遮罩），位置/尺寸/间距可调 |
| 录制 | 推流上线自动录制（可在设置里关闭）或手动按流名录制；分段时长可配 |
| 录像回放 | 列表 + 在线播放（支持拖动进度条）+ 下载 + 删除 |
| 自动启动 | 任务可设置「源流一上线就自动开始推送」，容器重启后配置与自动启动策略保留 |
| 状态与日志 | 每个任务、每个第三方目标都有独立状态、重连次数与 ffmpeg 日志（界面上可实时查看） |

> 单流转推与混流转推的差别只在「要不要合成」：单路走 copy 零转码，多路走 x264 合成。

## 交付形态

| 形态 | 入口 | 适用 |
| --- | --- | --- |
| 单容器（默认） | `Dockerfile` + `docker-compose.yml` | 自有服务器部署，SRS 与控制面同容器 |
| 双容器 | `jet/` 下的 `srs/` + `control/` 与 compose | 想独立升级 SRS，或与其它服务编排 |
| **捷兔桌面软件包** | `scripts/build-jet.sh` → `*.jet` | 终端用户双击安装，自带控制台与说明书 |

`.jet` 包内容见 `jet/`（jdconfig、compose、SRS conf、预编译的控制面二进制、包内说明书），
打包后约 **4.6MB**。安装时**不需要本地构建**：SRS 用官方镜像 `ossrs/srs:6`，
控制面跑包内预编译的静态二进制（amd64/arm64 各一份），基础镜像用 `jrottenberg/ffmpeg`（自带 ffmpeg）。
首次启动只拉镜像（约 460MB，20~60 秒）。

## 快速开始

### 1. 构建镜像

```bash
# 1) 把本地 SRS 源码快照进构建上下文（SRS 仓库内有指向仓库外的软链接，docker 无法直接跟随）
SRS_SRC=/home/sunz/AI/srs ./scripts/prepare-srs-source.sh

# 2) 构建（首次约 2~4 分钟，主要耗时在编译 SRS）
docker build -t srs-restream:1.0 .
```

也可以直接用 Makefile：

```bash
make prepare      # 快照 SRS 源码
make build        # 构建镜像
make run          # 启动容器（标准端口）
make logs         # 查看日志
```

### 2. 运行

```bash
docker run -d --name srs-restream \
  --ulimit nofile=65535:65535 \
  -p 1935:1935 \     # RTMP 推流 / 拉流
  -p 1986:1986 \     # 本项目管理 API + Web 控制台 + 预览（已反代 HTTP-FLV/HLS）
  -p 8080:8080 \     # 可选：直接访问 SRS 的 HTTP-FLV/HLS/播放器
  -p 1985:1985 \     # 可选：SRS 原生 HTTP API
  -v $(pwd)/data:/data \
  --restart unless-stopped \
  srs-restream:1.0
```

或使用 compose：

```bash
docker compose up -d
```

打开控制台：<http://<你的IP>:1986/>

> 预览不需要额外端口：控制台会把 `/players/`、`*.flv`、`*.m3u8`、`*.ts` 反向代理到容器内的 SRS 8080，
> 所以对外只暴露 `1935`（推流）和 `1986`（控制台）即可。
>
> **如果宿主机端口被占用、做了端口映射（例如 `-p 19351:1935`），务必设置 `PUBLIC_RTMP=rtmp://<你的IP>:19351/`**
> （或到设置页填「对外推流地址」）。控制台里的推流地址提示、ffmpeg 复制命令都取自它，否则用户会按 1935 推流而落到别的服务上。

### 3. 推一路流试试

```bash
ffmpeg -re -f lavfi -i testsrc2=size=1280x720:rate=25 -f lavfi -i sine=frequency=440 \
  -c:v libx264 -preset veryfast -g 50 -c:a aac -f flv rtmp://127.0.0.1:1935/live/camera01
```

在控制台「直播流」页即可看到 `live/camera01`，可预览、录制、一键转推。
推流上线后会自动录制（默认开启），录像出现在「录像库」。

## 控制台说明

- **直播流**：列出 SRS 上的所有流（含混流产生的 `mix/*`），显示分辨率/编码/码率/观看数；
  每行可「预览」（**在当前页弹窗内嵌播放器**，直接看到画面，另附「复制 FLV/HLS 地址」）、「转推」（带入源流新建任务）。
  - **「录制」列**显示该流当前是否在录制、已录时长；按钮会随状态切换成「开始录制 / 停止录制」。
  - 顶部有「自动录制：开/关」标识（在设置里可改）。**默认开着自动录制，所以推流一上线就已经在录了**，
    这时点「录制」是幂等的（不会重复建文件），页面现在会明确提示"该流已在录制中"。
- **转推任务**：卡片式展示每个任务的状态、源流、布局、各平台推送状态（运行中/重连中/已停止）、重连次数；
  支持启动/停止/重启、查看实时日志、预览混流结果（同样内嵌弹窗）、编辑、删除。
- **推流目标**：管理第三方平台推流地址（名称、地址、备注、启用状态）。地址形如
  `rtmp://live-push.bilivideo.com/live-bvc/xxxx?key=yyyy`。
- **录像库**：录像卡片直接内嵌 `<video>` 播放/下载，显示流名、开始时间、时长、大小。
- **设置**：自动录制开关、录像分段时长、对外访问地址（生成播放链接用）、SRS 播放服务地址（反代目标）。

### 预览说明

预览是**控制台弹窗里的原生 `<video>`**，用 mpegts.js（浏览器 MSE）直接播 HTTP-FLV，
播的就是「复制 FLV 地址」里那个地址（形如 `http://<IP>:1986/live/camera01.flv?key=<密钥>`）。

- 播放库 `/vendor/mpegts.js`（Apache-2.0）随控制面一起内嵌进二进制，**点预览时才加载**，
  不依赖外网 CDN，离线环境也能用；
- 弹窗里有状态行：连上是 `已连接：video/x-flv … · 1920×1080`；8 秒还没画面会直接给出排查方向，
  不用再对着黑屏猜；
- 静音起播以符合浏览器自动播放策略，点播放器音量图标即可听声音；
- 「新窗口打开」仍指向 SRS 自带的播放器页（`/players/srs_player.html`），排障时看它的报错最直观；
- 混流输出 `mix/<任务ID>` 走同一个弹窗；录像的「手机播放」仍用 SRS 播放器页（HLS）。

> 历史做法是把 SRS 自带的 `srs_player.html` **套进 iframe**：那个页面自带导航条、URL 输入框和
> 「推荐播放器」列表，播放参数靠它自己的脚本解析，一旦没跑起来，弹窗里就只剩一堆页面文字
> （看着像"一堆 HTML 代码"），完全看不到画面。1.5.2 起改成控制台自己播，不再依赖那个页面。

### 混流布局

| 布局 | key | 效果 |
| --- | --- | --- |
| 单画面 | `single` | 只用第一路铺满，可顺便把源统一成固定分辨率 |
| 上下分屏 | `vstack` | 多路竖向等分（主持人 + 画面） |
| 左右分屏 | `hstack` | 多路横向等分（双人访谈） |
| 宫格 | `grid` | 按 2×2 / 3×3 自动排布，间距可调 |
| 画中画 | `pip` | 第一路铺满，其余为方窗小画面叠在角落 |
| 圆窗口 | `circle` | 第一路铺满，其余为圆形窗口（类似主播头像圈），位置/直径可调 |

画面统一按「等比缩放 + 黑边补齐」放进各自窗口；圆窗口用超采样遮罩做抗锯齿，边缘不会有毛刺。

## HTTP API

基础地址 `http://<ip>:1986`。若设置了环境变量 `AUTH_TOKEN`，需带 `X-Auth-Token` 头或 `?token=` 参数。

### 概览与流

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/health` | 健康检查 |
| GET | `/api/discover` | **免密钥的最小发现**：只有 `service`/`name`/`version` 与 `auth_required`、`endpoints_path`、`auth_header`；**不含任何地址与口令** |
| GET | `/api/endpoints` | **需密钥**：`rtmp_base`（含宿主端口）、`rtmp_port`、`ui`、`publish_key`、`endpoints[]`（`containerPort`/`hostPort`/`portSource`/`keyQuery`/`url`/`publishUrl`） |
| GET | `/api/overview` | 版本、在线流数、任务数、录像数、`endpoints[]`（界面据此显示推流地址） |
| GET | `/api/streams` | 流列表（含播放地址、分辨率、音频信息、**是否正在录制 `recording`**） |
| GET | `/api/layouts` | 支持的混流布局 |

### 推流目标

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/targets` | 列表 |
| POST | `/api/targets` | 新增 `{"name","url","enabled","remark"}` |
| GET/PUT/DELETE | `/api/targets/{id}` | 查询/修改/删除 |

### 转推任务

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/jobs` | 列表（含运行时状态） |
| POST | `/api/jobs` | 新建任务 |
| GET/PUT/DELETE | `/api/jobs/{id}` | 查询/修改/删除 |
| POST | `/api/jobs/{id}/start` | 启动（源流不在线则进入「等待源流」） |
| POST | `/api/jobs/{id}/stop` | 停止 |
| POST | `/api/jobs/{id}/restart` | 重启 |
| GET | `/api/jobs/{id}/log?lines=200` | 日志与运行时状态 |

新建任务示例：

```bash
# 单流转推：camera01 → B站
curl -X POST http://127.0.0.1:1986/api/jobs -H 'Content-Type: application/json' -d '{
  "name": "主会场推B站",
  "mode": "direct",
  "sources": ["live/camera01"],
  "extra_urls": ["rtmp://live-push.bilivideo.com/live-bvc/xxxx?key=yyyy"],
  "auto_start": true,
  "enabled": true
}'

# 混流转推：camera01 铺满 + camera02 圆形小窗 → 1920x1080 推到两个平台
curl -X POST http://127.0.0.1:1986/api/jobs -H 'Content-Type: application/json' -d '{
  "name": "双机位圆窗混流",
  "mode": "mix",
  "sources": ["live/camera01", "live/camera02"],
  "layout": "circle",
  "width": 1920, "height": 1080, "fps": 25, "video_bitrate": 4000, "audio_bitrate": 128,
  "audio_mode": "mix",
  "pip_size": 28, "pip_pos": "topright", "gap": 12, "background": "0x101014",
  "target_ids": ["tg_xxx"],
  "extra_urls": ["rtmp://a.example.com/live/key1"],
  "auto_start": true,
  "enabled": true
}'
```

任务字段说明：

| 字段 | 说明 |
| --- | --- |
| `mode` | `direct`（单流 copy 转推）/ `mix`（多流混流后转推） |
| `sources` | 源流列表，格式 `app/stream`，如 `live/camera01` |
| `layout` | `single`/`vstack`/`hstack`/`grid`/`pip`/`circle` |
| `width`/`height`/`fps` | 混流输出规格（`direct` 模式忽略） |
| `video_bitrate`/`audio_bitrate` | 码率 kbps |
| `audio_mode` | `mix`（多路混音）/`first`（只用第一路）/`none` |
| `pip_size`/`pip_pos` | 画中画/圆窗尺寸（占宽度百分比）与位置 |
| `gap`/`background` | 宫格间距、填充底色 |
| `target_ids`/`extra_urls` | 引用已保存的推流目标 / 直接填写的临时地址 |

### 录像

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/recordings` | 列表（含时长、大小、是否录制中） |
| POST | `/api/recordings` | 开始录制 `{"stream":"live/camera01"}` |
| POST | `/api/recordings/{id}/stop` | 停止录制（停止后自动转封装） |
| POST | `/api/recordings/{id}/repair` | 重新封装：修复索引/时长，让浏览器能完整播放与拖动 |
| POST | `/api/recordings/{id}/hls` | 生成 HLS 切片（`/hls/<id>/index.m3u8`），供手机/微信内置浏览器播放 |
| GET/DELETE | `/api/recordings/{id}` | 详情/删除 |
| GET | `/media/{file}` | 播放（支持 Range）/ `?download=1` 下载 |

### 诊断

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET | `/api/diag` | 推流/播放地址、**每个对外端点的容器内端口/宿主端口/端口来源**（`endpoints[].portSource`）、在线流、录像健康、**最近 60 条访问日志**（含 Range、实际发送字节、UA、是否中断） |

访问日志同时落盘在 `/data/logs/access.log`。排查"播放只播一点""预览黑屏"时，先看这里：
如果日志显示服务器已经把整个文件发给客户端（`sent` 接近文件大小），那就是客户端/浏览器的问题；
如果 `aborted=true` 或 `sent` 很小，则是连接被中断。

### 设置

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| GET/PUT | `/api/settings` | `auto_record`、`record_segment_minutes`、`public_base`、`srs_api`、`srs_http`、`rtmp_base` |

### SRS 回调（内部）

SRS 的 `http_hooks` 会在推流上线/下线时回调 `/hooks/on_publish`、`/hooks/on_unpublish`，
用于触发自动录制与自动转推；回调失败会被控制面兜底轮询补上。

### 捷兔桌面契约

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/jetdesk/config` | 桌面推配置：`X-Access-Key` + **宿主端口回告**（`endpoints:[{name,service,protocol,containerPort,hostPort}]`，只放端口事实），幂等；GET 作健康探针 |

口令头**只留一个**：`X-Access-Key`（`X-API-Key`/`X-JetDesk-Key`/`X-Auth-Token` 已删除，无过渡；
`X-JetDesk-Agent-Token` 是协议规定的 MCP 身份头，保留）。
`/jetdesk/config` 上的 `Authorization: Bearer <configToken>` 是**另一道门**（公开常量，只防误连），
**绝不**拿来当访问密钥比对——否则公开常量会盖住用户口令。

> 本服务不提供大模型能力，因此没有 `models` 段，也没有 `/jetdesk/models` 换密钥接口；
> 需要模型能力的软件按协议 §6 实现。

## 目录与数据

| 容器路径 | 说明 |
| --- | --- |
| `/data/config.json` | 推流目标、任务、设置的持久化配置 |
| `/data/endpoints.json` | 桌面告知的宿主端口绑定（容器重建后到首次推送之间也能报对端口） |
| `/data/recordings/` | 录像 `*.mp4` 与同名 `*.json` 元数据 |
| `/data/logs/job-<id>.log` | 每个任务（编码器 + 各中继）的运行日志 |
| `/data/assets/circle_mask.png` | 自动生成的圆窗口遮罩 |
| `/usr/local/srs` | SRS 安装目录（`objs/srs`、`conf/`、`objs/nginx/html` 播放器） |

录像写入时使用分片 MP4（断电/强制停止也不丢），停止后自动转封装成 `faststart` 标准 MP4，浏览器拖动进度条无需等待。

## MCP 支持（让 AI 直接操作流媒体）

两种接入方式，工具定义同源（`control/agent.go`），行为一致：

### 方式一：通过捷兔桌面（推荐，零配置）

`jdconfig` 已声明 `agent.tools[]`（10 个工具）。捷兔桌面把这些工具以 `<服务slug>__<name>`
暴露给它托管的 MCP，本机 AI 客户端（Cursor / Claude Desktop / Cline）连桌面即可用，
不用你填任何地址。

### 方式二：直连内置 MCP 端点（不经过桌面）

控制面内置 MCP（Streamable HTTP），在 `POST /mcp` 上跑 JSON-RPC：

```jsonc
// Cursor / Claude Desktop 的 mcpServers 配置
{
  "mcpServers": {
    "jetstream": {
      "url": "http://192.168.1.10:1986/mcp",
      "headers": { "Authorization": "Bearer jetool" }   // 访问密钥
    }
  }
}
```

支持 `initialize` / `notifications/initialized` / `tools/list` / `tools/call` / `ping`，
协议版本 `2024-11-05`。`GET /mcp` 返回服务与工具数量，可用于探活。

### 工具清单

""" + tools_desc + """

### 调试

```bash
# 列工具
curl -s -X POST http://127.0.0.1:1986/mcp -H 'Authorization: Bearer jetool' \
  -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'

# 调工具
curl -s -X POST http://127.0.0.1:1986/mcp -H 'Authorization: Bearer jetool' \
  -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"streams_list","arguments":{}}}'

# 导出 agent 段（核对 jdconfig 用）
curl -s -H 'Authorization: Bearer jetool' http://127.0.0.1:1986/api/agent-manifest
```

同一套能力也以普通 REST 暴露在 `/api/agent/...`（固定路径，参数走 query/body），
供桌面按 `agent.tools[].path` 直接调用。

## 安全访问防卫（访问密钥）

服务默认**开启访问密钥**，初始值 `jetool`，覆盖范围包括控制面 API、预览反代、SRS 推流。

### 密钥从哪来、怎么改

`jetool` 只是**出厂初值**，不写死。生效密钥的优先级：

```
/data/config.json 里的 access_key（用户/桌面改过的值）  >  ACCESS_KEY 环境变量（仅初值）  >  出厂 jetool
```

用控制台或桌面改过之后，**重启容器仍是新值**；`ACCESS_KEY` 环境变量**不会**在每次启动时把用户改过的口令冲掉。

| 时机 | 行为 |
| --- | --- |
| 首次启动（无 config.json） | `jetool`（或 `ACCESS_KEY` 给的初值） |
| 控制台设置页保存 | 立即生效、持久化，本页自动换用新密钥 |
| 捷兔桌面推配置 | `POST /jetdesk/config`，body 带 `accessKey` 则**覆盖**为新值 |
| 改过之后 | 旧密钥（含 `jetool`）对所有业务入口立即失效 |

```http
POST /jetdesk/config
X-Access-Key: jetool           ← 唯一口令头；轮换那一轮这里放旧口令
Content-Type: application/json

{"self":"control","accessKey":"新密钥","instanceId":"d-xxx:jetsream"}
→ {"ok":true,"keyUpdated":true}
```

接口**幂等**：同一份内容重复推送结果一致（桌面会每 2 秒重试）。

#### 配置推送鉴权（两道门，无过渡后门）

第一道门是 `Authorization: Bearer <configToken>`（可选，**只防误连、不是密钥**，随 `.jet` 公开分发）。
第二道门是当前生效口令，**只有两个放行口**：

| # | 条件 |
| --- | --- |
| 1 | 服务本身没配口令（`access_key` 为空） |
| 2 | `X-Access-Key` == 当前生效口令 |

`JETDESK_CONFIG_STRICT=0` 是运维**排障开关**（默认关），不是兼容通道。

**已删除、不再存在**（2026-11-15 起，无过渡期）：

- 出厂弱口令 `jetool` 无条件放行；
- 报文自证（body 里带 `accessKey`/`key` 就放行）；
- `X-API-Key` / `X-JetDesk-Key` / `X-Auth-Token` 等旧口令头；
- `Authorization` 等值于口令也放行（那是公开 configToken，不是口令）。

> ⚠️ `configToken` **不是**永久放行凭据。用户改过口令后，桌面后续推送带的是**新口令**（规范要求）；
> 把公开常量当后门，等于长期开放「改配置」的权限。
>
> 换口令的那一次推送带**旧口令**、body 带新口令；之后一律用新口令。桌面收到 `401` 且文案含
> 「访问密钥」时，说明带的是旧口令，应改用当前口令重推，不要静默无限重试。

### 四种携带方式

| 场景 | 写法 |
| --- | --- |
| 脚本 / curl | `-H "X-Access-Key: jetool"` 或 `-H "Authorization: Bearer jetool"` |
| 浏览器控制台 | 首次访问弹框输入一次，存 localStorage + Cookie `jsk`，之后自动携带 |
| 播放（`<video>`/iframe/HLS 分片） | Cookie `jsk` 自动带；也可在 URL 加 `?key=` |
| 推流 | `rtmp://host:1935/live/流名?key=jetool` |

> **控制台的密钥输入框只会弹一次**（1.5.3 起）：首屏是 7 个并发请求（overview/streams/jobs/
> targets/recordings/settings/layouts），服务端会给每个请求各回一个 `401`。旧实现让每个 `401`
> 各自弹框 —— 不带密钥直接打开网页入口时要连点 7 次；中间点一次取消会让首屏整体不渲染，
> 5 秒后的自动刷新又来一轮，表现为「key 填对了却像没生效，要输入好几次」。
> 现在：同一个密钥被拒只问一次、用户刚输入过新密钥的请求静默重试、后台 5 秒轮询一律不弹框，
> 缺密钥时改为顶部横幅 + 右上角「密钥」按钮。捷兔桌面打开入口时 URL 带 `?key=<口令>`
> （`keyQuery`），首屏就有密钥，所以从来不弹。

> **口令含中文/空格/百分号也能用**（1.5.3 起）：浏览器里 `<video>`/HLS/播放器页没法加自定义头，
> 只能靠 Cookie `jsk` 带密钥，而前端写 cookie 必须 `encodeURIComponent`、cookie 值又不会被
> 服务端自动解码 —— 旧实现拿编码后的值直接跟口令比，于是「API 能进、播放一直 401」。
> 现在服务端比较口令走 `keyMatches()`：**原文**与 **URL 解码后**任一相等即放行（解码前后是同一个
> 秘密，不放宽权限）；推流 `on_publish` 的 `?key=` 用同一套比较。

> **密钥是按源（origin）分别记的**：控制台把口令存在 `localStorage` + Cookie 里，而浏览器的
> `localStorage`/Cookie 都以「协议 + 主机 + 端口」为界。所以换一个 IP（`127.0.0.1` ↔ 局域网 IP）、
> 换端口、换浏览器或隐私窗口，都要重输一次 —— 这是同源策略，不是服务端问题。
> 想免输入就从捷兔桌面进（自动带 `?key=`），或把带 `?key=口令` 的地址存成书签。

### 保护范围

| 入口 | 是否要密钥 |
| --- | --- |
| `/api/**`（除下列两个） | ✅ 要 |
| `/api/health`、`/api/discover` | ⬜ 免（`discover` 只做最小发现：服务名/版本 + `auth_required` + `endpoints_path`，不含地址与口令） |
| 预览反代 `/players/`、`*.flv`、`*.m3u8`、`*.ts` | ✅ 要 |
| SRS 推流（RTMP 1935） | ✅ 要（控制面 `on_publish` 校验 `?key=`，不匹配直接拒绝） |
| SRS 的 8080 / 1985 | ⬜ 不对外暴露（compose 里只 `expose`），外部一律经控制面反代 |

> SRS 配置不支持热重载，所以密钥不写进 `srs.conf`，而是靠"HTTP 端口只给控制面访问 + 推流走 `on_publish` 回调"实现动态生效。

### 关闭防护

设 `ACCESS_KEY=""`（空）即不校验，适合纯内网调试。

## 容器网络与推流目标地址

容器有独立的网络命名空间，**容器里的 `127.0.0.1` 是容器自己，不是宿主机**。因此：

| 想推到哪里 | 正确写法 | 错误写法 |
| --- | --- | --- |
| 宿主机上另一个 SRS / 平台（如 `srs6` 容器映射的 1935） | `rtmp://<宿主机IP>:1935/live/xxx`（如 `rtmp://192.168.0.14:1935/live/xxx`） | ❌ `rtmp://127.0.0.1:1935/live/xxx` |
| 同上，但不想写死 IP | `rtmp://host.docker.internal:1935/live/xxx`（容器需 `--add-host=host.docker.internal:host-gateway`，本项目 `make run` / compose 已带） | |
| 本容器自己的 SRS 的另一路（很少用） | `rtmp://127.0.0.1:1935/<app>/<另一个流名>` | ❌ 流名与源相同时会形成自环 |

把 `127.0.0.1` 当宿主机地址是最常见的坑：看起来"连上了"，其实是推回自己，
SRS 会因流名重复立即断开，界面上表现为**一直"重连中"**（ffmpeg 日志是 `Input/output error`）。

本项目已做防护：

- 创建/修改任务时**检测自环**（回环地址 + 端口匹配本容器 SRS + 流名与源相同）→ 直接报错并给出可用地址；
- 目标卡片上直接显示 ffmpeg 的真实报错（如"连接失败：127.0.0.1 在容器内指向容器自己…"）；
- 新增推流地址时会提示不要用 `127.0.0.1`。

## 端口 / 地址契约（宿主端口不写死）

`.jet` 包里声明的是**容器内端口**，宿主端口由捷兔桌面分配 —— 本机端口被别的程序占用时，
桌面会自动换号（例如 SRS 的 1935 → 1936）。因此包里**不写死任何宿主端口**，也不写死 `127.0.0.1`。

- `jdconfig` 的 `endpoints[]` 声明对外端点（名字 / 协议 / 容器内端口 / 主入口 / 路径）：

  ```json
  "endpoints": [
    {"name":"http","service":"control","protocol":"http","containerPort":1986,"primary":true,"path":"/"},
    {"name":"rtmp","service":"srs","protocol":"rtmp","containerPort":1935,"path":"/live/","publishPath":"/live/stream"}
  ]
  ```

- 桌面把分配到的宿主端口回告控制面（优先级从高到低）：
  1. `POST /jetdesk/config` body 带 `{"endpoints":[{"name":"rtmp","hostPort":1936}]}`（推荐，每 2 秒重推，幂等）；
  2. 环境变量 `JETDESK_PORT_1935=1936` 或 `JETDESK_ENDPOINT_RTMP_PORT=1936`；
  3. 都没有 → 回退容器内端口，并在 `/api/diag` 标 `portSource=container-port`。
- 对外地址一律用「请求方看到的 Host + 解析出的宿主端口」拼，`/api/endpoints` 与界面上的推流地址
  都会跟着宿主端口变化，不再需要手动改「对外推流地址」；
- 宿主端口绑定落盘在 `data/endpoints.json`，容器重建后到首次推送之间也能报对端口。

完整契约与真机复现步骤见 [`docs/port-contract.md`](docs/port-contract.md)。

## 常见问题

**预览是黑屏 / 看不到画面**

1. 先看「直播流」页该流的状态是否为「推流中」——没有推流自然是黑屏。
2. 看「视频」列的编码：如果是 **H.265/HEVC**，浏览器 HTTP-FLV 基本播不了（弹窗里也会提示），
   请把推流端改回 H.264，或用 VLC/PotPlayer 打开弹窗里的 FLV 地址。
3. 看弹窗里的状态行写了什么：`已连接：…` 说明流已经进来了（黑屏就是源本身没画面）；
   写着「8 秒还没收到画面」通常是流名/端口不对或密钥无效。
4. 仍看不出来时点弹窗里的「新窗口打开」，看 SRS 播放器页的具体报错（例如 404 说明流名/端口不对）。
5. 确认控制台能访问到 SRS 播放服务：设置页里的「SRS 播放服务地址」默认 `http://127.0.0.1:8080`，
   在容器内应始终可访问；若你改过它，改回默认值。

**录像"播放只能播一点点" / 拖不动进度条**

录制时为了让断电、强杀也不丢数据，写的是**分片 MP4（fragmented MP4）**：边写边可用，但索引不完整、时长未知。
浏览器打开这类文件通常只播到已写入的位置就停住——这不是录像坏了，而是还没"收尾"。本项目的处理：

- **录制中**：录像库不再提供播放器，只显示「正在录制 · 已录 N 分钟 · 大小」，避免被误判成坏文件；
- **正常停止**（推流下线 / 点停止）：自动转封装成带完整索引的 `faststart` MP4，可正常显示时长、拖动进度条；
- **异常中断**（容器被强杀、进程崩溃）：下次启动时自动扫描并重新封装（>2GB 的大文件跳过，避免占磁盘）；
- **历史文件**：录像卡片上点「修复并封装」可手动重建索引，几秒钟即可。

若某个卡片带「未收尾」徽标，说明它还没被修复，点一下「修复并封装」即可。

**推流已经停了，录像还在"录制中"**

理论上推流下线会触发 SRS 的 `on_unpublish` 回调让录制收尾；如果回调丢失（SRS 重启、网络抖动），
控制面还有一层兜底：**每 10 秒巡检一次**，发现"流已下线但还在录制"就自动停止并转封装。
早期的版本这里有个 bug——回调里同步执行了耗时操作导致 SRS hook 超时，已修复。

**播放一会儿就断（约 2~5 秒）**

控制台每 5 秒自动刷新一次数据。早期版本每次刷新都用 `innerHTML` 全量重建列表 DOM，
正在播放的 `<video>` 元素会被销毁重建 —— 表现就是"刚播几秒就断、进度回到 0"。
现已改为**内容指纹 + 播放保护**：

- 数据没变化时完全不重建 DOM；
- 有视频正在播放时，即使数据变化也跳过重绘（右上角会显示「播放中（已暂停自动刷新）」）；
- 播放/拖动后 15 秒内也不重绘；
- 设置页在输入框获得焦点时不重建，避免输入被冲掉。

回归测试：`node scripts/test-ui-refresh.js`（无需浏览器，9 项断言）。

**录像"手机/微信里播不动，电脑上正常"**

手机内置浏览器（尤其微信 X5）对上百 MB 的整段 MP4 支持很差。点录像卡片上的「手机播放」，
会生成 HLS 切片（`-c copy`，不转码）并用播放器播放，兼容性好得多；生成的切片在 `/data/hls/<id>/`，可随时删除。

**录像库是空的 / 之前的录像不见了**

录像存在容器的 `/data/recordings`。用命名卷或宿主机目录挂载时，`docker rm` + `docker run` 不会丢；
**只有删除数据卷（`docker volume rm`）或删除宿主机挂载目录才会丢**。

## 运维提示

- **文件句柄**：SRS 要求 `connections*1.128+128 <= nofile`。入口脚本会自动按实际 `nofile` 下调
  `max_connections`，但仍建议 `--ulimit nofile=65535:65535` 以支持更多连接。
- **CPU**：`direct` 模式几乎零转码开销；`mix` 模式每路任务只做一次 x264 编码（`veryfast` + `zerolatency`）。
  1280×720@25fps 双路混流约占 1~1.5 核，可按需提高 `video_bitrate` 与分辨率。
- **网络**：容器需要能出网访问第三方推流服务器（TCP 1935 或 443 for rtmps）。
- **端口占用**：若宿主机已有 SRS，请改映射端口，如 `-p 19350:1935 -p 18080:8080 -p 19850:1985 -p 19860:1986`。
- **WebRTC**：镜像默认关闭 RTC/SRT 以减小体积。需要时在 Dockerfile 中改
  `SRS_CONFIGURE_ARGS` 为 `--rtc=on --ffmpeg-fit=on --srt=on`（构建时间会明显变长），并在 `conf/srs.conf` 增加 `rtc_server` 段。
- **鉴权**：控制面默认不鉴权（内网使用）。对外暴露时请设置 `AUTH_TOKEN`，或在前面加一层反向代理做认证。

## 自测

```bash
# 在容器内跑（会自己推流、建任务、录制、校验播放，结束后清理）
docker exec srs-restream bash /tmp/smoke-test.sh
```

覆盖：服务健康 → 两路推流 → 单流 copy 转推（校验原分辨率）→ 圆窗口混流（校验输出规格）
→ 录制与 Range 播放 → 源流下线后任务不崩溃。

前端刷新逻辑（防止自动刷新打断播放/输入）有独立的无需浏览器测试：

```bash
node scripts/test-ui-refresh.js    # 或 make test-ui
```

## 与 SRS 的关系

本项目的改动全部在 **SRS 之外**：SRS 源码只做编译，`conf/srs.conf` 增加了 `http_hooks`
（推流上下线回调）、HLS 参数与秒开优化。转推、混流、录制、播放列表等逻辑都在 `control/`（Go 控制面）里，
通过 SRS 的 HTTP API 与 RTMP 接口协作，因此升级 SRS 版本不会影响业务代码。

## 源码结构

```
.
├── Dockerfile                 # 三段构建：SRS、控制面、运行镜像
├── docker-compose.yml
├── Makefile
├── docker/
│   ├── srs.conf               # SRS 运行配置（容器内使用）
│   └── entrypoint.sh          # 入口：拉起 SRS + 控制面，优雅退出
├── control/                   # Go 控制面（无第三方依赖，静态编译）
│   ├── main.go                # 启动、路由、圆窗遮罩生成
│   ├── api.go                 # REST 接口
│   ├── store.go               # 推流目标/任务/设置的持久化
│   ├── srs.go                 # SRS HTTP API 客户端
│   ├── ffmpeg.go              # 转推/混流的 ffmpeg 参数与布局算法
│   ├── jobs.go                # 任务调度：编码器 + 每目标中继 + 重连
│   ├── record.go              # 录制、收尾转封装、录像列表
│   └── web/index.html         # 单页控制台（内嵌进二进制）
├── jet/                       # 捷兔桌面 .jet 包模板（双容器编排）
│   ├── jdconfig               # 清单：type=compose，endpointPort=1986
│   ├── docker-compose.yml     # srs + control 两个服务
│   ├── srs/                   # SRS 引擎镜像（Dockerfile + srs.conf + 源码由脚本注入）
│   ├── control/               # 控制面镜像（Dockerfile + entrypoint）
│   └── help/index.md          # 包内使用说明书
├── docs/
│   └── trail-app-settings.md  # 捷兔行迹 App 推流设置项（本次改造说明）
├── scripts/
│   ├── prepare-srs-source.sh  # 把 SRS 源码快照为可构建的自包含副本
│   ├── build-jet.sh           # 组装并打包 .jet
│   ├── smoke-test.sh          # 端到端自测
│   └── test-ui-refresh.js     # 前端刷新逻辑测试
└── build/srs-src/             # SRS 源码快照（由脚本生成）
```
