# FleetDeck — 实现计划

> 状态:已实现(Phase 0-6 全部完成)。本文档是设计真源;运行/验证细节见 `AGENTS.md`,部署见 `docs/DEPLOYMENT.md`,路线图见 `ROADMAP.md`。

## 当前状态速览

**已实现**(与 ROADMAP.md 的 Shipped 一致):协议单一真源 + schema/TS 生成、goose 迁移 16 版、hub(REST + 双 WS + node 认证 + 离线级联)、多用户认证(admin/user 角色 + bcrypt + Bearer 会话 + 用户↔节点绑定与子树继承,见 §3.6)、node daemon、node 离线事件缓冲(`FLEETDECK_EVENT_BUFFER_DIR`,WAL 落盘 + FIFO 重放,见 §3.7)、Redis 读缓存(`FLEETDECK_REDIS_URL`,token/任务列表,显式失效 + TTL 兜底,见 §3.8)、fake + ACP 共享 adapter(codex / claude / opencode / pi / omp)、4 状态看板 + todo 单向镜像、实时会话(流式/历史/断线补齐/直链)、权限结构化选择器、form elicitation、fs/terminal workspace 沙箱、任务标题模糊搜索(pg_trgm)、PATCH 状态机及取消审计(`cancelled_at`)、任务生命周期(待办/启动、归档、完成会话可续跑、完成门,见 §3.10)、MCP 自查询工具(6 个)、Token 统计(分模型/汇总)、移动端适配、任务通知(见 §3.11)、无障碍(键盘可达 + 双主题)、Web 多语言(en + zh-CN,见 §3.9)、Docker Compose 部署(含 Traefik)、Go + web 测试套件。

**未实现**(详见 §5):子任务反向写回 agent;另:自定义 pi bridge 为**弃用方案**(由 `pi-acp` 取代,见 §3.4)。

## 1. 目标

一个 Web 控制面,用来管理分布在多台机器(node)上的 AI agent 会话:

- 每个 node 有多个工作空间(workspace)
- 每个工作空间是一个看板(board)
- 看板上的任务是「一次 agent session」,有 4 种状态:等待中 / 运行中 / 完成 / 等待用户响应
- 任务有多个子任务(subtask),子任务 = 该 agent session 的 todo,实时同步
- 实时看到任务进度,点开任务能进入会话(聊天、流式输出、可回复)
- 支持多种 agent:pi-agent、codex、opencode、claude 等(通过 adapter 抽象)

## 2. 架构总览

```
             ┌────────────────────────────────────────────┐
             │  Hub (Go :7710)                            │  控制面:唯一真源
             │  ├─ 嵌入式 Web UI(React + antd + Refine)  │  看板 / 会话 / 权限选择器
             │  ├─ HTTP API + WS(web 订阅)               │
             │  ├─ WS(node 注册/命令/事件)                │
             │  └─ Postgres (fleetdeck)                   │
             └──────┬──────────────────────┬──────────────┘
                    │ WS(出站)             │ WS(出站)
          ┌─────────▼────┐        ┌────────▼────────┐
          │ Node(本地)   │        │ Node(本地)      │
          │ + ACP adapter│        │ + fake adapter  │
          │ (codex/claude│        │   (测试用)      │
          │  /opencode/π)│        └─────────────────┘
          └──────────────┘
             MCP server(cmd/fleetdeck-mcp,stdio 二进制)
             —— 由 agent 在本机拉起,经 hub REST 自查询,不监听端口

  开发态另起 vite dev server(:7711),/api 与 /ws 代理到 hub;
  部署态 UI 由 hub 直接服务(同一端口/同源),SPA 也可独立部署到任意静态服务器。
```

**hub-and-spoke**:hub 是唯一真源(Postgres)。node 是跑在目标机器上的 daemon,通过 WS 连到 hub。web 只与 hub 通信,不直接接触 node。这样任意数量的 node 都能被同一个 hub 管理。MCP server 是 stdio 程序(无 `:7717` 服务),由 agent 自己拉起。

## 3. 核心设计决策

### 3.1 技术栈

| 层       | 选择                      | 说明                                |
| -------- | ------------------------- | ----------------------------------- |
| 后端     | Go 1.27                   | hub + node 都是 Go                  |
| 前端     | React + TypeScript + Vite | 看板 UI                             |
| 数据库   | Postgres                  | goose 迁移,sqlc 生成查询            |
| 实时     | WebSocket                 | hub↔web、hub↔node 两条 WS 通道      |
| 协议     | Go struct 单一真源        | 导出 JSON Schema → web 生成 TS 类型 |
| 进程管理 | devenv + process-compose  | `devenv up` 起 hub/node/web         |

### 3.2 数据模型

```
node        (id, name, host, status, agent_types, default_adapter, version, token_hash, machine_id?, last_seen_at)
workspace   (id, node_id, name, path, created_at)          -- 1:1 看板,不另设 board 表
task        (id, workspace_id, title, prompt, status, agent_type,
             session_id?, sort_order, cancelled_at?, created_at, updated_at)
subtask     (id, task_id, title, status, external_id?, sort_order)  -- external_id = agent todo id
session     (id, task_id, node_id, agent_type, external_session_id?, status, created_at, ended_at)
event       (id, session_id, type, payload_json, seq, ts)   -- 事件流:仅状态类事件(状态/用量/ask 出现),不含正文
```

