# Podsync 维护参考

按任务读取相关章节。日常开发规则见根目录 [AGENTS.md](../AGENTS.md)。

## 项目概览

Podsync 是一个 Go 服务，用来把 YouTube、Vimeo、SoundCloud、Twitch 和 Bilibili 的频道、用户、播放列表或空间内容转换成 podcast feed。它会发现节目、下载音视频文件，并生成可被 podcast 客户端订阅的 RSS。

## 本 Fork 的维护边界

本仓库以 upstream `mxpv/podsync` 的 `main` 分支为基底，目标是尽量保持 upstream 新能力，同时维护 Bilibili 转 podcast 的能力。`yangtfu/podsync` 是 Bilibili 能力的重要参考，但当前实现已经重新落在新版 Podsync 的 builder、model、update、ytdl 等结构上。

本 fork 的主要差异：

- 新增 Bilibili provider。
- 支持 Bilibili 用户空间：`https://space.bilibili.com/<mid>`。
- 支持 Bilibili 空间列表：`/lists/<id>?type=season` 和 `/lists/<id>?type=series`。
- 支持可选包含“充电专属”视频：`bilibili.include_upower_exclusive = true`。
- 支持 `bilibili.cookies_file`，用于 Bilibili API 请求和 `yt-dlp` 下载。
- Bilibili 下载时会自动追加常见 headers：`Referer`、`Origin`、`Accept-Language`。
- Bilibili cookies 会在下载前复制到临时目录，再传给 `yt-dlp`，避免源 cookies 文件被回写污染。
- Bilibili 不要求官方 API token，并且会跳过旧配置里的空 `bilibili` token。
- 新增 `filename_template`，用于控制下载文件名和 RSS enclosure 路径。
- 新增 `--migrate-filenames` 和 `--migrate-filenames-dry-run`，用于一次性迁移已下载文件名。
- GitHub Actions 已切到 `kyangc/podsync`：`main` 发布 `ghcr.io/kyangc/podsync:nightly`，`v*` tag 发布正式镜像和 release。
- Docker 镜像在 `/opt/podsync/yt-dlp-plugins/` 携带固定版本的 BgUtils PO Token provider 插件，但默认不激活；部署必须通过 `PYTHONPATH` 显式启用，并提供匹配版本的 provider sidecar。

Go module 路径仍保留 `github.com/mxpv/podsync`，这是为了降低与 upstream 的差异。不要为了“看起来更像 fork”随意改 module path。

## 关键目录

### 主程序：`cmd/podsync/`

- `main.go`：CLI 参数、信号处理、服务编排。
- `config.go`：TOML 配置加载、默认值和校验。

### 核心包：`pkg/`

- `builder/`：各平台 feed discovery，包括 YouTube、Vimeo、SoundCloud、Twitch、Bilibili。
- `feed/`：RSS/podcast feed 生成、OPML、hooks、API key 轮换、feed 配置结构。
- `db/`：基于 BadgerDB 的元数据和状态存储。
- `fs/`：存储抽象，支持本地文件系统和 S3 兼容存储。
- `model/`：核心数据结构和领域模型。
- `ytdl/`：`youtube-dl` / `yt-dlp` 下载封装。

### 服务：`services/`

- `update/`：feed 更新编排、调度、节目过滤。
- `web/`：HTTP 服务，提供 RSS、媒体文件、健康检查等。
- `migrate/`：文件名迁移工具，用于把已有文件迁移到新的 `filename_template`。

## 节目生命周期

### 发现阶段

- feed 更新时通过平台 API 发现节目。
- `services/update/updater.go` 中的 `updateFeed()` 会调用对应 builder。
- 新节目写入 BadgerDB，初始状态为 `EpisodeNew`。
- URL 解析和平台识别主要在 `pkg/builder/url.go`。

### 下载阶段

- `fetchEpisodes()` 会处理 `EpisodeNew` 和 `EpisodeError` 状态的节目。
- 过滤逻辑在 `services/update/matcher.go`，支持标题、描述、时长、发布时间过滤。
- 每次更新最多排队 `page_size` 期节目，默认 50。
- 下载先写入临时目录，成功后再复制到目标存储，避免留下不完整文件。
- 成功后状态变成 `EpisodeDownloaded`，并记录文件大小。
- 失败后状态变成 `EpisodeError`，下一轮更新会重试。
- 服务 context 取消时退出整批下载，不把取消或尚未开始的节目记为下载失败，不启动对应失败 hook，也不改写这些节目的状态；已返回的临时文件会关闭并清理。单次下载命令达到自己的 `timeout`、而服务 context 仍有效时，继续按普通下载失败记录并处理下一期。

