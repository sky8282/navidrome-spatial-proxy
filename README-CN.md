# Navidrome Spatial Proxy

[English](./README.md) / 简体中文

面向**官方原版 Navidrome** 的零侵入旁路反代外挂（Sidecar Proxy），基于纯 Go 标准库构建（零第三方依赖、`CGO_ENABLED=0` 静态单二进制）。无需修改 Navidrome 源码、无需维护 Fork，即可为官方原版 Navidrome 补齐 **Dolby Atmos 空间音频（AC-3 JOC / AC-4 A-JOC / AC-4 IMS）后台 `mpv` 实时双耳渲染与分片按需起渲缓存**，以及 **`.m4a` 封装 MV 视频识别、元数据还原与全客户端零拷贝 `raw` 透传直出** 能力。

* 配套空间音频解码渲染引擎 `mpv-openJOC`：https://github.com/sky8282/mpv-openJOC
* 深度魔改一体版 Navidrome（含双语逐字歌词与视频封面高斯模糊方图）：https://github.com/sky8282/navidrome

---

## 核心特性一览

| 能力模块 | 解决的痛点 | 实现方式 |
| :--- | :--- | :--- |
| **零侵入跟随官方升级** | 维护定制版 Navidrome 需频繁合并上游代码；官方 `.ndp`（WASM）插件无法拦截音频流与拉起宿主机进程 | 独立旁路反代架构，99% 请求透明透传官方 `deluan/navidrome`（含 `/api/events` SSE 实时无缓冲 Flush），官方发版直接更新镜像即可 |
| **空间音频双路径分流** | 官方 WebUI 播放空间音频会落入普通 FFmpeg 转 Opus（AC-3 JOC 丢对象、AC-4 直接报错）；移动端发 `format=raw` 无法播空间音频，开全局转码又会把普通无损强转有损 | 自动识别原生空间客户端（Feishin / mpv）直出原始码流；非原生客户端（WebUI / 手机端）仅对 AC-3 JOC / AC-4 劫持决策并转交 `mpv-openJOC` 渲染为 2ch/48kHz 双耳 fMP4（`audio/mp4`），普通 FLAC/ALAC 全程零触碰 |
| **定长 `sidx` fMP4 + 分片位图稀疏缓存** | 实时转码流不支持任意拖进度条，未缓存时拖拽只能从 `00:00` 重算，断连还会导致已渲染数据作废 | 固定 `2048B` 头 + `sidx` + `1.40x` 余量定长分片（`49152` 采样 / `1.024s`，零额外分配对齐填充与 `aac` 瞬态峰值约束）；缓存键纳入路径、本地 `mtime`/大小、源编码参数及含 HRTF 内容哈希/编码器/`mpv` 版本的运行期渲染指纹；`HEAD` 探测不创建空文件且不打断其他歌曲；拖入未缓存区自动拉起 `mpv --hr-seek=yes` + `0.256s` 预热丢弃并重写 `moof` 时间轴；已缓存区微秒级直读，补洞撞到已落盘分片即停机，全曲凑齐经 `f.Sync()` 落盘封盘并走 `http.ServeContent`，驱逐时优先清理半成品再按 LRU 淘汰 |
| **`.m4a` 视频识别、还原与零拷贝直出** | 将 MV `.mp4` 改为 `.m4a` 可被官方原版扫入库，但接口上报 `isVideo: false` / `audio/mp4`，客户端只出声音没画面 | 纯 Go 轻量 MP4 `moov`/`stsd` 解析（`ffprobe` 回退）并持久化缓存；自动改写 Subsonic JSON/XML 与 Native API 的 `isVideo`/`contentType`/`suffix`/`mediaType`，元数据路径自动剥离条件缓存头并在预热期间下发 `no-cache` 避免 `304` 脏缓存；所有视频（含 AC-3 JOC / AC-4 音轨）统一零拷贝透传 `raw`（改头 `video/mp4`），绝不做音轨渲染与大文件磁盘缓存 |
| **零挂载内网取源与元数据缓存** | Docker 部署中多音乐库路径映射极易配错；单曲多段 Range 请求易反复查询上游 | 默认透传客户端认证向内网官方 Navidrome 查 `getSong` 并通过 HTTP Range 拉取 `raw` 源，内置凭据隔离的 `45s` `getSong` 内存 TTL 缓存与并发 `singleflight` 去重，统一规范化 Subsonic/Native 时间戳；可选挂载 `music_dir` 直读本地文件并在权限不足时自动回退 HTTP |
| **进程自控、可观测性与安全脱敏** | 切歌/关闭播放器易残留后台转码进程或触发瞬时 `503`；误配普通版 `mpv` 与渲染瓶颈难定位；SSE 长连接拖慢重启；日志易泄露令牌 | 切歌、断连空闲宽限（默认 `15s`）及退出时自动强杀 `mpv`/`ffmpeg` 并记录取消原因；抢占并发槽支持 `1.5s` 短退避等待（仍满载返回带 `Retry-After: 2` 的 `503`）消除切歌竞态；内置分阶段耗时日志（`getSong`/`probe`/首帧 PCM/总耗时）与增强版 `/spatial/health` 指标；启动期探测真假 `mpv-openJOC`、计算 HRTF 内容哈希并清理残余缓存；日志凭据脱敏与 `SIGTERM` 秒级优雅退出 |

