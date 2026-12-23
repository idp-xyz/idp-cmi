# idp-cmi

IDP TELOS 的 Context, Memory & Knowledge Infrastructure（CMI）：可信的企业上下文——谁在什么时候从哪里得到了什么，它还有效吗，谁可以看。设计见 `docs/adr/ADR-0001-cmi-design.md`。

状态：**M1 完成并实测**：来源登记（信任级别）、记忆记录（作用域、来历、有效期、追加与撤销）、知识文档（版本取代、chunk 全文索引含 CJK bigram）、上下文包（检索 → 过滤 → 信任 / 新鲜度 / 相关度排序 → 预算装包 → 密封、内容寻址、可读回并报告失效项）、撤销传播与到期扫描、租户级敏感上限策略、RLS、审计、指标、追踪、TLS。**M2 完成**（ADR 第 5–6 节）：混合检索（OpenAI 兼容嵌入端点 + PostgreSQL 数组余弦，无扩展依赖，D11）、写入时注入扫描与隔离（`flags`、`includeFlagged` 策略，D12）、显式实体引用与实体视图（D13）、Kubernetes 清单与 compose e2e（`HOST=1` 时与真实 idp-host 联调，D14）；契约 `idp.telos.cmi` 1.1.0 已发布。**M3 完成**（ADR 第 7 节）：记忆整合 Worker（episodic → semantic，产出 informational、带 derivedFrom 与有效期、先过注入扫描，D15）、连接器与处理 Worker（http-manifest / filesystem，租约、重试、内容摘要跳过，D16）、评估套件（污染、来源优先级、撤销传播、时效、敏感与 ACL，证据入库，D17）；本机 Qwen 的 live 门禁通过。**M5 完成**（ADR 第 8–9 节，白皮书评审后的治理补全）：写入幂等键与预期版本（D19）、受控擦除与各域净化（D20）、候选 / 存疑状态与转换（D21）、组织 / 团队 / 项目作用域与显式共享（D22）、外部 PDP（D23）、消费时复验（D24，HOST 与 EER 侧已接）、双时态 asOf（D25）、outbox 向量投影（D26）、标注评估集与基线对照（D27，`make test-eval`，结果在 `docs/eval/`）；契约 1.3.0。**M6 完成**（ADR 第 10–11 节，文档对照后的补齐）：包报告未放入的条目与原因（D28，`omitted`）、按敏感级别限定可送外部模型的内容（D29，`externalModelCeiling`）、审批引用经审批系统核验（D30，`authorization.approvals`、`requireApproval`）、评估报告来源可追溯率（D31）；契约 1.4.0。

| 接口 | 角色 | 内容 |
|---|---|---|
| `/api/v1/sources`、`/api/v1/knowledge/documents`、`/api/v1/policy`、`/api/v1/audit` | `cmi-admin` | 来源、知识文档（索引、版本、撤回）、租户策略、审计 |
| `/api/v1/memory/consolidate`、`/api/v1/memory/consolidations` | `cmi-admin` | 立即整合（可限 scope）与整合记录（D15） |
| `/api/v1/connectors`、`…/{ref}/sync`、`…/{ref}/jobs` | `cmi-admin` | 连接器登记、立即同步、抓取任务（D16） |
| `/api/v1/evaluations` | `cmi-admin` | 跑治理套件并读回证据（D17） |
| `/v1/memory/records`、`/v1/memory/revoke` | `cmi-writer` | 追加记忆（必须带来历与已登记的来源；敏感级别受写者上限约束；可带 `entities`；写入时扫描注入模式并打 `flags`）、撤销；`?flagged=true`（管理员）审阅隔离区 |
| `/v1/context/resolve`、`/v1/context/packages/{id}` | `cmi-reader` | 解析上下文包（全文 + 向量混合检索，`entities`、`knowledgeBases`、`docTypes` 过滤）、读回（含 `stale` 与失效条目） |
| `/v1/context/read`、`/v1/context/find` | `cmi-reader` | 按文档 id 读一份文档的指定位置（页、幻灯片、标题前缀、工作表加范围）或按原词找（D71–D75）；产出的包与解析的包一样可核验 |
| `/v1/entities/{type}/{id}` | `cmi-reader` | 引用该业务对象的、调用者可见的记忆与文档 |
| `/v1/context/packages/{id}/verify`、`/v1/units`、`/v1/memory/records/{id}/share`、`…/{id}/transitions` | `cmi-reader` / `cmi-writer` / `cmi-admin` | 消费时复验（D24）、我的单元、显式共享（D22）、状态转换（D21） |
| `/api/v1/units`、`/api/v1/projections` | `cmi-admin` | 单元目录（D22）、投影积压（D26） |
| `/api/v1/erasures`、`…/{id}/approve` | `cmi-eraser`（管理员**不能**请求与批准，只能读状态） | 统一的擦除接口（D20、D82）：按主体幂等、四眼原则、不会因"没东西可擦"返回 404 |
| `/internal/v1/hosts/redactions` | `cmi-host`（只有 HOST 的服务身份） | 会话删除时 HOST 来清检索包的提问与摘要、真正擦除运行写的记忆（D82） |

