# Emby-In-One 更新日志

## V1.4.4-rc6

发布日期：2026-11-27（Pre-release）

### Web 界面与首页

- **导航与布局**：桌面端改用悬浮顶栏，将主导航、外观设置和退出入口集中在顶部。移动端通过独立菜单访问这些入口。
- **首页推荐**：首屏轮播新增左右箭头，可手动切换推荐。加载首屏和媒体库时使用骨架占位，减少内容出现时的布局跳动。
- **继续观看与媒体库**：「继续观看」改为横向滚动。首页媒体库入口支持按上游服务器筛选，可横向浏览，也可展开查看全部。
- **界面与播放器样式**：调整明暗主题的背景、卡片层次和文字对比度，统一播放器音轨、字幕与倍速按钮的样式，并更新 HDR 徽标。
- **安装到桌面（PWA）**：`/web/` 新增 manifest 与安装入口，支持的浏览器可以把网页播放器安装成独立窗口应用；播放、接口、凭据与媒体仍按网络路径访问，离线壳暂不提供。

### 外部播放与播放信息

- **外部播放（handoff）**：详情页与播放器菜单可为当前选中版本生成短期有效的单文件链接，复制后在本地播放器中打开；macOS 上可直接唤起 IINA。链接只授权该媒体文件本身，登出、禁用或权限变化后下一次请求即失效；网页播放不会自动停止，外部播放也不会写入网页播放进度。
- **播放信息面板**：播放器内新增「播放信息」展开层，显示当前版本与来源节点、传输来源（原源 / 兼容流 / 待确认）、实际播放引擎（原生视频 / 本地 MSE / 本地直解）、可证实的兼容原因、容器与编码、码率、缓冲和双缓存适用状态；无法确认的项目统一显示「—」，暂停和加载中不会逐帧刷新。

### 一起看与跨服列表

- **EIO 网页一起看**（可选，默认关闭）：在 `config.yaml` 打开 `playback.watchParty` 后，普通用户可在 Web 端创建房间并邀请其他人同步观看。房主控制播放、暂停与进度，成员各自使用自己的登录与播放授权，家长控制、库可见范围与并发限制分别生效；房间只在内存中，成员掉线可重连，房主断开后保留短暂宽限期。
- **个人播放列表**：可以把来自不同上游服务器的条目加入同一播放列表，按添加顺序播放；列表只属于本人，读取时按当前权限与可用副本过滤成员，不能播放的条目不会泄露数量或封面。
- **管理员共享合集**：管理员可以创建共享合集（BoxSet）并维护成员，普通用户只看到自己有权访问的成员；上游暂时离线时保留成员引用，恢复后自动重新可用。

### Emby 客户端兼容

- **播放状态写入与退出**：第三方客户端可通过标准 `PlayedItems`、`PlayingItems` 旧接口写入已看/未看、上报进度与停止，并支持 `Sessions/Logout` 退出登录；已看状态同时更新上游账户与本人的独立观看记录，可选 `DatePlayed` 作为用户数据保留。
- **聚合根目录与统计**：客户端可读取聚合根目录并以其为 ParentId 浏览；`Items/Counts` 按用户可见范围、家长控制与去重结果统计，隐藏库内的媒体不会计入，范围无法完整确认时返回不完整标记，而不是偏小的数字。
- **首页设置**：客户端可读取和写入 `DisplayPreferences` 与 `UserSettings`（含全量和增量 `Partial` 写入），设置按本地账号、目标对象与客户端名分别保存，重启后保留，未授权或已隐藏的库不会被旧设置重新暴露。
- **固定用户入口与旧凭据**：`Users/Me`、用户查询/前缀等固定路径改为本地应答，不再被多上游目标歧义挡住；兼容部分客户端使用的 `X-MediaBrowser-Token` 旧凭据头，新旧凭据同时出现且不一致时明确拒绝。
- **普通目录浏览**：没有指定 ParentId 的普通目录请求会按用户可见范围合并多台上游的条目，不再在多上游时返回目标歧义错误；显式锚定的代理请求、分页与筛选语义保持不变。
- **详情附件**：详情页可以读取特辑、预告片与影片分段列表，子项按父条目、所选版本、家长策略与本地观看状态过滤，无法确认归属时明确失败而不是返回混用的内容。
- **个人状态筛选**：支持「从继续观看隐藏」（`HideFromResume`）和「未观看」（`IsUnplayed`）筛选；隐藏不影响之后的正常播放与进度更新，取消隐藏后回到真实播放位置。
- **名称详情**：人物、类型、工作室与艺术家可按名称打开详情、图片和作品列表；同名不同人不会被合并，无法唯一确认时返回明确的多结果错误，失权或隐藏的候选直接丢弃。

### 媒体库与个人观看状态

- **跨服分集去重**：从搜索、最近添加或直接进入分集列表时，也会根据已确认的系列身份合并跨服重复分集。同一服务器上的不同剧集副本仍各自保留。
- **稳定分页**：媒体库及季、集列表在同一轮浏览中保持条目、顺序和总数稳定，续页仍显示最新的个人状态。部分结果会明确标记，刷新可纳入新找到的条目。轮次过期或内容视图变化后，客户端需从第一页刷新。
- **个人未看集数**：普通用户的整剧和单季未看数按可见分集与个人逐集记录计算，支持跳着看。可见分集范围暂时无法确认时省略计数，整剧或整季标记已看或未看也会提示稍后重试。

### Bug 修复

- **网页播放启动**：修复播放信息面板在 libmedia 完成加载前读取音轨，导致网页提前结束播放尝试、后续取流返回 `409` 的问题。音轨确认后再显示当前音轨。
- **播放与续播**：修复严格播放模式下 HLS fMP4 跳转定位错误、直连媒体的 HEAD 探测被当成 GET，以及播放协商失败后原有播放槽位被误释放的问题。多设备播放时按用户和条目记录观看进度，避免同一条目的旧播放覆盖新播放的位置。
- **播放信息凭据出站**：修复 `PlaybackInfo` 响应中 `Protocol:"Http"` 的媒体路径只替换条目 ID、把上游地址与共享凭据（如 OpenList 的 `api_key`）原样返回给客户端的问题；现在只输出本站受控资源地址，无法证明归属的地址直接移除。
- **媒体跳转凭据**：修复代理模式与流跳转响应的 `Location` 可能把上游地址、共享账号凭据或重定向页面原样发给客户端的问题；同源目标改为本站受控资源地址，外域跳转只保留已证实属于目标自身的签名，无法证明时明确失败。
- **上游登录退避**：上游持续拒绝认证（401/403）时按失败类别指数退避，健康检查不再每轮重复登录，避免触发上游风控或锁定；限流（429）遵循 `Retry-After`，配置、凭据或身份变化后立即重新验证，恢复后自动回到正常探测。
- **播放故障编号**：播放失败的错误卡会显示可复制的故障编号，服务端日志带同一编号，便于对照定位；切源、主动取消与旧请求的迟到失败不会覆盖当前错误。
- **单条外放撤销**：外部播放面板可以单独撤销当前链接，撤销后下一次 HEAD 或取流请求立即失效，已开始的传输在当前响应结束时停止，网页播放和其他外部链接不受影响；首次打开期限过后，已经激活的链接仍可在面板中撤销。
- **设置保存与详情附件**：修复并发保存首页设置与目录新映射时可能互相阻塞的问题（设置合并移出数据库写锁并按行版本重试）；修复逐项片头把客户端分页参数发给上游后又被本地切一次的问题；跨服相同物理 ID 的附件关系按来源服务器校验，不再丢失当前副本的附件。
- **目录轮次与完整性**：修复「已看」筛选取得的浏览轮次被「未看」请求复用、返回已看条目的问题（轮次身份以客户端原始筛选语义为准）；授权上游全部或部分掉线时，新的目录轮次会明确标记结果不完整，而不是把空结果当作完整。
- **名称详情与分类筛选**：人物、类型、工作室与艺术家的详情/图片/同名歧义必须先能由用户可见的作品证明，仅在隐藏库或受限作品中存在时不再泄露；按人物、类型、工作室、艺术家筛选的普通目录请求改为每服翻译后有界扫描，部分结果明确标记不完整。
- **附件媒体地址与流错误**：详情附件返回的媒体字段统一经过受控地址裁决，不再回传上游地址；带长度声明的上游响应提前结束时归类为截断而不是普通读错误；新增可选的上游读取空闲超时（`timeouts.streamIdle`，默认关闭）。
- **上游退避容量**：修复退避状态表满时新键的首个失败可能不被记录、导致反复重试的问题；表满时优先保留在途与未到期窗口。
- **一起看时序与控制**：修复首次进入播放器时房间读到空播放器、未发送准备状态并误报版本不匹配的问题；房间等待真实播放启动后再提交准备，并在会话期间持续复核隐藏库与家长权限；房间内普通播放器的进度、播放、换集和倍速控件锁定，只允许房主/房间命令改变播放。
- **Web 登录与播放菜单**：修复登录成功后可能停在登录页、切换播放后音轨和字幕菜单被锁住的问题。会话失效时返回登录页，缺少条目 ID 的播放链接会显示明确错误。
- **受限用户的列表总数**：修复相似推荐和主题媒体把当前页筛选后的条数误报为完整总数的问题。
- **管理面板**：修复刷新与重试按钮失效、部分表单保存失败、日志下载错误提示和上游库加载失败后无法重试的问题。退出登录会吊销管理会话，修改管理员密码后会提示重新登录。
- **访问控制**：收紧普通用户通过通用代理访问上游管理接口的权限，限制登录输入长度，并加强管理面板的网络探测限制。

### 性能与安装

- **数据库写入与查询**：批量提交虚拟 ID 和资源关系，合并本地观看状态查询，定期回收过期的播放会话映射。
- **安装与更新**：检查服务是否稳定启动，启动失败时回滚安装。Docker 源码更新失败时尝试恢复旧源码，并明确报告回退结果。

## V1.4.4-rc5

发布日期：2026-11-08（Pre-release）

### Bug 修复

- **继续观看重复卡片**：修复同一剧集因历史别名出现多张卡片、已看剧集仍出现在继续观看中的问题；合并已确认关联的播放历史，并在分页前核对本地已看状态，同名的不同剧集不会因此合并。
- **集数与下一集缺失**：修复慢上游拖住季、集和下一集列表，以及同一上游的多份剧集串用季 ID 的问题；并行读取可访问的副本，保留已取得的可用结果，不完整列表继续明确标记。
- **播放版本与字幕错配**：修复同一服务器存在多份版本时，视频、字幕、进度或播放会话未始终指向所选版本的问题；详情页与播放信息返回一致的字幕来源，来源冲突时明确拒绝，避免误用另一副本。
- **换源后的剧集归属**：修复切换播放来源后仍沿用旧剧集信息、导致集数或下一集查询发往错误上游的问题；更新历史记录中的剧集归属，并校验旧记录的服务器与剧集 ID。

## V1.4.4-rc4

发布日期：2026-11-07（Pre-release）

### 已有功能的 Bug 修复

- **继续观看排序与分页**：修复指定排序时先截取最近播放记录、再排序，导致返回顺序和分页不正确的问题；现在先取得有界候选集，再统一排序分页，仍保留未完成扫描标记。
- **季、集列表部分来源失败**：修复一个副本超时、失效或被删除时，可用副本的季/集结果也被丢弃的问题；保留已取得的条目并标记不完整，所有来源均无法确认时明确报错。此项不代表已经消除慢上游等待。
- **原始播放地址丢失**：修复根据扩展名重建直连流地址，丢失上游原始路径及必要查询参数而无法播放的问题；按授权来源保存原地址，保留 HEAD 与 Range/206。
- **播放并发槽与迟到事件**：修复旧的开始、进度或停止事件抢占、释放新播放槽的问题；上游离线时仍保存可确认的本地停止和观看进度，不再因停止请求无法上报而遗留会话。
- **资源及重定向请求身份丢失**：修复媒体资源请求未应用配置的客户端身份，以及媒体/图片手动跟随跳转后退化为默认 UA 的问题；同一次获取链复用已选身份。
- **登录重定向重发密码**：阻止携带已保存上游账号密码的登录 POST，经跨 API origin 的 307/308 重定向再次发送请求体；兼容 Go 1.23，确保转为无请求体 GET 后，后续跳转不再恢复原密码请求体。合法媒体 GET/HEAD 跳转保留既有独立处理。
- **资源 URL 中的旧认证值**：修复可信 Emby 资源 URL 保留旧 token、却在请求头使用新 token 的不一致；处理时保留无关参数，对无法安全修改的签名 URL 明确失败。
- **Emby 客户端跨源字幕**：修复 `mediasource_<条目ID>` 在字幕地址改写时被提前替换，丢失所选来源并误投主上游的问题。字幕地址携带所属 MediaSourceId；多副本缺少可识别来源时明确报错。升级后需重新打开播放以刷新缓存地址。
- **Web 字幕阻塞播放及引擎恢复**：修复默认字幕加载失败拖住可播放画面、旧字幕请求不能及时取消，以及恢复/清理长期等待的问题；切换引擎保留音量与暂停意图，避免旧工作覆盖新播放。
- **Web 加载期播放控制竞争**：修复加载、跳转期间播放/暂停互相覆盖或操作次序失效的问题，按当前播放实例与用户意图协调执行。
- **MKV 续播与跳转选点**：修复 Cues 定位可能选中其他轨道或目标之后位置的问题，使用同轨且不晚于目标的定位点；启动续播使用独立的有界等待预算，失败不伪造定位成功。
- **超大 MKV 附件导致播放失败**：附件达到或超过 20 MiB 时保留元数据并跳过 payload，避免超大字体/封面附件阻塞媒体加载；依赖该附件的字体、封面或字幕仍可能不可用。
- **内嵌 ASS 描边与阴影缺失**：修正渲染器后代节点的 CSS 选择器，使字幕原有描边、阴影声明生效。
- **播放器控制栏无法自动隐藏**：修复鼠标静止时仍被播放状态更新等信号反复续期的问题，按真实交互决定隐藏时机，菜单、焦点和拖动期间保持可见。
- **Web 转码能力字段位置**：将原先放在 PlaybackInfo 顶层的宽高限制移入 TranscodingProfile，按 Emby DTO 声明保守的 Web 能力，不因借用其他客户端身份而扩大格式支持。
- **UA 管理列表刷新**：修复刷新期间列表被清空、旧请求回填已退出页面等问题；保留已有行，加载和失败状态可见，并支持重试。

### 媒体库查询与首页

- **本地状态查询优化**：收藏、已看和播放中列表先读取当前用户本地记录，再按授权 ID 分批获取媒体，避免只扫描上游前 5000 条导致遗漏；保留目录、人员、别名、多实例及内容分级筛选。
- **聚合查询有界续扫**：相同查询可从候选快照继续扫描，按用户、权限、身份和查询条件隔离。每轮每上游最多新增 5000 条、每快照最多 50000 条；最多 16 个快照、合计 32 MiB 序列化候选、60 秒有效期。预算或超时可能使扫描提前停止。
- **部分结果明确提示**：未扫完或部分来源失败时，总数只表示已确认下界，Web 提供手动继续入口；不自动循环请求，不将不完整列表用于猜测相邻剧集。续扫扩充时排序可能变化，不保证跨刷新稳定分页。
- **首页媒体库横向行**：可见媒体库（含播放列表）进入视口后按需加载第一页，最多 2 个并发请求，支持重试及进入完整媒体库；顶部推荐仍保留独立 Latest 请求。
- **继续观看与剧集**：继续观看卡片优先展示系列名及季集号，点击进入系列选集，快捷播放仍续播原集。

### Web 播放器与字幕

- **兼容播放与会话恢复**：错误页可为当前版本重新协商上游转码流并保留进度；无有效转码地址时明确失败。
- **字幕资源限制**：文本和字体各限 16 MiB，PGS 限 64 MiB；超限只禁用对应字幕，不放宽媒体访问权限。
- **控制栏与点播倍速**：控制栏在无操作 3 秒后隐藏，菜单、键盘焦点和拖动期间保持可见；提供 `0.5 / 1 / 1.25 / 1.5 / 2×`，以引擎确认值为准，不支持直播倍速。
- **缓冲进度与播放信息**：显示可确认的真实缓冲范围、选中源码率和控制栏播放信息；支持主题 v2 进度配色。真实接收速率尚未接通，显示 `—`，不以源码率代替下载速度。
- **播放状态上报**：按 Emby DTO 上报实际位置、暂停、倍速、音量/静音、播放方式及可确认的音轨/字幕索引；相关状态变化及时发送 Progress，Stopped 使用独立停止 DTO。未知索引省略，页面卸载仍为尽力发送。

### 实验性 MSE 双缓存

- 新增管理员全局开关 `playback.dualCache`，**默认关闭**。符合条件的 MSE 点播按 **300,000,000 字节或向前 120 秒，先到者停止生产**；消费释放后继续填充。
- 接入常用 MP4、MKV/WebM、TS/PS 路径的分配前准入与资源计账，改进跨 Worker 传输、MSE 追加合批、原生缓存压力恢复、跳转和销毁。
- **范围限制**：HLS、直播、非 MSE 路径与纯音频容器不在完整准入覆盖范围内。300MB 不是进程/浏览器总内存上限，不包含 SourceBuffer 内部内存；120 秒是上限，不保证每种素材都能达到。广义 sample 最后引用释放覆盖仍未完全证明，不宣称所有释放路径均已验证。