---

## 入库前提（重要）

官方原版 Navidrome 依据文件扩展名决定是否入库。为了让原版正常扫描 **AC-4（A-JOC / IMS）音频** 与 **MV 视频**，只需将 `.mp4` 后缀重命名为 `.m4a` 放入音乐库目录即可：

* **AC-3 JOC / E-AC-3 JOC**：`.m4a` 直接入库
* **AC-4 A-JOC / AC-4 IMS**：将 `.mp4` 改为 `.m4a` 即可入库
* **MV 视频（H.264 / HEVC + AAC / AC-3 JOC / AC-4）**：将 `.mp4` 改为 `.m4a` 即可入库

入库后，本代理会自动探测 `.m4a` 容器内部编码与轨道类型，还原视频元数据并接管空间音频渲染。

---

## 支持的媒体格式与客户端分流矩阵

| 媒体探测分类 | 典型编码组合 | 原生客户端（Feishin / mpv） | 非原生客户端（WebUI / Amcfy / DS One / DS Cloud） |
| :--- | :--- | :--- | :--- |
| **1. 普通音频** | FLAC / ALAC / AAC / MP3 / WAV | 透明透传原版 Navidrome | 透明透传原版 Navidrome（普通无损不被强转） |
| **2. 纯空间音频** | AC-3 JOC / AC-4 A-JOC / AC-4 IMS | 强制 `raw` 原始码流直出（客户端本地渲染与 3D 可视化） | `mpv-openJOC` 实时双耳渲染为 2ch/48kHz 定长 `sidx` fMP4 + 分片原位稀疏缓存（支持按需拖拽起渲） |
| **3. 普通音轨 MV** | H.264 / HEVC + AAC | 元数据还原为视频，强制 `raw` 零拷贝直出（`Content-Type: video/mp4`） | 元数据还原为视频，强制 `raw` 零拷贝直出（`Content-Type: video/mp4`，零转码、完整 `206` 拖拽） |
| **4. 空间音轨 MV** | H.264 / HEVC + AC-3 JOC / AC-4 | 元数据还原为视频，强制 `raw` 零拷贝直出（`Content-Type: video/mp4`） | 元数据还原为视频，强制 `raw` 零拷贝直出（`Content-Type: video/mp4`，不做音轨渲染与磁盘缓存，完整 `206` 拖拽） |

---

## 系统架构与核心流程图

### 1. 整体拓扑与请求分发流程

```mermaid
flowchart TD
    CL["客户端<br/>Feishin · WebUI · Amcfy · DS One · DS Cloud"] --> RP["Navidrome Spatial Proxy (:4534)"]

    RP --> PATH{"请求路径路由"}
    PATH -- "/spatial/health" --> HLTH["返回健康状态<br/>mpv/ffmpeg · 缓存占用 · 活跃任务"]
    PATH -- "/api/events" --> SSE["透明反代 + FlushInterval=-1<br/>X-Accel-Buffering: no 保障 SSE"]
    PATH -- "/rest/getTranscodeDecision" --> DEC["决策劫持<br/>纯空间音频 -> mp4/aac 2ch 48kHz<br/>所有 MV / 视频 -> canDirectPlay: true"]
    PATH -- "/rest/stream<br/>/rest/getTranscodeStream" --> STR["流媒体分流引擎<br/>stream.go"]
    PATH -- "其他 /api/* · /rest/* · 静态资源" --> TRANSP["透明反代至官方 Navidrome"]

    TRANSP --> MOD{"ModifyResponse<br/>是否命中元数据类型接口?"}
    MOD -- "是 (JSON / XML)" --> RW["rewrite.go<br/>查 probe_cache.json 改写视频元数据<br/>未命中则后台异步 WarmAsync 探测"]
    MOD -- "否" --> OUT["原样返回客户端"]
    RW --> OUT

    SSE --> UP["官方原版 Navidrome (:4533)"]
    TRANSP --> UP
    DEC -. "透传鉴权查 getSong" .-> UP
    STR -. "透传鉴权查 getSong / 拉 raw 源" .-> UP
```