```sh
make test               # gofmt、vet、单元、契约与部署清单一致性测试（-race）
make test-integration   # 真实 PostgreSQL 上的集成测试（Docker 起一个临时实例）
bash deploy/build.sh    # 离线构建 scratch 镜像
bash deploy/e2e.sh      # compose 拓扑端到端（CMI 镜像 + PostgreSQL）；HOST=1 再起 idp-host 镜像验证 D10 / HOST D32
```

CI 与 `deploy/e2e.sh` 里的第三方镜像（PostgreSQL、pgvector、trivy）先由 `deploy/pull-image.sh` 显式拉取并重试（最多 5 次，间隔 15、30、60、120 秒；本机已有则跳过），因为公共 registry 对匿名拉取按来源地址限流，而 CI 的 runner 与许多项目共用地址。

可选配置文件 `IDP_CMI_CONFIG`（见 `internal/config`）：

```yaml
embedding:   # ADR-0001 D11: OpenAI 兼容 /v1/embeddings；不配则只有全文检索
  baseUrl: http://127.0.0.1:8080/v1
  model: text-embedding-3-small
  apiKeyFile: /run/secrets/embedding
  maxMemoryTokens: 1800   # 缺省 1800，范围 64 到 8192（D83、D86）：记忆文本嵌入前按估计的 token 数截断（中日韩与韩文每字 1 个，ASCII 数字与标点每个字符 1 个，其余每 4 字节 1 个；D90）；嵌入服务拒绝超过 2048 token 的文本；块不受它管
  writeTimeout: 3s        # 缺省 3s（D101；比 idp-host 给一次写入的 5 秒短）：写一条记忆的调用方在记录提交之后最多等它的向量这么久；到时没有就先应答，由投影补
  query:         # 可选，ADR-0001 D59：查询自己的端点（同一个模型）；文档（投影、回填、写入）仍用上面的端点
    baseUrl: http://embedding-query:8080/v1
    apiKeyFile: /run/secrets/embedding-query   # 自己的密钥，不继承；不写就不带密钥
    timeout: 10s                                # 缺省 10s；超时的查询只答词面检索
    # 不能写 model、dimensions 与主端点不同的值（启动即拒绝）；前缀、CA 与主端点共用
consolidation:   # ADR-0001 D15: OpenAI 兼容 /v1/chat/completions；不配则没有整合
  baseUrl: http://127.0.0.1:8080/v1
  model: qwen3.8-flash-next-iq3_xxs
  source: distiller      # 本租户里登记的 agent 来源，产出归于它
  interval: 1h           # 0 = 只在管理员触发时整合
```

`embedding.query`（D59）：摄入占着主端点时，查询会排在整个摄入请求后面（4 CPU 实测：每次 64 条输入等 247 秒，8 条时 p95 31 秒），所以查询可以有自己的实例。启动后和之后每 5 分钟（未通过时每 30 秒）CMI 把一条固定文字发给查询端点，与主端点的向量比较，要求维度相等、余弦至少 0.999（参照是主端点对同一条文字的向量，第一次拿到就存进库，之后探测只问查询端点；所以摄入期间重启不会让查询一直只答词面；迁移 0017）；**通过之前或不通过时查询只答词面检索**（不改用主端点），日志记一条（不匹配是 error），指标：`idp_cmi_query_endpoint_state{state}`、`idp_cmi_query_endpoint_probes_total{result}`、`idp_cmi_embedding_requests_total{role,outcome}`、`idp_cmi_embed_failures_total{kind,role}`（新增 `role` 标签；`kind="unavailable"`：整个请求没有得到可用答案，连不上、超时、5xx，每个失败的请求一次，不消耗任何块的重试次数）、`idp_cmi_embedding_last_success_timestamp_seconds{role}`（该角色最近一次成功嵌入的 Unix 时间，0 = 启动后还没有；告警可写 `time() - ... > 600`）。查询端点失败不会让解析失败，也不会把任何块记成永久失败。

`authorization.pdp`（可选，D23）指向 OPA 风格的决策端点；`authorization.approvals`（可选，D30，`url`、`caFile`、`timeout`）指向核验审批引用的审批系统。租户策略（`PUT /api/v1/policy`）中 `externalModelCeiling`（D29，缺省 internal）限定送往嵌入与整合模型的敏感级别，`requireApproval`（D30）要求接纳候选时带审批引用。`IDP_CMI_INGEST`（缺省 10s）是连接器、擦除与投影 Worker 的轮询间隔；`make test-live`（`IDP_LIVE_OPENAI_URL`、`IDP_LIVE_MODEL`）对真实模型跑整合门禁。