### 清理阶段

- `cleanup()` 在成功更新后运行。
- 只有配置了 `clean.keep_last` 时才会清理。
- 清理按 PubDate 倒序保留最近 N 期。
- 被清理的节目状态变成 `EpisodeCleaned`，标题和描述会被清空。
- 文件会从存储中删除，但数据库记录会保留。

### 数据库记录删除

节目只有同时满足以下条件才会从数据库删除：

1. 平台 API 已经不再返回它。
2. 它仍是 `EpisodeNew`，从未下载过。

`EpisodeDownloaded` 和 `EpisodeCleaned` 不会被自动物理删除。当前没有内置旧记录压缩或裁剪机制。

## BadgerDB 行为

- Feed 身份以 Badger key 中的配置 ID 为准；写入时保存该 ID，读取时兼容旧记录中缺失或不一致的 ID，无需文件迁移。
- 远端事件在记录时将脱敏后的事件、序号和 run 计数持久化到 Badger；确认上报成功后才移除待发送内容。
- 最终事件上传警告可能由下一次自然 Flush 恢复；应对账原批次、警告后的持久保留与成功移除边界，不能只用连续序号或其他批次成功判断。见 [11 月 14 日复核](incidents/2026-11-14-recovered-remote-event-upload.md)。
- 事件 EOF 也可能发生在轮次结束的空 events 最终摘要；先核对原轮与摘要，不能错配到下一轮。两次最终警告的原批次确认和空摘要恢复见 [11 月 17 日复核](incidents/2026-11-17-recovered-event-eof-and-download-alerts.md)。
- 终态下载失败可在下一自然轮恢复，历史错误仍保留；事件批次确认和墓碑失败窗内真实变更须分别对账。跨部署日志、原序号确认及双侧交付见 [11 月 18 日复核](incidents/2026-11-18-recovered-download-event-and-tombstone-alerts.md)。
- metadata EOF 应结合串行调用、本地原 feed 事务和远端字段核对；事件持久确认不能充当 metadata ACK。原调用内部重试的推断与首次响应未知边界见 [11 月 19 日复核](incidents/2026-11-19-recovered-updater-rate-limit-and-metadata-eof.md)。
- 配置 EOF 若发生在 request_written 后，须匹配原串行调用、原窗口持久事件与接受缓存；原调用恢复不能消除首次响应未知。格式选择与媒体耗时的独立边界见 [11 月 21 日复核](incidents/2026-11-21-youtube-format-media-deadline-and-config-eof.md)。
- 多次事件上传最终失败和墓碑轮询失败应分别核对原批次、cursor 与失败窗内真实变更；空 applied 次数不代表删除数。四次上传失败的持久保留、五次墓碑失败与三十八条真实变更对账见 [11 月 15 日复核](incidents/2026-11-15-recovered-sync-and-download-alerts.md)。
- `episode_upload_finished` 按 publisher 成功调用计数；hardlink 模式在节目上报失败后重试时，同 inode 重验也会再记一次。区分发布调用、独立下载和实际媒体交付，并按原样本核对补报；见 [10 月 31 日复核](incidents/2026-10-31-recovered-download-and-control-timeouts.md)。
- 调用诊断在 `database.dir/diagnostics`，异常与每 operation 每小时的成功基线分开、有界保存，覆盖 HTTP body/Decode/Close 及 Bilibili 阶段。读取时核对时间、并发歧义和丢弃计数，不能把阶段当唯一根因；容量、保留期及宿主恢复器入口见 [诊断记录](incidents/2026-10-31-bounded-diagnostics.md)。
- YouTube API discovery 尚无上述分阶段 HTTP 诊断；feed 成功也不能替代远端 metadata 上报验收。已恢复超时、metadata 最终警告及事件批次读回的区分见 [11 月 3 日复核](incidents/2026-11-03-recovered-discovery-and-remote-eof.md)。