**隐私存储模型(会话内容不落服务端)**:会话正文(消息、delta)不进 Postgres。运行中会话的权威
transcript 是 **node 本地内存缓存**(`internal/node/transcript.go`,24h TTL):user prompt、完整
assistant 消息、tool call 和进行中回合的流式正文按到达顺序写入,随后才上报 hub。浏览器打开/刷新
运行中会话时,`GET /api/sessions/{id}/messages` 经 `session.transcript_req/resp` 向 node 取缓存
(重启 hub 也不丢),tool call 作为 `role=tool` 的一等行按稳定 id 原地更新。已结束会话通过 node 按需
replay agent 自己的会话存储(`session.history_req/resp`,ACP `session/load` 全量回放),再与 node
缓存(agent 未回放的 tool call/额外输出)和 hub 兜底缓冲合并;三者都没有才 503。hub 仍保留一份
**内存文本缓冲**(24h TTL)用于会话快照的 `partial_output`/`partial_thought`/待答 ask 的 `pending_input`,以及 node
离线期间收到、尚未被 node 缓存的消息兜底。流式 delta 与推理片段仍会累积进缓冲并经快照暴露,运行中刷新不丢
已产出的正文和思考;完整 assistant 消息或终态清空 partial。node 在 `session/new`(或 resume 的
`session/load`)成功后上报 `session.started`,hub 把 agent 侧会话 id 写进 `session.external_session_id`
——没有它,回放无从定位,`GET /api/sessions/{id}/messages` 只能靠 node/hub 缓存,缓存没了就是 503。
任务下发时 hub 把 prompt 作为会话第一条 user 消息(同一 id)同时写入广播、hub 兜底缓冲和
`task.start`,运行中的会话一打开就能看到指令。已结束会话的回放还包含 agent 自己的 thinking 片段
(`role=thinking`,来自 `session/load` 的 `agent_thought_chunk`);实时回合的推理走 `session.thought`
实时流,node 缓存与 hub 缓冲各存一份有界副本(刷新可恢复),两者都不入库。`event` 表只存状态类事件的出现记录,`user_input_requested` 持久化时剥掉
prompt(空 prompt 占位,保持 web 事件契约)。

**任务状态机**(4 状态,固定):

```
waiting ──start──▶ running ──agent_done──▶ awaiting_user(待处理/审核) ──手动 PATCH done──▶ done
                       │                          ▲
                       ├──agent_requests_input────┘
                       │
                       └──(用户回复 /send)──▶ running
取消:running / awaiting_user ──手动 PATCH done──▶ done(首次时间记录于 cancelled_at)
```

**取消审计**:迁移 `00014_task_cancelled_at.sql` 添加可空 `task.cancelled_at`。手动 PATCH 把**仍在运行**的 `running` 任务结束为 `done` 时,与状态更新原子记录首次取消时间(待审核的 `awaiting_user` 任务结束属于正常验收,不记取消);重复 PATCH、续跑、再次结束及归档均保留该时间。agent 自然完成、失败和节点离线不设置此列;历史数据保持 NULL,不推断回填。任务 JSON 在有值时返回 `cancelled_at`,生成的 TypeScript 类型同步包含该字段。本项仅审计已有手动结束操作,不新增取消端点,也不改变 agent 的停止行为。

手动状态修改(`PATCH /api/tasks/{id}`)遵循同一状态机的**迁移表**:done 为终态、同状态幂等、非法迁移 409(`canTransitionTask`);session→task 的内部派生走自己的映射,不经过该表。

**派发前内容编辑**同样走 `PATCH /api/tasks/{id}`,但只对**尚未开始**的任务开放(无 `session_id`;已派发返回 409,因为 agent 已持有原提示词)。只改 `prompt` 时,临时标题(`title_auto`)按新提示词的首个非空行重算;显式 `title` 去掉首尾空白并关闭自动命名(agent 之后不再覆盖);传空 `title` 恢复临时标题。标题变化广播 `task.title_changed`,看板卡片(无会话)上的铅笔按钮打开编辑对话框,未改动的标题不随请求发送,以保留自动命名。

**任务标题模糊搜索**(pg_trgm):`task.title` 上建 GIN trigram 索引(`00008_task_title_search.sql`),`GET /api/tasks?...&q=term` 做子串 OR 三元相似度匹配、按相似度排序(容错打字错误);看板搜索框即接此端点。

### 3.3 协议(Protocol)

`internal/protocol` 里的 Go struct 是**唯一真源**。`cmd/fleetctl schema export` 导出 JSON Schema,`web/` 再生成 TS 类型。三端(hub/node/web)共享同一套消息形状。