Kubernetes 清单在 `deploy/kubernetes`：接口与后台工作是两个 Deployment（`idp-cmi`、`idp-cmi-worker`），由平台仓库的叠加层组合并在 kind 上验收；`tests/deploy` 保证其内部一致。

运行：`idp-cmi migrate`（owner 连接）→ `idp-cmi ensure-login idp_cmi_svc` → `idp-cmi seed-tenant acme` → `idp-cmi serve`（或分成 `api` 与 `worker`，见下一节；环境变量见 `cmd/idp-cmi/main.go` 的注释）。开发模式下 `idp-cmi dev-token TENANT SUBJECT ROLE...` 签发 HS256 令牌。

与 HOST 的联调（HOST 作为 `cmi-reader` 解析上下文并记录 `contextPackageId`）在 HOST 侧实现，见 HOST ADR-0001 的后续章节。

## 三种运行形态（ADR-0001 D97）

同一个二进制、同一份配置、同一个数据库，三个子命令：

| 命令 | 跑什么 | 什么时候用 |
|---|---|---|
| `idp-cmi serve`（缺省） | 接口与全部后台工作，一个进程 | 开发、单进程的小部署 |
| `idp-cmi api` | 只有接口：HTTP（`IDP_CMI_LISTEN`）、查询端点的探测；上传照样排转换任务，写记忆照样当场算向量，手动整合与手动同步照样能用（同步只排队） | 不让大的导入、转换、向量补算与成员的检索抢内存和 CPU。**旁边必须有 `worker`**，否则排队的转换、导入、连接器任务、擦除清理、投影、过期清扫都没有人做 |
| `idp-cmi worker` | 只有后台工作，加摄入沙箱的文件端点（`IDP_CMI_INGEST_LISTEN`）；没有对外的接口，不需要验证令牌的配置 | 与 `api` 成对部署；多副本安全 |

- `worker` **必须有 `IDP_METRICS_LISTEN`**：它的探针 `/healthz`、`/readyz`（查数据库）在那里；为空或绑不上就拒绝启动。`serve` 与 `api` 的指标监听仍是可选的，也有这两个路径。
- 摄入沙箱的 `IDP_SANDBOX_FILES_URL`（与 `endpointUrl` 一致）要指向 `worker`。
- `IDP_CMI_IMPORT_UPLOAD_BYTES` 归 `api`，`IDP_CMI_IMPORT_MEMORY_BYTES` 归 `worker`；两者都要数据库、对象存储、文档的嵌入端点和可写的临时目录。只在一种形态里用的环境变量，另一种不看。
- 启动日志的 `run form` 一行列出这个进程起了什么、接了什么、哪些没有配置；指标 `idp_cmi_run_form{form}` 说明它是哪一种。`idp_cmi_query_endpoint_state` 只有接口一侧有，`idp_cmi_conversions_total` 只有后台一侧有；积压、等对象存储的擦除两个指标来自数据库，两边相同，**不要相加**。
- Kubernetes（`deploy/kubernetes`，ADR-0001 D98）：Deployment `idp-cmi` 跑 `api`（2 副本，标签 `app.kubernetes.io/component: cmi`），`idp-cmi-worker` 跑 `worker`（1 副本，`cmi-worker`，探针走指标端口的明文 HTTP）；共用 ConfigMap `idp-cmi-env` 与 `idp-cmi-config`，各有自己的 NetworkPolicy。`worker` 不挂 TLS 私钥与身份 CA，清单里把那三个变量置空。开了 `knowledge.conversion` 的叠加层只给 `worker` 加：文件端点的端口与 Service、票据密钥、客户端密钥、到系统网关与令牌端点的出站。
- **从 `serve` 换过去的次序**：① 先起 `worker`，同时放开它要到的地方（网关与摄入沙箱那边的策略也要放它进来），旧 pod 原有的放行先留着；② 把文件端点的 Service 改选 `worker`；③ 把接口换成 `api`；④ 收掉只给旧 pod 的放行；⑤ 换告警规则。两种进程同时认领任务是安全的（锁与租约）。先收策略会把旧 pod 从系统网关切开，它们手里的转换任务会白白消耗重试次数。**退回反着做**，没有迁移。告警规则要在 `api` 与 `worker` 都起来之后才换：它们读 `idp_cmi_run_form`，D97 之前的发布不导出。

## 升级到有知识库的版本（ADR-0001 第 24 节）