- 使用版本化 keyspace：`podsync/v1/`。
- feed key 前缀：`feed/{feedID}`。
- episode key 前缀：`episode/{feedID}/{episodeID}`。
- 数据使用 JSON 序列化。
- `keep_last` 只删除媒体文件，不删除数据库记录。
- 长期运行且 feed 很多时，数据库可能持续增长。

常见配置：

```toml
[database]
dir = "/path/to/db"

[database.badger]
truncate = true
file_io = true
```

## 配置速查

### Feed 配置

```toml
[feeds.my_feed]
url = "https://youtube.com/..."        # 必填：平台 URL
page_size = 50                         # 每轮查询节目数量，默认 50
update_period = "6h"                   # 更新频率，默认 6h
cron_schedule = "0 */6 * * *"          # cron 表达式，会覆盖 update_period
quality = "high"                       # "high" 或 "low"
format = "video"                       # "audio"、"video" 或 "custom"
max_height = 720                       # 视频最大高度
playlist_sort = "desc"                 # 播放列表排序："asc" 或 "desc"
filename_template = "{{id}}"           # 支持 {{id}}、{{title}}、{{pub_date}}、{{feed_id}}
opml = true                            # 是否加入 OPML 导出
private_feed = false                   # 是否阻止 podcast 聚合器索引
youtube_dl_args = ["--arg1", "val"]    # 额外传给 youtube-dl/yt-dlp 的参数
```

### 自定义下载格式

```toml
[feeds.my_feed.custom_format]
youtube_dl_format = "bestvideo+bestaudio"
extension = "mkv"
# enclosure MIME 类型按扩展名映射：m4a、m4v、mp4、mp3、mov、pdf、epub，
# 以及 opus、ogg（统一发布为 audio/ogg）
```

### 清理

```toml
[feeds.my_feed.clean]
keep_last = 10
```

### 过滤

过滤项之间是 AND 逻辑，节目必须满足所有配置项才会下载。

```toml
[feeds.my_feed.filters]
title = "(?i)(tutorial|guide)"
not_title = "(?i)(shorts|preview)"
description = "(?i)interview"
not_description = "(?i)sponsor only"
min_duration = 60
max_duration = 3600
min_age = 1
max_age = 365
```

### 自定义 feed 元数据

```toml
[feeds.my_feed.custom]
title = "Custom Title"
description = "Custom description"
author = "Author Name"
link = "https://example.com"
cover_art = "https://example.com/image.jpg"
cover_art_quality = "high"
category = "Technology"
subcategories = ["Software How-To"]
explicit = false
lang = "en"
ownerName = "Owner"
ownerEmail = "owner@example.com"
```

### Bilibili 配置

```toml
[feeds.bilibili_user]
url = "https://space.bilibili.com/291222529"

[feeds.bilibili_upower]
url = "https://space.bilibili.com/10835521"
bilibili = { include_upower_exclusive = true, cookies_file = "/app/config/bilibili-cookies.txt" }

[feeds.bilibili_season]
url = "https://space.bilibili.com/7380321/lists/678635?type=season"

[feeds.bilibili_series]
url = "https://space.bilibili.com/7458285/lists/1067956?type=series"
```

注意：

- `include_upower_exclusive = true` 只表示尝试包含“充电专属”视频；能否拉取和下载取决于 cookies 对应账号是否有权限。
- `cookies_file` 必须是 Netscape cookies.txt 格式。
- `bilibili.cookies_file` 会比单纯 `youtube_dl_args = ["--cookies", "..."]` 更完整，因为它同时用于 API 拉取和下载。

### Hooks

```toml
[[feeds.my_feed.post_episode_download]]
command = ["notify-send", "Downloaded: ${EPISODE_TITLE}"]
timeout = 60

[[feeds.my_feed.on_episode_download_error]]
command = ["logger", "Failed: ${ERROR_MESSAGE}"]
timeout = 60
```

可用环境变量：

- 下载成功 hook：`EPISODE_FILE`、`FEED_NAME`、`EPISODE_TITLE`。
- 下载失败 hook：`FEED_NAME`、`EPISODE_TITLE`、`ERROR_MESSAGE`。

### Server