- **Hub ↔ Web(订阅/推送)**:事件类型如 `task.created` / `task.status_changed` / `task.title_changed` / `subtask.updated` / `session.delta` / `session.thought`(agent 推理流:实时广播,内存缓冲有界副本,不落库)/ `session.user_input_requested` / `node.status_changed`。
- **Hub ↔ Node(命令/上报)**:hub 下发 `task.start` / `session.send_message` / `session.cancel` / `session.history_req`(按需回放会话历史)/ `session.transcript_req`(读取 node 本地实时 transcript,运行中会话的权威顺序)/ `fs.list_req`(目录浏览);node 上报文本增量、完整消息/tool call(`session.message`,tool 行带稳定 id 原地更新)、todo 更新、状态变更、请求用户输入、`session.started`(agent 侧会话 id,供后续回放)、`session.title`(agent 自定会话标题,回填临时任务标题)、`session.history_resp`、`session.transcript_resp`、`fs.list_resp`。`task.start` / `session.send_message` / `session.resume` 携带 hub 记录的 `user_message`(同 id),node 用它作为本地 transcript 的 user 行。
- **node 注册**:未知节点名必须出示一次性加入令牌(`POST /api/nodes/join-tokens` 生成,任何已登录用户可生成;或部署级 `FLEETDECK_NODE_JOIN_TOKEN`)。hub 在创建节点行的同一事务里烧掉令牌,并把令牌创建者绑定到该节点;随后签发 node token(存 `token_file`),后续重连只用 node token。`POST /api/nodes` 已移除,不能凭空预建可被抢注的节点行。
- **工作空间创建**:web「新建工作区」的目录选择器经 `GET /api/nodes/{id}/fs?path=` 把 `fs.list_req` / `fs.list_resp` 转发给节点(只列目录、返回 symlink 解析后的绝对路径;空 `path` 从节点用户 home 开始;节点离线 503,路径不可读 400)。`fleetdeck-node workspace add|list` 从节点机器经 hub REST 管理工作空间,使用**用户** Bearer(`--token` / `FLEETDECK_HUB_TOKEN`,或 `--email`/`--password`;hub 地址取 `FLEETDECK_HUB_URL` 或配置里的 `hub_url`)——node token 从不用于 REST。hub 仍是唯一 DB 写入者。`PATCH /api/workspaces/{id}` 可改 `name` 和/或 `auto_allow_scope`;`DELETE /api/workspaces/{id}` 删除工作区并级联其任务/会话/事件/用量(节点磁盘文件不动),存在非终态会话时返回 409,先完成或取消会话。
- **工作区收藏**(`workspace_favorite`,`00030_workspace_favorite.sql`):`(user_id, workspace_id)` 主键是**每用户**书签,不授予任何访问权限。`GET /api/workspaces/favorites` 按创建时间倒序返回当前用户仍可见的收藏(非 admin 只保留仍绑定节点的工作区,绑定撤销后收藏自动隐藏);`PUT` / `DELETE /api/workspaces/{id}/favorite` 幂等增删,复用 `requireWorkspaceAccess`(不可见 404),删除工作区时级联。看板卡片与工作区页头的星标写入同一个 `['workspace-favorites']` 查询缓存;首页“收藏的工作区”快捷条和侧边栏 Favorites 子菜单都读它,星标变化即时同步。

### 3.4 Adapter 抽象(多 agent 的关键)

统一接口,把不同 agent 归一化:

```go
type Adapter interface {
    Start(ctx, StartRequest) (SessionHandle, error)
    SendMessage(ctx, sessionID, message string) error   // awaiting_user → running (session view)
    Cancel(ctx, sessionID) error
    // 事件通过回调/channel 流出:TextDelta / TodoUpdate / StateChange / UserInputRequested / Done / Error
}
```

- **ACP(Agent Client Protocol)**:codex、claude(`npx` 启动器)、opencode(自带 `opencode acp`)、pi(`npx pi-acp`)、omp(自带 `omp acp`)全部走**同一个 ACP adapter**(`internal/adapters/acp/`),只是启动命令不同。
- **pi**:经 `pi-acp` 包装后走上述共享 ACP adapter。早期计划的自定义 bridge(`integrations/pi/`)**未实施**——`pi-acp` 覆盖了同样的 RPC 翻译面,无维护两份的必要(若未来弃用 pi-acp 再重启,见 §5)。
- **fake adapter**:模拟 agent,产出 todo、推进状态、可请求输入。用于 UI 开发与集成测试,不碰真 agent。

**todo → subtask 同步**:adapter 的 `TodoUpdate` 事件携带带 id 的 todo 列表;node 按 `external_id` 与现有 subtask 做 diff(增/改/删),写回 hub。方向是**单向镜像**(session → 看板),即用户需求里「session 的 todo 就是任务的子任务」。

**permission 暂停 + 结构化选择**:ACP 的 `session/request_permission` 暂停回合,`UserInputRequested` 的 prompt 携带 `[permission_request] options=[{"id":…,"label":…}]`;web 端解析后渲染选择器(`web/src/permission.ts` + `PermissionPicker`),用户点选后经 `POST /api/sessions/{id}/send` 回传 `[permission_response] option_id="…"`(格式由 adapter 正则解包,不可漂移;解包失败或 option_id 不在已知集合按拒绝处理)。