- **迁移 0013–0016 要当停机处理**：0013 与 0015 取 ACCESS EXCLUSIVE 锁并改写每个 chunk 行，停机随语料增长（本机 30 万 chunk 约 7 秒，估算与测量办法见 ADR D47 之后的"迁移"一段）；事后对 `knowledge_chunks` 做 VACUUM。
- **被取代的旧版本要重新解读**：旧发布把被取代的文档版本存成 `superseded`；升级后"现行"按 D52 推导，撤回更新的一版会让上一版重新现行（之前什么都不返回）。一个版本到期不会让更早的版本复活。
- 对象存储（可选）在后台连：CMI 不等它，原件在它可达之前答 503；`IDP_CMI_ORIGINALS_CA_FILE`、`_TIMEOUT` 见 `cmd/idp-cmi/main.go`。配置文件新增 `knowledge` 一节（`indexContext`、`personalQuotaDocuments`、`personalQuotaBytes`、`maxInFlightUploadBytes`、`maxConcurrentDownloads`、`maxDownloadsPerCaller`、`transferTimeout`、`pendingTTL`：等原件的版本多久没有动静就撤回，缺省 7d，1h 到 90d，`0` 关闭，见 ADR D95）。**原件下载需要一个可写的临时目录**（`IDP_CMI_TEMP_DIR`；根文件系统只读时用 emptyDir / tmpfs，`deploy/kubernetes/cmi.yaml` 已带，compose 要加 tmpfs，见 `deploy/compose.yaml` 头部）。

## 原件转成文本（KB3，ADR-0001 第 26 节）

PDF、Word、PowerPoint、Excel 的原件存进对象存储之后，由一个**专做摄入的 idp-sandbox 实例**提取文本（办公档位，无网络），CMI 的后台线程经**系统网关**调它；字节只在沙箱与 CMI 的内部文件端点之间走。开关与设置都在配置文件的 `knowledge.conversion`（`enabled: false` 或没有这一节：原件只存不转，和以前一样）。

- **需要**：对象存储（`IDP_CMI_ORIGINALS_*`）、内部文件端点的监听（`IDP_CMI_INGEST_LISTEN`，**只给内网，不能是 API 的地址**）、票据的密钥文件（`IDP_CMI_INGEST_TICKET_KEY_FILE`，权限 0600 或 0400、至少 32 字节且至少 16 种不同的字节；可选 `IDP_CMI_INGEST_TLS_CERT_FILE`、`IDP_CMI_INGEST_TLS_KEY_FILE`），以及配置文件里的网关、令牌端点、客户端、工作负载身份。缺哪一项，启动即拒绝。
- **配置项**（`knowledge.conversion`）：`gatewayUrl`（系统网关的 MCP 地址）、`toolPrefix`（缺省 `ingest__`）、`caFile`、`tokenUrl`、`clientId`、`clientSecretFile`、`scope`、`tokenCaFile`（OAuth `client_credentials`，Keycloak 只是现在回答它的那一个）、`workloadTenant`与`workloadSubject`（网关对沙箱断言的调用者；票据里的 `tenant_id` 与 `sub`）、`endpointUrl`（沙箱的 `IDP_SANDBOX_FILES_URL`；票据的受众）、`ticketTtl`（缺省 5m）、`concurrency`（缺省 4）与`sandboxConcurrency`（摄入实例的 `IDP_SANDBOX_MAX_CONCURRENT`，缺省 8；前者不得超过后者）、`maxAttempts`（缺省 6）、`runSeconds`（缺省 300，不得超过摄入实例的 `IDP_SANDBOX_TIMEOUT_S`）、`callTimeout`（缺省 `runSeconds`+90 秒，必须大于系统网关的 `IDP_CALL_TIMEOUT`）、`jobTimeout`（15m）、`lease`（20m，大于 `jobTimeout`）、`interval`（5s）、`maxResultBytes`（6 MiB）、`maxConcurrentReads`（8）。
- **一个版本的文本**：要带 PDF 或 Office 原件的版本，**写的时候就带写入字段 `awaitsOriginal: true`**（再给一段占位文本，最简单的是标题）：它一开始就是 `pending`——不检索、不取代它要取代的那一版——然后用 `PUT /v1/knowledge/documents/{id}/original` 存原件；转换成功时它的文本在一个事务里被换成提取出来的，**这一刻它才生效**，定位信息（页、幻灯片、标题路径、工作表与单元格范围）随块出来，向量由现有的投影接着做。失败时它仍是 `pending`、前一版照常可取；`GET /v1/knowledge/documents/{id}` 的 `ingest` 给出状态、失败原因码和给上传者的说明，`POST /v1/knowledge/documents/{id}/ingest` 重新排队。**生效过的版本不改它的文本**（D77）：给一个 active、superseded、revoked 或 expired 的版本存要转换的原件是 409；已经转换过的版本只再转换它的文本来自的那一份原件（重试、转换器升级），换另一份是 409（不论服务现在开不开转换）。`awaitsOriginal` 的版本在转换成功或被撤回之前一直是 `pending`，占配额；服务关掉转换之后要由写的人撤回它们（清扫线程在待办里）。**与 1.6.0 的行为差别**：1.6.0 里给 active 的版本存原件会把它改成 `pending`，现在是 409；已知的调用者只有平台的验收脚本，随同一个 BOM 改。
- **契约 `idp.telos.cmi` 1.6.0**（只做新增）：`KnowledgeDocument.ingest`、`status` 增 `pending`、`ContextItem.locator` 增 `slide`、`sheet`、`range`。
- **升级**：迁移 0018 新建两张表、给 `knowledge_documents` 与 `knowledge_chunks` 各加列（不改写已有行）。