```toml
[server]
port = 8080
hostname = "https://example.com"
bind_address = "*"
path = "feeds"
web_ui = false
tls = false
certificate_path = "/path/to/cert.pem"
key_file_path = "/path/to/key.pem"
debug_endpoints = false
no_index = false
no_listing = false
```

### Storage

```toml
[storage]
type = "local"

[storage.local]
data_dir = "/path/to/data"

[storage.s3]
endpoint_url = "https://s3.amazonaws.com"
region = "us-east-1"
bucket = "my-bucket"
prefix = "podsync"
```

### API Tokens

```toml
[tokens]
youtube = "API_KEY"
youtube = ["KEY1", "KEY2", "KEY3"]
vimeo = "TOKEN"
soundcloud = "KEY"
twitch = "CLIENT_ID:CLIENT_SECRET"
```

对应环境变量：

- `PODSYNC_YOUTUBE_API_KEY`
- `PODSYNC_VIMEO_API_KEY`
- `PODSYNC_SOUNDCLOUD_API_KEY`
- `PODSYNC_TWITCH_API_KEY`

多个 key 用空格分隔。

### Downloader

```toml
[downloader]
self_update = false
timeout = 15
custom_binary = "/path/to/yt-dlp"
```

`self_update` 启动时先同步更新，之后在每次更新结束 24 小时后再次更新。后台循环沿用服务 context；退出信号取消 context 时停止等待，并取消正在执行的更新命令。配置 `custom_binary` 时仍关闭自更新。

GitHub release API 限流时更新检查会失败并保留现有程序；当前下载可用不能证明更新检查已恢复。可在原 producer 使用实际程序的只读版本查询核对配额和最新 stable，不绕过下载器串行锁替换程序；见 [11 月 19 日更新限流复核](incidents/2026-11-19-recovered-updater-rate-limit-and-metadata-eof.md)。

YouTube bot 登录拒绝、已进入媒体后的进程 deadline 和媒体 403 应分别关联原输出、阶段及重试；自然交付成功不代表匿名提取限制已解除。无 YouTube Cookie、当前多 client 仍拒绝及原三份媒体交付的证据边界见 [11 月 20 日下载复核](incidents/2026-11-20-youtube-bot-rejections-and-media-timeout.md)。

比较 yt-dlp 选择器时须重建其缓存的 `format_selector`，只改 `params['format']` 不足以切换选择器。当前会员限定提示、原 bot 拒绝与原格式不可用要分别取证，见 [11 月 22 日复核](incidents/2026-11-22-probe-write-budget-and-download-review.md)。

下载、playlist metadata 和自更新继续共用一个串行执行入口。等锁期间可响应调用方 context 取消；下载在拿到锁后才创建临时目录及 cookies 副本。配置的 `timeout` 仍从命令执行时开始计时，排队时限由调用方 context 决定。

Linux/macOS 为命令创建独立进程组，取消时终止该组，并在每次命令返回后清理遗留进程。子进程继承输出管道时最多额外等待 2 秒，避免父进程退出后一直等 EOF。Windows 在取消时通过 `taskkill /T /F` 清理仍存活父进程的进程树，失败则回退到终止父进程；同样限制管道等待。Windows 父进程提前退出后的孤儿进程，以及主动脱离 Unix 进程组的子进程，无法保证被该机制清理。

下载进程被取消或达到 `timeout` 时，返回错误保留 `context.Canceled` / `context.DeadlineExceeded` 原因，并在错误详情中写明终止原因；无输出的进程失败也会保留执行错误。管理器不再将这些已终止的尝试按旧传输文本重新执行。yt-dlp 自身报告的 TLS 或终态媒体读取超时仍沿用既有瞬态重试分类、次数和退避。

playlist metadata 将完整 stdout 作为 JSON 解码，stderr 单独读取为有容量上限的诊断文本。损坏、空输出、null 或非对象 JSON 返回明确错误；合法 JSON 不会因 stderr 诊断文字而失效。执行失败保留原始错误链和诊断，取消及进程时限原因优先于先前的 HTTP 429 输出；真实 429 仍沿用原限流行为。

### 全局清理

```toml
[cleanup]
keep_last = 50
```

### 日志

```toml
[log]
filename = "/path/to/podsync.log"
max_size = 100
max_backups = 3
max_age = 28
compress = true
debug = false
```