### 2. MP4 容器探测与视频元数据改写流程

```mermaid
flowchart TD
    IN["遇到 .m4a / .mp4 条目"] --> CHK{"内存 / probe_cache.json<br/>指纹 (Size + UpdatedAt + Duration) 命中?"}
    CHK -- "命中" --> HIT["< 0.1ms 直接返回探测结果"]
    CHK -- "未命中" --> CALL{"调用来源"}

    CALL -- "列表 / 详情接口" --> WARM["不阻塞列表响应<br/>投递 WarmAsync (4 并发信号量) 后台预热"]
    CALL -- "播放流 / 转码决策接口" --> SYNC["inflight 并发去重同步探测"]

    SYNC --> SRC{"配置了本地 music_dir 且文件存在?"}
    WARM --> SRC
    SRC -- "是" --> LOCAL["纯 Go ProbeFile<br/>读取 moov -> mvhd / hdlr / stsd"]
    SRC -- "否" --> REMOTE["内网 HTTP Range 拉取 moov<br/>纯 Go ProbeReader 解析"]

    LOCAL --> OK{"解析成功?"}
    REMOTE --> OK
    OK -- "失败 / 非标准封装" --> FFP["回退调用 ffprobe"]
    OK -- "成功" --> SAVE["写入内存并防抖原子落盘<br/>probe_cache.json"]
    FFP --> SAVE

    HIT --> APPLY{"结果分类应用"}
    APPLY -- "HasVideo == true" --> VIDRW["Subsonic: isVideo=true · video/mp4 · suffix=mp4<br/>Native: mediaType=video · suffix=mp4<br/>Duration==0 时补齐 mvhd 时长"]
    APPLY -- "IsSpatial == true" --> SPRW["标记 AC-3 JOC / AC-4<br/>Duration==0 时补齐 mvhd 时长"]
```

### 3. 空间音频定长 `sidx` fMP4 分片原位缓存与按需起渲流程

```mermaid
flowchart TD
    REQ["非原生客户端请求空间音频<br/>/rest/stream 或 /rest/getTranscodeStream"] --> KEY["计算隔离缓存键<br/>ID + Path + UpdatedAt/Mtime + Size + 源编码参数 + 运行期指纹(HRTF哈希/编码器/mpv版本/参数)"]
    KEY --> FULL{"稀疏缓存是否已全部分片凑齐?"}
    FULL -- "是，已封盘" --> DIRECT["OpenCompleteFile<br/>直接 http.ServeContent 零 CPU 读盘"]

    FULL -- "否，未缓存或部分缓存" --> RNG{"解析 HTTP Range"}
    RNG -- "文件尾探针 (total - start <= 256)<br/>且尾部未落盘" --> ZPAD["立即返回 206 零填充<br/>防止客户端等待 EOF 卡死"]
    RNG -- "常规 Range / 全量请求" --> READ["Entry.ReadAt 定位目标区间<br/>Header (2048B + sidx) 或分片索引 segIdx"]

    READ --> HITSEG{"目标分片位图是否已置位?"}
    HITSEG -- "已落盘" --> DISK["f.ReadAt 合并连续已缓存分片<br/>微秒级直接输出并 Flush"]

    HITSEG -- "缺口未缓存" --> PROD{"是否有相邻活跃生产者<br/>(距离 <= 6 分片)?"}
    PROD -- "有" --> WAIT["cond.Wait 复用现有 mpv 生产者"]
    PROD -- "无" --> SPAWN["启动后台 mpv-openJOC + ffmpeg 生产者"]

    SPAWN --> MODE{"起始位置"}
    MODE -- "头部未就绪 / 从头播放" --> HEAD["从 00:00 启动 -> 注入固定 2048B 头 + sidx<br/>逐片填充 free Box 对齐定长步长"]
    MODE -- "拖动到缺口 segIdx" --> SEEK["mpv --hr-seek=yes 回退 0.256s 预热<br/>skipBytesWriter 丢弃预热 PCM<br/>PatchFMP4Moof 重写 mfhd 与 tfdt 时间轴"]

    HEAD --> WRITE["WriteAt 原位写入稀疏 .m4a + 更新 .meta 位图"]
    SEEK --> WRITE
    WRITE --> STOP{"下一分片是否已存在于位图?"}
    STOP -- "是，撞到已缓存分片" --> HALT["立即停机绝不重复算<br/>全曲凑齐 Sync 封盘 · 空闲 15s 回收 · 半成品优先 LRU 驱逐"]
    STOP -- "否" --> WRITE
```