**workspace 自动允许范围**(`workspace.auto_allow_scope`,`PATCH /api/workspaces/{id}`):每个工作区可选 `none`(默认,总是询问)/ `workspace`(仅工作目录内)/ `all`(任意目录)。hub 在 `task.start` / `session.resume` 里把该值带给 node,ACP adapter 在暂停前检查请求的 `toolCall.locations`:`all` 无条件应答;`workspace` 只在请求报告的路径全部落在工作目录内时应答,未报告路径的请求(如纯 shell 命令,进程 cwd 即工作区)按范围内处理——否则最常见的权限询问永远不会被自动批准。只选 `allow_once`(不会替用户选择 `allow_always`,避免绕过逐次范围校验)。symlink 解析后做包含检查,无法解析的路径按范围外处理;报告了工作目录外路径的请求仍然询问。修改只对之后新建或恢复的会话生效,工作区页头可编辑。

**elicitation 表单**:ACP 的 `elicitation/create`(form mode)暂停回合,`UserInputRequested` 的 prompt 携带 `[elicitation_request] schema={…}`(平铺的原始 JSON Schema);web 端解析后渲染表单(`web/src/elicitation.ts` + `ElicitationForm`),提交时回传 `[elicitation_response] action="accept" content={…}`(拒绝/取消无 content)。adapter 在把 accept 转发给 agent 前按 schema 校验必填、类型、枚举和范围,不合法一律回 `cancel`;未广告的 URL mode 直接以 `-32602` 拒绝,让 agent 走降级路径。

**terminal 能力**:ACP adapter 广告 `clientCapabilities.terminal`,实现 `terminal/create|output|wait_for_exit|kill|release`。命令以 node 用户身份执行,`cwd` 限定在 session workspace 内(与 fs 同一沙箱边界),输出默认保留 1 MiB、上限 8 MiB,超限从头截断并保证 UTF-8 合法;`release` 终止进程并删除句柄,会话结束/取消时清理全部终端。这不是 OS 级沙箱:命令仍可通过绝对路径访问 workspace 之外。

**fs 能力协商**:ACP adapter 只广告已实现的能力 —— `fs/read_text_file` / `fs/write_text_file`(workspace 沙箱,symlink 解析后做包含检查)、form elicitation 与 terminal;URL-mode elicitation 不广告、调用即拒(广告了不实现会让 agent 挂死)。终态信号(`Done`/`Error`)携带最终状态,adapter 不再配对终态 `StateChange`。

### 3.5 目录结构

```
cmd/hub/                 hub 入口
cmd/node/                node daemon 入口
cmd/fleetctl/            CLI(schema export 等)
cmd/fleetdeck-mcp/       MCP server 入口(stdio,由 agent 拉起)
internal/protocol/       Go struct 单一真源(含 transport.go WS 信封)
internal/store/          sqlc 查询 + Postgres 访问
internal/hub/            hub 业务逻辑(API、WS、事件分发)
internal/node/           node 逻辑(注册、会话生命周期)
internal/adapters/       Adapter/EventSink 接口 + fake / acp / all 注册
internal/mcp/            MCP server 工具实现
migrations/              goose SQL 迁移
web/                     React 前端(antd + Refine)
deploy/                  Docker Compose 部署件(Caddyfile、Traefik 路由、node 模板)
scripts/                 smoke 脚本
examples/                node.config.yaml / fake-node.config.yaml / MCP 配置
docs/                    本文档 + DEPLOYMENT.md
Dockerfile / docker-compose.yml / README*.md / ROADMAP.md / AGENTS.md
```

### 3.6 多用户认证与权限

- **账号**:`users` 表(email 唯一、小写去空白,bcrypt 密码,`role ∈ {admin,user}`)。账号由 admin 创建,**无自助注册**;首启 `POST /api/auth/setup` 建首个 admin(仅当 users 表为空,否则 409)。
- **会话**:`auth_tokens` 存 sha256(token);token 为 32 字节随机 base64url,明文只回一次,TTL 30 天,`revoked_at` 可吊销。HTTP 用 `Authorization: Bearer`,`/ws/web` 用 `?token=`(浏览器 WebSocket 无法带 header);`/ws/node` 不变(node token 注册帧)。
- **节点接入**:未知节点名需要一次性加入令牌;令牌创建者自动获得该节点绑定(admin 仍全局可见)。加入令牌明文只显示一次,库里只存 sha256、15 分钟有效、单次使用;`FLEETDECK_NODE_JOIN_TOKEN` 供自动化部署,不绑定所有者。
- **权限**:两档角色 `admin`(系统管理员,全权)/ `user`;授权模型是**用户↔节点绑定**(`node_members`,在用户页由 admin 绑定)+ 子树继承——绑定用户可见/可写该节点下全部 workspace/task/session/event,会话正文经同一可见性检查的 history 代理按需取回。不可见的读返回 404(不泄露存在性),越权写返回 403;非 admin 的节点列表/详情只含已绑定节点。workspace/task 不单独设成员表,归属沿子树自动下传。
- **实现**:`internal/hub/{middleware,auth_handlers}.go`;MCP 客户端经 `FLEETDECK_HUB_TOKEN` 环境变量带 Bearer。认证属 HTTP 层,不进 `internal/protocol`(node/hub wire 契约不变)。

### 3.6.1 节点加入流程