每次节目下载最终结束时记录一条 `episode download summary`，成功为 info、失败为 warn。`download_status` 只表示下载和本地转码结果；存储、上传及远端发布是否成功仍应按后续事件验收。

摘要包含 feed/episode 的本地关联标识、`attempts`、含排队和退避等待的总耗时 `elapsed_ms`、最后一次下载进程耗时 `attempt_elapsed_ms`、该次等锁耗时 `queue_wait_ms` 和最后观察到的阶段 `last_stage`。阶段可为 `queued`、`extract`、`media`、`postprocess`、`complete`、`open_output` 或 `unknown`；排队时取消的进程耗时为 0。阶段是诊断线索，不能单独用于判定网络根因。临时失败的重试日志也带关联标识和该次尝试的摘要。

下载诊断输出持续读取，在占用保留容量前过滤 `[download] 数字%` 的百分比进度行，保留下载错误、目标路径和其他非百分比文本。过滤支持分块输出及 CR/LF/CRLF；进度仍参与阶段和重试信号观察。其余诊断最多保留 128 KiB，超过上限时保留约四分之一开头和四分之三末尾、标明中间省略，并丢弃截断处的不完整行。单行解析最多保留 8 KiB，避免超长无换行输出扩大缓冲区。`output_bytes` 记录此次原始 stdout/stderr 字节数（包括被过滤的进度和内部元数据标记），`output_truncated` 表示剩余诊断文本超过保留容量；因此原始字节数很大时也可能为 false。格式摘要、HTTP 429 和 YouTube 瞬态重试信号在读取时独立提取，不受文本截断影响。discovery 使用的 playlist JSON 仍完整读取。

失败摘要额外记录 `failure_reason`：`context_canceled`、`deadline_exceeded` 或 `downloader_error`。若在重试退避期间取消，最终摘要保留最后一次下载的阶段、格式元数据和进程耗时，同时标明取消原因。普通下载失败的最终错误事件仍只记录一次；服务取消退出时不记录节目下载失败事件。