## 读文档的指定位置与按原词找（KB8，ADR-0001 第 27 节）

解析给的是"最像的几块"；模型要核对一个条款、读一个表格范围时需要的是**这份文档的这个位置**或**这段原话**。两个新接口在一份文档里做这件事，可见范围与解析是同一条 SQL 谓词（D7、D52、D53），产出的包与解析的包一样密封、保存、可核验、会被擦除。

- **`POST /v1/context/read`** `{documentId, locator?, around?, budget?, purpose?, asOf?, sensitivityCeiling?}`：按 `locator` 取这份文档里的块，按文档顺序，前后各带 `around` 块（缺省 1，最多 5），不超过预算（放不下的在 `omitted.budget`）。`page`、`slide` 精确；`headings` 按标题路径前缀；`sheet` 精确、`range` 有重叠即算；给出几项就要全部成立；不给 `locator` 从开头读到预算用完。
- **`POST /v1/context/find`** `{documentId, text, maxHits?, budget?, purpose?, asOf?, sensitivityCeiling?}`：子串匹配，空白先规范化，只对 ASCII 字母不分大小写，中文按字。条目是含这段文字的块，`match` 为 `exact`，`hits: [{offset, length}]` 是在这一项**摘录**里的位置（按字符，即 Unicode 码点，摘录是返回的原样，标题行与开头的 `…` 都算；只列完全落在摘录里的），`hitCount` 是这一块里命中的总数，摘录以第一处为中心；线性匹配，跨过两块之间的接缝的话也找得到（记在它开始的那一块上）；`maxHits` 缺省 20，最多 100。
- **文档 id 指的是一份文档**：读到的是 `asOf`（缺省现在）那一刻这个 id 所在的库与 uri 的现行版本（D52）；`pending` 的版本不读；擦除了或撤回了的版本，它的 id 什么也指不到。看不到的文档一律 404，原因不说（另一个租户的、别的成员的个人库、超出敏感上限、ACL 之外、被撤回、过期、被擦除、不存在）。读或找另一个成员个人库里的文档要有点名权（写入服务与管理员），记 `knowledge.read_other`。
- **解析的 `knowledgeBases` 与 `docTypes`**（可选）：只取这些库（按名，`me` 是自己的个人库）、这些文档类别的知识条目；记忆条目不受影响；不扩大可见范围；点名别人的个人库记 `knowledge.read_other`。
- **契约 `idp.telos.cmi` 1.7.0**：**模式（schema）只做新增**（`ContextItem.match` 增 `exact`、增 `hits`、`hitCount`，`KnowledgeDocument` 增写入字段 `awaitsOriginal`），**有一处 HTTP 行为变了**：给生效过的版本存要转换的原件由「改成 pending」变成 409（见上面「一个版本的文本」与 D77）；OpenAPI 增两个路由和解析请求的两个字段。**迁移 0019**（评审之后，D76）：`knowledge_documents.in_force_since`（版本变成 active 的那一刻，asOf 视图只从这一刻起才看得到它；回填的判断见迁移文件与 D76）与 `context_packages.consulted`（读与找查过的版本，没有条目的包也能被擦除找到）。**升级**：迁移在启动时自动做，不改写已有行的内容。**生效过的版本不改它的文本**（D77）：给一个 active、superseded、revoked 或 expired 的版本存要转换的 PDF 或 Office 原件是 409；要带原件，写一个新版本并带写入字段 `awaitsOriginal: true`（一开始就是 `pending`，文本提交的那一刻才生效）；已经转换过的版本再转换同一份原件（重试、`POST …/ingest`）仍可以。**迁移 0019** 还加了 `knowledge_chunks.cut_after`（分块器在字数上限硬切处标记，两边都不是空白才标；`find` 只在硬切处用空串接相邻两块，已有的块里推断为硬切的记为未知，两种都试）与 `knowledge_documents.text_original_sha256`（版本的文本来自哪一份原件）。0019 在评审后原地改过，没有加 0020：评审前的形式只在测试库里跑过。**PDP 拒绝**对 `read`、`find` 答 404。**别的成员的个人库只有点名才读**（D78；文档的元数据与原件也一样，用查询参数 `?subject=成员`，管理员凭 id 不再读得到；管理员读别人请求的包仍可以，记 `package.read_other`）：`read`、`find` 的可选请求字段 `scope: {kind: subject, id: 成员}` 点名它的主人，而且调用者要有点名成员的权利（写入服务、管理员）；不点名，写入服务与管理员得到的也是看不到的文档的 404。可选的 `sources`（至多 32 个来源名）是可见谓词，范围之外的文档同样是 404。**部署规则**：HOST 调用 `read`、`find` 带成员换来的令牌，绝不用它自己的服务令牌，也绝不发 `scope`（成员是管理员时，模型不能悄悄用上管理员的越权）；发 `sources` 时带发布件的 `context.sources`。
- **投影与回填是两个循环**（D79）：每个 `embedding.backfill` 间隔，投影（`Project`，每次至多 200 个事件）与回填（`BackfillEmbeddings`，每次至多 100 行）各自在自己的 goroutine 里跑，CPU 上的长回填不会拖住新事件的投影；间隔与上限不变，不需要新配置。**两个循环都不在数据库事务里调用嵌入端点**（D80）：投影先在短事务里认领事件（租约 `max(10 分钟, 10 × embedding.timeout)`），事务外嵌入，再在短事务里按守卫写入，所以慢的嵌入不会拖住擦除请求；**迁移 0021** 加 `claimed_until`、`claim_token`。**擦除让它的对象的排队事件退役**：同一个事务里，对象已擦除的未处理事件标为已处理（`processed_reason = erased`，**迁移 0020**，启动时自动做，也退役已在队里的这类事件），积压与滞后不再数它们。
- **端点出错与文本出错的区分**（D91、D92）：用固定的探测文本，不用成员的文本。批以暂时的错误失败，或者逐条连续 3 条失败，就发一次探测；探测也失败，是端点出错：这一批的失败不记录，整轮停下。探测通过但 3 条文本连续暂时失败，这一批余下的记为暂时失败（走退避），整轮停下。永久的拒绝（400、413、422）要同一条文本被拒两次才记录（记忆文本被 413 时第二次用一半预算）。429 不探测、不记录、整轮停下，`Retry-After` 到期之前不再发请求。**指标 `idp_cmi_embed_probe_failures_total{role}`**：探测文本被拒的次数；持续增长说明端点在出问题，或者探测文本（`embedding.ProbeText`）被配置拒绝（例如模型或前缀改了），应当告警。