1. 登录后在 Nodes 页点 “Add node”,生成一次性加入令牌(15 分钟、单次)。
2. 节点机器上直接运行 `./fleetdeck-node config`:不带 `--config` 时使用并自动创建 `$XDG_CONFIG_HOME/fleetdeck/node.yaml`(`~/.config/fleetdeck/node.yaml`,目录 0700、文件 0600,`name` 取主机名,凭据落在 `$XDG_STATE_HOME/fleetdeck/node-token`),向导探测 PATH 中已安装的 launcher 并写回 `agent_types` / `default_adapter`;装了新 agent 后重跑即可。随后以
   `./fleetdeck-node --hub-url ws://host:7710/ws/node --join-token <token>` 启动;注册成功后 `hub_url` 回写到该文件,后续直接运行 `./fleetdeck-node`。
3. `/ws/node` 首帧 `register_request.JoinToken` 校验通过后,hub 在一个事务内创建节点、绑定令牌创建者并烧掉令牌,返回 node token 写入 `token_file`;之后重连只带 node token。加入令牌只走 `--join-token`(或配置里的 `join_token`),不落盘。握手同时携带 daemon 的发布版本(`version`,源码构建为 `dev`),hub 写入 `node.version` 并在节点列表展示。
4. 令牌无效/过期/已用、或未知节点名不带令牌:hub 回 `register_response.error` 并断开,节点日志给出原因。
5. hub 侧的 `FLEETDECK_NODE_JOIN_TOKEN` 是部署级密钥:节点把它作为 `--join-token` 传入即可跳过数据库令牌,不产生所有者绑定,用于 devenv 与自动化部署。
6. **一机一节点**:node 启动前获取机器级文件锁(`lock_file`,默认 `$TMPDIR/fleetdeck-node.lock`),第二个进程直接退出并打印持锁 pid;同时每次握手携带 `machine_id`(OS 机器标识的 sha256,可用 `machine_id` 覆盖),`node.machine_id` 有部分唯一索引——同一台机器换名字注册会被拒绝并报出已注册节点名,复制 node token 到另一台机器也会被拒。旧节点在下一次握手补录 machine_id。
7. **重连 ≠ 重启**:adapter 活在 node 进程内,所以离线级联有 30 秒宽限期,短暂断线重连不杀任务。每次握手还携带 `sessions`(本进程仍存活的 session id 列表):hub 在连接进入注册表、恢复派发之前,把该节点上仍未终态、却不在列表里的 session 直接置为 `failed`(并同步 task 状态)。因此 `node update`/崩溃/服务重启这类**进程重启**会立刻释放卡在 running 的任务,而同一进程的重连保留会话;旧版 daemon 不带该字段(JSON `null`)时 hub 不做推断。**running** session 丢失时 hub 会登记一次自动重试(`task.retry_pending` / `retry_count`,上限 `FLEETDECK_TASK_RETRY_LIMIT`,默认 1,0 关闭):节点重新注册后,`retryPendingTasks` 原子领取该行并**续跑同一个 session**——hub 清掉它的终态、记一条 `system` 续跑说明,再用记录下的 agent 侧 session id 发 `session.resume`,agent 经 `session/load` 重连后从断点继续,而不是把任务的第一句 prompt 重放一遍。命令同时携带 `fallback_prompt`(任务原始指令):没有 agent 侧 session id 时仍按新 session 重新派发;`session/load` 失败(或 adapter 不支持重连)时 node 用它开一个全新的 agent session(仍挂在同一个 hub session 行下)。`awaiting_user` 不重放(会丢掉待回答的问题),由用户回复继续。
8. **最后在线时间**:`node.last_seen_at` 是最近一次 WS 心跳(hub 每 30s 发 ping,node 自动回 pong)的时间,不是连接建立时间;离线级联只改 `status`,不再覆盖这个时间。web 节点列表/详情每 30s 重新读取,使展示的“最后在线”随心跳前进。

### 3.7 node 离线事件缓冲

- **启用**:`FLEETDECK_EVENT_BUFFER_DIR` 设置时启用;未设置保持旧行为(断线即丢)。
- **WAL 队列**(`internal/node/buffer.go`):每个出站信封一个 JSON 文件(`%020d.json`,原子 tmp+rename),序号续接磁盘最大值(重启不乱序);writer 是唯一消费者,按序号发送、**成功写入 socket 才删除文件**。
- **语义**:严格 FIFO、at-least-once(崩溃/断线后未删文件会重发);坏文件自动跳过删除,不阻塞队列。adapter 会话的 ctx 是进程级,跨断线存活,故运行中会话的全部事件都经此路径重放。

### 3.8 Redis 读缓存

- **接入**:`FLEETDECK_REDIS_URL` 未设置 → Noop 缓存(直连 DB);Redis 故障一律按 miss 处理,请求永不因缓存失败。devenv(`services.redis`,:56379)与 docker-compose(`redis:7-alpine`)各带一个 Redis。
- **缓存面**(cache-aside,`internal/cache`):①token→user 鉴权解析(TTL 60s,logout 显式删除,TTL 封顶批量吊销窗口)②工作区任务列表 `tasks:ws:<id>`(TTL 30s;create/patch/dispatch/会话推导/离线级联全部经 `invalidateTasks` 显式失效)。模糊搜索与 node 级列表(带成员过滤)刻意不缓存。
- **测试**:miniredis 提供真实 Redis 语义;`newTestHub` 默认挂缓存,整套 hub 测试都穿过缓存层(失效回归 + 登出吊销 + 故障降级)。