### 4. MV / 视频零拷贝 `raw` 透传直出流程

```mermaid
flowchart TD
    VREQ["探测确认 HasVideo == true 的 .m4a / .mp4 流请求<br/>(无论普通音轨还是 AC-3 JOC / AC-4 空间音轨，无论客户端类型)"] --> BYPASS["跳过 mpv 空间音频转码与磁盘缓存"]
    BYPASS --> MODE{"enable_video 是否开启?"}
    MODE -- "true (默认)" --> RAWVID["serveRawMedia 零拷贝透传<br/>本地直读或透传上游 206 Range<br/>改写 Content-Type: video/mp4<br/>Content-Disposition .m4a -> .mp4"]
    MODE -- "false" --> RAWPASS["serveRawMedia 原样透传上游 raw 流"]
```

---

## 播放控制、快进快退与进程回收机制

### 1. 切歌、暂停与关闭播放器时的 `mpv` / `ffmpeg` 进程回收

所有后台转码进程均绑定上下文取消信号并配置 `3s` `WaitDelay` 与 `--network-timeout=15` 保护，不会产生残留或僵尸进程：

* **关闭播放器 / 暂停断开连接**：客户端断开 HTTP 流后，活跃读连接计数归零并进入 `idle_cancel_grace` 空闲宽限期（默认 `15s`，避免 iOS / WebUI 分段拉流缓冲停顿期间被误杀反复冷启动）；超时无新读请求即自动终止 `mpv` 与 `ffmpeg`、记录取消原因并落盘已渲染的 `.meta` 位图。
* **切歌到另一首未缓存的空间音频**：纯 `HEAD` 探测直接返回长度且不打断其他歌曲；正式拉流时触发 `CancelOthers`——若上一首连接已断开（正处于宽限期），**0 秒立即强杀**；若旧连接尚未断开且超出单用户并发上限 `max_concurrent_per_user`，自动淘汰最早启动的转码任务，新任务在获取并发槽时最多短退避等待 `1.5s`（防止旧进程尚未退出导致的瞬时 `503`，仍超限时返回带 `Retry-After: 2` 的 `503`）。
* **切歌到普通音频、视频或已完整缓存的空间音频**：旧连接断开后在 `idle_cancel_grace`（默认 `15s`）内自动回收。
* **实时流回退模式（Windows 宿主机或带 `timeOffset` 请求）**：转码进程直接绑定当前 HTTP 请求上下文，切歌或关闭播放器瞬间立即终止。
* **容器重启 / `SIGTERM` 退出**：收到退出信号后并发关闭根上下文，立即中断 `/api/events` SSE 长连接、所有活跃流与后台 `mpv` 生产者，并落盘 `probe_cache.json` 与 `.meta` 位图，实现秒级平滑重启。

### 2. 快进 / 快退按需渲染与稀疏持久化缓存

在 Linux / Docker / macOS 环境下，空间音频默认启用定长 `sidx` fMP4 稀疏分片缓存（每片固定 `49152` 采样 ≈ `1.024s`）：

* **拉到哪从哪渲染（快进至未缓存区）**：
  * 若拖动目标在当前活跃 `mpv` 生产者前方 `≤ 6` 个分片（约 `6s`）内，直接等待并复用当前进程顺推，避免频繁重启。
  * 若跨度超过 `6` 个分片，立即杀掉旧进程并从目标位置启动 `mpv --hr-seek=yes --start=<目标时间 - 0.256s>`，通过 `skipBytesWriter` 丢弃前 `0.256s` 预热 PCM 消除起播爆音，再由 `PatchFMP4Moof` 重写 `mfhd` 序号与 `tfdt` 时间轴，从目标秒数直接输出。
* **已渲染区间永久保留（快退 / 回听 / 重启复用）**：每完成一片立即 `WriteAt` 原位写入稀疏 `.m4a` 并定期同步 `.meta` 位图；快退回已播区间或重启容器后再次访问，命中位图直接合并读取连续分片微秒级返回，完全不拉起 `mpv`。
* **撞到已缓存分片自动停机**：例如先听了 `02:00–03:00`，再拖回 `01:00` 播放，后台渲染推进到 `02:00` 检测到目标分片已在位图中置位时立即退出，绝不重复计算。
* **全曲拼齐自动封盘与分级驱逐**：零散渲染凑齐全部位图后先执行 `.m4a` `Sync` 再落盘 `.meta` 自动封盘，后续播放直接走 `http.ServeContent` 零 CPU 读盘；启动时自动清理异常退出遗留的 `.meta.tmp` / 孤立 `.meta` 并立即按 `cache_max_size` 执行淘汰（优先清理未渲染完成的半成品，再按 LRU 顺序淘汰）。