## 上传与管理页的 CMI 一侧（KB5，ADR-0001 D81）

约定在平台仓库 `docs/adr/kb5-api.md`（Workspace 一侧同时按它实现，CMI 实现时补记的形状在文末的补充说明里）。

- **相同内容只入一份**：同一个知识库里，已有现行版本的原件与这次上传的 SHA-256 相同、uri 不同，`PUT /v1/knowledge/documents/{id}/original` 返回 200 `{"duplicateOf": {documentId, uri}}`：不存原件、不转换、不进索引、不计配额，这一版以新状态 `duplicate` 结束，它的 uri 登记为别名（文档对象的 `aliases`）。在写原件的同一个事务里、持有库行锁时判定，并发的相同上传只有一个成为规范文档。同一 uri 的新版本、别的库里的相同字节、有自己内容的 uri 都不算重复；往别名 uri 传不同内容，别名解除。
- **压缩包导入**：`POST /v1/knowledge/imports?knowledgeBase=<名字或 me>&pathPrefix=` 收 zip（至多 128 MiB；更大的目录拆成几个 zip，或按文件夹上传），返回 202 `{importId}`；后台任务逐条展开（至多 1000 条、解压后 1 GiB、单文件按类型的原件上限、压缩比 ≤ 100，按流里实际出来的字节判；拒绝 `..`、绝对路径、反斜杠、非 UTF-8 的名字、链接、嵌套的压缩包、规范化后重复的路径；只收 pdf、docx、pptx、xlsx、md、txt），每条走与普通上传相同的路径，条目随完成逐条出现在 `GET /v1/knowledge/imports/{id}`。任务在重启后接着做，不写本地文件系统。成员只能导入自己的个人库（`me`），单元库要求是管理者，企业库要求是管理员。
- **报错**：`POST /v1/knowledge/documents/{id}/reports`、`GET /v1/knowledge/reports`、`POST /v1/knowledge/reports/{id}/resolve`；负责人、库的管理者（都要读得到文档）、管理员看到并处理，报错人看到自己的；主体擦除时报错的文字与报错人清掉，文档擦除时报错删除。
- **复核到期与负责人**：两条文档列表增 `reviewOverdue=true` 与 `owner=me`。**大纲**：`GET /v1/knowledge/documents/{id}/outline`，与读取同一条可见性。
- **契约 `idp.telos.cmi` 1.8.0**（只做新增）：`KnowledgeDocument` 增 `aliases`、`status` 增 `duplicate`，新定义 `KnowledgeReport`、`KnowledgeImport`、`DocumentOutline`、`OriginalDuplicate`。**迁移 0022**：`duplicate` 状态、`knowledge_aliases`、`knowledge_reports`、`knowledge_imports` 与 `knowledge_import_entries`（都有行级安全）。升级时迁移自动做，不需要停机；配了原件存储时导入工作线程随服务启动，没有新配置。**行为变化**：同一个库里相同的原件字节只入一份。另有三项：个人库的直接创建（`kb://me/…`）不写 `source` 时取个人库的来源或租户里第一个 `user` 来源；成员路由 `GET /v1/knowledge/bases`（库加 `canWrite`、`canManage`）；成员文档列表增 `knowledgeBase`（`me` 或库名）、`status`、`docType` 过滤。
- **迁移 0026**（ADR D96）：后台角色（`embedder`、`converter`、`importer`、`sweeper`）的行级安全收窄到代码实际做的读、改、删，加按列的触发器；没有新配置。上一个发布的副本还在服务时可以执行（语句不变、仍被允许），但上一个发布的副本一旦重启就拒绝启动（库版本检查），所以要尽快滚动完；退回上一个二进制需要恢复数据库。0026 在一个事务里对换策略的表短暂取 `ACCESS EXCLUSIVE` 锁，挑空闲时段执行。