### 3.9 Web 多语言

- **框架**:react-i18next,语言 `en` / `zh-CN`;按界面分命名空间 `common`(状态/动作/相对时间等共享原子)、`nav`、`auth`、`pages`、`board`、`session`。组件用 `useTranslation('<ns>')`,非组件代码用 `i18n.t('<ns>:key')`。
- **约定**:英文文案为规范值(测试与截图按其固定),新增键必须同时补两种语言;`util.ts` 的 `statusLabel`/`formatRelative` 已本地化,直接复用。
- **切换**:Header 与登录卡内置 `LanguageSwitcher`,持久化 `localStorage('fleetdeck.lang')`,首访按 `navigator.language`;`<html lang>` 同步;antd 内置文案经 `AntdProvider` 的 locale 包切换。

### 3.10 任务生命周期(续跑 / 转向 / 停止 / 待审核 / 待办 / worktree / 归档)

- **续跑**:对 `done`/`failed` 会话发消息(`POST /api/sessions/{id}/send`)即重开——会话→`running`、任务经 `moveTaskTo` 重开 `running`(手动 PATCH 表保持 `done` 终态不变),hub 下发 `MsgSessionResume`,node 以 `session/load` 重挂 agent 侧会话续跑;无法重挂(external id 缺失/未知会话)则**以该追问为 prompt 开新会话**兜底,保证用户消息必有回应。
- **转向(running 时发消息)**:`/send` 对 `running` 会话是转向指令(`SendMessageCommand.steer`)。node 调用适配器的 `InterruptTurn`(`adapters.Steerer`,ACP 实现为发 `session/cancel` 并等待该轮结束、保留进程)取消当前回合,把该回合已产生的文本先写入 transcript 与 hub(适配器不再自行 emit),然后由同一 agent 进程提示新消息。hub 不缓存、不广播这条用户行——只有 node 知道中断文本的边界,行由 node 回传(`session.message`),因此顺序永远是"被中断的文本 → 用户新指令 → 新回合";节点离线时是 503(指令不排队)。
- **消息排队(running 时发消息)**:`POST /api/sessions/{id}/send` 带 `queue:true` 时,`running` 会话不做转向,而是把消息交给适配器的 `adapters.Queueing`(`QueueMessage`),由它在**当前回合结束后**先把用户行 emit 到 transcript/hub,再以同一 agent 进程执行下一轮 prompt;顺序为"当前回合回答 → 排队的用户消息 → 新回答"。ACP 适配器用 `queueMu` 与回合收尾串行化,队列上限 16;fake 适配器同样实现。hub 不缓存、不广播这条行(与 steer 相同),节点离线返回 503;队列在会话终态时丢弃。
- **斜杠指令**:ACP agent 通过 `available_commands_update` 广告本会话可用的斜杠指令(`AvailableCommand{name, description, input.hint}`),ACP 适配器经 `adapters.CommandSink` 上报 → node 以 `ev.session.commands` 上行 → hub 缓存并写入事件流 → 会话快照的 `commands` 与 web 输入框的 `/` 补全展示。选中补全只插入 `/name ` 文本,发送仍走普通 `session/prompt`:指令由 agent 自己解释,适配器不另造调用通道。指令列表可在会话中动态更新(空列表 = 全部撤回);`session/load` 期间收到的列表仍生效(属于会话元数据,不是回放内容),独立历史回放则忽略。未广告指令的 agent 仍可手输 `/...`,只是没有补全。新建任务的 prompt 同样有补全:任务尚未启动、没有会话,因此 hub 通过 `GET /api/workspaces/{id}/commands?agent_type=...` 从事件表读取该工作区中该 agent 类型最近一次广告的列表(`store.LatestSessionCommands`),仅作提示;该工作区还没跑过该类型会话时返回空列表。
- **停止**:`POST /api/sessions/{id}/cancel` 停止 `running`/`awaiting_user` 会话(终态 409,节点离线 503)。node 下发 `session.cancel`;适配器取消当前回合并上报 **failed**,原因 `session stopped by user`——用户停止的任务不是完成的任务,看板与失败横幅都据此显示;停下的会话仍可用 `/send` 续跑。
- **传输失败不算完成**:部分 agent(如 omp)把模型请求的网络错误(如 `read tcp …: connection reset by peer`)当作普通 assistant 文本返回,并仍然回答 `end_turn`。ACP 适配器在该轮最后一条 assistant 消息整体匹配已知网络错误形态时上报 failed,而不是 done;正常回答里引用错误日志不会触发(要求整条消息匹配)。
- **待审核(完成门)**:会话自然结束(`end_turn` → session `done`)时,任务一律停靠 `awaiting_user`(看板的"待处理/审核"列),**不会自动 done**——只有用户自己把卡片移到 Done 才算完成,统计里的 completed 也只在那一刻计入;会话本身仍是 `done`,可直接 `/send` 继续(继续会把任务重开为 `running`)。`failed` 仍收敛 `failed`,由用户处理。镜像子任务的状态只影响卡片上的进度点,不再决定是否完成。
- **待办任务**:`POST /api/tasks` 带 `auto_start:false` 则不派发、停在 `waiting`(卡片带"待办"徽章);`POST /api/tasks/{id}/start` 手动派发(已启动/非 waiting → 409;节点离线 → 202 停 waiting)。任务必须有非空 `prompt`(创建和手动启动都校验,400):ACP 适配器在 prompt 为空时不发 `session/prompt`,会话会一直 running 且没有任何输出。`title` 可省略:缺省取 prompt 第一条非空行(截断到 80 个字符)作为**临时标题**(`task.title_auto`)。临时任务的 `task.start` / `session.resume` 带 `auto_title`,适配器取得 agent 自定标题(`session_info_update` → `MsgSessionTitle`)后由 hub 回填并广播 `task.title_changed`;用户填写了标题则永不覆盖、也不发起请求。各 launcher 的标题来源不同:codex-acp 在 `session/prompt` 响应之后用 fire-and-forget 的一轮生成标题,适配器在 reap 前多留 15s(否则更新被丢弃);opencode/pi 从不命名会话;omp 的 ACP 模式强制 `PI_NO_TITLE`(自动命名只在 TUI 生效),因此适配器在最终轮之后用 omp 内置的 `/rename` 请求生成标题——这一内部轮的输出被抑制、最长等 3 分钟,且在会话已上报 done 之后才进行。web 表单不再把 prompt 镜像到标题框。
- **Worktree**:新建任务可勾选 `worktree`(默认关)。node 从工作区路径解析仓库根,以当前分支为 base 切出 `fleetdeck/<task-short>`,checkout 放在仓库同级的 `.fleetdeck-worktrees/<task-short>-<base>`(不放进仓库,避免污染主工作树的 status;detached HEAD 直接报错)。node 用 `task.worktree` 回报 path/branch/base,hub 存储并广播 `task.worktree_changed`;`task.start` 只在需要创建时带 `Worktree:true`,之后派发/续跑都用已记录路径作为会话工作区。`GET /api/tasks/{id}/worktree` 实时返回领先提交数、未提交文件数与 diffstat;`POST .../worktree/merge` 先提交 checkout 内未提交改动,再在主工作树(要求 clean,且已在该 base 分支)执行 `merge --no-ff`,删除 checkout、保留分支,并把待审核任务置为 done;`.../worktree/discard` 删除 checkout 和分支。冲突时 `merge --abort` 并返回冲突文件(409)。归档只删 checkout、保留分支。同一仓库的 git 操作在 node 上串行。
- **归档**:`PATCH {archived:true}` 仅限 `done` 任务(否则 409),列表默认排除、`?archived=1` 只看归档;取消归档随时可用。