---

## 快速部署

### 方式一：Docker 一键运行（开箱即用，推荐已有官方 Navidrome）

官方多架构镜像（`linux/amd64`、`linux/arm64`）构建时已自动从 [`sky8282/mpv-openJOC`](https://github.com/sky8282/mpv-openJOC) 拉取对应架构的 `mpv`（位于 `/usr/local/bin/mpv`）并内置 `ffmpeg`，**无需手动下载或挂载 `mpv`，也无需提前手动 `mkdir` 创建目录**，直接执行以下命令即可启动：

```bash
docker run -d \
  --name navidrome-spatial-proxy \
  --restart unless-stopped \
  --network host \
  -v /opt/navidrome-spatial-proxy:/data \
  ghcr.io/sky8282/navidrome-spatial-proxy:latest
```

#### 1. `config.yaml` 自动生成位置

首次启动容器后，Docker 会自动创建宿主机目录 `/opt/navidrome-spatial-proxy`，程序会在该目录下自动释放默认配置文件 `config.yaml` 并创建缓存目录 `cache/`（后续更新镜像不会覆盖你的配置）：

* 配置文件路径：**`/opt/navidrome-spatial-proxy/config.yaml`**（内置完整中文参数说明）
* 缓存目录路径：**`/opt/navidrome-spatial-proxy/cache/`**（存放探测缓存与空间音频分片缓存）
* 可选 HRTF 目录：**`/opt/navidrome-spatial-proxy/hrtf/`**（手动创建并放入自定义 `.jochrtf` / `.sofa` 模型）

#### 2. 修改 `config.yaml` 并重启生效

打开自动生成的配置文件，按实际环境修改参数（例如将 `upstream_url` 改为你的官方 Navidrome 地址，如 `http://192.168.1.2:4533`，或调整 `spatial_mpv_args`、码率、日志级别等）：

```bash
nano /opt/navidrome-spatial-proxy/config.yaml
```

保存后**只需重启容器即可生效**（无需删除重建容器）：

```bash
docker restart navidrome-spatial-proxy
```

> **提示**：环境变量（`-e NSP_*`）优先级高于 `config.yaml`。上述命令未传任何 `-e`，所有配置均由 `/opt/navidrome-spatial-proxy/config.yaml` 统一接管。如果后续需要修改容器挂载目录、网络模式或新增 `-e` 环境变量，则不能只 `restart`，需先执行 `docker stop navidrome-spatial-proxy && docker rm navidrome-spatial-proxy`，再重新运行新的 `docker run` 命令（宿主机 `/opt/navidrome-spatial-proxy` 内的配置与缓存不会丢失）。

#### 3. 验证运行状态

检查健康检查接口（确认 `"mpvAvailable": true`、`"mpvOpenJOC": true` 且 `"upstreamUrl"` 为你配置的地址），客户端统一连接 **`http://<你的IP>:4534`**：

```bash
curl [http://127.0.0.1:4534/spatial/health](http://127.0.0.1:4534/spatial/health)
docker logs --tail 30 navidrome-spatial-proxy
```

### 方式二：Docker Compose（搭配全新官方原版 Navidrome / NAS 推荐）

1. 打开 `docker-compose.yml`，将 `navidrome` 服务中的音乐挂载路径 `/volume1/music` 改为你本机或 NAS 的真实音乐文件夹路径（仅官方 `navidrome` 需要挂载音乐目录；代理容器默认通过内网拉流，无需挂载音乐目录）：

| NAS / 系统环境 | 常见音乐共享目录路径参考 |
| :--- | :--- |
| 群晖 Synology / 绿联 / 极空间 | `/volume1/music` |
| 飞牛 fnOS | `/vol1/1000/music` |
| 威联通 QNAP | `/share/Music` |
| Unraid | `/mnt/user/music` |
| TrueNAS SCALE | `/mnt/<存储池名>/music` |
| Linux 服务器 | `/mnt/music` 或 `/data/music` |

2. 首次拉取并启动（镜像已内置对应架构的 `mpv-openJOC` 与 `ffmpeg`，无需手动准备二进制）：

```bash
docker compose up -d
```

3. 客户端（WebUI、Feishin、Amcfy、DS One、DS Cloud 等）统一连接 **`http://<你的IP>:4534`**，并访问 `/spatial/health` 验证状态。

**后续修改配置或变更音乐文件夹路径的操作流程：**

* **修改 `docker-compose.yml`（例如修改音乐文件夹路径 `/volume1/music`、映射端口或环境变量）**：注意不能只执行 `docker compose restart`（不会重新挂载目录），请按 **先停止 → 修改文件 → 重新创建并启动** 的顺序操作：
  ```bash
  # 1. 先停止并移除旧容器（不会删除 ./navidrome-data 和 ./proxy-data 里的数据）
  docker compose down

  # 2. 编辑 docker-compose.yml，修改音乐文件夹路径或其他参数
  nano docker-compose.yml

  # 3. 按新配置重新创建并后台启动容器
  docker compose up -d

  # 4. 查看启动日志确认无报错
  docker compose logs -f navidrome-spatial-proxy
  ```
  > 若更换了全新的音乐文件夹路径，启动后进入 Navidrome 网页端右上角触发一次**全量扫描（Full Scan）**，让新目录的曲库立即生效。

* **仅修改代理配置 `./proxy-data/config.yaml`（如调整 `spatial_mpv_args`、码率、HRTF 等）**：无需 `down`，编辑完直接重启代理容器即可：
  ```bash
  nano ./proxy-data/config.yaml
  docker compose restart navidrome-spatial-proxy
  ```

* **更新到最新镜像版本**：
  ```bash
  docker compose pull
  docker compose up -d
  ```

### 方式三：宿主机直接运行预编译二进制 / 源码编译（推荐轻量 Debian / macOS / Windows）

GitHub Releases 发布的 5 平台压缩包（`linux_amd64`、`linux_arm64`、`darwin_amd64`、`darwin_arm64`、`windows_amd64`）**均已自动打包对应平台架构的 [`mpv-openJOC`](https://github.com/sky8282/mpv-openJOC) 与 `config.yaml`**，程序启动时会优先调用同级目录下的 `mpv`，宿主机只需安装 `ffmpeg`（含 `ffprobe`）即可开箱运行。

**直接下载 Release 预编译包：**

```bash
mkdir -p /opt/navidrome-spatial-proxy
cd /opt/navidrome-spatial-proxy
tar -xzf navidrome-spatial-proxy_*_linux_amd64.tar.gz
nano config.yaml
./navidrome-spatial-proxy -config config.yaml
```

**或从源码自行编译（需 Go 1.24+，并自备 `ffmpeg` 与 `mpv-openJOC`）：**

```bash
CGO_ENABLED=0 go build -o navidrome-spatial-proxy .
./navidrome-spatial-proxy -config config.yaml
```

**Linux `systemd` 后台常驻示例（修改 `config.yaml` 后执行 `systemctl restart navidrome-spatial-proxy` 生效）：**

```bash
cat > /etc/systemd/system/navidrome-spatial-proxy.service << 'EOF'
[Unit]
Description=Navidrome Spatial Proxy
After=network.target

[Service]
Type=simple
WorkingDirectory=/opt/navidrome-spatial-proxy
ExecStart=/opt/navidrome-spatial-proxy/navidrome-spatial-proxy -config /opt/navidrome-spatial-proxy/config.yaml
Restart=always
RestartSec=3

[Install]
WantedBy=multi-user.target
EOF

systemctl daemon-reload
systemctl enable --now navidrome-spatial-proxy
```

---

## 配置说明

配置加载优先级从低到高为：**内置默认值 < `config.yaml` < `NSP_*` 环境变量 < 命令行参数**。当目标 `config.yaml` 不存在时，程序会自动释放一份带完整中文说明的默认配置文件到该路径。

| `config.yaml` 键名 | 环境变量 | 命令行参数 | 默认值 | 说明 |
| :--- | :--- | :--- | :--- | :--- |
| — | `NSP_CONFIG` | `-config` | `config.yaml`（容器默认 `/data/config.yaml`） | 配置文件路径；不存在时首次启动自动生成默认模板 |
| `listen_addr` | `NSP_LISTEN_ADDR` | `-listen` | `:4534` | 代理监听地址 |
| `upstream_url` | `NSP_UPSTREAM_URL` | `-upstream` | `http://127.0.0.1:4533` | 上游官方 Navidrome 地址 |
| `music_dir` | `NSP_MUSIC_DIR` | `-music-dir` | `""` | 可选本地音乐库根目录；留空走内网 HTTP 拉流，填写真实目录可直接本地读取 |
| `cache_dir` | `NSP_CACHE_DIR` | `-cache-dir` | `./cache` | 缓存根目录（相对路径自动以 `config.yaml` 所在目录为基准，包含 `probe_cache.json` 与 `spatial/`） |
| `cache_max_size` | `NSP_CACHE_MAX_SIZE` | `-cache-size` | `2GB` | 空间音频分片缓存上限（优先清理半成品，再按 LRU 自动驱逐） |
| `mpv_path` | `NSP_MPV_PATH` | `-mpv` | `mpv` | `mpv-openJOC` 可执行文件路径（指定路径不存在时自动回退搜索系统 `PATH`） |
| `ffmpeg_path` | `NSP_FFMPEG_PATH` | `-ffmpeg` | `ffmpeg` | `ffmpeg` 可执行文件路径（自动优选 `aac_at` > `libfdk_aac` > `aac`，路径不存在时回退 `PATH`） |
| `ffprobe_path` | `NSP_FFPROBE_PATH` | `-ffprobe` | `""` | `ffprobe` 路径；留空或不存在时按 `ffmpeg_path` 与系统 `PATH` 自动推导 |
| `spatial_output` | `NSP_SPATIAL_OUTPUT` | `-spatial-output` | `binaural` | 空间输出模式（`binaural` / `speakers`） |
| `spatial_engine` | `NSP_SPATIAL_ENGINE` | `-spatial-engine` | `openjoc` | 解码渲染引擎（`openjoc` / `auto` / `legacy`） |
| `spatial_mode` | `NSP_SPATIAL_MODE` | `-spatial-mode` | `mid` | 渲染模式（如 `mid` / `near` / `far`） |
| `spatial_hrtf` | `NSP_SPATIAL_HRTF` | `-spatial-hrtf` | `""` | 自定义 `.jochrtf` / `.sofa` 路径（支持相对 `config.yaml` 所在目录、`hrtf/` 子目录及 `mpv` 目录自动查找；启动时自动计算内容 SHA-256 哈希纳入缓存键） |
| `spatial_dialogue_enhancement` | `NSP_SPATIAL_DIALOGUE_ENHANCEMENT` | `-spatial-dialogue` | `0` | AC-4 对白增强级别（`0` 为关闭） |
| `spatial_mpv_args` | `NSP_SPATIAL_MPV_ARGS` | `-spatial-mpv-args` | 见 `config.yaml` | 逗号分隔的附加 `mpv` 参数，按 AC-3 JOC / AC-4 自动过滤 `--ad-joc-*` 与 `--ad-ac4-*` 前缀，并与编码器/`mpv` 版本/源编码一并计入运行期渲染指纹 |
| `spatial_bitrate` | `NSP_SPATIAL_BITRATE` | `-spatial-bitrate` | `256` | 空间音频转码 AAC 目标码率（kbps，范围 `64`–`512`） |
| `max_concurrent` | `NSP_MAX_CONCURRENT` | `-max-concurrent` | `2` | 全局最大并发转码任务数（`0` 不限制；满载时短退避等待 `1.5s`，仍不足返回 `503` + `Retry-After: 2`） |
| `max_concurrent_per_user` | `NSP_MAX_CONCURRENT_PER_USER` | `-max-concurrent-per-user` | `2` | 单用户最大并发转码任务数（`0` 不限制） |
| `idle_cancel_grace` | `NSP_IDLE_CANCEL_GRACE` | `-idle-grace` | `15s` | 无活跃读连接后后台 `mpv` 生产者空闲宽限时间 |
| `enable_video` | `NSP_ENABLE_VIDEO` | `-enable-video` | `true` | 开启 `.m4a` 视频探测、元数据改写与 `video/mp4` 响应头修正（所有视频均直接透传 `raw`，不做空间音轨渲染与磁盘缓存） |
| `native_clients` | `NSP_NATIVE_CLIENTS` | `-native-clients` | `feishin,mpv` | 原生空间音频客户端关键词（匹配 `c` 参数或 `User-Agent`，命中则直出 `raw`） |
| `log_level` | `NSP_LOG_LEVEL` | `-log-level` | `info` | 日志级别（`debug` / `info` / `warn` / `error`） |

---

## 健康检查接口

访问 `GET /spatial/health` 可实时查看代理状态与缓存占用：

```json
{
  "status": "ok",
  "uptimeSec": 3600,
  "upstreamUrl": "http://navidrome:4533",
  "mpvAvailable": true,
  "mpvOpenJOC": true,
  "mpvVersion": "mpv v0.40.0",
  "mpvPath": "/usr/local/bin/mpv",
  "ffmpegPath": "/usr/bin/ffmpeg",
  "aacEncoder": "aac",
  "hrtfHash": "9f8e7d6c5b4a3210",
  "spatialOutput": "binaural",
  "spatialEngine": "openjoc",
  "spatialMode": "mid",
  "spatialBitRate": 256,
  "profileKey": "fmp4m4a.256.binaural.openjoc.mid.0.builtin.fp.1a2b3c4d5e6f7a8b",
  "enableVideo": true,
  "probeCacheCount": 128,
  "activeTranscodes": 1,
  "runtime": {
    "numCpu": 4,
    "goroutines": 18,
    "heapAllocBytes": 6291456,
    "sysBytes": 25165824
  },
  "spatialCache": {
    "files": 12,
    "bytes": 94371840,
    "active": 1,
    "hits": 42,
    "misses": 8,
    "hitRate": 0.84,
    "avgTtfbMs": 145,
    "lastCancelReason": "idle_timeout",
    "producers": [
      {
        "key": "a1b2c3d4e5f60718",
        "user": "admin",
        "curSeg": 32,
        "doneCount": 32,
        "segCount": 210,
        "readers": 1,
        "runningSec": 9
      }
    ]
  }
}
```

---

## 项目文件结构

| 文件 | 职责说明 |
| :--- | :--- |
| `main.go` | 程序入口、日志初始化、模块装配、`BaseContext` 绑定与秒级快速优雅退出 |
| `config.go` | 纯 Go YAML 解析、`config.yaml` / 环境变量 / CLI 参数加载与运行期空间渲染指纹计算 |
| `upstream.go` | 上游官方 Navidrome 认证透传（区分 Basic 与 Bearer JWT）、`45s` `getSong` 凭据隔离 TTL 缓存与 `singleflight` 并发合并、时间戳统一规范化、本地可读性校验、内网 `raw` URL 构造与 HTTP Range 读取器 |
| `probe_mp4.go` | 纯 Go 轻量 MP4 Box（`moov`/`mvhd`/`hdlr`/`stsd`）边界安全解析与 `ffprobe` 回退 |
| `probe_cache.go` | 探测结果内存 + JSON 原子落盘缓存、并发去重与列表后台异步预热 |
| `fmp4.go` | `1.40x` 定长步长 `sidx` fMP4 布局计算、`moov` 时长修补、`moof`（`mfhd`/`tfdt`）重写与零额外分配 `free`/`mdat` 对齐填充 |
| `mpv.go` | `mpv-openJOC` 能力/版本与 HRTF 内容哈希启动计算、支持短退避等待的并发限流器、复用 32KB 缓冲池的 `mpv` + `ffmpeg` 管线、`--hr-seek=yes` + `0.256s` 预热丢弃、分阶段耗时埋点与日志凭据脱敏 |
| `spatial_cache.go` | 稀疏 `.m4a` + `.meta` 分片位图原位缓存、封盘 `Sync`、半成品优先 LRU 驱逐、撞缓存即停调度、取消原因追踪、命中率/TTFB/活跃进度统计与退出强杀落盘 |
| `rewrite.go` | Subsonic JSON/XML 与 Native API 视频元数据改写、预热期防 `304` 脏缓存处理与 `/rest/getTranscodeDecision` 决策劫持 |
| `stream.go` | `/rest/stream` 与 `/rest/getTranscodeStream` 路由、`HEAD` 提前零开销响应、完整文件与运行期缓存键拼装、全视频零拷贝 `raw` 透传、空间音频分片 `206` Range（含 `Retry-After` 与分阶段埋点）及实时回退分发 |
| `server.go` | 透明反向代理（`/api/events` SSE 实时 Flush、元数据路径剥离条件请求头）、统一退出上下文管理与增强版 `/spatial/health` 观测接口 |
| `config.yaml` | 默认配置文件（通过 `go:embed` 内嵌，首次启动自动释放至配置目录） |
| `Dockerfile` / `docker-compose.yml` | 多阶段跨架构构建镜像（自动拉取 `mpv-openJOC`、统一 `/data` 挂载）与官方 Navidrome 编排模板 |

---

## 相关项目

* 空间音频解码渲染引擎 `mpv-openJOC`：https://github.com/sky8282/mpv-openJOC
* 魔改版 Navidrome（内置双语逐字歌词、视频封面高斯模糊方图填充等更多定制功能）：https://github.com/sky8282/navidrome