支持 [分阶段 `--print`](https://github.com/yt-dlp/yt-dlp#verbosity-and-simulation-options) 的 yt-dlp 通过 `before_dl` / `after_move` 输出只含 `format_id`、`acodec`、`protocol` 的 JSON，日志对应字段为 `format_id`、`audio_codec`、`protocol`。这些字段只接受最多 64 个白名单字符；缺失字段使用 JSON null 并省略对应日志字段，`metadata_available` 表示至少一个格式字段可用。`configured_player_client` 来自显式 per-feed extractor 参数，仅表示配置值，不证明请求实际使用了该 client。摘要不包含资源 URL、请求头、Cookie、PO Token 或完整提取 JSON。

启动及下载器自更新后会用最多 5 秒的 `--help` 检测 `--print [WHEN:]TEMPLATE` 支持；不支持或检测失败时沿用原下载参数，仍记录结果、次数及耗时，格式元数据不可用。元数据标记行会从下载错误文本中移除；摘要不会参与重试分类，也不改变格式选择、重试预算或源 Bilibili Cookie 的临时复制行为。

远端 `episode_download_failed` 的 `error_detail` 在完整脱敏后去掉下载百分比进度行，超过 2048 字符时保留约三分之一开头和三分之二末尾，并标明中间省略。这样可同时保留播放器传输告警和终态错误；其他事件仍沿用原截断规则。

## 平台行为

### YouTube：`pkg/builder/youtube.go`

- 支持频道、用户、handle、播放列表。
- 自动跳过 live streams 和 Premiered videos。
- API 成本大致为：Channel/User 5 units、Handle 105 units、Playlist 3 units/request。
- 缩略图优先级：maxres > high > medium > default。
- 大小估算基于时长和质量，不是实际文件大小。
- 支持 `playlist_sort`。

### Vimeo：`pkg/builder/vimeo.go`

- 支持 channels、groups、users。
- API 分页，每页 50 条。
- 大小估算基于时长和分辨率。

### SoundCloud：`pkg/builder/soundcloud.go`

- 只支持 playlists，也就是 `/sets/` URL。
- 不支持单曲、用户主页、likes playlists。
- 不需要 API key。
- 大小根据时长粗略估算。

### Twitch：`pkg/builder/twitch.go`

- 支持用户频道的视频归档。
- 不支持 clips、highlights 和直播中内容。
- token 格式必须是 `CLIENT_ID:CLIENT_SECRET`。
- 每次请求最多 100 个视频。

### Bilibili：`pkg/builder/bilibili.go`

- 支持用户空间、season 列表、series 列表。
- Bilibili API client 会设置 `Origin`、`Referer`、`Accept-Language` 等请求头。
- 可通过 cookies 获取登录态、充电专属或受限视频信息。
- 下载阶段在 `pkg/ytdl/ytdl.go` 中追加 Bilibili headers 和临时 cookies 副本。
- 如果没有 cookies，公开视频仍应能正常发现和下载；受限视频可能失败。

## Web Server Endpoints

- `/{path}/{feed_id}.xml`：RSS/podcast feed。
- `/{path}/{feed_id}/{episode_name}`：节目文件下载。
- `/{path}/podsync.opml`：OPML 导出，包含 `opml = true` 的 feed。
- `/{path}/index.html`：Web UI，仅在启用且使用本地存储时可用。
- `/health`：健康检查；数据库错误、尚无任何 feed 成功更新、或超过 `server.health_max_feed_age` 没有任何 feed 成功更新时返回 503。过去 24 小时内仍有处于下载错误状态的节目时，默认返回 200（`status="degraded"` 并保留 `failed_episodes` 计数）；仅当配置了 `server.health_max_failed_episodes > 0` 且失败数量达到该阈值时才返回 503。成功更新以下载处理和 XML/OPML 发布均完成后的持久化时间为准；discovery 的 `updated_at` 不代表发布成功。旧记录没有成功时间时，需等待一次完整更新才恢复健康。一次下载失败后已恢复的节目不再计入错误；更早发布的失败节目和远端发布错误仍须结合事件与内容交付检查。
- `/debug/vars`：运行指标；仅当 `debug_endpoints = true` 时启用。
- `/robots.txt`：仅当 `no_index = true` 时提供。

## 存储行为

### Local Storage

- 文件保存到 `{data_dir}/{feed_id}/{episode_name}`。
- Web UI 从 `./html/index.html` 提供。

### S3 Storage

- 文件 key 为 `{prefix}/{feed_id}/{episode_name}`。
- Podsync 不能直接代理提供 S3 文件，内容需要外部托管。
- 文件名迁移只支持 dry-run。
- Web UI 不可用。

### 文件名生成

- 支持 token：`{{id}}`、`{{title}}`、`{{pub_date}}`、`{{feed_id}}`。
- 默认模板是 `{{id}}`。
- 会清理非法字符并规整空白。
- `--migrate-filenames` 会把现有文件改名为当前模板对应的文件名。

## 错误处理

- YouTube 429：停止当前批次，下一轮重试。
- 下载失败：节目状态设为 `EpisodeError`，下一轮重试。
- API 失败：记录日志，调度器继续处理其他 feed。
- 下载超时：由 `downloader.timeout` 控制，默认 15 分钟。
- 可以用 `on_episode_download_error` hook 做失败通知。

## 已知限制

### 数据库

- 没有自动压缩或垃圾回收机制。
- 清理过的节目仍保留数据库记录。
- `keep_last` 只删除文件，不删除 DB 记录。
- 长期运行后数据库会随发现过的节目数量增长。

### 平台

- YouTube：自动跳过直播和 Premiered videos。
- SoundCloud：只支持 playlist URL。
- Twitch：只支持视频归档，不支持 clips/highlights。
- Bilibili：受限、会员或充电专属内容依赖 cookies 权限和平台风控状态。

### 存储

- S3：不能通过 Podsync 直接服务文件，也不支持真正执行文件名迁移。
- Local：Web UI 需要 `./html/index.html` 存在。

### 性能

- feed 更新是顺序执行，不是并行。
- 大播放列表按 50 条分页。
- 遍历数据库时会把节目加载到内存。

## 常用开发命令

### 构建

```bash
make build
make
```

### 测试

```bash
make test
go test -v ./...
go test ./pkg/...
```

### 格式化和 lint

```bash
gofmt -s -w .
goimports -w .
golangci-lint run
```

### 运行

```bash
./bin/podsync --config config.toml
./bin/podsync --debug
./bin/podsync --headless
./bin/podsync --no-banner
./bin/podsync --migrate-filenames
./bin/podsync --migrate-filenames --migrate-filenames-dry-run
```

### Docker

```bash
make docker
docker run -it --rm localhost/podsync:latest
```

### 当前生产运行与巡检入口

2026-10-24 已完成 NAS → Mac mini 生产切换；11 月 12 日平台运行状态冷迁至
`/Volumes/4T/PersonalCloud/runtime`，原 runtime 路径保留为唯一登记兼容链接。
当前唯一 producer 是 Colima `platform` 环境中的 `podsync` 容器；NAS 的旧容器、Docker daemon 和
`127.0.0.1:9091` 不再是生产巡检入口。不要因旧入口不可达而启动旧实例。

| 项目 | 当前入口 |
| --- | --- |
| Docker | `/Users/chengkangyang/.local/bin/docker-platform docker`，显式选择受守卫的 `platform` 环境 |
| Compose | `/Users/chengkangyang/DockerPlatform/runtime/stacks/podsync/compose.yaml` |
| 媒体 | `/Volumes/4T/PersonalCloud/PublishedMedia/podsync`；通过媒体门禁与恢复器接入，nginx 只读挂载 `.remote-media` |
| 数据库 / 下载临时目录 | `podsync-db` / `podsync-tmp` Linux volumes，VM 与底层数据盘物理位于 PersonalCloud runtime |
| 内部健康 | 容器内 `http://127.0.0.1:9090/health`；Mac loopback 发布端口为 `9091` |

只读探针：

```sh
/Users/chengkangyang/.local/bin/docker-platform docker ps -a --filter name=podsync --format '{{.Names}} {{.Image}} {{.Status}}'
/Users/chengkangyang/.local/bin/docker-platform docker inspect podsync --format '{{.State.Status}} started={{.State.StartedAt}} restarts={{.RestartCount}}'
/Users/chengkangyang/.local/bin/docker-platform docker exec podsync python3 -c 'import urllib.request; print(urllib.request.urlopen("http://127.0.0.1:9090/health", timeout=15).read().decode())'
```

启动 commit 从 `running podsync` 日志核实，报告只显示前 7 位；镜像标签不能替代
实际二进制版本。日志须覆盖近 24 小时，跨迁移时结合旧实例归档，缺少的时段明确标注。
默认 Docker context 和 `/var/run/docker.sock` 不指向该环境，不能据此判断生产停机。
管理和 Compose 继续使用登记兼容路径，避免相对挂载解析到 guest 未共享的物理路径。
历史 VM 位于 PersonalCloud Archives，仅作冷备，不能直接启动；回退必须先排空并同步新状态。
媒体仍在 4T，不能恢复 USB VirtioFS 直挂；完整运行约定见 [DEPLOYMENT.md](../DEPLOYMENT.md)。
维护卸载/同盘重挂的自动恢复、持久 TERM 对账及未知写入边界见
[10 月 31 日维护重连记录](incidents/2026-10-31-planned-usb-reconnect.md)。
11 月 1 日未知租约发布的审查交接、guest 阶段有界持久留证修复及真实交付核验见
[租约审查恢复记录](incidents/2026-11-01-unknown-lease-publication.md)。
11 月 4 日的独立未知发布、同窗内置盘 APFS 延迟、十六阶段/相邻上下文留证、正常重新准入
与 event/tombstone 逐项对账见 [guest 租约 I/O 停顿记录](incidents/2026-11-04-guest-lease-io-stall.md)。
11 月 13 日审查磁盘压力停机后的未知发布，修复 PersonalCloud 兼容链接下的 sandbox
物理路径授权并重新准入；当时 Podsync 冻结制品位于
`runtime/control/media-recovery-podsync-personalcloud-20261113/`，原控制器、应用和 gate 保留。
证据边界、自然同步与媒体交付见 [PersonalCloud 重新准入记录](incidents/2026-11-13-personalcloud-media-readmission.md)。
11 月 13 日晚宿主关机/重启后，Docker socket 缺席和异常 writer 退出使原恢复器保持
保护性阻塞。经原 ID 日志、隔离数据库恢复和 D1 对账后，以同镜像替换 writer，保留
原 media ID，由原恢复器完成重新准入；见 [重启播放恢复](incidents/2026-11-13-reboot-playback-recovery.md)。
11 月 22 日审查了新 SSH 媒体探针的部分提交，Podsync 专属控制器启用写前预算及
nonce 确认；正常未开写回执可有限重验，未知结果仍阻塞，原期限、预算与 gate 保持。
延长观察通过原 gate syscall 复现 VirtioFS 换约时第二次打开 ENOENT；平台
`4eee924` 把可替换租约放入 Linux 本地卷，原宿主完整 ACK 仍为授权来源。
当前冻结目录为 `runtime/control/media-recovery-podsync-native-4eee924-20261122/`，
两个消费者只读挂载 native lease 与宿主 ACK；原 gate、双时钟十秒 TTL、预算保持。
当前制品、原残留、正常重新准入及七份原下载失败交付见
[探针、租约与下载复核](incidents/2026-11-22-probe-write-budget-and-download-review.md)。
巡检保持总体结论、生产实例、同步、异常、Worker / Access 五项，结合更新新鲜度、
D1 事件序号及计数、RSS/媒体大小和 Range 判断，不能只凭 `running` 或 HTTP 200。

若出现 `previous process stopped before its final event report`，先关联进程启动与
平台故障记录，再核对旧轮次闭合、后续轮次及事件计数，不删改历史失败记录。
回退到 NAS 前必须先停止 Mac 写入者并保全最新数据库、outbox 和媒体。
切换与平台中断的复核见 [10 月 25 日巡检修复记录](incidents/2026-10-25-production-inspection-runtime.md)。
10 月 25 日晚 4T 失盘、次日恢复、日志缺口及 D1 瞬时 API 错误见
[10 月 26 日复核记录](incidents/2026-10-26-storage-interruption-recovery.md)。
内置盘迁移后的 DNS 批量错误、媒体恢复器 blocked 与租约交接、403 原样本及巡检自动化入口更新见
[10 月 27 日复核记录](incidents/2026-10-27-media-recovery-and-migration-dns.md)。

## CI/CD

- CI 在 `push` 到 `main` 和针对 `main` 的 PR 上运行。
- CI 覆盖 Linux、Windows、macOS 构建，以及 Ubuntu 测试、覆盖率和 lint。
- Nightly workflow 在 `main` push、手动触发和每日定时触发时构建 multi-arch 镜像。
- Nightly 镜像：`ghcr.io/kyangc/podsync:nightly`。
- Release workflow 在推送 `v*` tag 时构建并推送：
  - `ghcr.io/kyangc/podsync:<tag>`
  - `ghcr.io/kyangc/podsync:latest`

## 维护本文档

修改代码行为时同步更新这份文档：

- 新功能：补充配置项、CLI flag、endpoint 或能力。
- 行为变化：更新节目处理、存储、清理、下载相关说明。
- 新平台支持：在“平台行为”里补充。
- API 变化：更新配置示例。
- 会影响用户认知的 bug fix：修正文档里对应行为。
- 新限制或限制解除：更新“已知限制”。

## 关键文件索引

- 主入口：`cmd/podsync/main.go`
- 配置加载：`cmd/podsync/config.go`
- Feed 更新：`services/update/updater.go`
- 节目过滤：`services/update/matcher.go`
- 数据库：`pkg/db/badger.go`
- 存储：`pkg/fs/local.go`、`pkg/fs/s3.go`
- RSS 生成：`pkg/feed/xml.go`
- 文件名迁移：`services/migrate/migrate.go`
- Web 服务：`services/web/server.go`
- YouTube builder：`pkg/builder/youtube.go`
- Vimeo builder：`pkg/builder/vimeo.go`
- SoundCloud builder：`pkg/builder/soundcloud.go`
- Twitch builder：`pkg/builder/twitch.go`
- Bilibili builder：`pkg/builder/bilibili.go`、`pkg/builder/bilibili_api.go`
- URL 解析：`pkg/builder/url.go`
- yt-dlp 封装：`pkg/ytdl/ytdl.go`
- Hooks：`pkg/feed/hooks.go`
- API key 轮换：`pkg/feed/key.go`