### 3.11 Token 统计 / 移动端 / 通知

- **Token 统计**:adapter 每轮上报 `EventSink.Usage`(ACP `session/prompt` 结果的 `usage` 字段:inputTokens/outputTokens/totalTokens,可选 thoughtTokens/cachedReadTokens/cachedWriteTokens;model 取 `session/new` configOptions 的 `model` 当前值,缺省回落 `agent_type`,无 usage 则不落行)→ `EvSessionUsage` → `token_usage` 表(thought/cache 列可空,"未上报" 与 0 区分);`GET /api/stats/tokens` 出分模型与汇总(按节点绑定裁剪可见性),缓存命中率 = `cached_read / (cache_prompt + cached_read + cached_write)`(ACP 的 inputTokens 是非缓存输入部分,故完整输入 = prompt + cached read + cached write)。用量页、仪表盘与会话侧栏展示完整输入与推理列,使 input + output + reasoning 与 agent 上报的 total 对齐;omp `/rename` 这类内部标题轮同样跑模型,其 usage 也会落行。会话侧栏订阅 `session.usage` 实时刷新。
- **任务统计 / 仪表盘**:`GET /api/stats/tasks` 按窗口统计 `created`/`completed` 及当日任务的 `by_status` 分布(过滤/可见性与 `GET /api/stats/tokens` 同契约)。`/` 为仪表盘(今日任务 + Token 统计),节点列表在 `/nodes`。
- **管理后台布局**:`web/src/components/AppLayout.tsx` 提供左侧菜单栏(可折叠为图标栏;<768px 收为顶部汉堡 + 抽屉菜单)。菜单图标必须转发 antd 注入的 `className`/`style`(`cloneElement` 会加 `ant-menu-item-icon`,折叠态靠 `ant-menu-item-icon + span` 隐藏文字)。
- **移动端**:<768px 单列布局(看板列纵向堆叠、会话侧栏下沉、弹窗收缩、粗指针触控目标 ≥36px),320px 起可用。
- **通知 / PWA**:web 构建产物注册 service worker(`web/public/sw.js`,仅生产环境;离线缓存 shell,导航 network-first、带哈希资源 cache-first,`/api` 与 `/ws` 不缓存),manifest + 图标使其可安装。`TaskNotificationBridge` 订阅 WS 的 `task.created`/`task.status_changed` → 浏览器通知(权限 + `localStorage('fleetdeck.notify')==='on'` 双门控,按任务 tag 合并,点击聚焦);同时 hub 通过 Web Push 覆盖应用关闭的场景:hub 首次启动生成并持久化 VAPID 密钥(`push_vapid_key`),`GET /api/push/public-key` + `POST/DELETE /api/push/subscriptions` 管理浏览器订阅,广播监听器把每个 `task.status_changed` 交给投递 worker,按**管理员 + 绑定该节点的用户**裁剪后发送 RFC 8291 `aes128gcm` 加密载荷(404/410 自动删订阅)。投递有界且尽力而为,失败只记日志;service worker 在前台窗口已聚焦时跳过系统通知(WS 通知已显示),并按订阅的 `lang` 本地化文案。登出/401 会取消浏览器订阅并删除服务端记录,避免同一设备的下一个账号收到上一个用户的通知。浏览器只在安全上下文(HTTPS 或 localhost)暴露 SW/PushManager。