### 上游身份、安全与客户端兼容

- **Web 播放身份隔离**：每次协商候选独立绑定媒体、HLS、字幕及会话事件，沿用上游透传/自定义/常驻身份。相容的 token 刷新可继续使用；撤权、绑定过期、账号或身份不相容时明确拒绝旧请求并要求重新协商，不退回宽松播放路径。
- **资源代理与凭据**：授权资源用绑定用户、条目和实际服务器的不透明句柄代理。可信上游媒体响应明确签发的精确跳转 URL 可保留必要凭据及签名字节，仅限单跳委托，不向任意外部目标新增上游认证头。
- **出站诊断**：入口、出站跳转及凭据处理共用排障关联号；日志记录目标类别、状态码、耗时及身份/认证载体是否存在，不记录凭据值或完整签名地址，不承诺与原生客户端 TLS 指纹或风控行为一致。

### 主题与管理面板

- **明亮/暗色/跟随系统**：默认暗色，播放器保持深色；提供受限声明式主题包的安装、更新、启停、默认主题及隔离预览。只允许受限 JSON 和 PNG/JPEG，不执行包内 CSS/JS/HTML。
- **账号外观偏好**：用户可跟随站点或选择已启用主题，登录/刷新时跨设备读取；匿名偏好仅本机，无实时跨设备推送。支持网络失败回退及陈旧保存保护。
- **播放器主题 v2**：新增已播、缓冲、底轨、滑块配色，保持 v1 包兼容。见[主题包指南](docs/web-theme-format.md)及[v2 说明](docs/web-theme-format-v2.md)。
- **上游观看活动与保活提醒**：只累计本代理观察到且上游确认的可靠播放，区分自动观测与人工参考，支持周期、观看门槛、风险筛选和排序；默认关闭。提醒不会自动播放，也不保证上游账号保活成功。

### Docker 安装与管理

- 已发布 `ghcr.io/arizesky/emby-in-one:v1.4.4-rc4`，支持 `linux/amd64` 和 `linux/arm64`；多架构 digest：`sha256:9ec1107f451a226cb0b5f6b46771765b9e7b7637f8a989ac69e79ab0c3e13b0c`。rc4 不创建或更新 `latest`。
- 安装脚本支持选择源码构建或预构建镜像，新增镜像专用 Compose 和 `eio-docker.sh` 管理工具，SSH 菜单可管理两种部署方式。
- 镜像部署按 digest 固定版本；更新时备份配置和完整数据，启动检查失败后恢复旧镜像及配套数据。

### 工程与发布

- 程序与镜像由准确标签注入 `v1.4.4-rc4`，SSH 菜单、包版本及 Web 静态资源版本同步更新；保留 rc3 之后的完整开发提交历史。
- 后端 race 按完整用例清单分为 6 组，在单 CPU、低优先级下运行；汇总检查不允许漏项、重复或失败，保留原测试中的显式跳过。
- 前端使用 Node 22 执行完整回归，并校验生成 CSS 与页面一致；修正浏览器恢复测试中 Node 计时器句柄带来的取消问题，保留全部断言。
- 发布二进制覆盖 amd64、arm64、armv7、mips、mipsle、riscv64，并附带 SHA-256；Docker 独立验收 amd64/arm64，rc4 不提升 `latest`。

### 升级提示与已知限制

- 升级前备份配置和完整数据目录（包括存在的 SQLite WAL/SHM），保留旧程序或镜像；回滚应恢复配套快照，不承诺跨版本数据库直接兼容。不要让两个实例共用可写数据。
- 年龄分级仍需更多大库、限频和客户端兼容验证，不建议作为唯一的生产级内容管控保障；无法确认分级时仍拒绝访问。
- 目录候选预算、快照有效期及部分结果下界仍是设计边界，不代表已建立完整全库索引或所有查询都会更快。
- 浏览器、硬件和编解码组合仍有差异；合成 H264/FLAC、真实主线程/Worker 的隔离验证不能替代用户 Edge + HEVC Main10/FLAC 等组合验收，也不能证明所有卡顿和内存问题已消除。
- 发行流水线核验准确提交的 Go build/vet、普通回归、分组 race、Node 前端、六架构产物及 Docker 双架构运行；条件跳过在 CI 报告保留。合成夹具和空上游健康检查不能替代所有真实媒体及客户端组合验收。

## V1.4.4-rc3

发布日期：2026-10-24

> V1.4.4-rc3 是 V1.4.4-rc2 之后的预发布，聚焦**代码审查修复与工程门禁**：修复授权快照过期、令牌撤销持久化失败、跨主机重定向转发上游凭据三项安全/权限问题，修复 Series 播放乱序与静态资源陈旧缓存两项前端/资源问题，修正安装脚本完整性校验 fail-open，并补齐 `gofmt` 与前端测试的 CI 门禁。随后的一轮全项目静态审查又修复了登录限速绕过、跨服副本选路越权、UserData 隐私泄露、HLS 清单语法损坏、播放进度误清零、跨服误合并等 rc2 及更早已存在的问题。本版还新增 **UA 管理与服务器绑定**（`spoofClient: resident`），支持最近采集、常驻身份与多服务器共用固定身份（详见下方新功能章节）；并新增**上游聚合开关**与**根页面双入口**（`/web/` 与 `/admin/`）。本次社区贡献整合还加入**用户内容分级限制、按节点配置的播放 302 直通与分页扫描、跨服海报补全及客户端兼容支持**。**对外接口与配置保持兼容，无需手动迁移。**

### 预发布提示与已知限制

> ⚠️ **年龄分级功能仍需要更多测试与调整。** 大型媒体库、上游请求频率限制和不同客户端的兼容性尚需继续验证；启用分级后，可能出现额外元数据补查、加载较慢，以及部分列表或筛选接口加载失败。本版尚未完成这些性能与兼容性调整，建议先用测试账号、小范围验证，不建议直接作为唯一的生产级内容管控保障。分级无法确认时仍拒绝访问，不通过放宽权限规避失败。

- 此前下载过 rc3 的用户请重新下载，并使用本次随附的 SHA-256 校验文件核验；旧下载文件不代表本次产物。

### 安全与权限修复

- **授权快照过期**（`auth_context.go` / `user_store.go`）：用户令牌在登录时快照 `AllowedServers` 且令牌永不过期，此前每请求只复查账号是否启用，收窄用户服务器权限对已签发令牌不生效。现 `withContext` 每请求经新增的 `UserStore.LiveGrants` 实时刷新授权集，收窄/放宽在下一次请求即生效；禁用/删除账号仍直接拒绝。新增 `auth_live_grants_test.go` 覆盖。
- **令牌撤销持久化失败被静默忽略**（`auth_manager.go`）：`RevokeToken`、`RevokeAllTokens`、`RevokeTokensByUserID` 此前用 `_ = m.save()` 丢弃写盘错误，撤销可能“报告成功”却在重启后复活。现记录错误并把受影响令牌回滚回内存，保持内存与 `tokens.json` 一致。
- **跨主机重定向转发上游凭据**（`upstream.go` / `upstream_outbound.go`）：跟随重定向时 net/http 只在跨主机时剥离 `Authorization`/`Cookie`，而本代理把上游凭据放在自定义头 `X-Emby-Token`/`X-Emby-Authorization` 与 `api_key` 查询里，会被原样转发到跳转目标主机。现 `redirectPolicy` 始终安装 `CheckRedirect`，保留 10 跳上限，并在主机或协议变化时剥离上述凭据。
- **登录限速可被成功登录清零**（`login_limiter.go` / `handlers_user.go`）：同一 IP 交错「失败→任意账号成功」即可无限绕过 5 次/15 分钟的登录限速。现成功登录不再清零该 IP 的失败预算，失败计数只随既有到期规则恢复；正常登录不受影响。
- **跨服副本选路忽略用户授权**（新增 `route_access.go`；`media_items.go`、`media_playback.go`、`library_image.go` 等内容出口）：用户被收窄到服务器 A 时，若条目在服务器 B 也有副本，详情、播放、续播、图片等出口仍可能路由到 B。现所有内容出口按每次请求的实际授权枚举并选择可用副本：未知 ID 404、已知但无授权副本 403、授权副本全部离线 503；显式 `MediaSourceId`、播放会话与资源句柄绑定其所属服务器，不允许时直接拒绝，不改投其他服务器。
- **UserData 泄露共享账号观看状态**（新增 `response_privacy.go`、`userdata_overlay.go`；`fallback_proxy.go`、`session_userdata.go`、`item_detail.go` 等）：聚合与 fallback 响应原样携带共享上游账号的播放进度、收藏等 UserData 字段；本地覆盖只改写个别字段，本地记录缺席或读取失败时保留共享值。现普通用户响应中的所有 UserData 块（含数组、嵌套条目、独立 DTO）一律先移除共享字段、再按请求者本人记录重建；本地记录缺席返回干净默认状态，读取失败返回 502；fallback 的用户态响应改 `Cache-Control: private, no-store`，不再照搬上游缓存头。

### 前端与静态资源修复

- **Series 播放乱序覆盖**（`public/web/app.js`）：`playItem` 解析剧集存在 `await`，慢的 NextUp 可能在后一次点击之后才返回并覆盖新选择。现加每次调用序号，被更新请求取代的解析结果直接丢弃。
- **静态资源陈旧缓存**（`handlers_web.go` / `admin_validation.go` / `web.html`）：`/web`、`/admin` 静态资源此前只有 `Last-Modified` 而无 `Cache-Control`，浏览器启发式缓存可能升级后仍跑旧 `admin.js`/`app.js`。现两个文件服务统一返回 `Cache-Control: no-cache`（未变更时走 304 重验证），并把 `web.html` 资源版本参数统一到 `v1.4.4-rc3`。
- **/web 播放器安全响应头**（`middleware.go`）：`/web` 此前没有 CSP、nosniff 与帧策略。现返回 `X-Content-Type-Options: nosniff`、`X-Frame-Options: SAMEORIGIN` 与播放器专用 CSP（无第三方源；`script-src 'self' 'unsafe-eval' blob:`、`worker-src`/`media-src 'self' blob:`，blob: 授权逐项对应 vendored 播放器的 Blob worker、AudioWorklet 模块与 MSE 媒体源）。

### 管理端修复

- **上游节点排序/删除不再触发全量重新登录**（`handlers_admin.go`）：`handleAdminUpstreamReorder` / `handleAdminUpstreamDelete` 此前走 `commitConfig`（`commitConfigFull(…, true)`，`Reload` + `LoginAll`），仅调整顺序或删除一个节点也会让全部上游重新登录、短暂打断在线会话；现改走 `commitConfigSettingsOnly`，只重建连接池、沿用既有凭据，不再触发全量重登。
- **管理面板请求错误与设置原子校验**（`public/admin.js` / `admin_validation.go` / `handlers_admin.go`）：任何空响应体都被当作成功，列表请求失败被伪装成空列表，设置保存可能先落盘一部分再拒绝。现非 2xx 一律报错（含无法解析 JSON 的响应），设置加载失败时不可保存并保留已知数据；超时设置出现非整数、溢出、0 或负数时整体返回 400，不部分写入。

### 数据一致性与稳定性修复

- **HLS 清单重写吞掉右引号**（`streamproxy.go`）：`URI="..."` 的重写区间包含右引号，改写后的清单行语法损坏，严格解析的播放器会播放失败。现重写保留引号与后续属性，URI 属性识别改为有边界匹配。
- **播放事件缺字段清零已存进度**（新增 `watch_event.go`；`session_userdata.go`）：进度上报缺少 `PositionTicks` 时，已存播放位置被 0 覆盖；被取代会话的迟到事件也能覆盖新状态。现缺字段保留已存值（显式 0 仍是合法位置），进度、已看、收藏分开更新，被取代会话的迟到事件不再生效。
- **跨服去重键不含媒体类型、删除上游丢失幸存副本**（`idstore.go` / `media_items.go`）：Movie 与 Series 拥有相同 TMDB ID 时会被误合并；删除一台上游时，其余服务器上的幸存副本连同虚拟 ID、alias 与观看记录一起消失。现去重键全部携带媒体类型，强 ID 冲突不合并，无强 ID 时要求同名且年份一致等可信条件；删除上游在同一数据库事务内把幸存副本提升为新主，保留虚拟 ID、alias 与历史记录。
- **续播按库/系列过滤**（新增 `resume_scope.go`）：`ParentId` 指向库、文件夹或季时，此前续播列表无法按容器过滤（库 ID 解析不到条目虚拟 ID 时直接返回空）。现按请求者实际可访问副本的系列/季/库归属过滤，分页在过滤后进行。
- **停服顺序**（`server.go` / `aggregation.go` / `sqlite_cgo.go`）：收到停服信号后只等 HTTP 排水就关闭 SQLite，后台扫描、清理任务可能仍在写库。现按「停止新工作→排水 HTTP→结束后台任务→关闭数据库」顺序关停，SQLite 关闭在独占锁下进行，关闭后的读写返回明确错误。

### 安装脚本

- **完整性校验 fail-open**（`release-install.sh` / `install.sh`）：`release-install.sh` 在缺失 `.sha256` 时静默放行，现对应当发布校验和的版本改为**中止**（`≤ V1.4.3` 仍跳过）；`install.sh` 远程源码此前 `curl | tar` 无校验，现下载到文件后要求 `SOURCE_SHA256`（或显式 `ALLOW_UNVERIFIED_SOURCE=true`）才解压，`REPO_URL` 可用 `EIO_SOURCE_URL` 覆盖。
- **CLI 更新链路校验闭环**（`emby-in-one-cli.sh` / `install.sh` / `release-install.sh`）：`verify_download` 在缺校验文件或多文件校验不匹配时回退「任意首行」，更新流程会自动执行 raw.githubusercontent 上的安装脚本，Docker 升级会覆盖用户改过的 Dockerfile/compose。现校验失败一律中止（仅 V1.4.3 及更早不带 `.sha256` 的 Release 保留兼容放行）；Release 资产先校验后执行，不再自动执行 raw 脚本；Docker 升级保留用户 Dockerfile/compose，新模板写入 `Dockerfile.release` 供比对；新增 Docker 源 GPG 指纹独立校验（apt/yum 两路）与 compose 二进制「临时文件→同源 sha256→同目录原子替换」。

### 工程与 CI

- **gofmt 归位**：全量 `gofmt -w cmd internal`，修复此前提交进 HEAD 的 914 行行首多余空格（26 个文件，17 个 `gofmt -l` 不通过）；新增 `.git-blame-ignore-revs` 忽略该纯空白提交。
- **CI 门禁**：`.github/workflows/ci.yml` 的 go job 增加 `gofmt` 校验，新增 `js` job 运行 `tests/` 下 55 个前端用例；`package.json` 增加 `test` 脚本。
- **文件拆分**：身份头与重定向/超时辅助从 `upstream.go` 拆到 `upstream_outbound.go`，`upstream.go` 回到 1000 行以内。
- **镜像构建工作流**：新增 GHCR 镜像构建流程，支持手动触发 `linux/amd64` 与 `linux/arm64` 双架构镜像的构建与发布。

### 验证

- 本次播放与查询修复已通过定向回归、`go vet ./...`、`go build ./...`、97 项前端测试及三个 shell 脚本语法检查。该修复提交的公开 CI 全量 `-race` 测试达到 20 分钟超时，**不能视为竞态检测通过**；发布流程另行执行不带竞态插桩的全量测试。以下记录为此前阶段验证，不代表本次修复后的全量 race 结果。
- `go build -p 1 ./...`、`go vet -p 1 ./...` 通过；`go test -race -p 1 -parallel 2 -timeout 20m ./...` 通过（无数据竞争）；`node --test tests/*.test.cjs` 55/55；`bash -n` 三个脚本通过。
- 第二轮全项目静态审查修复后复验：`gofmt -l internal` 干净；`go vet ./...`、`go build ./...` 通过；`go test ./internal/backend -count=1` 全量通过；S8 关停生命周期等并发用例通过 `-race`；`npm test` 97 项（94 通过、0 失败、3 项需 bash 的脚本检查在无 bash 环境跳过）。

### 新功能：UA 管理与服务器绑定（`spoofClient: resident`）

新增「UA 管理」页面与 `resident` 客户端身份模式，让多台上游服务器共用一条由管理员维护的固定客户端身份：