**独立安全评审之后的补充（ADR-0001 D81 补记）**：压缩包的中央目录在解析前先按结束记录校验（条目数、目录大小、偏移），重叠的条目、总量绕过、过长与带格式字符的名字都被拒；去重只对着调用者读得到、ACL 与敏感级别完全相同的文档，已生效的版本从不变成别名，别名在规范文档消失后显示为 `orphaned`；导入有自己的闸门、内存预算（`IDP_CMI_IMPORT_UPLOAD_BYTES`、`IDP_CMI_IMPORT_MEMORY_BYTES`）、数量限制（每人 3、每租户 10、暂存 1 GiB）、30 分钟的时限、分页的状态（`?after=`、`limit`，游标 `next`）、清扫器；导入的内存：一个任务取 2×压缩包＋100 MiB，预算缺省 512 MiB（`IDP_CMI_IMPORT_MEMORY_BYTES`），导入上传预算缺省 256 MiB（`IDP_CMI_IMPORT_UPLOAD_BYTES`），一个租户至多占一半，导入请求必须带 `Content-Length`；**pod 1.5 GiB、`GOMEMLIMIT=1300MiB`，在这些缺省下最坏的并发（收一个包 256、做一个任务 512、收原件 256）装得下**（服务自己的稳态堆要在 250 MiB 以内）；缺省能收的最大压缩包：单租户 128 MiB，任务 206 MiB（实测数字见 D81 补记二）。

## 删除会话与主体擦除的 CMI 一侧（H6，ADR-0001 D82）

约定在平台仓库 `docs/adr/h6-erasure-design.md`（第 3、6 节）。契约 `idp.telos.cmi` **1.9.0**（只做新增：`Erasure`、`HostRedaction`，新状态 `awaiting_approval`），**迁移 0023**。