## 4. 阶段计划(✅ 已全部完成)

依赖关系:`P0 → P1 → P2 → P3 → P4` 为主线;`P5`、`P6` 依赖 `P3`(adapter 接口)后可并行。各阶段产出与验收均已落地;与原计划的实质偏差集中在 Phase 5:**没有独立的 codex adapter 和 pi bridge** —— codex/pi 均归一到共享 ACP adapter(§3.4),真实验收含 opencode 端到端 smoke。

### Phase 0 — 骨架 + 协议

- **目标**:repo 能编译,协议类型三端一致。
- **产出**:`go.mod`、目录骨架、`internal/protocol` 全部 Go struct、`cmd/fleetctl schema export`、`web/` 初始化 + `gen:types` 脚本。
- **验收**:`just gen` 干净跑通,web 下生成 `src/gen/protocol` TS 类型。
- **依赖**:无。

### Phase 1 — 数据库

- **目标**:数据模型落地,查询可用。
- **产出**:goose migrations(node/workspace/task/subtask/session/event 等;message 表已随隐私存储模型移除)、sqlc 配置与生成查询。
- **验收**:`migrate up` 干净、`db-reset` 可重建、`go test` 通过。
- **依赖**:P0。

### Phase 2 — Hub 核心

- **目标**:hub 能接 node、能推 web。
- **产出**:HTTP API(CRUD node/workspace/task)、两条 WS 端点、node 认证、事件写入 store 并广播给 web。
- **验收**:hub 启动、`/api/health` 通、可注册一个假 node 并收到广播。
- **依赖**:P1。

### Phase 3 — Node + Adapter 接口 + fake adapter

- **目标**:跑通「任务 = session」的完整生命周期,不碰真 agent。
- **产出**:`cmd/node`(读 YAML 配置、连 hub、注册)、Adapter 接口、fake adapter(产出 todo、推进状态、可请求输入)。
- **验收**:`devenv up fake-node` 后,一个任务走完 `waiting→running→done`,todo 实时生成。
- **依赖**:P2。

### Phase 4 — Web 看板 UI

- **目标**:可视化 + 实时 + 会话。
- **产出**:node 列表、工作空间/看板视图、4 列看板、任务卡(含子任务)、实时 WS 更新、会话视图(点任务进入、流式输出、`awaiting_user` 时可回复)。
- **验收**:用 fake-node 在 UI 上完成「建任务→看状态流转→点开会话→回复→完成」全流程。
- **依赖**:P3。

### Phase 5 — 真实 adapter

- **目标**:接真 agent。
- **产出**:pi bridge、ACP adapter(codex/claude/opencode/pi/omp)、codex adapter。
- **验收**:`probe-adapters` 报告可用 agent,真 agent 驱动一个任务跑通。
- **依赖**:P3(接口);可与 P4 并行。

### Phase 6 — MCP server

- **目标**:agent 能自查询自身任务/session 状态。
- **产出**:`fleetdeck_*` MCP 工具。
- **验收**:agent 通过 MCP 查询到自己的任务与子任务状态。
- **依赖**:P3(可与 P4/P5 并行)。

## 5. 未实现(Deferred)

以下均为**刻意不做**,附重新启动的触发条件(与 `ROADMAP.md` 的 Later 表同源;该表另含测试覆盖扩展、多 hub 等条目):

- **子任务反向写回 agent**(现为 session→看板单向镜像)——触发:产品定下反向语义(ACP 无标准方法)
- **自定义 pi bridge** —— **弃用方案**,由 `pi-acp` 取代(§3.4);仅当 pi-acp 能力不足时重启

## 6. 约定

- 协议 Go struct 是唯一真源,改协议只改 `internal/protocol`,再 `go run ./cmd/fleetctl schema export` + `cd web && pnpm gen:types` 同步 web 类型。
- 所有数据库访问走 sqlc;新增表先写 migration。
- 新 adapter 必须实现 `internal/adapters` 的接口,并在 `probe-adapters` 中可探测。
- 状态流转只经 hub 落库后广播,node 不直接改看板状态。
- hub 对任意 origin 放行(WS `CheckOrigin` + HTTP CORS 头不变),但 `/api/*` 与 `/ws/web` 均需 Bearer 认证(§3.6;`/api/health`、`/api/auth/*` 的登录/setup、SPA 静态资源除外)。开发态 vite(:7711)把 `/api`、`/ws` 代理到 hub(:7710);部署态 UI 由 hub 内嵌服务(同源),SPA 也可经 `web/public/config.js` 指定接口域名后独立部署到静态服务器。