- **最近采集**：管理员用真实客户端以 admin 身份登录本代理时，记录最近 10 种完整客户端身份（`User-Agent`、`X-Emby-Client`、`X-Emby-Client-Version`、`X-Emby-Device-Name`、`X-Emby-Device-Id`、`Accept`、`Accept-Language`），按完整指纹去重、按最近采集时间倒序；不按设备 ID、客户端类型或 UA 前缀合并。
- **常驻身份**：首次采集自动保存一条常驻身份（只执行一次，持久化标记，删除/重启不重置）；之后由管理员在「UA 管理」中保存、重命名、用最近采集更新、删除，并通过「分配」把常驻身份绑定到服务器。
- **固定出站身份**：`resident` 上游在登录、API、图片、健康检查和流媒体代理中始终使用同一条身份，不受实时请求、Token 缓存、最新采集或重试覆盖；服务器仅保存 `uaProfileId` 引用，绑定关系实时反查。
- **超过 30 天照常使用**：仅提示建议采集新版 UA，不自动停用、不自动轮换。
- **删除保护与并发**：被服务器引用的常驻身份禁止删除（返回绑定服务器）；重命名/更新/删除/分配均带 revision 校验，陈旧编辑返回 409；配置写操作统一串行，批量分配先校验后一次性保存，仅重连受影响服务器。

**管理接口**：`GET /admin/api/ua`、`POST /admin/api/ua/resident`、`PATCH /admin/api/ua/resident/{id}`、`POST /admin/api/ua/resident/{id}/replace`、`DELETE /admin/api/ua/resident/{id}`、`POST /admin/api/ua/resident/{id}/assignments`。

**新增/修改文件**：新增 `ua_library.go`、`ua_library_persistence.go`、`ua_library_test.go`、`upstream_resident_identity.go`、`admin_ua_assignments.go`、`handlers_admin_ua.go`；修改 `config.go`、`admin_validation.go`、`handlers_admin.go`、`handlers_user.go`、`healthcheck.go`、`identity.go`、`routes.go`、`server.go`、`upstream.go`、`upstream_outbound.go`、`public/admin.html`、`public/admin.js`、`public/vendor/tailwind.css`、`README.md`。

**验证**：`go build ./...`、`go vet ./...` 通过；`go test ./...` 全绿（含新增 UA 单元/端到端用例）；`npm test` 55/55；`npm run build:panel` 成功；`gofmt`、`git diff --check` 干净。

### 新功能：上游聚合开关与根页面双入口

- **聚合开关**：`/admin` 的「上游节点」每行新增聚合切换（`role="switch"`，支持键盘与 tooltip）。关闭后该节点保留配置、在线检测、管理员重连、UA 绑定与历史数据，但不参与 `/web` 与 Emby 客户端的内容聚合（媒体库、搜索、最新、继续观看、下一集、跨服副本与播放版本列表等），管理员访问内容时同样受约束。保存即时生效，不重启、不重新登录、不触发全量上游重连。
- **持久化**：`UpstreamConfig.AggregationDisabled`（YAML `aggregationDisabled`，缺省/`false` 为开启），按持久服务器 ID 绑定，排序/改名不改变绑定；开关判断只读 ConfigStore，不读 `client.Config`。
- **专用接口**：`PATCH /admin/api/upstream/{id}/aggregation`，请求体 `{"aggregationEnabled": bool}`，幂等；使用 `withAdminMutation` 串行化与 `SaveAndReplace` 原子落盘，不调用登录/Reload。
- **清理例外**：已开始的播放进度/停止、`PlayingItems` DELETE 与转码清理保留纯授权判断，关闭节点仍可释放播放槽；新播放开始（`/Sessions/Playing`）拒绝关闭节点，且不为关闭节点发起新的元数据补查。
- **根页面双入口**：`/` 保留管理面板入口并新增 `/web/` 播放客户端入口，使用固定同源路径、无 token、纯 HTML/CSS。

**新增/修改文件**：新增 `aggregation_policy.go`、`handlers_admin_aggregation.go`、`session_cleanup.go`、`root_page.go` 及对应测试；修改 `config.go`、`auth_context.go`、`media.go`、`media_source.go`、`media_stream.go`、`media_resume.go`、`media_nextup.go`、`fallback_proxy.go`、`session_userdata.go`、`watch_store.go`、`handlers_admin.go`、`handlers_system.go`、`routes.go`、`public/admin.html`、`public/admin.js`、`assets/panel.css`、`public/vendor/tailwind.css`、`tests/admin-panel.test.cjs`。

**验证**：`go build ./...`、`go vet ./...` 通过；`go test ./...` 全绿（含新增聚合/根页面用例）；`npm test` 61/61；`npm run build:panel` 成功。

### 新功能：用户内容分级限制

- **按用户设置**：管理面板的用户编辑中新增「内容分级上限」和「拦截未分级内容」，可与允许访问的服务器范围同时使用。已有用户默认不限制，数据库自动补充字段；修改策略后，后续请求按新策略检查，无需重新登录。
- **依据上游分级**：读取上游的 `CustomRating` / `OfficialRating` 并映射为本地等级，非空自定义分级优先；单集、季缺少分级时可沿同服父级查询。可选择同时拦截缺少分级或无法识别分级的内容。
- **浏览与播放限制**：在列表、搜索、继续观看、下一集、详情和播放选源中按实际服务器副本检查，超限副本不提供给该用户。受限用户的播放与 HLS 资源经本代理转发，不使用会向客户端交出共享上游凭据的直连播放方式；分级查询失败时不直接放行播放。

### 新功能：播放 302 直通与合并查询分页扫描

- **播放 302 直通**（上游 `directRedirect`）：在「上游节点」中按节点开启，默认关闭。适用于代理播放模式下，STRM 等上游返回网盘/CDN 播放跳转的场景：符合检查条件的外部地址交给播放器直接下载，减少本代理的媒体流量。它与原有「直连模式」是独立设置；启用内容分级限制的用户仍通过代理播放。
- **合并查询分页扫描**（上游 `pagedScan`）：按节点开启，默认关闭。跨服合并查询从每次 200 条开始翻页，兼容拒绝大 `Limit` 的上游；扫描存在条数和请求预算上限，达到上限或部分来源失败时标记结果不完整。

### 新功能：跨服资料匹配与海报补全

- **资料不全时匹配副本**：电影、剧集的一方缺少 TMDB ID 时，可按相同名称及不冲突的年份匹配同类型副本；合并过程中持续积累已知身份资料。
- **独立补全海报**：保留原有「元数据优先节点 → 中文简介 → 简介长度 → 节点顺序」的展示资料选择规则；选中的资料缺少主海报时，可从其他可访问副本补图，图片请求指向实际图片来源，不因另一副本有海报就整体替换标题、简介等资料。

### 新增客户端兼容支持

- **表单登录**：除 JSON 外，支持 URL 编码的用户名、密码表单；仍使用现有账号验证和登录限速。
- **查询参数认证**：支持 URL 查询参数 `X-Emby-Token` 及其大小写变体。
- **播放与资源路径**：支持小写 `/videos/`、`/audio/` 播放路径，以及字幕、附件路径中的 `mediasource_<虚拟影片ID>` 写法，按实际来源转换。
- **字母索引**：新增 `/Items/Prefixes`，供客户端显示 A–Z 跳转索引；启用内容分级限制的用户不展示该索引。

### 社区 PR 与贡献者致谢

感谢以下社区 PR 为本版带来的功能与兼容性改进：