- **擦除接口**：`POST /api/v1/erasures` 只有角色 `cmi-eraser`（只能擦除、不能读内容；管理员不因是管理员而有这个角色）。必须带 `Idempotency-Key`（没有是 422）。按（租户，主体）幂等：已有的擦除返回 200，不论在什么状态；新建返回 201，状态 `awaiting_approval`，**即使一行内容都没有**也会走到 `verified`，**从不因为"没东西可擦"返回 404**。请求人就是被擦除的主体是 409。**四眼**：`POST /api/v1/erasures/{id}/approve` 由**另一位**擦除员调用（同一位是 409），批准时才选目标、设读屏障，然后清理。别的租户的擦除是 404。其他选择器（记录 id、文档 id、引用、实体）照常。
- **擦除记录是保留的处理记录**：主体只存租户密钥下的 HMAC（`tenant_keys`，第一次用到时生成），理由只存摘要，另有请求人、批准人；清理完成（`verified`）后连清理期间为了选择而暂存的主体原文也清掉。扫描验证时只有这一类记录例外，RUNBOOK 要写明。
- **主体擦除期间拒绝写入**：进行中（`pending`、`running`、`failed`）的主体，往他的作用域写记忆是 409；清理时再按主体补选一遍（屏障之后才写进来的也擦），最后复查一遍才 `verified`。**只拦记忆写入**，个人知识库的上传沿用 D81 的做法（清理时补选）。
- **补（独立评审之后，D82 补记）**：个人知识库的写入（建文档、存原件、导入）在主体的擦除进行中同样被拒，**错误码 `SUBJECT_ERASING`（409）**，记忆写入也用它；擦除 `verified` 之前再查一遍个人内容与记忆，有后来的就重来；找（find）的原话（摘录与命中位置）在脱敏时一并清掉；HOST 的 `run:<id>` 同时匹配 `run:<id>/` 之下的事实，前缀按斜杠截止；失败的擦除不占着主体（唯一索引与屏障都不算 `failed`），次数用完后清掉主体原文，运维再发一次请求即新建一条并接手未做完的部分，重试带退避。
- **补（第二次复核之后，D82 补记四）**：HOST 路由的请求有可选的 `subject`（会话属主），应答有顶层 `tenant`；擦除一位擦除员不改他经手的擦除的请求人与批准人（只清他自己请求并自己批准的删除）；主体不批准自己的擦除（409）。
- **补（D82 补记五）**：`failed` 是终态，只在最后一次尝试之后出现；重试中的擦除是 `pending`（带错误与退避），同一主体的新请求返回它；`Purge`/`PurgeAll` 遇到出错的擦除继续做后面的；主体不能是空、`(none)`、`erased-`/`deleted-` 开头、含控制字符或超过 512 个字符（422）；擦除员与 `cmi-host` 的令牌对自己之外的路由都是 403（有测试）。
- **补（D82 补记六）**：清理带租约（认领不算尝试，每个域续租，丢了租约就什么也不写）；只有真正的失败才算一次尝试，被打断或末尾复查重置都不算，第 max 次失败才是终态 `failed`；请求里的清理与后台工作线程不会同时清理同一条擦除；`ValidSubject` 与其他组件统一（`[erased]`、不分大小写的前缀、C1 控制字符、按字符数）。
- **补（D82 补记七，平台 X1 查出的泄漏）**：审计域把 `subject`、`resource_id`（等于主体或 `subject:<主体>`）与 `detail` 里完全相等的字符串都换成标记（`erasure.*` 的处理记录保留，自己的删除除外）；`verified` 之前新域 `verify` 读 `pg_class` 里**所有**表，找 text、text[]、json 值里**完全相等**的主体，读不了的表也让验证失败并点名。
- **主体擦除多清的东西**：记忆记录的作用域、写入者、记录者、撤回者里的主体换成标记（`erased-<擦除 id 前 8 位>`，同一次擦除里相同，不能从猜到的名字算出来），ACL 里的主体换成标记（不是删掉：删掉会让只点名他的 ACL 变成"谁都能读"），单元成员删掉；`idempotency_keys` 里他的行和应答里带着他或被擦记录 id 的行删掉；审计的 `subject` 列与详情里的主体换成标记；检索包的**摘要换成脱敏后文档的摘要**（原来的摘要能让人确认猜到的提问）。
- **HOST 专用路由**：`POST /internal/v1/hosts/redactions {packageIds[], runRefs[]}`，只有角色 `cmi-host`（HOST 的服务身份；管理员与写入者都是 403）。包：清掉提问与用途，摘要换掉；`run:<id>` 的记忆：真正擦除（文本、向量、检索词、实体引用、包里的副本）并同步做完。每项至多 1000，格式不对是 422；每个 id 一条结果；幂等。
- **"我的记忆"删除（决策人 2026-12-02 裁定）**：`POST /v1/memory/revoke`（路径不变）里成员删自己的一条，**行为变了**：原来只标为撤回（原文与向量还在），现在是按 D20 的真正擦除（同步做完，文本、向量、检索词、实体引用都清），再删同一条是 404。
- **`POST /v1/context/packages/{id}/verify`**：请求人、管理员、写入者（HOST 用自己的凭据）都可以核验，后三者核验别人的包记 `package.read_other`；别的成员、别的租户仍是 404。
- **谁的令牌要换**：HOST 的服务身份要加 `cmi-host`；擦除员要有两个人、各有 `cmi-eraser`；原来用管理员（如 alice）调 `POST /api/v1/erasures` 并期待立即生效的，要改成"擦除员请求、另一位擦除员批准、等清理"，见 ADR D82。

## 许可证

本仓库采用 [PolyForm Noncommercial License 1.0.0](LICENSE)：允许非商业用途，禁止任何商业使用。