| PR | 贡献内容 | 贡献者 |
| --- | --- | --- |
| [#18](https://github.com/ArizeSky/Emby-In-One/pull/18) | 按上游分页扫描、播放 302 直通、跨服资料匹配与图片处理，以及 GHCR 镜像构建工作流 | [@ssabv](https://github.com/ssabv) |
| [#20](https://github.com/ArizeSky/Emby-In-One/pull/20) | URL 编码表单登录，改善 Emby Android TV 客户端兼容性 | [@CucumberOnMoon](https://github.com/CucumberOnMoon) |
| [#22](https://github.com/ArizeSky/Emby-In-One/pull/22) | ATV 风格 `mediasource_<itemId>` 字幕与附件路径兼容 | [@CucumberOnMoon](https://github.com/CucumberOnMoon) |
| [#23](https://github.com/ArizeSky/Emby-In-One/pull/23) | 按用户设置内容分级上限及代理侧分级限制 | [@CucumberOnMoon](https://github.com/CucumberOnMoon) |
| [#24](https://github.com/ArizeSky/Emby-In-One/pull/24) | 查询参数 Token、小写媒体路由、分类与 GenreIds 翻译、A–Z 字母索引 | [@CucumberOnMoon](https://github.com/CucumberOnMoon) |

感谢 **@ssabv** 和 **@CucumberOnMoon** 投入时间提交代码、反馈问题并提出功能建议，让项目的上游适配、客户端兼容与用户访问管理更加完善。也感谢所有参与测试和提出建议的朋友。

## V1.4.4-rc2

发布日期：2026-09-30

> V1.4.4-rc2 是 V1.4.4-rc1 之后的累积预发布（未单独发布，内容持续合入至 2026-10-13）。除**内置 Web 客户端与播放器**（libmedia 1.3.1 流式播放、内嵌/外挂/PGS 全套字幕、桌面化界面重设计，见「Web 客户端与播放器」「Web 界面重设计」）外，本版还包含多轮代码审查的修复产出：**7 项高危、17 项中危、2 项低危**（见「安全修复」「安全与稳定性修复」等章节），并**彻底移除三套内置客户端身份方案（无UA / 诚实UA / Infuse UA 伪装）**——`spoofClient` 只剩 `passthrough` 与 `custom` 两种模式。**对外接口保持兼容（存量配置自动迁移）。** 主要变更集中在：管理员改密后令牌吊销、经代理转发的上游 SSRF 校验、SQLite 共享连接写锁的调用点补齐、HLS 清单的错误状态码与压缩处理、上游验证错误中的凭据脱敏、双写一致性、内置身份机制的全面拆除，以及全新的 `/web` 客户端。**升级前请读「升级须知」。**

### Web 客户端与播放器

- 正式 Web 播放器接入 libmedia 1.3.1：原生 MP4、流式 MKV/HEVC、按需本地 WASM，以及直链失败后的上游 HLS 兜底。优先使用浏览器 MSE/WebCodecs；兼容 HLS 请求限制最大 1080p，高分辨率 canvas 路径拒绝持续软解。
- 加入内嵌文本/ASS、外部 JASSUB/libass ASS、SRT/VTT 与 SUP/PGS 字幕；补齐本地中文字体，修正 PGS 分片、彩色 RLE、缓存复用和清屏。刷新 JASSUB 1.7.17 资源，替换有尾部空字节、无法解析的旧 worker。
- 修复首页最新添加、媒体库、剧集分季、Series 播放解析、搜索类型与播放器退出清理；修复画布尺寸为零的问题。
- 管理员禁止登录 `/web/`；上游用户名必填、密码可留空；修复大小写流路径及 HLS EXT-X-MAP 初始化片段的 URL 改写。
- 退役 FFmpeg 全文件转码资源，旧播放器归档保留。

### Web 客户端修复

- 修复媒体库导航函数重名导致的 ParentId 丢失；浏览指定服务器的库时仅查询该库，按电影/剧集类型筛选，分类筛选生效，加载更多追加而非覆盖。
- 剧集分季及单集列表完整分页；按来源的 ProviderIds 查找同一作品的其他副本，合并各服务器可用季/集后再分页。显示每季实际可用集数；上游分页失败显示重试，不把部分结果当作完整列表。调整单集卡片，避免标题被挤成竖排。
- 详情页的视频版本标注“视频名 (来源服务器名)”，音轨与字幕可以点击选择，选择随播放请求传递。聚合详情等待各来源结果，失败来源提示列表可能不完整。
- 选中的视频版本决定 PlaybackInfo、播放会话和字幕请求的目标服务器；播放信息中的会话 ID 按实际来源映射，观看进度上报包含版本 ID，修复默认来源与选中来源混用。
- 播放器统一提供上一集/下一集、版本、音轨、字幕、播放/暂停、音量与全屏控件；版本切换保留进度及暂停状态。直接流音轨由 libmedia 选择，HLS 音轨通过上游兼容流切换。
- 播放进度条允许小数秒，拖动预览、松开跳转，移除整数步进引起的浏览器“请输入有效值”提示。修正 libmedia MSE 跳转时音视频共用缓冲循环、较短音频包未缓冲到目标位置的问题；暂停跳转及版本切换保持目标时间，界面即时同步。
- 左侧首页下新增“继续观看”和“收藏”独立页面，按用户加载完整列表；侧栏固定在视口，退出登录按钮始终可见，退出时停止播放并清理本地登录态。

### Web 界面重设计

`/web` 客户端的界面与交互整体重做：导航拆为桌面侧栏（首页 / 收藏 / 搜索）+ 首页“继续观看 · 全部”，统一色板、按钮、卡片、加载/空态/焦点态；首页新增 Hero、续看行与分块局部重试；媒体库增加网格/列表与有界自动分页；详情分季、单季重试、版本卡与真实进度；搜索分组与最近搜索；播放器控制层增加自动隐藏、菜单、快捷键与可重试错误卡。

- 首页各板块独立加载，失败可局部重试，不把加载失败当作空库。
- 快速切换页面时旧请求自动取消，过期结果不会覆盖当前页面。
- 媒体库滚动到底自动加载更多，加载失败可手动重试。
- 详情页先显示主数据，季与单集独立加载；单季失败只重试该季；简介可展开/收起。
- 播放失败统一显示可重试的错误卡（服务器并发已满时明确提示）；切换版本/音轨期间显示忙态；字幕加载失败自动恢复原字幕轨或明确关闭。

> 预发布测试状态：跨季连播、切换版本后的恢复速度、复杂 ASS/PGS 字幕、各浏览器全屏兼容等场景仍需真实片源与设备进一步验证，遇到问题欢迎反馈。

### ⚠️ 升级须知

- **管理员修改普通用户密码后，该用户已登录的令牌会立即失效**。这是安全修复：令牌此前永不过期，改密无法切断泄露令牌的访问。被改密的用户需要重新登录，这是预期行为。
- **经 HTTP 代理转发的上游地址现在会做目标地址校验**。指向 **link-local / 云元数据地址（`169.254.0.0/16`、`fe80::/10`）** 的上游或推流地址会被拒绝。**本机回环与局域网地址（`127.0.0.1`、`192.168.x.x` 等）仍然允许**，自建 Emby 不受影响；如果你确实把上游指向了元数据地址，请改回真实地址。
- **`/System/Info/Public` 与 `/System/Info` 的 `LocalAddress` 只在 `server.trustProxy: true` 时才采信 `X-Forwarded-*` 头**。反代部署请确认已开启 `trustProxy`（`config.yaml` 的 `server.trustProxy`），否则该字段会回退为请求自身的 Host。
- **会话上报（`/Sessions/Playing*`）的本地记录语义修正**：当上游**明确拒绝（非 2xx）**时，代理不再写入本地观看进度（此前会写，造成本地状态与上游不一致）；客户端仍收到 `204`（Emby 客户端的 fire-and-forget 契约不变）。网络层失败（无应答）仍保留本地记录，因为请求可能已送达。
- **HLS 清单请求现在会显式声明 `Accept-Encoding: identity`**，且上游返回非 2xx 时不再被改写成 200。若上游强制对清单压缩，代理会原样透传（保留 `Content-Encoding`），不再把压缩字节当作明文重写。
- **内置客户端身份方案已全部移除**：`spoofClient` 不再支持 `none`（Emby Aggregator 五元组）与 `infuse`（Infuse 伪造身份），合法值只剩 `passthrough | custom`。**存量 `none` / `infuse` 配置在加载时自动迁移为 `passthrough`**；未配置 `spoofClient` 的上游默认值也从 `none` 变为 `passthrough`。
- **passthrough 上游的延迟登录扩展到 API Key 模式**：没有已捕获的真实客户端身份时（无论密码还是 API Key），启动登录与健康检查一律跳过，上游保持 offline 等待捕获——不再用伪造身份顶替。**升级后如果上游显示 offline，用任意真实 Emby 客户端（Infuse、Emby iOS 等）以 admin 身份登录一次本代理即可全量恢复**（这是既定的身份种子流程）；全新部署暂时无法做种子登录时，可改用 `custom` 模式显式定义客户端身份（`customUserAgent` 现为必填）。
- **历史持久化污染会在加载时清洗**：旧版本 Infuse 合并基底写入 `captured-headers.json` 的 `infuse-spoof-id` 固定设备 ID 条目会在加载时被丢弃，不再外发。

### 安全修复（高危）

- **管理员改密后吊销该用户令牌**（`handlers_admin.go`）：`handleAdminUsersUpdate` 此前只在禁用用户时调 `RevokeTokensByUserID`，改密码不吊销；而管理员改自己的密码会全量吊销。现改密与禁用统一吊销该用户令牌，与管理员自身行为对齐。
- **经代理转发的上游补上目标地址 SSRF 校验**（`upstream.go` / `ssrf.go` / `admin_validation.go`）：HTTP 代理模式下 dialer 只解析代理地址，URL 中的目标主机从不经过校验，导致可经代理访问云元数据与任意内网服务。现在 `validateUpstreamDraft` 对上游 URL 与每条推流地址复用上游 SSRF 策略做目标校验，拒绝 link-local / 未指定地址；本机回环与私有网段仍放行以兼容自建部署。
- **补齐三处绕过 SQLite 共享连接写锁的写操作**（`user_store.go` / `library_visibility.go`）：`RemoveServerGrants`、`HiddenLibraryStore.RemoveServer`、`HiddenLibraryStore.RemoveUser` 此前直接 autocommit 写入共享连接，可能落入其它 store 正开启的事务并在回滚时被一并丢弃，造成「内存已清理、数据库仍在、重启后复活」。现统一改走 `writeParams` / `withWriteTx`。

### 安全修复（中危）

- **上游验证错误中的凭据脱敏**（`admin_validation.go`）：`LastError` 会带上完整请求 URL（含 `api_key=<上游 AccessToken>`）并原样回显到管理 API 的 502 响应。现经 `redactURLInError` 脱敏后再返回。
- **消除拨号期 DNS 重绑定窗口**（`ssrf.go`）：`validatingDialer` 此前「校验一次解析结果、再拨原始主机名」会二次解析。现统一为单次解析、校验后只拨已验证 IP，并保留多地址轮询失败转移；`pinnedDialer` 与 `blockedTargetReason` 一并收敛到同一实现。

### 代理与流转发修复（中危）

- **HLS 清单分支不再丢失上游状态码**（`media_stream.go`）：playlist 分支此前只设 `Content-Type` 就写正文，上游 404/500 被以 200 返回。现仅在上游 2xx 时改写清单，其它状态原样透传真实状态码。
- **压缩的清单不再被当作明文重写**（`media_stream.go`）：转发 `Accept-Encoding` 且 transport 禁用自动解压时，gzip 的 `.m3u8` 会被 `io.ReadAll` 后重写成乱码。现清单请求强制 `Accept-Encoding: identity`；若上游仍压缩，则保留 `Content-Encoding` 原样透传，不做改写。
- **会话上报不再在上游拒绝时写本地**（`session_userdata.go`）：见「升级须知」。以类型化 `upstreamHTTPError` 区分「上游明确拒绝」与「网络失败」。

### 数据一致性修复（中危）

- **watch store 读错误不再被当作「无记录」**（`watch_store.go` / `session_userdata.go` / `media_nextup.go`）：`GetProgress`、`GetNextUpForSeries` 改为返回 `error`。此前读失败返回 nil 会被上层解释为「无本地记录」并清空上游 UserData，导致 SQLite 瞬时故障时普通用户的进度/已看/收藏被「抹零」且无日志。现读失败跳过覆盖并记录告警。
- **id 映射先写库成功再登记内存**（`idstore.go`）：`GetOrCreateVirtualID`、`AssociateAdditionalInstance` 此前先写内存再尝试写库、失败仅告警，进程内一致但重启后映射丢失（客户端持有的虚拟 ID 变 404）。现改为持久化优先，失败时记录告警并保留进程内一致。
- **双写本地失败补日志**（`session_userdata.go`）：`MarkPlayed` / `SetFavorite` 的本地写入失败此前被 `_ =` 静默丢弃，现记录告警。
- **删除上游时级联清理骨架行**（`watch_store.go` / `handlers_admin.go`）：`MarkPlayed`/`SetFavorite` 为无历史记录的条目插入的 `server_id=''` 骨架行，此前不会被 `DeleteServerData` 清掉。现经 `id_mappings` 级联删除，并把删除处理器的清理顺序调整为「先 watch 数据、后 id 映射」以满足级联依赖。

### 健壮性与可观测性

- **拒绝令牌不再记录任何前缀**（`auth_manager.go`）：此前 Debug 日志会打印被拒令牌前 8 字符，给暴力猜测提供日志确认。现只记录已知令牌数量。
- **转发头只在 `trustProxy` 下采信**（`middleware.go` / `handlers_system.go`）：`requestOrigin` 此前无条件信任 `X-Forwarded-Proto`/`Host`，任何人可伪造公开端点回显的服务器地址。现仅在 `server.trustProxy: true` 时采信。
- **缓冲型上游响应加上限**（`fallback_proxy.go` / `upstream.go`）：回退代理的 JSON/ID 重写与 HTML 检测路径、以及错误信息读取此前会无上限 `io.ReadAll`，现分别限制为 32 MiB 与 64 KiB（流式转发路径不受影响）。
- **401/403 恢复不再每次响应都 spawn goroutine**（`upstream.go`）：新增 `requestAuthRecovery`，在锁内做廉价去抖预检，仅去抖窗口内的首个响应创建 goroutine；去抖逻辑仍在 goroutine 内复核，避免竞态放大。
- **流式响应头白名单移除 `Transfer-Encoding`**（`media_stream.go`）：代理对每个响应重新分帧，透传上游的 `Transfer-Encoding` 会声明与正文不符的分帧。
- **PlaybackInfo 畸形请求体显式报 400**（`media_playback.go`）：此前解析失败被忽略，空 body 被转发上游造成困惑结果。
- **流探针响应 drain 后再关闭**（`stream_probe.go`）：便于连接复用。
- **迁移探测与清理错误不再吞掉**（`db_migration.go`）：列探测失败与临时表清理失败现记录告警，避免静默选择到不存在的列。
- **日志轮转失败会告警**（`logfile.go` / `logger.go`）：轮转 rename 失败此前被吞，大小上限静默失效、日志可能无界增长；现收集并在 stdout 告警一次（避免写回同一文件造成循环）。
- **id store 关闭错误不再忽略**（`server.go`）：`Close` 失败记录告警。
- **仓库 `gofmt`**：`handlers_admin.go`、`library_visibility.go`、`session_userdata.go` 三个文件格式化归位。

### 管理面板改进

- **「首页库显示/隐藏」改为折叠列表**（`public/admin.js` / `public/admin.html`）：用户编辑弹窗的「首页隐藏库」与「管理员首页库显示」弹窗此前在打开时对所有上游并发拉取库列表、并默认把每台服务器的库全部展开——上游一多既卡又难操作。现打开时只渲染服务器骨架（名称、在线状态、已隐藏计数），点击某台服务器才按需展开并拉取其库列表（可折叠回、失败可重试）；未成功加载的服务器保存时不提交对应 key，后端原样保留其已存配置（patch 语义不变）。

### 移除内置客户端身份（无UA / 诚实UA / Infuse UA 三方案）

代理此前内置三套出站客户端身份：`none` 模式实际发送 `Emby Aggregator` 五元组（「无UA」只是标签，Go 实现里并不无 UA）、显式 `infuse` 模式发送伪造的 `Infuse/7.7.1` 身份、passthrough 解析链全空时兜底伪造 Infuse 身份，且所有 passthrough 身份都叠加 Infuse 基底（含固定 `infuse-spoof-id` 聚类指纹，会落盘污染 `captured-headers.json`）。本次全部拆除：

- **`spoofClient` 值域收紧为 `passthrough | custom`**（`config.go` / `admin_validation.go`）：默认值改为 `passthrough`；存量 `none` / `infuse` 自动迁移为 `passthrough`；未知值同样归一为 `passthrough`。`custom` 模式新增 `customUserAgent` 必填校验，防止自定义身份退化成无 UA 出站请求。YAML 渲染的省略条件与身份持久化键（`StableUpstreamKey`）同步对齐。
- **passthrough 无身份时不再伪造、不再裸发**（`identity.go` / `upstream.go` / `healthcheck.go`）：四级解析链（实时请求头 → 当前 Token 捕获头 → 服务器上次成功登录头 → 最近捕获头）全空时返回 `no-identity` 空头集；LoginAll、健康检查、管理验证的延迟挡板扩展到 API Key 模式。Go `http.Client` 在无 UA 时会自动补 `Go-http-client/1.1`，「裸发」本身就不干净，唯一自洽答案是「不发」。
- **Infuse 合并基底删除**（`identity.go`）：passthrough 身份只呈现客户端真实发出的头字段，缺失字段保持为空；复合 Authorization 头的字段回填改为「四字段任一为空即回填」，对所有客户端一视同仁（此前只优待 Infuse）。
- **API Key 捕获重试贯通**（`upstream.go`）：捕获触发的离线重试此前在 API Key 分支丢弃捕获头（`validateAPIKey` 不接收 override），且验证成功后不落盘身份——API Key 上游会裸发 `/Users/Me` 且永远无法让后续请求共用捕获身份。现在 override 贯通到 API Key 验证，成功后同样 `recordSuccessfulIdentity` 落盘，web/API 用户经 last-success / captured-latest 共用捕获身份的机制对 API Key 上游同样生效。
- **历史污染加载清洗**（`identity.go`）：`captured-headers.json` 中带 `infuse-spoof-id` 的 last-success / latestCaptured 条目在加载时丢弃（真实 Infuse 客户端的设备 ID 是随机的，不会撞上该固定哨兵）。已知残留：真实 Device-Id + 基底补齐的 `iPhone`/`7.7.1` 字段按值与真实捕获不可区分，不做启发式清洗（会误杀真实 Infuse 捕获）；危害远小于固定指纹。
- **对内字符串改名**（`auth_manager.go` / `handlers_system.go`）：会话信息与 Ping 响应中的 `Emby Aggregator` 改为 `Emby-In-One`（对内响应，从不下发上游）。连通性探测 UA `Emby-In-One-Liveness` 保留（探测非客户端身份）。
- **管理面板**（`public/admin.html` / `public/admin.js`）：下拉只剩「透传真实客户端 / 自定义」两项并说明捕获与延迟登录语义；新增服务器默认 `passthrough`；自定义身份的 User-Agent 标记必填，示例值全部换为中性值。
- **legacy/ 目录保留为历史存档**（不参与构建与分发），其中 Node 旧实现的三方案代码一并封存。

### 安全与稳定性修复

> 对外接口、端点与配置格式均无变化，每项修复均附带回归测试。Web 客户端为本版新增，其开发期间的问题修复已并入上方 Web 相关章节，不单独列出。

**高危（4）**

- HLS 清单截断或超大时拒绝转发并返回 502，不再当作成功响应下发。
- Sessions / UserData 上游响应体有界读取，防止恶意上游耗尽内存。
- AuthManager 令牌持久化与内存变更串行化，消除并发写坏 `tokens.json` 的窗口。
- 上游在线状态一律经锁保护的访问器读取，消除数据竞争。

**中危（8）**

- 禁用 / 删除普通用户后其令牌立即失效：撤销记录之外逐请求复查用户状态。
- SQLite 读操作不再与打开的写事务共用连接路径，读走共享读锁。
- ID 重写器不再为非路由响应字段铸造虚拟 ID，抑制 ID 空间膨胀。
- 配置 Save 全程持锁，消除并发保存的丢失更新。
- 无效代理的日志行脱敏 URL 中的 `user:pass@` 凭据。
- userdata 转发被上游拒绝时透传原状态码，不再一律 500。
- 本地 NextUp 按有界波次并行获取各剧下一集。
- 管理面板切页 / 新刷新中止在途请求，防止旧响应清空新列表。

**低危（2）**

- 日志文件与轮转备份按 `0600` 权限写入，旧版本遗留文件自动收紧。
- SSRF 预检 DNS 解析带请求上下文与 5 秒上限，解析器卡住不再挂起管理请求。

**质量验证**

- 后端与前端全部自动化测试通过（含并发竞态复核）；Web 客户端与管理面板经浏览器冒烟验证。

## V1.4.4

发布日期：2026-09-18（V1.4.4-rc1 预发布；正式版日期待定）

> V1.4.4 为 V1.4.3 的累积更新，汇总一次全项目审查的修复产出（15 项）与后续跟进项：**上游服务解耦数组下标全面采用持久化唯一 `server_id`**、内容访问控制与 SSRF 加固、普通用户本地观看状态筛选落地、无 `ParentId` 聚合列表的分页缺陷修复、虚拟用户 ID 透传缺陷修复、仓库行尾统一，以及管理面板前端依赖自托管与 CSP 收紧；rc1 预发布期间继续并入：**多推流线路（主线路 + 备用线路）**、**每用户首页库隐藏**、安装脚本与 SSH 菜单在非 root 服务下的两处致命问题修复，以及透传（passthrough）功能专项审查的代码修复。**管理面板的资源加载方式、安全策略与普通用户的响应身份有变化，升级前请先读「升级须知」。**

### ⚠️ 升级须知

- **管理面板不再从任何第三方地址加载资源**。Vue、lucide、Tailwind CSS 与字体全部改为自托管并内嵌进二进制，CSP 同时收紧，**不再允许内联脚本与内联样式**。
- **只换二进制、不刷新面板文件可能白屏**。新 CSP 会拦掉磁盘上旧版 `public/admin.html` 里的内联 `<style>` 与 CDN 引用。正常升级（`emby-in-one-cli.sh` 更新或重跑安装脚本）会自动刷新面板文件；**万一刷新失败，现在会明确告警**，不再静默跳过。遇到白屏时删掉 `public/admin.html` 即可，面板会改用二进制内嵌版本（内嵌版本永远与新 CSP 匹配）。
- **`public/vendor/` 不需要存在于磁盘**。安装脚本不会创建它，面板会自动回退到二进制内嵌的 vendor 资源。
- **普通用户响应中的用户 ID 取值变化**：`Views`、`PlaybackInfo`、媒体列表、`UserData`、收藏等「当前用户」响应，此前统一填全局管理员占位 ID，现在填该普通用户自己的本地 ID。这是**一致性修复**，不是新增故障；**不需要清客户端缓存**（旧 ID 与本地 ID 都被当作当前用户别名接受，见「虚拟用户 ID 透传缺陷修复」）。
- **四个筛选项对普通用户仍是上游语义**，见「已知限制」。
- **代理模式 HLS 清单重写行为修复**：此前 Go 版把 HLS 清单里的分片 URL 重写为**上游主机的绝对地址**（携带虚拟 ID 与代理 token，客户端实际无法使用，HLS 转码播放会失败）。现恢复为**代理相对路径**——分片请求回到本代理，与 Node 版 V1.2 的既定行为一致。已配置反向代理 / 公网域名的部署无需任何改动。
- **推流线路旧配置无需迁移**：旧配置里的单条 `streamingUrl` 键继续有效，保存时自动并入新的有序列表。

### 安全增强

- **内容访问控制**：新增 `requireServerAccess` 权限检查；聚合结果中会过滤掉当前用户无权访问的 `OtherInstances`，按 ID 取单项的接口也改走同一套检查，堵住通过跨服实例 ID 绕过内容权限的路径
- **SSRF 防护**（新增 `ssrf.go`），区分两套策略，避免“一刀切”误伤自建环境：
  - 管理面板的「代理连通性测试」使用严格策略，拦截 loopback / 私有网段 / link-local 目标，并带 DNS 重绑定防护
  - 访问上游 Emby 使用宽松策略，**只拦 link-local 与未指定地址**，保证局域网或本机回环地址上的 Emby 仍可正常使用
- **登录速率限制**：从 `handlers_user.go` 抽出独立的 `login_limiter.go`；同一 IP 连续失败 **5 次锁定 15 分钟**（最多跟踪 10000 个 IP）。记录表写满时**驱逐最旧记录而不是拒绝新请求**，避免被刷满后限制失效
- **敏感文件权限**：新增 `privatefile.go`，配置与 token 文件在 Unix/Linux 上按 `0600` 写入；SQLite 建库后同步收紧 `-wal` / `-shm` 权限
- **管理 API 审计日志**：非 GET 请求与全部 4xx/5xx 均记录操作者身份（无效 token 记为 `unknown token`，非管理员标注角色），**绝不记录请求体与查询参数**——其中含密码与 API Key
- **管理面板 CSP 收紧**：详见「前端依赖自托管与 CSP 收紧」

### 架构升级：上游解耦数组下标，全面采用持久化唯一 server_id（全库零移位重排与外键级联）

此前 `mappings.db` 和 `user_servers`、`user_watch_progress` 使用服务器在列表中的**数组位置下标（`server_index`）**寻址。这种设计带来严重的架构耦合与脆弱性：每当删除或移动上游服务器时，系统都需要对多张表进行复杂的全库位移与回滚“手术”，一旦进程在配置变更与数据操作之间崩溃，将导致映射与授权静默错位。本次彻底淘汰了数组下标，全面重构为**持久化、唯一的字符串标识符 `server_id`**：

- **持久化 ID 自动分配与配置保存**：`UpstreamConfig` 新增 `ID string`（序列化为 YAML 中的 `id:` 字段）。系统启动加载配置时，若发现存量上游缺失 ID，自动为其分配 8 字节 Hex 随机字符串并原子持久化回写 `config.yaml`。上游重命名、换 URL、调序均不改变 ID，彻底免疫历史孤儿化痛点。
- **SQLite 数据库单事务平滑原子迁移**：系统启动检测到旧 schema 时，在单一事务内对 `id_mappings`、`id_additional_instances`、`user_servers`、`user_watch_progress` 全部 4 张表执行平滑迁移，自动把旧下标转换为对应 `server_id`；迁移过程对全部字段增加容错与 `COALESCE` 防护，杜绝历史 NULL 值触发约束而静默丢失数据；同时保留 `user_servers` 关联用户的级联外键（`ON DELETE CASCADE`）。
- **彻底根除“位移手术”，重排变为纯内存零开销**：从 `idstore.go` 和 `user_store.go` 中彻底删除了全部 8 个脆弱的移位与回滚函数（`ShiftServerIndices`、`RemoveByServerIndex`、`ReorderServerIndices` 等）；上游服务器排序彻底脱离数据库变更（Zero DB Mutation），实现平滑无感重排；删除上游统一由 `RemoveByServerID` 与 `RemoveServerGrants` 按 ID 级联清理对应映射与授权。
- **关联已知限制清空**：彻底解决了此前因 `user_watch_progress` 副本下标未同步而导致的排序偶发播放错位问题。

### 新功能：普通用户列表筛选改为本地状态

此前普通用户在客户端点击「收藏 / 已播放 / 未播放」等筛选时，用的是**上游共享账号**的状态，看到的是所有人的聚合结果。本次让代理接管这部分筛选：

- **本地生效**：`IsFavorite`、`IsPlayed`、`IsResumable` 改为按**本地观看记录**计算——上游只负责提供候选集，代理做本地交集、本地排序、本地分页
- **本地排序**：支持 `SortName`、`DateCreated`、`ProductionYear`、`CommunityRating`
- **季 / 集 / 搜索建议**接口同步补上本地观看状态覆盖，避免同一部剧在不同页面显示不一致的观看状态
- 新增 `user_filter.go`；`WatchStore` 新增 `GetPlayedItems` / `GetResumableItems`

### 虚拟用户 ID 透传缺陷修复

代理此前把客户端手里的 EIO **虚拟用户 ID** 原样发给上游，上游查不到该用户；`passthrough` 模式下，客户端复合认证头里的**本地 Token 与 UserId** 也会被带进上游请求。本版在代理出站出口统一归一化请求身份，并让普通用户的响应身份与其登录身份一致。实现落在新增的出站准备层（`outbound_identity.go` / `outbound_identity_policy.go` / `outbound_errors.go` / `outbound_log.go` / `upstream_auth_state.go` / `identifier_lookup.go`），`upstream.go` 只做接线。

**请求身份（全部上游请求）**

- **一次请求只冻结一次认证快照**：UserId 与 AccessToken 在同一把锁内读取，URL、body、认证头全部来自同一次快照，不会出现「早先读到的用户 ID 配上稍后取得的 token」
- **已支持接口的 UserId 归一化**：`Items`、`Shows/NextUp`、`Seasons`、`Episodes`、媒体库读取、`Genres/MusicGenres/Studios/Persons/Artists`、`Search/Hints`、`Views`、`/Users/{id}/...`、`PlaybackInfo`、`Sessions/Playing|Progress|Stopped|Capabilities` 等接口声明的 `UserId`（query 与顶层 JSON body）按目标上游身份写入；字段缺省则不新增
- **路径用户段归一化**：只替换业务 path 中完整的 `/Users/{id}` 用户段，不再对整条字符串做 `ReplaceAll`。旧 fallback 的全局字符串替换补丁已删除——它会把路径中任何位置出现的相同文本一起改掉
- **认证头清理**：复合认证头（`X-Emby-Authorization` / `Authorization`）里的 `UserId`、`Token` 与原始凭据在重建时移除，只保留 Client / Device / DeviceId / Version 等设备信息；captured / last-success / latest **所有身份来源**走同一套清理，旧的持久化捕获文件在加载时也会被清洗
- **`api_key` 只在流请求里出现**：客户端发来的 `api_key` / `ApiKey` 等大小写变体一律清除。**只有流请求**（含 redirect 模式的 `Location` 与 HLS 基准 URL）由同一次快照把上游 token 写入 query；普通 API 请求改由认证头认证，不再把 token 放进 URL——这既少了一处凭据暴露面，也不影响上游认证
- **会话事件状态码**：`Progress` / `Stopped` 无法准备请求时不再吞成 204，改为返回准备错误对应的状态码；上游网络失败仍维持原有 204 约定，停止清理在该路径上继续执行，不会因为上报失败而漏放并发名额

**响应身份（普通用户）**

- 新增 `clientFacingUserID`：已认证请求返回该请求自己的用户，仅在完全没有代理用户的公开/内部路径回退到全局占位 ID
- 聚合改写函数（`rewriteItems` / `mergedItemsPayload` / `mergeRoundRobinItems`）改为显式接收响应身份，后台聚合协程不会再拿到全局值
- 后台迟到结果的 ID 登记（`aggregation.go`）**有意保留全局值**——它只登记映射、不生成客户端响应，是生产代码中唯一的例外，已在代码中注明

**日志脱敏**

- redirect 目标、客户端流查询、上游错误里的 URL 一律经脱敏助手输出；`api_key` / `Token` / `Authorization` / 密码类字段、URL userinfo 与 fragment 不落日志
- `Debugf` 同样进入内存日志，因此同样脱敏，不以“只有 debug”为由保留凭据
- **对客户端的错误串同样脱敏**：`net/http` 的**传输错误**（连接失败、超时等）是按请求 URL 拼出来的，而流请求的 URL 含上游 token，此前该错误会原样转发给客户端；现已在出口统一去掉凭据，同时保留 `errors.Is/As` 语义，取消检测不受影响。已用变异验证覆盖（去掉脱敏后测试立即报出明文 token）

### Bug 修复

- **上游「自动 302」开关不生效**：上游配置里的 `followRedirects` 只在解析、写回与管理 API 之间往返，**没有任何请求路径读它**——`http.Client` 从未设置 `CheckRedirect`，因此无论面板选什么，Go 的默认行为（跟随最多 10 跳）恒定生效。该开关在 Node 版是接线的（`emby-client.js` 的 `maxRedirects: 5/0`），Go 重构时丢的。现已接上：`followRedirects: true`（默认）保持原有跟随行为不变，`false` 时请求停在上游的重定向处并按上游错误处理（502），**不会把上游的重定向地址交给客户端**——那个地址可能带上游自己的凭据
- **面板标签「自动 302」更名为「跟随上游重定向」**：原标签只写状态码，且与同一表单里播放模式的「直连模式 (302)」方向相反——一个指上游回 302 时本代理跟不跟，一个指本代理自己回 302。现标签写明动作与方向，选项为「跟随（默认）／不跟随」，并标注实际覆盖的 301/302/303/307/308
- **无 `ParentId` 的聚合列表分页错误**：普通用户请求不带 `ParentId` 的列表时存在两个缺陷——偏移量被应用两次，翻到第 2 页起可能直接返回空列表；`TotalRecordCount` 只报告当页条数、丢失上游总数，导致客户端无法正确分页。现改为由代理统一接管分页并正确回传总数
- **候选集截断无提示**：聚合扫描超过 5000 条时，现在会输出一条节流 WARN 说明总数与列表尾部可能被截断，而不是静默返回不完整的列表
- **`login` / `healthCheck` 超时未接入请求链路**：两个配置项此前不生效，现已接入；默认值由 10000ms 调整为 **30000ms**（与接线前的实际行为一致）。启动时会检查 `login` 或 `healthCheck` 是否小于 `api` 并给出提示
- **超时配置缺少上限**：现约束为单项最长 **1 小时**、健康检查间隔最长 **24 小时**、宽限期最长 **1 分钟**，避免误填极大值使超时形同虚设
- **管理面板宽限期输入框无法关闭功能**：两个宽限期输入的 `min` 由 1000 改为 0，并标注 `0=禁用`
- **管理面板入口多一跳、地址栏重复 `admin`**：`/admin` 原先 302 到 `/admin/admin.html`，地址栏最终停在带文件名的二级路径上。这一跳是被逼出来的——面板自身的资源引用是相对路径（`vendor/vue.global.prod.js`、`admin.js`），只有在以 `/` 结尾的目录 URL 下才能正确解析，而当时的 `/admin/` 返回的是 `http.FileServer` 的**目录列表**（列出 `admin.html`、`admin.js`、`vendor/`），并不是面板。现在 `/admin` 一跳跳到 `/admin/`，由 `/admin/` 直接返回面板内容，目录列表不再暴露；`/admin/admin.html` 继续可用，旧书签不受影响。`admin.html` 本身一行未改，因此磁盘上任何历史版本的面板文件在新入口下都能正常加载
- **安装脚本文件权限**：`install.sh` 与 `emby-in-one-cli.sh` 补齐 `data/` 与 `config.yaml` 的权限设置，避免脚本重写配置后权限被放宽
- **上游排序会让普通用户的「允许服务器」串位**（越权/失权风险）：`handleAdminUpstreamReorder` 只同步了 ID 映射（`IDStore.ReorderServerIndices`），**没有同步每个用户的允许服务器列表**——而该列表存的是**下标**，删除路径是有对应处理的（`UserStore.ShiftServerIndices`），排序这条漏了。面板上点一次上移/下移，普通用户的权限就悄悄指向另一台上游（实测：允许服务器 1 = "B"，排序后下标仍是 1，却已变成 "A"）。现补 `UserStore.ReorderServerIndices`，并与 ID 映射一起封进 `App.remapServerIndices`，两半不再可能被拆开；重映射会写回 `user_servers` 表（只改内存的话重启后权限又跳回去），且**保持「无限制用户」的空列表不变**——`nil`（允许全部）与空列表（不允许任何服务器）在鉴权里不是一回事
- **上游「认证方式」在面板上无法切换**：面板的 `authType` 只是从「`apiKey` 是否为空」**推导出来的展示值**，不是可写字段；后端更新分支里 `apiKey` 与 `password` 都只在非空时覆盖，没有任何分支能清掉另一种凭据，而校验要求两者**恰好其一**。结果 apiKey ↔ 用户名/密码 两个方向都被 400「上游认证方式必须为 apiKey 或 用户名+密码 二选一」挡下，配好之后只能删掉服务器重建。现在 `authType` 是真正的输入：显式声明的那一种凭据生效，另一种被清空；清除动作在逐字段写入**之后**执行，因此声明值胜过请求里顺带带上的旧凭据（面板切换时会带着旧的 `username`）
- **设置页保存后 `api` / `login` / `healthCheck` / `healthInterval` 不生效**：这四个值在构建上游客户端时被读入（`http.Client.Timeout`、客户端的 `timeouts` 字段、健康检查 ticker），而设置页保存走 `commitConfigSettingsOnly`（不重建上游池）——面板提示「保存成功」，运行中的客户端却一直用旧值，直到重启或碰巧改一次上游。现在设置页保存同样重建上游池（`healthInterval` 由这次重建顺带重启的健康检查循环生效），但**不重新登录**：凭据按 `serverKey` 沿用，上游不会被踢下线（已有用例 `TestAdminSettingsUpdateKeepsUpstreamOnlineAfterCommit` 继续守住这一点）。`global` 与三个宽恕期本来就是每请求读快照，行为不变

### 稳定性与可维护性

- **日志轮转**：新增 `logfile.go`，按大小轮转（默认 **10 MiB × 3**），可用 `LOG_MAX_SIZE_MB` / `LOG_KEEP` 调整；进程重启后能正确接续计数，不再从头覆盖
- **去重与收敛**：聚合扇出统一为泛型 `fanOutClients`；流媒体代理的多条路径统一为 `proxyStream`，消除重复实现
- **面板样式移出模板**：原先内联在 `admin.html` 里的样式规则移入构建产物，这也是 CSP 能去掉内联样式许可的前提

### 前端依赖自托管与 CSP 收紧

管理面板此前从四个第三方地址加载资源，其中两个是**浮动版本**——上游发新版会直接改变用户面板行为，且无法复现：

| 依赖 | 原来源 | 现在 |
|---|---|---|
| Tailwind CSS | Play CDN（官方标注仅限开发使用） | 构建期预生成静态 CSS，**407 KB JS → 18.9 KB CSS** |
| Vue 3 | `vue@3`（浮动版本） | 自托管，锁定 **3.5.42** |
| lucide 图标 | `lucide@latest`（浮动版本） | 自托管，锁定 **1.46.0** |
| Inter 字体 | Google Fonts | 自托管 latin 子集（面板是中文界面，Inter 无 CJK 字形，其余回落系统字体） |

新的 `Content-Security-Policy`：

```
default-src 'self'; script-src 'self' 'unsafe-eval'; style-src 'self';
font-src 'self'; img-src 'self' data:; connect-src 'self';
object-src 'none'; base-uri 'none'; form-action 'self'; frame-ancestors 'self'
```

- 两个 `'unsafe-inline'` 均已移除，且**不再出现任何第三方来源**：面板既不从外部加载，也不向外部发送
- 同时移除 `X-XSS-Protection` 响应头——浏览器已移除该过滤器，而它当年在 Safari 上启用的遗留审计器反而引入了绕过
- 以上响应头**只作用于 `/admin` 路径，代理流量完全不受影响**
- **保留 `'unsafe-eval'`**：面板使用 DOM 内模板，Vue 需要在运行时编译它。去掉它要把模板改为构建期预编译，属于后续独立改动

### 仓库工程

- **行尾与 BOM 统一**：全仓库 **46 个文件**的行尾/BOM 问题一次性清理，现为 **100% LF、零 BOM**；另有 **14 个 Go 文件**此前未格式化，一并 `gofmt`
- 新增 **`.gitattributes`**（`* text=auto eol=lf` + 显式后缀 + 二进制声明 + `third_party/** -text`）与 **`.editorconfig`**，防止问题复发

### 测试与验证

- 新增测试文件：`user_filter_test.go`、`media_items_pagination_test.go`、`userdata_overlay_test.go`、`admin_panel_assets_test.go`
- 已 fresh 通过以下 Go 定向测试：
  - `go test ./internal/backend -run 'TestUserItems|TestItemsCollection|TestUserDataOverlay' -count=1`
  - `go test ./internal/backend -run 'TestAdminPanel|TestAdminResponses|TestAdminStatus|TestAdminUpstreamList|TestAdminProxyList' -count=1`
- 全量：`go test ./...` 全绿；`go test -race ./internal/backend/` → **414.4s，exit 0**
- 虚拟用户 ID 透传修复新增测试：`outbound_identity_test.go`、`outbound_identity_policy_test.go`、`identifier_lookup_test.go`、`response_identity_test.go`、`outbound_diagnostics_test.go`、`stream_identity_test.go`、`stream_hls_identity_test.go`、`passthrough_identity_test.go`
- 该批验证：`go build ./...` exit 0；`go test ./... -count=1` 全绿；`go test -race ./internal/backend -count=1` → **494.0s，exit 0**，无 DATA RACE
- 上游重定向开关新增 `upstream_redirect_test.go`：默认跟随、关闭时不跟随且回 502 且不把重定向目标当流返回、流请求连接失败时错误串不含上游 token、`errors.Is` 穿透脱敏包装；面板文案用 `admin_panel_assets_test.go` 的用例守住。两处均做变异验证：把标签改回「自动 302」、去掉错误脱敏，对应用例分别失败
- 该项复查后再次全量：`go build ./...` / `go vet ./...` / `gofmt` 干净；`go test ./... -count=1` 全绿；`go test -race ./internal/backend -count=1` → **510.8s，exit 0**，无 DATA RACE
- 面板设置接线复查（上游排序权限、认证方式切换、超时即时生效）新增测试：`admin_settings_reload_test.go`、`admin_upstream_auth_test.go`、`user_store_test.go` 的 `TestUserStoreReorderServers`、`multiuser_test.go` 的 `TestUpstreamReorderKeepsUserPermissionsOnTheSameServer`
- 该批四处均做**变异验证**：设置页保存改回不重建上游池 → 四个超时断言全部失败；移除 `applyDeclaredAuthType` → 两个方向的切换都退回 400；排序只同步 ID 映射 → 权限串回 "A"；索引只改内存不落库 → 重启后的持久化断言失败
- 该批全量：`go build ./...` / `go vet ./...` / `gofmt` 干净；`go test ./... -count=1` 全绿；`go test -race ./internal/backend -count=1` → **537.7s，exit 0**，无 DATA RACE
- 关键修复均做**变异验证**（故意破坏 → 确认测试失败 → 还原），覆盖：CSP 放回 `'unsafe-inline'`、样式表指回 CDN、面板资源改名、磁盘/内嵌回退方向反转、移除反斜杠守卫、移除 `/admin/{$}` 精确路由（确认 `/admin/` 退回目录列表时测试失败）
- **上游解耦持久化 `server_id` 重构验证**：
  - 新增测试：`server_id_migration_test.go`（旧版 SQLite 数据库原子平滑迁移与字段兼容防护）、`server_id_cascade_test.go`（删除上游时的 ID 映射与用户授权级联清理）、`server_id_reorder_test.go`（上游排序零数据库开销与映射授权稳定性）
  - 全量回归：`go test ./...` 100% 通过（ok 28.5s）；`go vet ./...` 0 错误 0 告警；二进制构建成功

### 已知限制

- **`IsUnplayed` / `Likes` / `Dislikes` / `IsFavoriteOrLiked` 对普通用户仍是上游语义**：
  - `IsUnplayed` 的语义是「未观看」= 全部 − 已观看，本地库无法枚举全集（这是补集语义，不是白名单语义）
  - `Likes` / `Dislikes` / `IsFavoriteOrLiked` 本地没有对应数据

  这些筛选会透传上游并返回共享账号的结果，同时给出响应头提示与节流 WARN 日志（仅普通用户，管理员不受影响）
- **`'unsafe-eval'` 仍在 CSP 中**，原因见上
- **管理面板 token 仍存放于 localStorage**：任何同源脚本都可读取。本次收紧 CSP 降低了被注入脚本触发的概率，但没有改变这一点
- **未分类接口的 UserId 保持原值**：动作表之外的 query / body / path 用户值**原样透传**并记录 `unclassified`。这意味着未知接口仍可能把本地 ID 或跨上游真实 ID 发到不理解它的上游；标记不等于修复
- **redirect 会把上游 token 放进直连 URL**：客户端因此可能得知上游真实用户 ID，不能把「客户端永远不知道上游 ID」当作安全前提
- **响应改写器仍按字段名推断语义**：未知接口中的多用户实体需要后续独立适配，替换响应身份参数不等于解决全部响应语义
- **raw body 不是「物理不可改写」**：JSON 声明以外的原始字节按原样转发（含前后空白），已知格式之外的 UserId 本轮不做适配
- **身份来源覆盖有限**：临时 session ID、已删除标识、重置数据库前的缓存值与过期 token 不在查询覆盖内
- **面板「默认播放模式」对已有上游无效（本次未修）**：全局模式只在**新建上游**时作为初始值写入（加载期 `normalizeUpstream` 把全局值填进每个上游），此后该上游的 `PlaybackMode` 非空，`streamPlaybackMode` 的「回退到全局」分支永远走不到；设置页保存又不重建上游池，因此改全局模式**既不立刻生效、重启也不生效**。更麻烦的是这次保存会把当时的旧模式当成「显式覆盖」写进每个上游（序列化条件 `upstream.PlaybackMode != cfg.Playback.Mode`），等于把全局设置**永久钉死**。要改某台上游的模式，请用该服务器的「播放模式」下拉（**即时生效**）。彻底修法需要区分「显式设置」与「继承全局」（空值=继承、校验允许空、序列化只写显式值），留待后续版本；新增服务器对话框的「播放模式」下拉目前也固定显示「代理模式」，与全局默认无关，同属这一处
- **删除网络代理不会清理上游对它的引用**：上游配置里的 `proxyId` 会留下悬空值，运行时静默回退为直连（只写一条日志），面板列表显示「不使用」，但配置文件里始终留着那个已删除的 id

### 文档与版本同步

- `README.md` / `README_EN.md`：当前版本与推荐部署版本同步更新为 **V1.4.4**；补充 `trustProxy` 使用前提与 nginx 配置片段、日志轮转说明、超时参考与「上游服务器显示离线 / 登录超时」FAQ；`followRedirects` 的注释写清实际覆盖的状态码与关闭后的行为
- `docker-compose.yml` / `install.sh` / `emby-in-one-cli.sh`：默认构建版本与 CLI 展示版本同步更新为 **V1.4.4**
- `Update Plan.md`：当前稳定版本同步更新为 **V1.4.4**

### 新功能：多推流线路（`streamingUrls`）

上游配置新增 `streamingUrls` 有序列表（管理面板为多行输入框，每行一条，也支持逗号分隔）：第 1 条为主线路，其余为备用线路。所有线路必须指向**同一台** Emby 服务器——多条线路是到同一服务器的多条路由，不是镜像集群（转码会话存在服务器本地，跨镜像换线路会导致 404）。

- **代理模式——连接级故障转移**：主线路连接失败（连接拒绝 / 超时 / TLS 错误）时自动改用备用线路拉流，客户端无感知；上游返回的任何 HTTP 状态（含 404/403，例如转码会话尚未就绪）**不**视为线路故障，不触发切换
- **直连模式——线路健康选择**：每个健康检查周期对推流线路做连接级存活探测（`GET /Videos/probe`，不带任何凭据）。**任何 HTTP 响应都算存活**——包括只反代 `/Videos/`、`/Audio/` 的分流线路返回的 403/404，不会被误杀；只有 DNS / TCP / TLS 失败才判死。被标记死亡的线路 60 秒内不再选用，之后自动恢复候选；全部被标记死时仍按配置顺序尝试（探测误判不会导致无线路可用）
- 302 直连发出后流量不经过代理，播放中途的线路故障由播放器重新拉取清单时自然切换
- 单条线路配置（或留空 = 与 `url` 相同）行为与旧版完全一致

**代理模式 HLS 清单重写修复（阻塞性）**：`RewriteM3U8ForItem` 输出的分片 URL 恢复为代理相对路径（虚拟 ID + 代理 token），上游主机名与上游 token 不再出现在客户端可见的清单中；无法路由的分片行（非 `/Videos/{id}` / `/Audio/{id}` 形态）原样透传但剥离上游凭据；上游部署在子路径（如 `/emby`）时该前缀不再泄漏进代理路径。测试同步补上主机名断言（旧断言只查子串、恰好被 `127.0.0.1` 测试地址绕过）

**涉及文件（多推流线路）**

| 文件 | 修改内容 |
|------|----------|
| `internal/backend/streamproxy.go` | HLS 清单重写改为代理相对路径；剥离不可路由行的凭据；丢弃上游路径前缀 |
| `internal/backend/config.go` | `StreamingURLs` 有序列表：流式序列解析、渲染、旧键迁移去重、快照深拷贝 |
| `internal/backend/upstream.go` | `StreamBaseURLs` 候选与死亡标记；`doRequestForMode` 拆分单次执行并在 stream 模式按候选故障转移；`BuildURLForMode` 选首个存活线路 |
| `internal/backend/stream_probe.go`（新增） | 连接级存活探测：任何 HTTP 响应即存活 |
| `internal/backend/healthcheck.go` | 健康检查周期接入线路探测（在线上游） |
| `internal/backend/admin_validation.go` / `handlers_admin.go` | `streamingUrls` 输入归一化（换行/逗号）、逐条校验、列表回显 |
| `public/admin.html` / `public/admin.js` | 推流地址多行输入框，数组与文本互转 |
| `internal/backend/streaming_urls_test.go`（新增） | 故障转移、HTTP 状态不触发切换、探测语义（403 存活）、redirect 选线、HLS 集成、配置往返 |
| `internal/backend/streamproxy_test.go` / `media_test.go` | 清单重写断言更新为代理相对路径 + 主机名守卫 |

### 新功能：每用户独立的首页库隐藏

管理员可为**每个用户（含管理员自己）**单独配置哪些媒体库不在 Emby 客户端首页显示，解决多上游聚合后首页库过多的问题。

- **按库勾选，按服务器分组**：管理面板"用户管理"页新增配置入口——每个用户的编辑弹窗内含"首页隐藏库"区块（按服务器分组列出库，每组带全选/全不选）；页面顶部的"管理员（我）"卡片可配置管理员自己的首页。勾掉一台服务器的全部库 = 该服务器从该用户首页整体消失
- **只隐藏首页库入口**：搜索、"最新添加"行、继续观看、接下来观看、播放、详情全部不受影响，被隐藏库的内容保持可达（已知局限：隐藏库的**新增内容仍会出现在"最新添加"行**，因 `/Items/Latest` 响应不携带库归属，逐条查询开销不可接受）
- **过滤覆盖 5 个列库端点**：`/Users/{id}/Views`（主路径）、`/Library/MediaFolders`、`/Library/VirtualFolders`、`/Library/SelectableRemoteLibraries`，以及 `/Users/{id}/Items` 根目录浏览（部分客户端如 Kodi Emby 插件经此旁路列库，按 `UserView`/`CollectionFolder` 类型过滤）
- **实时生效**：隐藏配置不写入 Token（Token 永不过期，快照会导致改配置后必须重新登录），每次请求实时读取内存快照，保存后下一次刷新首页即生效
- **保存契约（Patch 语义）**：提交中某服务器的 key 存在（含空数组 = 全部取消隐藏）则更新该服务器；key 缺席或为 `null` 则完全不触碰——离线服务器的已存配置由此天然保留，不会被误清空
- **库列表 TTL 缓存**：管理面板拉取上游库列表带 10 分钟内存缓存（`?refresh=1` 强制刷新）；服务器离线时回退到缓存副本，无缓存才报错。上游修改连接信息或删除时缓存自动失效
- **数据清理联动**：删除上游服务器 / 删除用户时自动清理对应的隐藏记录；收窄用户"允许服务器"时同步清理不再可访问服务器的记录（空列表 = 全部允许，不触发清理）

**技术实现（首页库隐藏）**

- 存储为共享 SQLite 库新表 `user_hidden_libraries(user_id, server_id, library_id)`，一行一条隐藏记录，无二级索引（复合主键前缀即索引）；管理员配置存于保留常量 `__admin__`（与易失的 `tokens.json` 解耦，用户 ID 为 32 位十六进制永不碰撞）
- 内存缓存采用 COW（`atomic.Pointer` 全量快照）：读路径零锁，写路径先提交 SQLite 事务再深拷贝换快照，任何路径不得原地修改已发布快照
- 过滤发生在 ID 虚拟化之前（此时 `item.Id` 仍是上游原始库 ID，即配置存储的键）

**涉及文件（首页库隐藏）**

| 文件 | 修改内容 |
|------|----------|
| `internal/backend/library_visibility.go`（新增） | 存储层：建表、COW 快照、Patch 写入、清理联动、`__admin__` 映射 |
| `internal/backend/library_filter.go`（新增） | 请求期过滤助手（5 个过滤点共用，含库类型判定） |
| `internal/backend/handlers_admin_home_libraries.go`（新增） | 管理 API：上游库列表（TTL 缓存）、管理员自助读写、Patch 语义应用 |
| `internal/backend/handlers_user.go` | `handleUserViews` 过滤（主路径） |
| `internal/backend/library_image.go` | `handleLibraryNamedArray` / `handleLibraryMediaFolders` 过滤 |
| `internal/backend/media_items.go` | `handleUserItems` 根目录旁路过滤（仅无 ParentId 分支） |
| `internal/backend/handlers_admin.go` | 用户列表回显 `hiddenLibraries`、用户更新接受 Patch 载荷并联动清理、上游更新/删除时缓存失效与记录清理 |
| `internal/backend/server.go` / `routes.go` | App 装配与新路由注册 |
| `public/admin.html` / `public/admin.js` | "管理员（我）"卡片、用户弹窗库勾选区块（仅编辑时显示）、管理员自助弹窗、离线组保留提示 |
| `internal/backend/library_visibility_test.go`（新增） | 存储层：增删改、Patch 清空、持久化、清理、COW 并发（-race） |
| `internal/backend/library_filter_test.go`（新增） | 5 个端点过滤命中/未命中、ParentId 路径不过滤、无 DB 降级 |
| `internal/backend/admin_home_libraries_test.go`（新增） | 库列表端点与 TTL/离线回退、Patch 语义（缺席/null/空数组）、用户更新回显、删除联动、权限 403 |

### 修复：安装脚本与 SSH 菜单的多处致命与隐患问题

- **全新安装失败（`无法创建专用运行用户 eio` 后回滚）**：安装脚本先用 `groupadd` 建了同名组，随后 `useradd` 未带 `-g`，其默认行为是再建一个同名用户组，撞上已存在的组即失败（真实报错 `group eio exists - if you want to add this user to that group, use -g.` 被 `2>/dev/null` 吞掉，只显示笼统的"无法创建"）。现组已存在时显式传 `-g`，组不存在时仍由 `useradd` 自建
- **无版本参数一键安装卡在旧稳定版的校验环节**：V1.4.4 正式版发布前，不指定版本的安装会经 `releases/latest` 解析到 V1.4.3，而 `.sha256` 校验和产物自 V1.4.4-rc1 起才随 Release 发布——旧版 Release 无校验和可校验。现对 V1.4.3 及以下版本默认跳过完整性校验（输出一条明确警告），保证一键安装可用；V1.4.4-rc1 及以上版本仍强制校验
- **SSH 菜单改密码/改账号后服务崩溃循环（`open config/config.yaml: permission denied`）**：菜单以 root 运行，而服务以专用用户 `eio`（binary 部署）或 uid 1000（Docker 部署）运行。选项 8（改密码）经内置 `--reset-password` 重写 `config.yaml` 与 `tokens.json`、选项 9（改账号）经 `awk+mv` 重写 `config.yaml`，root 重写后文件属主变为 root，服务重启即因读权限被拒而崩溃循环。两层修复：
  - **二进制层（治本）**：`WriteFileAtomic` 以 root 运行时在 rename 前把原文件的 uid/gid 转移到临时文件，原子写不再改变属主——覆盖 `--reset-password` 与运行期全部落盘路径
  - **菜单脚本层（兼容已部署的旧版二进制）**：新增 `restore_ownership`，选项 8/9 与在线更新写入后按 systemd unit 的 `User=`（无 systemd 时退回目录属主）还原属主；Docker 模式还原为 `1000:1000`
- **SSH 菜单「在线更新（最新版）」会把预发布版本降级**：更新目标取自 GitHub `releases/latest`（不含预发布），V1.4.4 正式版发布前那是 V1.4.3——在 rc1 上执行更新会把二进制换回 V1.4.3。现更新前做版本比较（新增 `version_lt`，忽略 `V`/`v` 前缀与 `-rc` 后缀按点分段数值比较）：目标低于当前即拒绝（不降级），相同则提示已是最新；且安装脚本改为优先从**目标版本**的 Release 获取（与要装的版本配套、含该版本修复），磁盘旧副本仅作离线兜底，版本号显式传参不再二次解析
- **install.sh 对 standalone docker-compose 的兼容缺口**：脚本自己的 Compose 兜底安装路径装的是 standalone `docker-compose` 二进制，后续却无条件使用插件语法 `docker compose`，仅有 standalone 的机器上必然失败回滚。现与 SSH 菜单一致：`compose_cmd` 插件优先、standalone 兜底（构建/启动/回滚三处全部接入）
- **release-install.sh 在 Docker 部署上并行安装**：安装目录为 Docker 布局（有 docker-compose.yml、无二进制）且容器正在运行时，并行装二进制服务会抢 8096 端口——现检测到运行中的容器直接中止并给出指引；容器未运行则提示后继续（支持从 Docker 切换到二进制部署）
- **SSH 菜单改管理员账号的竞态**：选项 9 此前在服务运行中直接重写 `config.yaml`（运行中的服务可能用内存里的旧配置回写覆盖改动），且无论之前服务是否在跑都会被重启。现与选项 8 一致：先停服务再改，之前在跑才重启
- **杂项加固**：安装脚本回滚时清理**本次创建**的 `eio` 用户/组（安装前已存在的不动）；SSH 菜单卸载 binary 部署时删除专用运行用户与用户组；`get_admin_token` 的 awk 匹配收紧到 4 空格缩进的 `role` 字段，避免未来 tokens.json 出现嵌套对象时误取非管理员 token

**涉及文件（安装与菜单修复）**

| 文件 | 修改内容 |
|------|----------|
| `release-install.sh` | 组已存在时 `useradd` 显式 `-g`，修复全新安装必失败；新增 `version_lte` 版本比较，V1.4.3 及以下默认跳过 sha256 校验（旧 Release 无校验和产物）；Docker 部署检测（容器运行中中止）；回滚清理本次创建的用户/组 |
| `internal/backend/atomicfile.go` | `WriteFileAtomic` rename 前调用 `preserveOwner` |
| `internal/backend/atomicfile_owner_unix.go`（新增）/ `atomicfile_owner_windows.go`（新增） | 属主保留的平台实现（Windows 为空操作） |
| `internal/backend/atomicfile_owner_unix_test.go`（新增） | root 下跨用户属主保留的回归测试（非 root 自动跳过） |
| `emby-in-one-cli.sh` | 新增 `restore_ownership` 并接入选项 8/9 与二进制在线更新；新增 `version_lt` 降级拦截，选项 4 改为从目标版本取脚本并显式传参；选项 9 先停服务再改；卸载清理 `eio` 用户/组；`get_admin_token` awk 收紧 |
| `install.sh` | 新增 `compose_cmd`（插件优先/standalone 兜底），构建/启动/回滚三处接入 |

### 修复：透传（passthrough）功能专项审查

对透传客户端身份功能做了一次全链路审查（捕获、清洗、复合头解析、出站策略、持久化、串流/兜底/图片路径），核心链路确认无恙；以下为本次修复项：

- **出站头准备的死代码**：`prepareOutboundHeaders` 中"调用方已装好凭据头则只重清洗、不重建"的分支，是在删除 `Authorization` / `X-Emby-Authorization` / `X-Emby-Token` / `X-MediaBrowser-Token` **之后**才检查这四个头，恒为假、从未执行，注释描述的行为与实际不符。该分支连同只为它服务的 `explicitAuthHeader` / `sanitizeCompoundAuthorization` 一并删除。实际执行的重建路径行为不变（设备参数在删除前读取、凭据与 UserId 来自同一 `authSnapshot`），纯死代码清理
- **损坏的 `captured-headers.json` 会永久阻断身份持久化**：文件 JSON 解析失败后，此后的每次保存（读-改-写）都在同一处失败，直到人工删除文件才能恢复；现解析失败时记录告警并按空快照继续，下一次保存即把文件重写为合法内容（该文件只含设备字段、无凭据，丢弃安全）
- **持久化告警接线**：`NewClientIdentityServiceFromDetectedConfig` 此前固定传 nil logger，生产路径下身份持久化的 WARN 恒为静默；现接收 `NewApp` 已创建的 logger
- **防御分支的身份退化**：`doRequestOnce` 的 `headers == nil` 兜底分支此前传 nil 身份服务，passthrough 上游会在此分支退化为 Infuse 伪装身份；现改用进程级 `activeIdentityService()`（当前无调用方传 nil，纯防御加固）
- **一致性小项**：`RevokeToken` / `RevokeAllTokens` 调用 `DeleteCaptured` 补 nil 守卫（与 `RevokeTokensByUserID` 对齐）；`Clear()` 注明为测试专用（会永久脱离持久化）
- **确认两项行为为既定设计、本次未改动**：普通用户登录不捕获客户端身份（仅管理员登录采集，避免上游记录过多设备、固定身份防风控）；`HasCapturedHeaders` 只认"已验证"身份（token 级捕获不算，健康检查不会拿未验证身份反复撞上游登录）

**涉及文件（透传审查修复）**

| 文件 | 修改内容 |
|------|----------|
| `internal/backend/outbound_identity.go` | 删除恒假的 explicitAuthHeader 分支及 `explicitAuthHeader` / `sanitizeCompoundAuthorization` 两个死函数 |
| `internal/backend/identity_persistence.go` | 损坏捕获文件自愈（告警 + 空快照继续）；`newIdentityPersistenceFromDetectedConfig` 接收 logger |
| `internal/backend/identity.go` | `NewClientIdentityServiceFromDetectedConfig` 接收 logger；`Clear()` 标注测试专用 |
| `internal/backend/server.go` | 装配处向身份服务传入 logger |
| `internal/backend/upstream.go` | `headers == nil` 防御分支改用 `activeIdentityService()` |
| `internal/backend/auth_manager.go` | `RevokeToken` / `RevokeAllTokens` 的 `DeleteCaptured` 补 nil 守卫 |
| `internal/backend/identity_persistence_test.go` | 两个 corrupt-file 测试改写为自愈断言（保存成功 + 文件被修复为合法 JSON 且含新条目） |

---

## V1.4.3

发布日期：2026-04-27

> V1.4.3 为 V1.4.2 的补丁版本，重点修复代理模式下独立字幕流仍暴露上游 `api_key`、导致部分 Emby 客户端选择字幕后自动回退为“无字幕”的问题，并同步更新对外版本号。

### Bug 修复

- 修复代理模式下 `PlaybackInfo` 返回的 `MediaStreams[].DeliveryUrl` 仅重写 item / `MediaSourceId`、却保留上游 `api_key` 的问题：现在会统一替换为代理 token，避免客户端后续拉取独立字幕流时因鉴权失败而自动取消字幕选择
- 修复 `.ass` 外挂字幕在部分 Emby 客户端中选择后立即回退为“无字幕”的问题；同类走 `/Subtitles/.../Stream.xxx` 独立字幕流链路的格式（如 `.ssa`、`.srt`、`.vtt` 等）也一并受益

### 测试与验证

- 已 fresh 通过以下 Go 定向测试：
  - `go test ./internal/backend -run 'TestPlaybackInfoAndMasterPlaylistProxy|TestPlaybackInfoRewritesSubtitleDeliveryURLForASSTracks|TestSubtitlePathResolvesMediaSourceID|TestVideoStreamFailsExplicitlyWhenMediaSourceTargetServerIsUnavailable' -count=1`

### 文档与版本同步

- `README.md` / `README_EN.md`：当前版本与推荐部署版本同步更新为 **V1.4.3**
- `docker-compose.yml` / `install.sh` / `emby-in-one-cli.sh`：默认构建版本与 CLI 展示版本同步更新为 **V1.4.3**
- `Update Plan.md`：当前稳定版本同步更新为 **V1.4.3**

---

## V1.4.2

发布日期：2026-04-20

> V1.4.2 为 V1.4.1 的补丁版本，重点修复播放状态双写对上游失败过度敏感的问题，并收紧跨服 `MediaSourceId` 的流路由行为，补充 PlaybackInfo 诊断日志。

### Bug 修复

- 修复普通用户标记已播放 / 未播放时，本地 `WatchStore` 状态更新会被上游 `UserData` HTML / 502 错误连带阻断的问题：本地 Played 状态现可独立落盘，不再依赖上游成功
- 修复 `WatchStore.MarkPlayed()` 仅执行 `UPDATE`、在无现有记录时无法创建播放状态的问题：现已改为 UPSERT，可直接写入首条 Played/Unplayed 记录
- 修复 stream 路径中 `MediaSourceId` 明确指向其他上游但目标服务器不可用时，代码仍可能继续沿用原服务器尝试请求的问题：现改为显式返回 `Target media source server is unavailable`
- 为 `PlaybackInfo` 增加按实例失败日志，记录具体失败的上游服务器与原始 item id，便于定位 `all upstream requests failed` 的真实来源

### 测试与验证

- 已 fresh 通过以下 Go 定向测试：
  - `go test ./internal/backend -run 'TestWatchStoreMarkPlayedUpsertsWithoutPriorRecord|TestUserDataPlayedStillUpdatesLocalStateWhenUpstreamFails|TestVideoStreamFailsExplicitlyWhenMediaSourceTargetServerIsUnavailable|TestPlaybackInfoAndMasterPlaylistProxy|TestAdminUpstream(Create|Update)PassthroughWithoutCapturedHeadersDoesNotCallUpstream|TestPassthrough(Reconnect|AuthErrorRecovery)WithoutCapturedHeadersDoesNotCallUpstream' -count=1`

---

## V1.4.1

发布日期：2026-04-18

> V1.4.1 为 V1.4.0 的补丁版本，重点修复 UA 伪装与 passthrough 身份透传安全问题，并修正源码仓库 Docker 构建上下文缺失导致的安装失败。

### Bug 修复

- 修复 `custom` UA 伪装模式仅在管理面板可配置、但未真正作用于后端链路的问题：管理 API、配置持久化、运行时请求头生成、登录认证、健康检查、图片代理与流媒体代理现已全部接通；再次编辑上游服务器时也会正确回填已保存的自定义字段
- 修复源码仓库 Docker 安装在 builder 阶段构建失败的问题：builder 现会显式复制 `public/` 目录参与 Go 编译，避免出现 `package emby-in-one/public is not in std` 错误
- 修复 passthrough 模式下剩余的主动登录入口仍可能以 `infuse-fallback` 身份触碰上游的问题：手动“重连上游”和 401/403 后自动恢复登录现已在无真实客户端身份时安全跳过，避免再次以 `Infuse` 身份误碰上游服务器

### 文档与版本同步

- `README.md` / `README_EN.md`：补充 `custom` 模式当前真实行为说明，并补充源码仓库 Docker 构建上下文要求
- `Update.md`：按补丁版本新增独立的 V1.4.1 条目，保留原始 V1.4.0 发布内容
- 对外显示版本统一更新为 **V1.4.1**

---

## V1.4.0

发布日期：2026-04-13

> V1.4.0 在 V1.3.0 Go 后端基础上新增多用户管理、独立观看历史、并发播放数限制、内容权限过滤、SSH 面板在线更新、管理面板版本号显示和角色权限体系，同时修复了多个稳定性和前端交互问题。

### 新功能：多用户管理

- **UserStore**：基于 SQLite（与 IDStore 共享 `data/mappings.db`）存储用户数据，使用参数化查询防止 SQL 注入，内存缓存加速查询
- **角色系统**：管理员（admin）和普通用户（user）两种角色。管理员拥有全部权限，普通用户仅能访问被分配的服务器
- **认证流程**：三步认证链（管理员匹配 → UserStore 认证 → 401 拒绝），使用 scrypt 密码哈希
- **Token 扩展**：Token 携带 Role 和 AllowedServers 字段，在每次 API 请求中自动过滤可访问的服务器
- **管理 API**：`GET/POST/PUT/DELETE /admin/api/users`，仅管理员可访问（`requireAdmin` 中间件）
- **管理面板**：新增「用户管理」页面，支持创建、编辑、启用/禁用、删除用户，可视化配置可访问服务器
- **SSH 面板**：新增菜单项 12-14，支持查看用户列表、添加用户、删除用户

### 新功能：独立观看历史

由于所有分发用户共享上游 Emby 账户，上游观看进度/已播放/收藏是共享的。V1.4 新增基于本地 SQLite 的独立观看历史系统：

- **管理员**保持上游行为不受影响
- **普通用户**的观看进度、已播放状态、收藏、继续观看和接下来观看完全隔离在本地数据库中
- 所有播放事件和用户操作**双写**至上游服务器和本地数据库
- 播放完成（进度 ≥ 90%）自动标记为"已看"
- 删除用户时自动清除其本地观看数据
- 首次播放某项目时自动从上游获取元数据以支持 NextUp 计算

### 新功能：并发播放数限制

- 每台上游服务器可独立配置最大并发播放数 `maxConcurrent`
- **PlaybackLimiter**：内存中跟踪每个 (用户ID, 服务器索引) 的播放状态
- 播放中和进度上报时自动刷新心跳，3 分钟无心跳自动释放占用
- 管理员豁免 `maxConcurrent` 限制
- 超出限制时返回 `429 Too Many Requests`

### 新功能：内容权限过滤

- 普通用户只能看到和播放被分配服务器上的内容
- `allowedClients(reqCtx)` 根据用户权限过滤在线客户端
- `isServerAllowed(reqCtx, serverIndex)` 单服务器权限检查
- 覆盖所有内容路由：UserViews、Items、搜索、媒体库、PlaybackInfo、流代理、Session 等
- MediaSource 服务器切换时额外验证目标服务器权限

### 新功能：聚合宽恕期与后台补全

搜索和媒体聚合不再阻塞等待所有上游服务器响应——引入宽恕期机制，快速服务器的结果即时返回，慢速服务器在宽恕期窗口内继续汇入：

- **三分离可配置宽恕期**：`searchGracePeriod`（搜索聚合，默认 3000ms）、`metadataGracePeriod`（元数据获取，默认 3000ms）、`latestGracePeriod`（最新添加，默认 0=等待所有服务器），管理面板超时设置区域可实时调整
- **通用聚合框架**：新建 `aggregation.go` 封装 `aggregateUpstreams()` 统一处理多上游扇出、宽恕期等待、结果合并
- **后台静默补全**：宽恕期超时后，后台 goroutine 继续收集剩余服务器结果并写入 ID 映射，不阻塞客户端响应，确保数据完整性
- **元数据多实例并行获取**：`handleUserItemByID` 的多实例元数据获取从顺序改为并行 goroutine + 宽恕期，减少请求延迟叠加

### 新功能：管理面板版本号显示

管理面板侧边栏底部显示当前运行版本号（如 `Emby-In-One v1.4.0`），便于快速确认版本。版本号通过编译时注入，支持 `--version` 命令行标志。向后兼容 V1.3.0 旧二进制（不返回 version 字段时不渲染）。

### 安全增强

- **参数化 SQL 查询**：UserStore 使用 `prepare` + `bindAll` + `step` 参数化查询，防止 SQL 注入。移除 `sqlEscape` 函数
- **Token 过期内存清理**：`save()` 遍历 Token 时，同时从内存中删除过期条目
- **防御性权限检查**：`reqCtx == nil` 或 `ProxyUser == nil` 时返回 false / 空列表，防止上下文缺失导致越权
- **并发限制防绕过**：通过聚合搜索选择不同服务器片源时，服务器切换前重新检查 `PlaybackLimiter.TryStart`
- **Admin API CORS 同源检查加固**：管理 API 的 CORS 同源检查改为仅使用 `r.Host`，防止通过 `X-Forwarded-Host` 伪造绕过
- **批量 ID 查询大小限制**：批量 `?Ids=` 查询参数新增 2000 个上限，防止恶意超大请求消耗资源
- **SSH 面板 JSON 注入修复**：SSH 管理菜单中用户名/密码直接拼接到 curl JSON 请求体的安全隐患，已通过 `json_escape()` 转义函数修复
- **UA 透传仅限管理员**：`passthrough` 模式下普通用户登录时不再捕获客户端 UA 标识（`SetCaptured`），仅管理员登录时采集，防止普通用户覆盖管理员已捕获的身份信息

### 安全审计修复

基于完整代码安全审计的修复，共修补 4 项漏洞：

- **密码验证明文回退移除**（HIGH）：`VerifyPassword()` 在存储的密码不是 scrypt 哈希格式时，原先回退到明文常量时间比较。虽然 `ensureAdminPasswordHashed()` 在启动时已将明文密码转为哈希，但此回退路径属于纵深防御缺失。修复后 `VerifyPassword()` 在存储密码不匹配 scrypt 格式时直接返回 `false`
- **代理测试 SSRF 防护**（CRITICAL）：`handleAdminProxyTest` 的 `targetUrl` 参数仅校验 `http(s)://` 格式，未限制为外部地址。已认证管理员可令代理向任意内网地址发请求（如云实例元数据 `169.254.169.254`）。新增 `isPrivateOrReservedIP()` 函数，DNS 解析后检查 `IsLoopback/IsPrivate/IsLinkLocalUnicast/IsUnspecified`，拦截私有/保留地址
- **IP 欺骗绕过登录限速**（HIGH）：`clientIP()` 原先无条件信任 `X-Real-IP` / `X-Forwarded-For`，攻击者可伪造 IP 绕过限速。新增 `server.trustProxy` 配置项（默认 `false`），仅在 `trustProxy: true` 时才信任代理头。**部署在反向代理后的用户需在 `config.yaml` 的 `server` 段添加 `trustProxy: true`**
- **限速器内存耗尽 DoS**（HIGH）：`loginRateLimiter.attempts` map 无容量上限，结合 IP 欺骗可无限增长导致内存耗尽。新增 10000 条上限（`loginMaxTrackedIPs`），超出容量时拒绝新 IP 登录请求

### Bug 修复

- 修复 `custom` UA 伪装模式仅在管理面板可配置、但未真正作用于后端链路的问题：管理 API、配置持久化、运行时请求头生成、登录认证、健康检查、图片代理与流媒体代理现已全部接通；再次编辑上游服务器时也会正确回填已保存的自定义字段
- 修复源码仓库 Docker 安装在 builder 阶段构建失败的问题：builder 现会显式复制 `public/` 目录参与 Go 编译，避免出现 `package emby-in-one/public is not in std` 错误
- 修复 passthrough 模式下剩余的主动登录入口仍可能以 `infuse-fallback` 身份触碰上游的问题：手动“重连上游”和 401/403 后自动恢复登录现已在无真实客户端身份时安全跳过，避免再次以 `Infuse` 身份误碰上游服务器
- 修复跨服务器播放时"继续观看"记录不更新：`translateSessionBodyIDs` 重写为独立解析每个 ID，目标服务器优先级改为 ItemId → MediaSourceId → PlaySessionId → ActiveStream
- 修复前端管理面板交互失效：旧 Token 加载时自动迁移 Role；`api()` 检查 `response.ok`；处理 204 无 body 情况；所有 async 方法添加 try-catch
- 修复前端网络代理检测显示 undefined：后端统一错误响应格式，前端添加 undefined 兜底
- 修复 `install-release.sh` 中 `curl` 命令缺少超时参数
- 修复选择保留配置和数据的卸载选项时，`find` 命令会意外删除整个项目目录
- 修复SSH 面板输出中 ANSI 颜色转义序列未渲染为颜色
- 修复SSH 面板所有交互式输入中退格键不会删除字符，而是输出 `^H`
- 修复管理面板代理连通性测试在上游返回 403（如 Cloudflare 拦截）时误报"连通失败"：改为只要收到 HTTP 响应即视为连通成功
- 修复 Docker 模式下"下载指定版本"下载 Release 二进制而非重建镜像的问题：拆分为 Binary/Docker 双模式下载安装路径
- 修复观看进度 UPSERT 仅更新 `position_ticks` 而未更新 `played` 和 `is_favorite`，导致已完成剧集被进度事件重置为"未看"并反复出现在 Resume 列表
- 修复子用户无本地观看记录时上游管理员的 `Played/IsFavorite/PlaybackPositionTicks` 泄露至普通用户页面——无记录时主动清除上游 UserData
- 修复 `GET /Items/{itemId}` 单条目路由缺少观看状态叠加调用，导致详情页显示上游管理员的观看标记
- 修复 Resume 首页同一部剧集显示多集：新增 SQL 窗口函数系列级聚合（`ROW_NUMBER() OVER PARTITION BY series_name`），每部剧集只保留最近一集进度
- 修复启动时脏数据（播放进度 ≥ 90% 但 `played` 仍为 0）导致 Resume 列表膨胀：启动时自动幂等迁移修正
- 修复管理面板普通用户可登录空白界面：`doLogin()` 增加 `/admin/api/status` 权限验证，非管理员提示并退出
- 修复 Passthrough 模式首次登录使用 Infuse 伪装身份被持久化，导致后续设备受限服务器全部 403：`recordSuccessfulIdentity()` 排除 `infuse-fallback` 来源
- 修复管理员浏览器登录时浏览器 UA 污染透传身份缓存：添加 `hasPassthroughIdentity` 前置检查
- 修复管理面板不显示上游节点地址：`handleAdminStatus` 字段名 `host` → `url` 与前端模板对齐
- 修复上游服务器离线/断开/删除后，以该服务器为元数据源的内容返回 404"找不到项目"：`resolveRouteID()` 和 `resolveFallbackTarget()` 增加 OtherInstances 回退，自动路由到持有相同内容的在线服务器
- 修复上游服务器离线后普通用户的"继续观看"和"接下来观看"全部消失：`enrichWatchItems()` 和 `handleLocalNextUp()` 新增离线重映射逻辑，通过 IDStore 查找在线替代服务器获取元数据

#### 稳定性修复

- 修复 ID 映射中 `activeStreamServer` 内存泄漏：过期条目未被清理，长时间运行后无限累积。已补充 TTL 淘汰逻辑
- 修复客户端身份持久化数据丢失：JSON 文件损坏时覆盖写入导致数据清零。已改为遇到错误时中止写入
- 修复数据库操作错误静默忽略：关键数据库操作失败时不记录日志。已补充条件日志输出
- 进行了高聚合代码的拆分，保证项目易读性和易维护性
- 新增 `install-release.sh` 中 `systemctl` 可用性检查，不可用时提示用户手动启动
- 增强 `go_install.sh` 密码生成鲁棒性：初始熵从 12 字节增加到 24 字节，确保截取密码长度充足

### Passthrough 延迟登录

`passthrough` 模式的上游不再在 `LoginAll()` 启动时使用 Infuse 身份尝试登录。新增 `HasCapturedHeaders()` 方法检测是否已有捕获的客户端身份，无已捕获身份时跳过登录。上游保持 Offline 状态直到真实客户端连接后自动完成认证，避免在上游 Emby 产生虚假 Infuse 设备记录。

### SSH 管理菜单增强

#### CLI 双模式部署

SSH 管理菜单新增 Binary/Docker 自动检测。所有操作（启动/停止/重启/更新/状态/日志/卸载/用户管理）自动分发到 systemd 或 Docker Compose 对应命令。

- **Binary 模式更新**：下载并执行 `release-install.sh`，自动停止/升级/重启 systemd 服务
- **Docker 模式更新**：源码重建流程——下载最新源码 → 替换源码（保留 config/data/log）→ 重建镜像 → 重启容器
- **Binary 模式状态**：显示 systemd 运行状态、PID、内存占用、运行时长、监听端口
- **菜单显示版本号**：标题栏显示当前版本号

#### CLI 自替换安全修复

修复 `do_update()` 使用 `cp` 直接覆盖正在执行的脚本导致 bash 懒读取出错的问题。改为 temp + `mv` 原子替换模式，`mv` 在同一文件系统上执行 `rename()` 系统调用，运行中的 bash 进程仍持有旧 inode 的文件描述符，可安全读完当前脚本。

---

## V1.3.1
发布日期：2026-04-02

> V1.3.1 针对部分客户端出现间歇性断线/401 的问题，对代理 Token 策略和上游认证恢复机制进行了改进。

### Token 永不过期
- 代理 Token 不再有 48 小时硬性过期限制，改为**永不过期**
- Token 仅在以下场景被撤销：用户主动登出、管理员修改密码、CLI `--reset-password`
- 修复 Yamby TV 等长时间后台挂起的客户端每 48 小时被强制 401 的问题

### 上游认证自动恢复
- 当上游服务器返回 401/403（非登录路径）时，代理自动触发异步重新登录
- 30 秒防抖：短时间内大量 401 不会导致登录风暴
- 登录路径本身的 401 不会触发恢复（避免死循环）
- 修复上游 Token 过期后需要手动重连的问题

### 密码修改安全增强
- 管理面板修改密码后，自动撤销所有已签发的代理 Token（要求所有客户端重新登录）
- CLI `--reset-password` 同步清除 tokens.json 中的所有会话

### 测试与维护
- 修复 `distribution_test.go` 中 `repoRootPath()` 路径层级错误
- 修复 `TestAdminHTMLSaveServerHandlesUpstreamErrors` 测试断言与实际 HTML 不匹配
- 导出 `TokenFileMode()` 确保 CLI 与核心模块使用一致的文件权限策略

---

## V1.3 (Pre-release)
发布日期：2026-03-30

> V1.3 将后端从 Node.js 重构为 Go，性能与并发处理能力大幅提升。以下为相对 V1.2.1 的新增功能与改进。

### 架构升级
- Go 后端取代 Node.js 实现，并发处理能力大幅提升，SQLite 持久化 ID 映射支持重启恢复
- 多服务器请求改为并行（goroutine），聚合延迟取决于最慢服务器而非所有服务器之和

### 新功能
- 4 级元数据优先级选择：priorityMetadata 标记 → 中文简介 → 更长简介 → 服务器顺序
- UA 伪装新增 custom 模式，可独立配置全部 5 个 Emby 身份标识字段（旧版仅支持 infuse/none）
- SSH 管理菜单：支持服务管理、账号管理、系统维护、更新服务
- 登录速率限制：连续 5 次失败锁定 IP 15 分钟，支持反向代理 IP 识别
- 优雅关机：收到 SIGINT/SIGTERM 信号后先排空活动连接再退出
- 搜索分页支持 StartIndex/Limit 参数

### 安全增强
- 请求体大小限制（2MB，超限返回 413）
- 配置文件权限收紧（0o600，防止其他用户读取密码）

### 管理工具改进
- 管理面板全面汉化
- SSH 面板现代化重写，新增更新服务功能
- 代理池管理面板支持连通性测试

---

## V1.2.1
发布日期：2026-03-29

### Bug 修复
- 修复港机/境外服务器 Docker 构建失败（exit code 100）：改为先尝试官方 Debian 源，失败再回退阿里云镜像
- 修复 --reset-password 命令行重置密码无效：saveConfig() 改为返回 Promise，等待磁盘写入后再退出
- 修复多服务器搜索结果仅显示第一个服务器内容：/Search/Hints 改为交错合并 + TMDB/标题去重

---

## V1.2

发布日期：2026-03-23

---

## 稳定性修复

### 搜索进入剧集时的观看历史隔离

修复通过搜索进入聚合剧集时，系列级观看历史混入多个上游服务器进度的问题。

- `GET /Users/:userId/Items/Resume?ParentId=...` 改为“主实例优先，顺序回退”
- `GET /Shows/NextUp?SeriesId=...` 改为“主实例优先，顺序回退”
- 当主实例返回了不属于当前剧集的条目时，会先过滤，再继续尝试同剧的下一实例
- 不再出现搜索进入剧集后把多个服务器的观看进度排在一起，导致集数重复或倒排（如 `2,1,2,3`）的情况

### HLS 代理清单重写修复

修复代理模式下 HLS 清单被重写为 `localhost` 绝对地址的问题，避免反向代理或公网域名部署时播放失败。

- `rewriteM3u8()` 改为输出代理相对路径，而不是 `http://localhost:<port>`
- 保留 `api_key` 替换逻辑，但不再向客户端暴露 `localhost` 或上游域名
- 代理模式下更适合直连、反向代理和公网域名部署场景

### 跨服附加实例关系持久化

修复 `otherInstances` 仅保存在内存中、重启后丢失的问题。

- 新增 SQLite 表 `id_additional_instances`
- `associateAdditionalInstance()` 现在同时写入内存和 SQLite
- 启动时自动恢复附加实例关系
- 重启后仍能保留多版本 `MediaSources`、同剧 fallback 与附加实例可见性

### 上游配置草稿验证

修复管理面板新增/编辑上游服务器失败后污染运行时配置的问题。

- 新增上游：先构造草稿并验证登录成功，再写入 `config.upstream` 与 `upstreamManager.clients`
- 编辑上游：先复制旧配置生成 draft，通过验证后再原子替换
- 失败时不再留下脏内存配置，也不会在后续 `saveConfig()` 时被意外落盘

## 安全修复

### Passthrough 客户端身份按 Token 隔离

修复 passthrough 模式下所有设备共享同一份已捕获客户端身份的问题。

- `captured-headers` 从全局单槽改为 `token -> headers` 映射
- 当前请求无实时客户端头时，仅允许回退到“当前 token 对应”的已捕获身份
- 登出、Token 撤销、Token 过期时同步清理对应 captured headers
- 避免多设备、多用户场景下 UA / 设备信息串线

### Admin API CORS 真正同源化

修复 `/admin/api/*` 反射任意 `Origin` 的问题。

- Admin API 不再反射任意来源的 `Access-Control-Allow-Origin`
- 管理面板接口回归真正的 same-origin 策略
- 普通 Emby 客户端接口仍保持宽松 CORS 兼容性

## 文档更新

- `README.md` 同步补充本次 HLS、Passthrough、持久化与 Admin 安全修复说明
- `README_EN.md` 同步补充本次 HLS、Passthrough、持久化与 Admin 安全修复说明
- 两份 README 中的 passthrough、HLS、ID 持久化描述已更新为当前实现

## 本次涉及文件

| 文件 | 修改内容 |
|------|----------|
| `src/utils/series-userdata.js` | 系列级用户态选择 helper |
| `src/routes/items.js` | 修复带 `ParentId` 的 `Resume` 聚合逻辑 |
| `src/routes/library.js` | 修复带 `SeriesId` 的 `NextUp` 聚合逻辑 |
| `src/utils/stream-proxy.js` | HLS 清单改为相对路径重写 |
| `src/routes/streaming.js` | 移除 `localhost` HLS 重写依赖 |
| `src/utils/captured-headers.js` | 改为 token 级客户端头隔离 |
| `src/emby-client.js` | passthrough 头优先级调整 |
| `src/routes/users.js` | 登录成功后按 token 捕获客户端头 |
| `src/auth.js` | Token 撤销/过期时清理 captured headers |
| `src/routes/admin.js` | 上游草稿校验提交流程 |
| `src/id-manager.js` | 附加实例关系持久化到 SQLite |
| `src/utils/cors-policy.js` | 新增 Admin/客户端分级 CORS 策略 |
| `src/server.js` | 接入新的 CORS 与请求上下文逻辑 |
| `tests/routes/items.resume-series.test.js` | `Resume` 回归测试 |
| `tests/routes/library.nextup-series.test.js` | `NextUp` 回归测试 |
| `tests/utils/stream-proxy.test.js` | HLS 重写测试 |
| `tests/utils/captured-headers.test.js` | passthrough token 隔离测试 |
| `tests/routes/admin.upstream-draft.test.js` | Admin 草稿提交流程测试 |
| `tests/id-manager.persistence.test.js` | `otherInstances` 持久化恢复测试 |
| `tests/utils/cors-policy.test.js` | Admin CORS 策略测试 |
| `README.md` | 同步更新功能与实现说明 |
| `README_EN.md` | 同步更新功能与实现说明 |

---

## V1.1

发布日期：2026-03-23

---

## 安全增强

### 管理员密码哈希存储

管理员密码不再以明文形式存储在 `config.yaml` 中。系统现使用 Node.js 内置 `crypto.scryptSync` 算法进行加盐哈希处理。

- 当前默认 Go 后端会在**服务启动时**自动将明文密码迁移为哈希格式，无需等待首次登录
- 使用 `crypto.timingSafeEqual` 进行安全的常量时间比较，防止时序攻击
- 每次哈希使用 16 字节随机盐，格式为 `salt:hash`

### Token 过期与撤销机制

代理认证 Token 现具有 48 小时有效期，超时后自动失效。

- `validateToken` 增加 TTL 校验，过期 Token 自动清除
- 持久化保存时过滤已过期 Token，避免 `tokens.json` 无限膨胀
- 新增 `revokeToken` 方法，支持主动撤销 Token
- 新增 `POST /admin/api/logout` 登出端点

### 密码修改安全验证

通过管理面板修改管理员密码时，现需提供当前密码进行身份确认。

- `PUT /admin/api/settings` 接口在检测到密码修改请求时，要求携带 `currentPassword` 字段
- 当前密码验证失败返回 `403 Forbidden`
- 新密码自动以哈希格式存储，无需额外处理
- 管理面板已同步更新，密码输入框下方动态显示「当前密码（验证）」输入框

### 配置文件写入保护

`saveConfig` 函数引入 Promise 链序列化机制，防止并发写入导致配置文件损坏。

- 多个管理操作（添加服务器、修改设置等）同时触发时，写入操作按队列顺序依次执行
- 写入失败时捕获异常并记录日志，不影响服务运行

### Redirect 模式安全提示

在管理面板中选择「直连模式 (302)」时，新增可视化安全警告。

- 全局设置和单服务器设置中的播放模式选择器均已添加警告
- 明确告知管理员：直连模式会将上游服务器的 Access Token 暴露在重定向 URL 中

---

## 访问控制

### Fallback 路由认证加固

兜底路由（未匹配到特定路由的请求）现要求有效的代理认证 Token。

- 此前未认证请求可通过 Fallback 路由直接转发至上游服务器
- 现由 `requireAuth` 中间件拦截，未认证请求返回 `401 Unauthorized`

### CORS 策略分级

Admin API 和 Emby 客户端路由采用差异化 CORS 策略。

- `/admin/api/*` 路径：仅允许同源请求，`Access-Control-Allow-Origin` 设为请求来源
- 其他 Emby 客户端路由：保持 `Access-Control-Allow-Origin: *`，确保各类 Emby 客户端兼容

---

## 稳定性修复

### ID Manager 迭代删除修复

修复 `removeByServerIndex` 在迭代 Map 时同时删除元素可能跳过条目的问题。

- 改为先收集所有待删除的 key，再统一执行删除操作
- 确保删除上游服务器时所有关联的 ID 映射被完整清理

### Admin 端点边界校验完善

- `POST /api/upstream/:index/reconnect`：新增索引范围检查，越界返回 `404`
- `POST /api/upstream/reorder`：新增 `fromIndex` / `toIndex` 范围检查，越界返回 `400`
- `POST /api/upstream`：新增 URL 协议校验，仅允许 `http://` 和 `https://` 前缀

### PlaySession 定时清理

`playSessions` Map 新增 30 分钟周期性清理，独立于请求触发。

- 此前仅在注册新 PlaySession 时附带清理过期条目
- 现通过 `setInterval` 主动清理，使用 `.unref()` 不阻止进程退出
- 防止长时间无新播放请求时过期 Session 持续占用内存

---

## 性能优化

### 日志文件级别调整

文件日志 transport 默认级别从 `debug` 调整为 `info`，大幅减少生产环境日志文件体积。

- 支持通过环境变量 `FILE_LOG_LEVEL` 自定义文件日志级别
- 控制台日志级别不变，仍由 `LOG_LEVEL` 环境变量控制（默认 `info`）

### ID 重写器内存优化

`rewriteResponseArray` 中的循环引用检测 Set 改为按 item 隔离创建。

- 此前所有 item 共享一个 `seen` Set，导致前序 item 的对象引用无法被 GC 回收
- 现每个 item 使用独立 Set，处理完即可释放，降低大型响应的峰值内存占用

### BufferTransport 防重复注册

`createAdminRoutes` 中的 Winston BufferTransport 添加重复检测守卫。

- 通过检查现有 transport 的构造函数名称避免重复添加
- 防止热重载等场景下产生重复日志条目

### Dockerfile 多阶段构建

Docker 镜像改为两阶段构建，运行时镜像不再包含编译工具链。

- **builder 阶段**：安装 `build-essential`、`python3`、`g++`、`make`，编译 `better-sqlite3` 等原生模块
- **runtime 阶段**：基于干净的 `node:20-slim`，仅拷贝编译好的 `node_modules` 和源码
- 最终镜像体积显著减小

---

## 修改文件清单

| 文件 | 修改内容 |
|------|----------|
| `src/auth.js` | 密码哈希、Token TTL、撤销机制 |
| `src/config.js` | 写入队列序列化 |
| `src/server.js` | CORS 分级策略、传递 authManager |
| `src/routes/admin.js` | 登出端点、密码验证、URL 校验、边界检查、Transport 防重 |
| `src/routes/fallback.js` | 添加 requireAuth |
| `src/routes/playback.js` | playSessions 定时清理 |
| `src/id-manager.js` | 迭代删除修复 |
| `src/utils/logger.js` | 文件日志默认级别调整 |
| `src/utils/id-rewriter.js` | seen Set 按 item 隔离 |
| `public/admin.html` | Redirect 警告、当前密码验证框 |
| `Dockerfile` | 多阶段构建 |

---

## 升级说明

### 从 V1.0 升级

1. **密码自动迁移**：当前默认 Go 后端会在服务启动时自动将 `config.yaml` 中的明文密码转换为哈希格式，无需等待首次登录。
2. **已有 Token 过期**：升级后已发放的 Token 将在 48 小时后自动失效，需重新登录。
3. **Docker 用户**：重新构建镜像即可（`docker compose build && docker compose up -d`），镜像体积会明显减小。
4. **日志级别**：文件日志默认降至 `info`，如需调试级别日志，设置环境变量 `FILE_LOG_LEVEL=debug`。
5. **无破坏性变更**：所有 Emby 客户端接口行为保持不变，升级对终端用户透明。
