# ADR-0001　IDP CMI 的设计（Context, Memory & Knowledge Infrastructure）

| 项 | 内容 |
|---|---|
| 状态 | 已接受（2026-11-04，决策人选择按建议顺序开始缺失的子系统，CMI 先于 Workspace；同日决策人要求先把 CMI 的后续阶段做完，见第 5 节） |
| 范围 | `idp-cmi`：Source（来源）、MemoryRecord（记忆）、KnowledgeDocument 与索引（知识）、ContextPackage（上下文包）、Context API、记忆生命周期（时效、撤销）、ACL 与敏感级别、来源追溯 |
| 依据 | 《IDP TELOS System Architecture v1.0》（CMI：ContextResolver、ContextPackage、记忆生命周期、知识检索、语义索引、企业 ACL、来源追溯与治理；状态与权威：上下文与记忆资产，不替代事实库、执行状态或 Agent Session）；《Final Audit v1.1》§4.1（CMI：ContextPackage、Memory Record、Knowledge Index、来源、版本与过期；不能把历史记忆当作当前业务事实）与 §5 P0（业务来源优先级、记忆失效、证据及敏感信息治理：ContextPackage Schema、污染测试、撤销传播、时效评估）；《Repository & Engineering Architecture v1.0》的 `idp-cmi` 目录树（建议稿）；idp-host 的 ADR-0001（身份、RLS、审计、指标、TLS、契约的做法在这里沿用） |

## 1. 背景与边界

五个子系统里 HOST、EER、MCP 已存在；HOST 的 `context` 只是调用方给的文本，EER 没有记忆。CMI 补的是**可信的企业上下文**：谁在什么时候从哪里得到了什么，它还有效吗，谁可以看。它不持有订单、库存、账本等业务事实（领域系统持有），不持有 AgentRun（HOST）或 Execution / Checkpoint（EER）。

设计前先排除的做法：
- 把向量库当产品：检索只是组装的一步，来源、时效、权限和撤销才是边界；M1 不引入向量库，索引用 PostgreSQL 全文检索，嵌入检索作为 M2 的另一种检索器接入。
- 让 agent 自由写记忆并当作事实回放：agent 写入的记忆永远是 informational，而且每条记忆带来源与有效期；上下文包里每一项都标明种类与新鲜度。
- 返回"一段拼好的文本"：ContextPackage 是结构化、内容寻址、可引用的发布件；HOST / EER 引用 packageId，审计能回答"模型当时看到了什么"。

## 2. 决策

| # | 决策 | 理由 |
|---|---|---|
| D1 | **权威状态只有四种对象**：Source、MemoryRecord、KnowledgeDocument（及其 chunk 索引）、ContextPackage。每一项内容都带 **provenance**（来源、引用、观察时间、记录者）、**validity**（生效 / 失效时间）、**ACL**（主体、角色）与 **sensitivity**（public / internal / confidential / restricted）。CMI 不存业务事实：来自领域系统的内容是对事实的引用与摘录，不是事实本身 | 审计 §4.1：来源、版本与过期；不能把历史记忆当作当前业务事实 |
| D2 | **Source 是登记的来源**：名字、种类（domain-system / document-store / agent / user）、信任级别（authoritative / informational）、可选的基址。每条记忆与文档必须指向一个 Source；agent 与 user 来源永远是 informational | 业务来源优先级是 P0：排序时 authoritative 先于 informational |
| D3 | **MemoryRecord**：作用域（tenant / subject / thread / agent）、种类（episodic：发生过的事；semantic：总结出的偏好与事实性陈述）、文本内容与可选结构化字段、标签、provenance、validity（`validUntil` 或 TTL）、状态（active / expired / revoked）、撤销信息、sensitivity、ACL。写入必须给出 provenance 与来源；只有 `cmi-writer` 角色可写；写入是追加，修改 = 撤销旧的 + 写新的 | 记忆有生命周期；追加与撤销比就地修改可审计 |
| D4 | **KnowledgeDocument**：来源、URI、标题、版本、内容摘要（sha256）、文本按段切成 chunk 建 PostgreSQL 全文索引（`tsvector`，`simple` + 中文按字符 bigram 的辅助列），ACL、sensitivity、validUntil。同一 URI 的新版本取代旧版本（旧版本保留、标 superseded，不再检索） | M1 不引入向量库；全文索引确定、可测；嵌入检索是 M2 的另一个检索器 |
| D5 | **ContextPackage 是组装结果，不可变、内容寻址**：`POST /v1/context/resolve`（query、scope、purpose、budget、filters、sensitivityCeiling）→ 检索（对调用者可见的记忆与知识）→ 过滤（过期、撤销、超出敏感上限、ACL 不可见）→ 排序（信任级别 > 新鲜度 > 文本相关度）→ 装包（按 token 预算，4 字符 ≈ 1 token；按来源引用去重）→ 密封（规范化 JSON + sha256）并保存。每一项带 kind（memory / knowledge）、source、ref、excerpt、observedAt、validUntil、trust、sensitivity、score。`GET /v1/context/packages/{id}` 读回；引用了之后被撤销或过期项的包标 `stale: true` 并列出受影响项 | 让 HOST / EER 能引用"模型当时看到的上下文"；撤销传播（P0）落在读回而不是改历史 |
| D6 | **撤销传播**：`POST /v1/memory/revoke`（按记录 id 或来源引用）把匹配的记忆标 revoked，记审计；文档撤回同理（`DELETE /v1/knowledge/documents/{id}` 是逻辑撤回）。到期由 Worker 定时扫描标 expired。两者都不从索引里物理删除内容，只让它们在检索里消失、在包的读回里显示为 stale | P0：撤销传播、时效评估 |
| D7 | **身份、租户、审计、指标、追踪、TLS 与 HOST 同款**（OAuth bearer JWT、FORCE RLS、只追加审计、Prometheus、OTLP）。角色：`cmi-admin`（来源、文档、策略）、`cmi-writer`（写记忆、撤销自己来源的记忆）、`cmi-reader`（解析上下文）。ACL 判定在 SQL 里：行对调用者可见当且仅当租户相同、且（记录的 subjects 为空或含调用者、或记录的 roles 与调用者角色相交）、且 sensitivity ≤ 调用者的上限（角色映射：reader → internal，writer → confidential，admin → restricted，可在租户策略里下调） | 同一套运维与安全口径；跨租户不可见由数据库保证 |
| D8 | **依赖尽量少、代码复制不共享**：pgx、golang-jwt、OpenTelemetry、yaml.v3；identity、transport、canonical、observability、store 骨架从 idp-host 复制（HOST ADR D13） | 仓库文档禁止跨仓库引用未发布的依赖 |
| D9 | **契约 `idp.telos.cmi` 1.0.0**：ContextPackage、ContextItem、MemoryRecord、Source、KnowledgeDocument（由 `api/contracts` 产出并有实现侧一致性测试）；REST 由 `api/openapi.yaml` 描述并由测试钉住与路由一致 | idp-contracts 的四条规则 |
| D10 | **与 HOST 的联调（CMI 侧）**：HOST 作为 `cmi-reader` 调 `resolve`，把 ContextPackage 的条目作为 developer 消息交给模型，并在 Run 上记录 `contextPackageId`；HOST 侧的改动（发布件的 `context` 配置、契约 1.6.0）在 CMI M1 通过后做——已做：idp-host ADR-0001 第 14 节 D32，`idp.telos.host` 1.6.0（2026-11-04） | HOST ADR 第 3 节留下的"与 CMI 的 Context API 联调"空位 |

## 3. 第一阶段范围（M1）

**包含**：D1–D9 的对象、API 与 Worker（到期扫描）；PostgreSQL 迁移与 RLS；单元测试；真实 PostgreSQL 上的集成测试（ACL 与敏感上限、租户隔离、来源优先级、时效与撤销传播、包的内容寻址与 stale 读回、预算装包）；contract 1.0.0；Kubernetes 清单待 M2。

**不包含（后续阶段）**：嵌入检索与语义索引；记忆整合（consolidation）；连接器（connectors）与处理 Worker；实体索引；评估（evaluation）；与 EER 的联调。

## 4. 工程结构

Go module `idp-cmi`，单个可执行程序 `cmd/idp-cmi`（`serve` = API + 到期扫描 Worker、`migrate`、`ensure-login`、`seed-tenant`、`dev-token`）。目录：`internal/{context,memory,knowledge,api,authorization,observability,transport,canonical}`、`adapters/{identity,store/postgres}`、`api/{openapi.yaml,contracts/}`、`migrations/`、`tests/integration`、`deploy/`。与建议稿的差异：`context/{resolver,assembly,packaging,validation}` 合为 `internal/context`；`memory/{semantic,episodic,lifecycle}` 合为 `internal/memory`；`retrieval` 在 `internal/knowledge`；`provenance`、`permissions` 是对象上的字段与 SQL 策略而不是包；`connectors`、`processing-workers`、`entity-index`、`evaluation` 进入后续阶段。

## 5. M2–M4：后续阶段（2026-11-04 决策）

决策人 2026-11-04 选择在 Workspace 之前把第 3 节列为"后续阶段"的条目做完，分三个里程碑：M2（检索与治理补全、交付件）、M3（记忆生命周期：整合、连接器与处理 Worker、评估）、M4（与 EER 的联调）。约束不变：不引入向量库产品，不让记忆取代事实，所有来自 agent 的内容仍是 informational 且按不可信输入处理（《Repository & Engineering Architecture》08：对 Memory 按不可信输入处理，避免记忆污染）。

| # | 决策 | 理由 |
|---|---|---|
| D11 | **嵌入检索作为第二个检索器（混合检索）**（M2）。配置文件 `embedding`（OpenAI 兼容 `POST /v1/embeddings` 的 baseUrl、model、维度 ≤ 4096、可选 apiKey）；配置了嵌入时，记忆与 chunk 在写入时同步取嵌入存入 `embedding real[]`（取不到不阻塞写入，行留空，由回填 Worker 补），查询时同样取嵌入；相似度在 SQL 里以 `real[]` 的余弦函数计算（租户 + 可见性谓词之内的暴力比较；ANN 索引如 pgvector 留作部署选项，本仓库不依赖扩展）。候选 = 全文命中 ∪ 向量 top-N；文本相关度 = max(归一化 ts_rank, 余弦)；排序仍是信任 > 新鲜度加权相关度；条目增 `match`（lexical / semantic / both）。未配置嵌入时行为与 M1 相同。测试用确定性的假嵌入器（词袋哈希向量）；真实嵌入端点的门禁留给有端点的环境 | 全文检索对同义改写召回差；但向量只是"另一条召回路"，来源、时效、权限、撤销的边界不变。不依赖扩展是因为本仓库必须在任何 PostgreSQL 上可测可运行 |
| D12 | **记忆污染防线在写入时**（M2）。写入记忆与索引文档时用确定性注入规则（与 HOST D27 同一组模式，代码复制）扫描内容；命中的记录带 `flags`（如 `injection:instruction_override`），文档按 chunk 标记、文档汇总 `flags`。被标记的记忆与 chunk **默认不进入上下文包**（租户策略 `includeFlagged`，缺省 false；打开时进入但条目带 flags，HOST 侧仍有 D27 护栏）；管理员以 `GET /v1/memory/records?flagged=true` 审阅。整合（D15）产出的记忆同样过扫描，命中则不落库并记审计 | 审计 P0"污染测试"：agent 写入的记忆是最可能被投毒的入口，拦在写入时比在每次组装时便宜且可审计 |
| D13 | **实体索引是显式声明的引用**（M2）。记忆与文档可带 `entities: [{type, id}]`（type 为名字，id 为引用，≤ 32 个），存入 `entity_refs`；`resolve` 增 `entities` 过滤（任一匹配即取），条目带 `entities`；`GET /v1/entities/{type}/{id}` 列出调用者可见的、引用该实体的记忆与文档。不做自动实体抽取 | 自动抽取不确定且难测；显式引用让 HOST / EER 以订单号、客户号把上下文钉在业务对象上，正是"事实的引用而不是事实本身"（D1） |
| D14 | **交付件**（M2）：Kubernetes 清单（与 HOST 同样的加固、`tests/deploy` 一致性测试）、compose 拓扑与 `deploy/e2e.sh`（PostgreSQL + 迁移 + CMI 容器 + `tests/e2e`；带 `HOST=1` 时再起 idp-host 镜像与假模型，HOST 发布件 `context.cmi = true`，证明 D10 / HOST D32 在真实进程之间成立） | HOST ADR 第 14 节的局限之一就是"与真实 idp-cmi 进程的联调未做" |
| D15 | **记忆整合**（M3）：Worker（间隔 `IDP_CMI_CONSOLIDATE`，0 关闭）或管理员 `POST /api/v1/memory/consolidate` 把同一（scope、sensitivity、ACL）组里、上次整合之后新增且 ≥ 策略 `consolidateMinRecords`（缺省 5）条的 active episodic 记忆交给配置文件 `consolidation` 一节的 OpenAI 兼容聊天模型，要求只输出 JSON 陈述列表；每条陈述成为一条 semantic 记忆：来源 = 配置里登记的 agent 来源（必然 informational）、`provenance.ref = consolidation:<id>`、`structured.derivedFrom` = 输入记录 id、sensitivity = 输入的最高级、ACL = 该组的、有效期 = 策略 `consolidatedTtlDays`（缺省 90）。输入记忆不删除不改。整合记录表 `consolidations` 存输入、输出与模型；输出先过 D12 扫描。测试用假模型；本机 Qwen 的真实门禁为 `make test-live` | 架构图："CMI 提炼经验"。整合是最像"把历史当事实"的地方，所以产出永远 informational、带可追溯的 derivedFrom、有有效期 |
| D16 | **连接器与处理 Worker**（M3）：`connectors`（属于一个 document-store 来源；kind：`http-manifest` = 一个列出文档 {uri, url, title, sensitivity, acl, entities} 的 JSON 清单 URL；`filesystem` = CMI 主机上的目录，开发用）；`POST /api/v1/connectors`、`POST /api/v1/connectors/{id}/sync`（管理员）生成 `ingest_jobs`，Worker 以租约领取（与 HOST Worker 同款）：抓取 → 限制（≤ 4 MiB；text/plain、text/markdown、text/html 去标签、application/json）→ 内容摘要未变则跳过 → `CreateDocument`（走 D12 扫描与 D11 嵌入）；失败重试 ≤ 3；`GET /api/v1/connectors/{id}/jobs`。抓取只允许 url 以连接器登记的 baseUrl 为前缀 | 知识不该靠人手 POST 文本；Worker 的租约与重试和 HOST 一样可观测 |
| D17 | **评估**（M3）：`POST /api/v1/evaluations`（管理员）对本租户跑固定套件并保存证据：污染（带注入文本的探针记忆必须被标记且不进包）、来源优先级（同一查询下 authoritative 探针先于 informational 探针）、撤销传播（解析 → 撤销 → 读回 `stale` 且新解析不再含它）、时效（已过期探针不进包）、敏感与 ACL（restricted 探针对 reader 不可见）。探针是真实记录（tag `cmi-eval`、唯一随机词、短 TTL），套件结束时撤销；结果 PASSED / FAILED 与每项证据存 `evaluations`，`GET /api/v1/evaluations/{id}` 读回 | 审计 P0 要求的证据正是"污染测试、撤销传播、时效评估"；跑在真实数据路径上而不是单元测试里，才算证据 |
| D18 | **与 EER 的联调**（M4，EER 侧）：EER Intelligence worker 以工作负载身份（cmi-reader + cmi-writer）在决策前 `resolve`（purpose = decision，scope = thread:<executionId>，实体 = 执行引用的业务对象），把包条目作为决策输入并在证据里记 `contextPackageId`；决策后追加一条 episodic 记忆（来源 `eer`，agent 种类）。Checkpoint 与执行状态不写入 CMI（《Repository & Engineering Architecture》：不可把执行 Checkpoint 写入 CMI 记忆）。**已做（2026-11-04）**：idp-eer ADR-037；`DecisionProposal.context_package_id`（eer/v1 可选新增）；CI `cmi.yml` 对真实 idp-cmi 跑通 | 第 3 节留下的空位；写什么、不写什么由仓库文档已定 |

**契约**：D11–D13 进入 `idp.telos.cmi` 1.1.0（MemoryRecord 增 `entities`、`flags`；KnowledgeDocument 增 `entities`、`flags`；ContextItem 增 `entities`、`match`；新定义 Entity），只做新增。D15–D17 的对象（Connector、IngestJob、Consolidation、Evaluation）是 CMI 自己的管理对象，由 `api/openapi.yaml` 描述，不进契约。

## 6. M2 实施结果（2026-11-04，WSL 实测）

- 混合检索（D11）：配置文件 `IDP_CMI_CONFIG` 的 `embedding` 一节（OpenAI 兼容 `/v1/embeddings`）；记忆与 chunk 写入时同步取向量存 `embedding real[]`（取不到留空），回填 Worker 每 `backfill` 间隔补齐缺向量或换了模型的行；SQL 函数 `cosine_similarity(real[], real[])` 在可见性谓词之内暴力比较；候选 = 全文 ∪ 向量，相关度 = max(归一化 ts_rank, 余弦)，条目带 `match`。未配置时与 M1 相同。
- 污染防线（D12）：`internal/guard`（与 HOST D27 同一组规则加不可见字符）在写入时扫描；记录 `flags`，文档按 chunk 标记并汇总；解析默认排除被标记的记忆与 chunk（其余 chunk 照常）；`GET /v1/memory/records?flagged=true`（管理员）审阅；策略 `includeFlagged` 打开时条目带 flags。
- 实体索引（D13）：`entities` 写入 `entity_refs`；`resolve` 的 `entities` 过滤；`GET /v1/entities/{type}/{id}` 列出可见引用；条目带 `entities`。
- 交付件（D14）：`deploy/kubernetes`（与 HOST 同样加固，`tests/deploy` 一致性测试）、`deploy/compose.yaml` + `deploy/e2e.sh` + `tests/e2e`；`HOST=1` 时起 idp-host 镜像与其假模型：HOST 发布件 `context.cmi = true` 的运行记录了 `contextPackageId`，事件 `idp.host/context.resolved` 的包 id 与摘要与 CMI 中保存的包一致，包的 `requestedBy` 是 HOST 的身份、scope 是运行的线程。
- 契约 1.1.0 发布（Entity；MemoryRecord / KnowledgeDocument 的 entities、flags；ContextItem 的 entities、match、flags），只做新增。

**验证**：单元（guard、embedding 假与 OpenAI 线格式、config）、契约（1.1.0：示例含实体、标记记录与三种 match，5 种新拒绝用例）、集成（新增 hybrid-flags-entities：同义改写只被向量命中、实体过滤与实体视图、跨租户为空、注入记忆被标记并隔离、策略放行后条目带 flags、部分被标记的文档只有干净 chunk 可解析、回填后原本无向量的记录被语义命中）、部署清单一致性、compose e2e（单 CMI；HOST=1 与真实 idp-host 进程联调）全部通过。

**局限（不标 PASS）**
- 真实嵌入端点未验证（本机模型服务没有 `/v1/embeddings`）；向量比较是暴力的，无 ANN 索引。
- 注入检测是确定性模式，不是分类器；它拦的是已知句式。
- HOST 联调用 static 凭据（HOST 以自己的 cmi-reader 身份解析），委派模式对真实 Keycloak 未验证。

## 7. M3 实施结果（2026-11-04，WSL 实测）

- 记忆整合（D15）：`internal/consolidate`（OpenAI 兼容聊天模型，只要 JSON；`ParseStatements` 容忍代码围栏与前言，≤ 5 条、每条 ≤ 300 字符）；分组 =（scope、sensitivity、ACL）里 active、未整合、未被标记的 episodic 记忆，≥ 策略 `consolidateMinRecords`（缺省 5），每组至多 50 条；产出以配置的 agent 来源写为 semantic 记忆（`provenance.ref = consolidation:<id>`、`structured.derivedFrom`、tag `consolidated`、有效期 `consolidatedTtlDays` 缺省 90 天、sensitivity 与 ACL 继承该组、实体为输入的并集），与"标记输入已消费 + 记 `consolidations`"在同一事务；产出先过 D12 扫描，命中的不落库并记入 detail。管理员 `POST /api/v1/memory/consolidate`（可限 scope）与 `GET /api/v1/memory/consolidations`；配置 `consolidation.interval` 时后台按租户轮询。
- 连接器与处理 Worker（D16）：`connectors`（`http-manifest`：清单 URL 与 `baseUrl`，只抓取其下的 URL；`filesystem`：CMI 主机上的目录，开发用）；`POST /api/v1/connectors/{ref}/sync` 枚举并按 uri 排队 `ingest_jobs`（已排队的不重复）；Worker 以租约领取（`FOR UPDATE SKIP LOCKED`）、抓取（≤ 4 MiB；text/plain、markdown、HTML 去标签与脚本、JSON）、内容摘要未变则 `skipped`，否则经 `CreateDocument`（D12 扫描、D11 嵌入、版本取代）；失败重试至 3 次后 `failed`；`scheduleSeconds` 到期自动 sync。
- 评估（D17）：`POST /api/v1/evaluations` 在本租户真实数据路径上写探针（唯一 nonce、tag `cmi-eval`、10 分钟有效期，结束后全部撤销）并证明五项：注入探针被标记且不进包；同一查询下 authoritative 先于 informational；撤销后旧包 `stale` 且新包不含；已过期探针不进包；restricted 探针只有管理员可见、角色绑定的探针只有持该角色者可见（管理员无该角色也看不到）。结果与证据存 `evaluations`。
- `tests/live`：本机 Qwen（OpenAI 兼容）对 5 条 episodic 便签产出 4 条事实陈述；加入一条注入便签后产出的 5 条陈述均无注入模式（写入时扫描仍会兜底）。

**验证**：单元（consolidate 解析、ingest 媒体类型与 HTML 转文本）、集成（新增 consolidation：来源缺失 404、非管理员 403、5 条便签 + 1 条被标记便签 → 1 组 1 条产出、被注入的产出被扫描丢弃并记录、产出可解析且 informational、输入被消费后再跑无组；connectors：baseUrl 之外的条目被丢弃、HTML 去标签入库并带实体、角色绑定文档只有持角色者可见、404 重试三次后 failed、内容未变的重同步 skipped、filesystem 连接器只收文本类文件、跨租户为空；evaluation：PASSED 且 5 项证据、探针不残留、跨租户为空）、部署清单一致性、compose e2e（迁移 0003）、live 门禁全部通过。

**局限（不标 PASS）**
- 整合与抓取的 Worker 在每个副本都跑；整合按租户串行，抓取按租约并行，但没有跨副本的整合互斥（同一组被两个副本同时整合时，后者在 `consolidation_id IS NULL` 的更新上写不到行，仍可能产出重复陈述）。
- 连接器只支持两种种类；没有增量清单（每次 sync 列全量，靠内容摘要跳过）。
- 评估套件覆盖审计 P0 列出的五类属性；它证明的是"此刻此租户的策略与数据路径"，不是对所有输入的穷尽。

## 8. M5：白皮书评审后的治理补全（2026-11-04 决策）

《IDP CMI 企业上下文与记忆基础设施白皮书》V1.0（2026-11-04）依据 10 月中的 Python 原型资料写成，与本实现有差异（V1.1 已对齐，见 `docs/IDP_CMI_Enterprise_Context_Memory_Whitepaper_V1.1.html`）；但它指出的下列缺口是实现确实没有的。决策人 2026-11-04 选择把它们作为 M5 范围。顺序按风险：先是让写入与撤销"可重放、可擦除"的 D19–D21，再是授权与作用域的 D22–D24，最后是检索一致性与评估的 D25–D27。

| # | 决策 | 理由 |
|---|---|---|
| D19 | **写入幂等与预期版本**：四条写入路由接受 `Idempotency-Key` 头（每租户、每写者唯一）：`POST /v1/memory/records`、`POST /v1/memory/facts`（D100）、`POST /v1/knowledge/documents`、`POST /api/v1/knowledge/documents`（D101），四条都是写入与键在一个事务里。同键同请求重放返回首次结果（200 而非 201，带 `Idempotent-Replayed: true`），同键不同请求 409 `CONFLICT`；键保留 24 小时。撤销与状态转换接受 `If-Match: <recordVersion>`，记录增 `version`（每次状态变化 +1），版本不符 409 `CONFLICT`（契约没有为这两种 409 另定代码）。契约 1.2.0：MemoryRecord / KnowledgeDocument 增可选 `version` | 白皮书 10.2.1、15.1"已知缺口"：Worker 重试会产生重复记忆；状态转换没有并发保护 |
| D20 | **擦除是独立的受控过程**：`POST /api/v1/erasures`（管理员）按记录 id、来源引用、主体或实体发起擦除；同一事务内先对规范读路径设屏障（`erasure_id` 置于记录，所有读路径排除，包读回标 stale 并列出），再由 Worker 异步净化：明文内容、structured、向量、全文索引、实体引用、审计明文被替换为最小化墓碑（保留 id、来源名、时间、擦除原因摘要）；每个域分别记录 pending / done / failed；`GET /api/v1/erasures/{id}` 报告各域状态，只有全部域 done 才标 `verified`。备份不在本仓库承诺范围内，状态里明示 | 白皮书 7.5、9.3：失效、归档、擦除不能混为一谈；"接受删除请求"不等于"所有副本已删" |
| D21 | **候选与存疑状态**：MemoryRecord 的 `status` 增 `candidate` 与 `disputed`；写者可以 `status: candidate` 提交（整合与连接器的产出按租户策略 `consolidatedAsCandidate` 决定是否先为候选）；候选不进包；管理员或策略许可的审批者以 `POST /v1/memory/records/{id}/transitions`（带 `If-Match`、`reason`、可选 `approvalRef`）转为 active 或 revoked；active 记录与同 scope 内权威来源的新记录冲突时（同 `entities` 且 structured 中声明 `contradicts`）标 `disputed`，不进包直到解决。转换记审计 | 白皮书 7.1、7.4.1：未经验证的聊天与模型输出只能是候选；冲突不能静默覆盖 |
| D22 | **作用域扩展与多范围检索**：Scope 的 `kind` 增 `organization`、`team`、`project`；租户策略登记组织单元目录（`units: [{kind, id, parent?, members: [subjects], roles: [..]}]`，由管理员维护或由 IdP 声明映射），记录对某单元可见当且仅当调用者是其成员（或持其角色）；`resolve` 的 `scope` 变为可多值（`scopes: [...]`），缺省 = tenant + subject + 调用者所属全部单元 + 请求给出的 thread/agent；条目带 `scope`。个人记忆（subject 范围）发布到单元需 `POST /v1/memory/records/{id}/share`（显式、记来源、可撤回） | 白皮书 6.1–6.4：多范围、组织层级、个人到组织的显式共享 |
| D23 | **外部策略决策点（PDP）**：配置 `authorization.pdp`（HTTP，OPA / 自建均可）：每次读取与写入前以 {tenant, principal, roles, actor, action, resource{kind, scope, sensitivity, source, entities}, purpose} 询问；允许则继续并在 SQL 可见性之上再加 PDP 返回的 `obligations`（如 `maxSensitivity`、`excludeSources`）；拒绝则 403 并记审计；PDP 不可用时按策略 `pdpOnError`（`deny` 缺省）处理，绝不以缓存结论放行。委派（RFC 8693 `act`）作为 `actor` 传给 PDP | 白皮书 6.3、9.1：资源级、用途级授权由策略服务决定；CMI 的角色 + ACL 是纵深防御的内层 |
| D24 | **消费时复验**：`POST /v1/context/packages/{id}/verify` 返回 `{stale, staleItems, revisions}` 并可按 `since` 只报变化；HOST（D32）在运行的每一步开始前调用一次，发现 stale 时按发布件 `context.onStale`（`continue` 缺省 / `refresh` 重新 resolve / `fail`）处理；EER 在决策交付前调用。包读回与 verify 都不延长包的有效期 | 白皮书 8.2 回放边界、9.3.1：检索后、模型调用前的撤权窗口要有约定的交付边界 |
| D25 | **双时态查询**：记录已有 `validity`（业务有效期）与 `createdAt`（登记时间）；`resolve` 与 `GET /v1/memory/records` 增 `asOf: {valid?: time, recorded?: time}`：只取在 `valid` 时点有效、且在 `recorded` 时点已登记（且当时未撤销）的记录；撤销与过期保留时间戳，使"当时已知什么"可答。不承诺跨事务严格全序 | 白皮书 5.3：区分业务时间与登记时间；历史案例要标明当时适用的规则 |
| D26 | **投影一致性**：嵌入与全文索引改为 outbox 投影：写入事务只写规范行与 `projection_events`（记录 id、版本、代际）；投影 Worker 幂等消费（旧事件不覆盖新版本，撤销/擦除事件删除向量与索引）；`GET /api/v1/projections` 报告积压与代际；`resolve` 在积压超过策略阈值时在包里标 `projectionLag`。回填 Worker 并入投影 Worker | 白皮书 10.2：不要双写后假定一致；旧事件不能复活已撤销内容 |
| D27 | **评估集与基线对照**：`tests/eval` 增带标注的中文 / 英文评估集（脱敏、仓库内），度量 Recall@k、精确引用命中率、错误合并率、过期引用次数，并对照"无 CMI""只全文""全文 + 向量"三条基线；结果写入 `docs/eval/`，每次发布更新；D17 的套件继续作为租户级运行时证据 | 白皮书 14：公开基准不能代替企业数据上的对照；效果须可复验 |

**不做的**：MCP 适配器（HOST / EER 通过契约 API 调用即可，第三方消费者再议）；外部记忆引擎（Mem0 / Hindsight / Graphiti）接入（白皮书 10.4 的约束已满足"不依赖"，接入在有真实需求后评估）；候选自动提取（agent 写什么由 HOST 的发布件决定）。

**契约**：D19、D21、D22、D24、D25 进入 `idp.telos.cmi` 1.2.0（MemoryRecord 增 `version`、status 增 `candidate` / `disputed`、Scope kind 增三值、ContextItem 增 `scope`、ContextPackage 增 `projectionLag`、新定义 Verification），只做新增。

## 9. M5 实施结果（2026-11-04，WSL 实测）

- D19：`Idempotency-Key`（每租户、每写者；同键同请求 200 重放并带 `Idempotent-Replayed: true`，同键不同请求 409；键 24 小时后由扫描器清理）；记忆 `version`、文档 `revision` 随每次状态变化加一，撤销与转换接受 `If-Match`（不符 409）。
- D20：`POST /api/v1/erasures` 在同一事务内设读屏障（目标置 `erasure_id` 并撤销；所有读路径以 SQL 把正文、structured、来源引用、标题替换为 `[erased]`），Worker 按域净化（content、vectors、index、entities、packages、audit），包文档改写为墓碑并标 `redacted`（原摘要保留为"当时密封了什么"的记录），每域记录 done / failed，全部 done 才 `verified`；集成测试最后以服务角色扫全部表确认明文为零。
- D21：`candidate` / `disputed` 状态，`POST /v1/memory/records/{id}/transitions`（管理员、reason 必填、可带 approvalRef、If-Match），`structured.contradicts` 只允许权威来源的记录指认并把被指认的 active 记录标 disputed；策略 `consolidatedAsCandidate` 让整合产出先为候选；管理员以 `?status=candidate|disputed` 审阅。
- D22：`units` 目录（organization / team / project，成员与角色，可带 parent），单元范围的读写都要求成员资格（管理员例外）；解析缺省加入调用者所属全部单元，请求 `scopes` 命名非成员单元时 403；`POST /v1/memory/records/{id}/share` 由记录的 subject 或管理员把记录复制进单元（`sharedFrom`、tag `shared`，原记录不变）；删除单元后其记忆不可达。白皮书 14.3.2 的 Alice / Bob 场景以集成测试落实。
- D23：配置 `authorization.pdp`（OPA 数据 API 线格式）：解析、记忆读写撤销转换共享、知识写撤、擦除请求前询问；拒绝 403 `PDP_DENIED` 并记审计；义务 `maxSensitivity` / `excludeSources` 只收窄可见性（含来源排除进入两条检索 SQL）；PDP 不可达按 `onError`（deny 缺省 → 503 `PDP_UNAVAILABLE`；skip → 以 CMI 自身授权继续并告警）。
- D24：`POST /v1/context/packages/{id}/verify` 返回每一引用项此刻的状态、版本与可用性（契约 Verification / ItemStatus），不延长包的有效期。HOST 侧（idp-host 契约 1.7.0 `context.onStale`）在第二步起每步复验：continue 记 `idp.host/context.stale`、refresh 以静态凭据重新解析并替换上下文、fail 以 `CONTEXT_STALE` 结束；EER 侧（idp-eer ADR-037 §6）在交付前复验并把 `contextStale` 记进留下的记忆。
- D25：`asOf: {valid, recorded}` 进入 `resolve` 与 `GET /v1/memory/records`（`validAt` / `recordedAt`）：记忆按 `valid_from ≤ valid < valid_until`、`created_at ≤ recorded`、`revoked_at > recorded` 判定，文档另排除在 `recorded` 之前已有更新版本者；缺失的 recorded 轴取数据库的 now（登记时钟是数据库的）；包记录 `asOf`。
- D26：写入事务同时写 `projection_events`（kind、object、version、action）；投影 Worker 幂等消费（`FOR UPDATE SKIP LOCKED`，只在行仍为事件版本且 active 时写向量，旧事件与已撤销行不写），嵌入端点失败时事件留队并计 attempts；`GET /api/v1/projections` 报告积压与最旧事件年龄；包带 `projectionLag`。全文索引仍在写入事务内同步建立（它不是投影）。
- D27：`tests/eval/dataset.json`（20 条中英文查询，人工标注相关项与禁止项：撤销、过期、被标记）；`make test-eval` 对比只全文与全文 + 向量（确定性假嵌入器），度量 Recall@5、Precision@5、nDCG@5、禁止项与重复项，结果写入 `docs/eval/`，CI 校验结果未变。评审中发现向量路径的噪声近邻会在固定预算下挤掉高相关的 informational 条目（hybrid 一度低于 lexical），据此加入 `SemanticFloor = 0.35`（仅向量命中的候选低于此不予考虑）；当前 lexical Recall@5 0.8889、hybrid 0.9444，两者禁止项均为 0。
- 契约 1.2.0（D19、D21、D22、D24）与 1.3.0（D25、D26）均只做新增；1.3.0 待登记。

**验证**：单元、契约（1.3.0）、集成（新增 idempotency-and-versions、erasure、candidates-and-disputes、units-and-sharing、policy-decision-point、verify-at-delivery、as-of、projections 八个场景）、评估集、部署清单、compose e2e；idp-host 集成（cmi-verify-at-steps：fail / continue / refresh）；idp-eer 单元与契约（PR #22，CI 含真实 idp-cmi）全部通过。

**局限（不标 PASS）**
- 擦除不覆盖数据库备份与已交付给调用方的明文（状态里明示）；审计净化只处理 memory.create / knowledge.create 的 detail。
- 整合与投影 Worker 在每个副本都跑；投影靠 `SKIP LOCKED` 并行安全，整合仍无跨副本互斥。
- PDP 只验证了假 PDP；对真实 OPA 的策略包未写。
- 评估集是合成的、小规模的；真实嵌入模型的数字需在有端点的环境重跑。

## 10. M6：文档对照后的补齐（2026-11-04 决策）

白皮书 V1.1 与统一入口逐条对照实现后，决策人选择补齐其中四项属于 CMI 本体的缺口；其余（委派在 CMI 内判定、精确标识独立路由、包内 tokenizer 配置、成本度量）不做，理由记在对照记录（统一入口第 15.4 节）。密钥轮换、运行手册、备份内擦除、真实 OPA 策略包属于部署与运营，不在本仓库范围。

| # | 决策 | 理由 |
|---|---|---|
| D28 | **包报告它没放进去的东西**：ContextPackage 增 `omitted: {budget, flagged, candidate, disputed, forbidden, lowSimilarity}`——解析时分别统计因预算（token 或条目数）、写入时标记、候选、存疑、PDP 义务排除来源、低于相似度下限而未进入包的候选数（去重后的候选为单位，不含 ACL / 敏感上限 / 状态过滤——那些在 SQL 内发生且对调用者本就不可见，不报告以免泄露存在性）。契约 1.4.0 只加字段 | 白皮书 8.2：必要信息放不下时应明确报告预算不足，而非静默删除 |
| D29 | **按敏感级别决定什么可以送外部模型**：租户策略增 `externalModelCeiling`（缺省 `internal`）。敏感级别高于它的记忆与 chunk 不取向量（写入时不嵌入、投影事件直接标 processed、回填跳过），不进入整合分组；它们仍可被全文检索到。策略下调时已存向量由 Worker 清除；策略上调不回填（由回填 Worker 按 `embedding IS NULL` 自然补齐） | 白皮书 9.2、统一入口 7.2：敏感数据能否发给外部模型须先满足企业政策 |
| D30 | **审批引用可以被核验**：配置 `authorization.approvals`（HTTP）：带 `approvalRef` 的转换先向审批系统 `POST {approvalRef, tenant, recordId, to, principal}`，期望 `{valid: true, approvedBy, expiresAt}`；无效、过期、对象不符或服务不可达均 409 `APPROVAL_INVALID` / 503 `APPROVAL_UNAVAILABLE`（不以缓存放行）；通过的审批人与时效写入审计。未配置时保持只记审计，审计里标 `approvalVerified: false`。对候选的 `active` 转换可由策略 `requireApproval` 强制要求审批引用 | 统一入口 10.4：审批应由可信审批系统返回可校验决定并绑定对象、范围、时效 |
| D31 | **来源可追溯率进入评估**：D27 的评估对每个返回条目反查其来源（记忆 → `GET /v1/memory/records/{id}` 的 provenance 与来源名；知识 → 文档 URI 与 chunk 序号可定位），报告可追溯比例；目标 1.0，低于 1.0 失败 | 统一入口 15.2：返回记忆中具有可访问来源和正确版本的比例 |

**契约**：D28 进入 `idp.telos.cmi` 1.4.0（ContextPackage 的 `omitted`，新定义 Omitted），只做新增。


## 11. M6 实施结果（2026-11-04，WSL 实测）

- D28：解析对每条去重后的候选记录未进包的原因：`budget`（token 或条目数）、`flagged`（`includeFlagged` 关闭时）、`candidate`、`disputed`、`forbidden`（PDP 义务排除来源）、`lowSimilarity`（低于 `SemanticFloor` 的仅向量命中）；全为 0 时不出现 `omitted`。候选、存疑、标记与排除来源以与检索同一查询条件的全文计数得到，ACL、敏感上限与租户隔离过滤掉的不计。
- D29：策略 `externalModelCeiling`（缺省 internal，迁移 0009）。高于它的记忆与文档在写入时不嵌入；投影 Worker 对其事件直接完成而不调用端点；回填跳过；整合分组不收它们。全文索引照常建立。下调策略在同一事务内清除新上限以上的已存向量；上调后由回填 Worker 补齐。
- D30：配置 `authorization.approvals`（`url`、`caFile`、`timeout`）。带 `approvalRef` 的转换先请求审批系统，回答须 `valid`、有审批人、`expiresAt` 在未来，且回显的 `recordId` / `to`（若有）与请求一致；否则 409 `APPROVAL_INVALID`，不可达或非 200 为 503 `APPROVAL_UNAVAILABLE`，记录状态不变。审计记 `approvalVerified`、`approvedBy`、`approvalExpiresAt`；未配置审批系统时引用照记，`approvalVerified: false`。策略 `requireApproval`（迁移 0010）使"候选 → active"必须带引用，否则 409 `APPROVAL_REQUIRED`；拒绝（→ revoked）不需要。
- D31：评估对每个返回条目以同一读者身份反查：记忆回到记录（来源与引用一致、仍 active、来源已登记），知识回到该 URI 的现行文档与存在的 chunk 序号。`docs/eval/` 报告 `traceabilityRate`；lexical 与 hybrid 均为 1.0，低于 1.0 测试失败。
- 契约 `idp.telos.cmi` 1.4.0（D28 的 `omitted` 与 Omitted 定义）只做新增，已登记到 idp-contracts。D29、D30 只改管理接口与配置，不进契约。

**验证**：单元（含 `internal/approvals` 的有效、拒绝、过期、无时效、对象不符、转换不符、不可达）、契约（1.4.0）、集成（新增 omitted-report、approval-verification、external-model-ceiling 三个场景）、评估集（含可追溯率）全部通过。

**局限（不标 PASS）**
- 审批只验证了假审批系统；与真实工单或审批平台的对接需按其接口写适配。
- `externalModelCeiling` 只管 CMI 自己调用的嵌入与整合模型；包交付给 HOST 或 EER 之后送往哪个模型，由它们的策略决定。
- `omitted` 的计数是全文路径上的近似：仅向量命中的候选、存疑或被标记条目不计入。

## 12. 补充：整合的跨副本互斥（2026-11-04）

§9 的局限"整合仍无跨副本互斥"已解决：`Consolidator.RunTenant` 先取该租户的 PostgreSQL 会话级咨询锁（`Store.TryWorkLock`，键为 `idp-cmi:consolidate:<tenant>` 的哈希，持锁连接专用、崩溃即释放）。取不到时本副本不做任何事：定时任务跳过该租户，管理员手动触发得到 409 `CONSOLIDATION_RUNNING`。集成测试 consolidation 场景：另一会话持锁时调用返回 409 且模型未被调用；同一锁不能取两次；其他租户不受影响；释放后正常整合。

## 15. 成员擦除自己的记忆（2026-11-06）

起因：idp-host 开始把对话写成 subject 作用域的情景记忆（HOST ADR D33），成员应当能看到并删除"关于自己的记忆"，而他们不是写入者（`recordedBy` 是 idp-host），也没有 cmi-writer 角色。

| # | 决策 | 理由 |
|---|---|---|
| D26 | **`POST /v1/memory/revoke` 允许 cmi-reader 撤销自己 subject 作用域里的记录**：只能按 `recordId`（按 `ref` 撤销仍要 cmi-writer，否则 403），只限 `scope = {subject, 调用者}`，不论谁写的；别人的记录或不存在的 id 一律 404（不泄露存在性）；不带 If-Match；审计动作 `memory.revoke_own`。存储层是单独的 `RevokeOwnMemory`，不改原有 `RevokeMemory` 的规则（写入者撤销自己写的、管理员撤销任何） | 一个人有权让系统忘记关于他的事；范围限定到他自己的 subject 作用域，不给读者任何别的撤销能力。测试：`tests/integration` 的 `memory` 子测试（按引用 403、他人记录 404、自己的 200、重复 404、列表里消失、他人的记录没动） |

契约 `idp.telos.cmi` 不变（请求体不是契约文档）。

## 16. 生产就绪：限额、运行指标、成员导出（2026-11-09）

| # | 决策 | 理由 |
|---|---|---|
| D34 | **写入限额与速率限制**：配置 `limits {maxRecordsPerScope, maxRecordsPerTenant, writesPerMinute}`（0 = 不限）。超限返回 429：`QUOTA_EXCEEDED`（作用域或租户已满，撤销或过期后腾出空间）、`RATE_LIMITED`（带 `Retry-After`）。条数在插入前检查，不在同一语句内，并发突发可小幅超出；速率是每主体、每副本一分钟固定窗口，内存实现 | 失控的 Agent 或写错配置的写入者不能把库写满；限额按作用域计（HOST 用同一个服务身份写所有成员的记忆，按写入者计无意义） |
| D35 | **运行指标与告警**：`idp_cmi_memory_writes_total{outcome}`、`idp_cmi_projection_pending`、`idp_cmi_projection_oldest_age_seconds`、`idp_cmi_db_up`；`deploy/observability/alerts.yaml`（SLO 记录规则与 8 条告警，promtool 单测）；SLO：可用性 99.5%、resolve p95 1 s、投影滞后 10 分钟 | 没有告警就是靠用户发现故障；指标名由测试保证存在，改名不会让告警静默失效 |
| D36 | **成员导出自己的记忆**：`GET /v1/memory/export`（cmi-reader 或 cmi-writer）返回调用者 subject 作用域里 CMI 当前视为有效的记录，信封 `idp-cmi.memory-export.v1`，`Content-Disposition: attachment`，超过 500 条时 `truncated: true`；永不包含别人的记录 | 数据主体访问权；与 D26（成员删除）配套 |

契约 `idp.telos.cmi` 不变（导出信封与 429 不是契约文档）。局限：限额计数不是原子的；速率限制按副本；导出只含有效记录，不含已过期、已撤销或待审的记录。

## 17. 检索质量：评测、真实嵌入模型、pgvector（2026-11-09）

起因：生产就绪盘点里"检索质量"一项。先建评测，再按数据决定，而不是凭感觉。

**评测集**（`tests/eval/dataset_large.json`，`docs/eval/LARGE.md`）：虚构的包裹承运商手册（中英文）、客户与订单记忆，88 条查询分 10 类（同义改写、关键词、跨语言、标识符、多答案、近似干扰、个人、线程、租户、无答案）。指标：Recall@1/3/5/10、MRR、nDCG@10、"无答案时返回空"的比例、禁止项（撤销、过期、被标记、他人）。`make test-eval` 校验全文基线逐字节不变；真实嵌入端点用 `IDP_EVAL_EMBEDDING_*` 环境变量接入（TEI 在本机 CPU 上跑通）。

两套数据，同一组冻结之前选定的配置（自建集 88 条查询，用来选；留出集 97 份文档 / 321 条查询，模型模拟，从不用来选阈值）：

| 配置 | 自建集 R@5 / MRR / 无答案返回空 | 留出集 R@5 / MRR / 无答案返回空 |
|---|---|---|
| 只全文 | 0.635 / 0.624 / 4 of 10 | 0.536 / 0.448 / 6 of 30 |
| Qwen3-Embedding-0.6B，原融合（取较大者，下限 0.35） | 0.891 / 0.760 / 3 of 10 | 0.577 / 0.473 / 5 of 30 |
| 校准，下限 0.45，混合 0.05 | 0.936 / 0.849 / 8 of 10 | 0.852 / 0.805 / 23 of 30 |
| **校准，下限 0.40，混合 0.05（推荐）** | **0.962 / 0.864 / 7 of 10** | **0.921 / 0.847 / 20 of 30** |
| 下限 0.50 | — | 0.708 / 0.696 / 23 of 30 |
| 校准 0.45 + 重排（10 个候选，下限 0.05） | 0.942 / 0.917 / 10 of 10 | 0.790 / 0.766 / 30 of 30 |
| 校准 0.40 + 重排（下限 0.01） | — | 0.887 / 0.832 / 29 of 30 |
| granite-embedding-97m-multilingual-r2（下限 0.75） | 0.891 / 0.808 / 1 of 10 | — |

| # | 决策 | 理由 |
|---|---|---|
| D37 | **嵌入要按模型校准**：配置 `embedding.queryPrefix` / `documentPrefix`（非对称模型的指令前缀；文档前缀的哈希进入 `embedding_model`，改了就重算，查询前缀不影响存量向量）、`floor`（余弦下限）、`lexicalBlend`（> 0 时相关度改为"余弦 + blend × 归一化全文分"，有向量的候选低于下限一律丢弃，没有向量的候选按全文半权保留）。默认值不变（0.35、旧融合），所以旧部署的行为不变 | 原融合里最佳全文命中归一化后恒为 1，垃圾查询也会返回东西（无答案返回空 3/10）；不同模型余弦分布差很多（Qwen3 在 0.45 附近分界，granite 要 0.75 以上），常数 0.35 对谁都不对。查询指令前缀对 Qwen3 有小幅收益（R@5 0.878 → 0.891）。**推荐 `floor` 0.40、`lexicalBlend` 0.05（Qwen3-Embedding-0.6B）**：我最初在自建集上选了 0.45，留出集显示 0.45 以上召回断崖式下降（0.50 时 R@5 掉到 0.708），而多拦住的无答案查询只多 3 条；0.40 在两套数据上召回都最高。这是只在一套数据上调参会得出错的结论的实例。**记忆另有下限 `embedding.memoryFloor`（0 = 同 `floor`；Qwen3 推荐 0.20）**：`floor` 是在知识分块上校准的，一条记忆是一整轮对话，答案常是其中顺带的一句，和问题的余弦更低。LongMemEval（`docs/eval/LONGMEMEVAL.md`，470 题）上含答案的轮次有 40% 低于 0.40，被整条丢掉，混合检索反而不如纯全文（any@5 0.851 对 0.875）；记忆下限 0.20 时为 0.930，全部证据进前 10 从 0.672 升到 0.857。代价：自建记忆集里问没说过的事时“什么都不返回”从 0.34 降到 0（`docs/eval/MEMORY.md`），拒答交给阅读模型。知识不能跟着降：留出集上 0.20 时无答案返回空只剩 2/30（0.40 时 20/30） |
| D38 | **可选 pgvector**：`Migrate` 在扩展可用时（幂等，晚装也行）加 `embedding_v vector` 列，用触发器与 `real[]` 保持同步（擦除、撤销清空数组时副本同步清空，写入路径一行不改）；语义检索改用原生 `<=>`；`idp-cmi vector-index DIMS` 为每种向量维度建部分表达式 HNSW 索引（`CONCURRENTLY`，`maintenance_work_mem` 可设，默认 1GB），查询自动识别并设置 `hnsw.ef_search ≥ LIMIT` 与迭代扫描。没有扩展时仍用 SQL 函数，行为不变；两条路径在评测集上给出同样的指标 | 实测（本机，1024 维）：SQL 函数逐行扫描 5 000 行 0.8 s（十万行按线性外推约 16 s，未实测）；原生精确扫描 50 000 行 22 ms；HNSW 在 5% 选择度过滤下 10–22 ms。HNSW 构建 50 000 × 1024 在默认内存下 233 s，所以构建要给内存。`LIMIT 200` 而 `ef_search` 默认 40 会静默只返回 40 行，查询侧必须设置 |
| D39 | **可选交叉编码器重排，默认关闭**：配置 `rerank {url, style tei\|cohere, model, top, floor}`。检索与打分之后，对最好的 `top` 个候选（默认 30，建议 10）用重排模型重新打分，相关度换成重排分，低于 `floor` 的丢弃，其余按它排序；候选的 `Score` 仍乘新鲜度。重排失败（超时、响应不完整）时保持之前的顺序并记警告，检索不受影响 | 交叉编码器把查询和文本一起读，它的分数对每个查询含义一致，所以一个阈值就能判断"这里没有答案"（嵌入余弦做不到）。**但它是取舍，不是白赚**：自建集上它显得很好（MRR 0.849 → 0.917），留出集上只排序不过滤时 MRR 仅 +0.012（0.805 → 0.817），加下限后无答案能全拦住（20 of 30 → 29 of 30），代价是召回少 3 到 7 个点（下限 0.40 加重排 0.01：R@5 0.921 → 0.887；0.45 加 0.05：0.852 → 0.790）。CPU 上约 0.85 s 每查询（10 个候选，p95 约 1.7 s）。所以：默认关；只在"宁可不答也不要答错"的场景下开，下限从 0.01 起、在自己的数据上测 |

局限与待办：两套评测数据都不是真实语料。自建集 88 条，既用来选又用来评；留出集由聊天模型模拟，它根据文档写出的问题措辞往往接近原文，所以对全文基线偏友好，嵌入的优势在真实问题上可能更大，也可能不同。两套数据给出的最佳下限不同（0.40 到 0.45）而召回在 0.45 以上陡降，说明阈值对语料敏感：**上线前必须在真实文档和真实问题上重测**，并按需给下限留余量。嵌入模型测了 Qwen3-Embedding-0.6B、granite-97m、multilingual-e5-large-instruct（R@5 0.827，余弦分布很高，下限 0.85 才能让无答案返回空，但召回掉到 0.744；该组数字未入库）；bge-m3（仓库只有 onnx）、jina v5、Qwen3-Embedding-4B/8B 未测（EmbeddingGemma 2 见本节末）；重排只测了 bge-reranker-v2-m3，生产要放 GPU 或接托管服务，GPU 路径尚未试；标识符类查询在语义主导模式下有一例（`HS 9503.00`）掉到下限以下，实体（`entities`）仍按精确匹配；多模态未做；pgvector 对每种维度需单独建索引，换模型要重建。Kubernetes 与 compose 里的 PostgreSQL 镜像已换成带 pgvector 的（kind 验收与备份演练在其上通过）。

**补测 EmbeddingGemma 2（2026-11-12）。** `google/embeddinggemma-2`（提交 f9972ac，Apache 2.0，只加载文本部分 270M，BF16，768 维）。text-embeddings-inference 1.9.4 还不认识它的架构（`embedding_gemma2`），所以用 sentence-transformers 6.3 临时起了一个 OpenAI 兼容端点（脚本未入库）；查询前缀 `task: search result | query: `，文档前缀 `title: none | text: `。它的余弦分布整体偏高（相关约 0.8、不相关 0.6～0.7），下限要按它重新校准：自建集上 0.68 最好，留出集上 0.66 最好，与 Qwen3 的 0.40 不能通用。

| 配置 | 自建集 R@5 / MRR / 无答案返回空 | 留出集 R@5 / MRR / 无答案返回空 | 留出集跨语言 R@5 / MRR |
|---|---|---|---|
| Qwen3-Embedding-0.6B，下限 0.40（现行） | 0.962 / 0.864 / 7 of 10 | 0.921 / 0.847 / 20 of 30 | 0.93 / 0.81 |
| EmbeddingGemma 2，下限 0.68 | 0.936 / 0.831 / 6 of 10 | 0.914 / 0.777 / 27 of 30 | 0.82 / 0.55 |
| EmbeddingGemma 2，下限 0.66 | 0.923 / 0.817 / 5 of 10 | 0.938 / 0.779 / 24 of 30 | 0.85 / 0.54 |

同语言的改写与关键词它略好（留出集改写 R@5 / MRR 0.98 / 0.87，Qwen3 0.91 / 0.83），**中英跨语言明显差**（MRR 0.54 对 0.81），而中文问题查英文资料（或反过来）正是 CMI 语料的常态。结论：不换，Qwen3-Embedding-0.6B 仍是推荐模型。它的长处是多模态，而 CMI 现在只收文本（记忆、知识文档、连接器只取文本类内容），用上多模态先要有接入、存储和"命中一张图时交给阅读模型什么"的设计，那是产品范围的事，不是换模型。LongMemEval 没有跑完（这个端点比 TEI 慢约三倍，全量约 85 分钟）：它只能回答英文对话记忆，结果怎样都不改变上面的结论。该组数字未入库。

## 18. 记忆评测与事实抽取（2026-11-09）

起因：对照 Mem0、Graphiti、Hindsight 等记忆系统的想法时，先问"我们现在的记忆到底差在哪里"。idp-host 现在每轮对话写一条"用户说了…助手答了…"的情景记忆（HOST D33）。

**评测**（`tests/eval/dataset_memory.json`、`memory_test.go`、`gen_memory.py`，结果 `docs/eval/MEMORY.md`）：25 个人物、1750 轮对话、6 个个人属性（四成被更新一到两次，夹杂闲聊和"同事的属性"干扰），350 条提问。同一份对话存两种：**原样存回合**（HOST 现在）和**抽取成事实**（每个事实一条，同属性的旧事实关闭有效期；这里抽取是精确的，所以是上限）。

| 存法（Qwen3 混合，下限 0.40），被更新过的属性 170 条 | 当前值第一 | 当前值在前 5 | 前 5 含过期值或同事的值 |
|---|---|---|---|
| 原样存回合（HOST D33） | 0.45 | 0.92 | 0.92 |
| 抽取成事实，精确（上限） | 0.96 | 0.99 | 0.00 |
| **抽取成事实，idp-host 的 Extractor + 本机 Qwen3.8-flash，第一版提示词** | 0.71 | 0.80 | 0.20 |
| **同上，改进后的提示词（HOST D34）** | **0.79** | **0.89** | **0.06** |

全文检索基线：当前值在前 5 仅 0.21（原样）/ 0.54（事实）。语义检索解决了召回；**原样存回合的问题是过期值**：被更新过的属性有 93% 的提问会同时取回旧值，模型要自己判断哪个是新的。事实抽取并关闭旧值的有效期后，旧值不再出现。问从未说过的事，原样存只有 4% 返回空，事实 34%（同一个人的其他属性也与问题相近），真实抽取同为 34%。

| # | 决策 | 理由 |
|---|---|---|
| D40 | **做事实抽取，分两步**：(1) CMI 提供原子的事实写入 `POST /v1/memory/facts`（主体作用域、属性键、取值、内容、出处）：同一事务里关闭同一主体同键的现行事实的有效期并写入新事实，同值重复写入只刷新；(2) idp-host 在每轮之后用模型**只从用户的话里**抽取事实再调用它，不再把助手的回答写进记忆 | 评测显示召回已不是瓶颈，过期值才是；"关闭有效期"用的是已有的双时间模型（D25），不需要图或新存储。只存用户的话还去掉了"助手答错被当成事实"的污染 |
| D41 | **事实写入的语义**：`POST /v1/memory/facts {key, value, scope, content, provenance, sensitivity, ...}`（cmi-writer，检查、配额、幂等键与 `POST /v1/memory/records` 相同）。事实是 `structured = {"fact": {"key", "value"}}` 的语义记忆，同一（租户、作用域、键）同一时刻至多一条现行值。在一个事务里、持（租户|作用域|键）的咨询锁：找出现行值 → 取值相同（忽略大小写和空白）则 `unchanged`（200，不写）；现行值比这条陈述更新则 409；否则把现行值的 `valid_until` 关到新值的 `valid_from`（状态仍是 active，版本加一，审计 `memory.fact.close`）并写入新记录（走 `insertMemory`：写入时注入扫描、嵌入、实体、投影都照常），返回 `created` / `updated` 与被关闭的记录 id。不接受 `validUntil`（下一个值就是它的终点）。迁移 0011 加部分表达式索引 | 关有效期而不是撤销或标"被取代"：D25 的双时间查询仍能回答"某天它是什么"，而可用谓词（`valid_until` 在未来）只看现行值，不需要改任何读路径；咨询锁让并发更新留下恰好一个现行值（测试：8 个并发写者）；评测里事实经此接口写入，全文基线的结果与手工关闭有效期的逐位一致 |

局限：精确事实是上限；真实抽取已经接进同一评测（`idp-host` 的 `TestExtractOnTheMemoryDataset` 产出 `tests/eval/extracted_*.json`，`IDP_EVAL_EXTRACTED` 读入）：1750 条用户消息，1.3% 的调用失败，268 条真值事实抽到 252 条（94%；第一版提示词 89%），键名更接近一个属性一个键（158 个，理想 150；第一版 168）；用的是一个模型（本机 Qwen3.8-flash），换模型要重测，且提示词是在这批数据上改的，换成真实对话要再看；属性是我设计的 20 个，真实对话的属性分布更杂；闲聊、同事的属性是模型写的，比真实的更干净；助手回答污染这一项只是间接涉及。

## 19. 安全评审后的加固（2026-11-10）

评审记录在 `docs/security/REVIEW-2026-11-10.md`。最重要的一条：**别人的个人记忆原来对任何同租户的 `cmi-reader` 可读**（只要显式指名那个作用域），之前的"记忆是私有的"验收没有覆盖到这一点。

| # | 决策 | 理由 |
|---|---|---|
| D42 | **(1) 个人记忆只有本人、写入它的服务（`cmi-writer`）和管理员能指名**：列表的 `scopeKind=subject&scopeId=`、resolve 的 `scope`/`scopes`、按 id 读取（404）都检查；对别人记忆的读取写审计 `memory.read_other`。**(2) 连接器的出站请求**：`cmi.URLWithin` 按解析后的协议、主机、端口与路径段边界判断"在 baseUrl 之下"（不再是字符串前缀）；连接器客户端不走环境代理、连接时拒绝非公网地址（`IDP_CMI_INGEST_ALLOW_PRIVATE=true` 放开）、重定向必须仍在 baseUrl 之下。**(3) 文件系统连接器默认禁用**，`IDP_CMI_FILESYSTEM_ROOT` 指定唯一根目录，解析符号链接后必须在其下，遍历不跟随符号链接。**(4) JWKS 必须是 https**（`IDP_CMI_ALLOW_INSECURE_JWKS=true` 显式放行开发网络），密钥在颁发方不可达时最多再用 24 小时。**(5) 开发模式在非回环监听上拒绝启动**，除非 `IDP_DEV_ALLOW_REMOTE=true`。**(6) `go.mod` 固定 `toolchain go1.26.10`**（本机 1.26.8 的二进制带 10 个标准库漏洞），CI 增加 `govulncheck` | 这些都是"默认就不安全"的行为；修复把安全作为默认，把不安全变成需要显式写出的运营选择，并在平台的开发配置里显式写明 |

未修复：线程作用域没有所有者（O1）、连接器请求头仍可带类凭据头（O3）、PDP `onError: skip` 的 fail-open（O5，需显式配置）。

## 20. 公开基准 LongMemEval（2026-11-11）

自建的记忆评测集是我们自己编的，分数没法和别人比。加了公开基准 [LongMemEval](https://github.com/xiaowu0162/LongMemEval)（500 题，每题约 50 次会话的历史），按 idp-host 的写法入库、按论文的会话级指标量检索，结果在 `docs/eval/LONGMEMEVAL.md`。它带出了两个决定：记忆单独的相似度下限（写在 D37 里：`embedding.memoryFloor`），和下面这条。

| # | 决策 | 理由 |
|---|---|---|
| D43 | **包内条目按相关度排，不按事件时间调整；消费方必须把每条的 `observedAt` 交给阅读模型**。考虑过并放弃的两种做法：分数相近的按时间排（新的在前）、包内说同一件事的条目之间新的在前。评测里也不再量“最新的证据是不是排最前”，改量“最新的证据在不在前 k 条里” | 起因：问一件后来改过的事，旧的那次有 29% 排在最新那次前面，担心模型照旧值回答。实验（`tests/eval/longmemeval_reader.py`，72 道知识更新题，同样的 10 条，只换顺序和带不带日期，本机 qwen3.8-flash 答题并裁判）：**带日期时三种顺序都是 63 / 72**，顺序不起作用；**不带日期**时相关度顺序 50、新的在前 46、旧的在前 63——模型没有日期就按“越靠后越新”猜，所以“新的在前”恰恰最差。两种重排的代价也量了：按分数带宽 10% 重排，全部证据进前 5 从 0.719 掉到 0.698；按主题分组重排不改包的内容，但前 5 条被打乱。结论是日期起作用，顺序不起作用。平台里的两个消费方都已带日期：idp-host 的每条上下文前有 `observed <时间>`（`cmiclient.ContextOf`），EER Intelligence 把 `observedAt` 原样交给 Decision Provider。新的消费方照此办理；实在不能给日期的，自己把条目按 `observedAt` 从旧到新排（63 / 72，和带日期一样） |

局限：答题实验只有一个阅读模型、一类题、72 题，裁判是同一个模型（同一句答案偶尔被判成两样，量级 1–2 题）；相关度顺序下带不带日期差 13 题，远大于这个噪声；带日期时三种顺序之间的 0 题差异则只能说“看不出差别”。LongMemEval 的会话是模型生成的英文闲聊，不是我们的真实语料。

## 21. 线程记忆的归属与连接器请求头（2026-11-12）

起因：安全评审（`docs/security/REVIEW-2026-11-10.md`）留下的 O1、O3。决策人要求先修这两项，再做检索上的实验。

O1 的实际暴露面：现在写线程作用域的只有 EER（每个决策一条 `thread:<executionId>` 的情景记忆，`acl: {}`），同租户任何 reader 只要知道执行 id 就能读；执行 id 和线程 id 会出现在运行记录、上下文包和日志里。HOST 只写个人作用域、只在解析时带线程作用域，Workspace 用默认作用域，平台的端到端路径不读线程记忆。

| # | 决策 | 理由 |
|---|---|---|
| D44 | **线程记忆默认归写入者**：写入线程作用域且没给 ACL（`subjects`、`roles` 都空）的记录，CMI 把 ACL 填成 `{subjects: [写入者], roles: [cmi-admin]}`，写在存储层唯一的写入路径 `insertMemory` 里（记录、事实、整合、共享都经过它），返回的记录带着这个 ACL。写入者要让别人读，就显式给 ACL（比如 HOST 以自己的身份替用户写，就写 `subjects: [用户]`）。读路径不改：ACL 本来就在每条读 SQL 里执行（列表、按 id、解析、实体视图、双时态），所以不是本人的 reader 指名线程时什么都拿不到，按 id 读得到 404，不会泄露"有没有"。迁移 `0012_thread_acl.sql` 给之前写的、没有 ACL 的线程记录补上同样的 ACL：该线程的写入者（不含整合与评估这两个内部写入者）加 `cmi-admin`；逐租户绑定执行（行级安全对表所有者也强制），有改动的租户写一条审计 `migration.0012_thread_acl`。租户、Agent、组织单元作用域不变：它们本来就是共享的，要保密的内容自己带 ACL | 评审建议的方向是"把线程所有者写进 ACL，用现有机制执行"。放在 CMI 这一侧兜底，而不是让每个写入方记得设 ACL：EER 不用改（它读写用同一个工作负载身份，默认 ACL 正好是它自己），以后的写入方忘了 ACL 也不会漏。没有选"线程所有者表"：谁拥有线程只有 HOST / EER 知道，CMI 只看得到写入者；也没有选"线程写入必须带 ACL（否则 422）"：那会让 EER 现有的写入失败 |
| D45 | **连接器请求头不能带凭据**：除了 `Authorization`，名字里有 auth、token、secret、key、cookie、session、pass、credential、signature、csrf、xsrf、jwt、bearer 的头，以及值以 Bearer / Basic / Digest / Token / Negotiate 开头的头，登记时一律 422（`cmi.CredentialHeader`）；之前存进库的这类头由迁移 0012 把值改成 `<redacted>`（保留名字，管理员看得到该删什么），抓取时遇到这类头直接拒绝（同步返回 502，任务记错误），不发出去 | 请求头明文存库、并原样返回给管理员；配置说明里"不要放凭据"没有强制。按名字的规则会误伤个别普通头（比如名字里带 key 的），对抓文档的 GET 请求影响很小，凭据本来就该放在文档库前面的反向代理里 |

测试：`tests/integration/thread_test.go`（不是本人的 reader 用 `scope`、`scopes`、列表、按 id 都读不到；写入者和管理员能读；显式 ACL 只共享给被指名的人；租户作用域不变；迁移在旧行上的效果、重跑不再改动、审计、被改写的连接器不再同步；各类凭据头被拒、普通头可用）、`internal/cmi/credentials_test.go`。原有的两处集成测试由 bob（写入服务）替 carol 写线程记忆，按 D44 改为显式 `acl.subjects: [carol]`。

局限：默认 ACL 用的是写入时令牌的 subject；同一个线程由多个身份写入时，各自的记录各归各的，互相读要显式 ACL。迁移把一个线程的所有写入者都放进该线程每条旧记录的 ACL，比按条归属宽一些，但不会比修之前更宽。

## 22. 多证据召回：按会话限额（2026-11-12）

起因：LongMemEval 上"全部证据都在前 k 条"偏低（跨会话 all@10 0.785、时间推理 0.740，而"至少一条"在 0.95 左右），猜测是同一会话的几轮占满了前 10 条，把别的证据会话挤了出去。实验（`IDP_EVAL_SESSION_CAPS`，不改产品代码）：同一个解析器取一个更大的候选池（100 条，受 32000 token 预算），每个会话最多留 c 条，取剩下的前 10 条。全部 470 题，混合检索（Qwen3-Embedding-0.6B，memoryFloor 0.20，blend 0.05）：

| 每会话上限 | any@5 | all@5 | all@10 | 答案轮@10 | 跨会话 all@10 | 时间推理 all@10 | 时间推理 答案轮@10 | 知识更新 答案轮@10 |
|---|---|---|---|---|---|---|---|---|
| 不限（现状） | 0.930 | 0.719 | 0.857 | 0.906 | 0.785 | 0.740 | 0.835 | 1.000 |
| 1 | 0.953 | 0.838 | 0.908 | 0.734 | 0.835 | 0.858 | 0.638 | 0.750 |
| 2 | 0.936 | 0.781 | 0.883 | 0.849 | 0.818 | 0.803 | 0.772 | 0.944 |
| 3 | 0.932 | 0.760 | 0.870 | 0.891 | 0.810 | 0.764 | 0.803 | 1.000 |

结论：猜测成立，同一会话挤占位置是真的（上限 1 时 all@5 +0.12、all@10 +0.05）；但一个会话里得分最高的那一轮常常不是含答案的那一轮，限额把答案轮挤掉了（上限 1 时答案轮@10 −0.17，时间推理 −0.20）。阅读模型读的是轮次不是会话，答案轮在不在包里才决定能不能答对，所以上限 1、2 得不偿失，上限 3 基本持平（all@10 +0.013，答案轮@10 −0.015）。**不做按会话限额。**全文检索上结论相同（上限 1：all@10 0.726 → 0.785，答案轮@10 0.811 → 0.702）。

### 默认预算下（同日）

上面的 LongMemEval 数字量的都是 10 条的包（预算 32000 token，实际约 2750 token：记忆条目的摘录截到 1200 字节，一条最多约 300 token）。CMI 的默认预算是 2000 token / 20 条（D5），HOST 的发布件不设 `context.maxTokens` 时用的就是它（本节初稿说默认包"只装得下三到六轮"，是忘了摘录截断，错了：实测平均 8.4 条）。`IDP_EVAL_BUDGETS=20:2000` 在同一份存储上再按默认预算解析一次；同时新量"答案可见"：含答案的那一轮在包里，且含答案的那句话的开头在摘录里（阅读模型看到的是摘录）。全部 470 题，混合检索：

| 预算 | 平均条数 / token | 任一证据 | 全部证据 | 答案轮在包里 | 答案可见 | 跨会话 全部证据 | 时间推理 答案轮 | 知识更新 最新证据 |
|---|---|---|---|---|---|---|---|---|
| 默认 2000 token | 8.4 / 1975 | 0.940 | 0.772 | 0.853 | 0.851 | 0.620 | 0.772 | 0.972 |
| 10 条（评测一直用的） | 10 / 2751 | 0.964 | 0.857 | 0.906 | 0.904 | 0.785 | 0.835 | 1.000 |
| 3000 token | 11.9 / 2970 | 0.964 | 0.860 | 0.906 | 0.904 | 0.777 | 0.835 | 1.000 |
| 4000 token | 15.7 / 3967 | 0.975 | 0.889 | 0.928 | 0.925 | 0.826 | 0.874 | 1.000 |

（证据与答案轮量的是整个包：10 条的包是前 10 条，其余是包里的全部条目。）全文检索同样随预算上升（答案轮 2000 / 3000 / 4000 token：0.772 / 0.808 / 0.834，10 条 0.811）。

结论：默认预算比评测量的包少约 1.6 条，含答案那一轮的召回少 5 个点，"全部证据"少 8.5 个点，跨会话题最多（全部证据 −16.5 个点）。3000 token 和 10 条基本相同（多出的约 2 条几乎没用）；4000 token 再涨一截（答案轮 +2.2 个点、全部证据 +2.9 个点，跨会话全部证据 +4.9 个点），回报在递减：2000 → 3000 每千 token 换答案轮 5.3 个点，3000 → 4000 换 2.2 个点。摘录截断几乎不丢答案（答案可见只比答案轮低 0.002～0.003；这是上限：量的是含答案那句话的开头在不在摘录里，答案本身可能还在更后面）。| # | 决策 | 理由 |
|---|---|---|
| D46 | **默认预算改为 3000 token**（条数上限仍是 20）：请求不带 `budget` 时用它（`context.DefaultMaxTokens`）。HOST 的发布件不设 `context.maxTokens` 时得到的就是它；EER 自己带预算（`EER_CMI_MAX_TOKENS`，缺省 2000），不受影响。需要更高召回的消费方自己设更大的预算（4000 token：答案轮 0.928） | 2000 token 的默认包比所有 LongMemEval 结论（含 D43 的阅读实验）所依据的 10 条包少约 1.6 条，含答案那一轮的召回低 5.3 个点；3000 token 恢复到那个水平，每个包多约 1000 token。没有直接选 4000：检索更好，但阅读模型面对约 16 条时答得是否更好没有量过 |

未做、可以试的：命中一轮时带上同一会话的相邻轮次（用 token 换召回，和预算一起看）。

## 23. 真实语料评测（2026-11-13）

起因：第 17 节写明"上线前必须在真实文档和真实问题上重测"。

- **语料：** 一份真实的内部设计文档，以中文为主，夹大量英文术语与代码标识符。文档按章节切分，同一文档的旧版本不收（同一 URI 下旧版本本来就被取代，D4）。
- **问题：** 文档所有者写的 40 个中文问题，其中 37 个文档里有答案、3 个没有；另把这 40 个问题译成英文，单独统计。
- **标注：** 答案章节经核对确定，平均每题约 3 个章节。
- **不进仓库：** 语料、问题和标注都不进仓库，测试 `TestRetrievalOnAnExternalSet` 通过 `IDP_EVAL_DATASET` 读取仓库外的数据文件。
- **指标：** 前 k 条里出现任一标注章节就算命中（hit@k）。评测自带的 R@k 是"标注章节被找回的比例"，每题有多个标注章节时偏严。

| 配置 | 中文 hit@1 / @5 / @10 | 英文 hit@1 / @5 / @10 | 无答案返回空 |
|---|---|---|---|
| 全文 | 0.46 / 0.81 / 0.81 | 0.32 / 0.62 / 0.73 | 0 / 6 |
| Qwen3 混合，下限 0.35～0.50（结果完全相同） | 0.51 / 0.78 / 0.92 | 0.35 / 0.59 / 0.78 | 0 / 6 |
| 下限 0.60 | 0.46 / 0.76 / 0.92 | 0.30 / 0.54 / 0.73 | 0 / 6 |
| 下限 0.70 | 0.38 / 0.49 / 0.54 | 0.27 / 0.41 / 0.46 | 0 / 6 |
| 下限 0.40 + 重排（bge-reranker-v2-m3，前 10 个候选，重排下限 0.01） | 0.51 / 0.78 / 0.89 | 0.41 / 0.65 / 0.76 | 2 / 6 |

结论：

1. **全文检索在前 5 条上与混合检索持平（0.81 对 0.78）。** 真实问题里带着大量文档原词和代码标识符，全文就能命中。向量检索的价值在前 10 条（0.92 对 0.81）。默认预算 3000 token（D46）大约装 8 条知识摘录，正好落在 5 和 10 之间。
2. **相似度下限在这份语料上几乎不起作用。** 现行的知识下限 0.40 什么也筛不掉；提到 0.70 时召回已经崩了，无答案的问题仍然不返回空。无答案的问题问的都是同一个系统的同主题内容，只是文档里恰好没有答案，余弦相似度分不出"相关但没答案"。
   - 下限保持现值：它挡的是离题问题，这在模拟集上有效。
   - "这里没有答案"交给读包的模型来判断：HOST 交给模型的条目都标为 informational，并带来源和观察时间。
3. **重排（下限 0.01）没有改变 D39 的结论，仍是以召回换拒答、默认关闭。**
   - 英文问法 hit@1 和 hit@5 各提高约 6 个点；中文前 10 条从 0.92 降到 0.89。
   - 6 个无答案问法里挡住了 2 个，都是语料完全没涉及其主题的那一题。
   - 另把 1 个有答案的中文问题判成了空。
   - 重排下限 0.05 的那一组没有跑完：CPU 上的重排太慢，测试在 40 分钟时超时，不计入。

局限：

- 只有一份语料、一位所有者、40 道题。
- 无答案问题只有 3 个，"返回空"的数字只能说明方向。
- 标注以每题 3 个左右章节为准，语料里可能还有别的章节也能回答，所以命中率会被低估。
- 英文问法是中文问题的翻译，不是独立写的；而且有不少标注章节本身就是英文，所以英文问法并不全是跨语言检索。

## 24. 知识库（2026-11-24；2026-11-25 评审后按决策人的裁定修订）

企业知识库计划在平台仓库 `docs/adr/knowledge-base-plan.md`。这一刀做库本身、三级可见、成员写入、生效窗口、结构分块和原件，契约 `idp.telos.cmi` 1.5.0 只做新增（新定义 KnowledgeBase；KnowledgeDocument 增 `knowledgeBase`、`validFrom`、`docType`、`owner`、`reviewDue`、`original`；ContextItem 增 `locator`）。D47–D50 是这一刀的基本决定，D51–D58 是评审后补写的语义规则：每一条都有对应的回归测试（见本节末的删除表）。

| # | 决策 | 理由 |
|---|---|---|
| D47 | **知识库是新对象**：`knowledge_bases`，作用域为企业、单元或个人。已有文档在迁移时归入以其来源为名的企业库，可见性不变（迁移的做法见下）。管理员不指明库的文档归入来源同名的企业库，库在第一次用到时建立。个人库必须用 `user` 来源；**一个成员只有一个个人库，按所有者（作用域）查找而不按名字**（`(租户, 作用域 id)` 在个人库上唯一）；`personal-` 前缀留给服务为成员建的库，管理员登记不得用。别人读不到的个人库，读取返回 404。归档后不再检索、不再接收文档，归档库里的文档在包的复验里是陈旧的；管理员可以重开任何库，成员只能重开自己的个人库（`POST /api/v1/knowledge/bases/{name}/unarchive`）。审计一律用库的 id 作资源 id（创建、归档、重开、读取），名字放在 detail 里 | 权限按库生效，而不是逐份文档配 ACL。按名字找个人库会让管理员建一个同名的库把成员锁在外面 |
| D48 | **成员写入**：`POST /v1/knowledge/documents` 允许读者与写入者往自己能写的库里写文档：个人库只有所有者能写（管理员也不能往成员的个人库里写，能撤回里面的文档）；企业库和单元库要求是该库的管理者（主体或角色）——是单元成员却不是管理者得 403，读不到的库是 404。不指明库时，第一次上传建立本人的个人库。文档的敏感级别不得高于写入者的上限和库的上限；没写敏感级别时用库的 `defaultSensitivity`。**每条成员路由都像管理员路由一样先问 PDP（D23）**：`knowledge.read`（列表、读取、下载）、`knowledge.write`（上传、存原件）、`knowledge.revoke`；PDP 的 `maxSensitivity` 与 `excludeSources` 对成员的列表、读取、撤回和原件下载同样生效。成员的列表与撤回用和读取相同的可见性（ACL、敏感级别、擦除、范围）：管理者撤不了自己读不到的文档；`If-Match` 不符在两条撤回路径上都是 409 | 成员不是管理员。写权限不等于读权限，两个都要过 |
| D49 | **知识文档按结构分块**：标题另起一块；表格放得下 1500 字节（`cmi.KnowledgeChunkBytes`）就整块，放不下就按行分组，每组重复表头和分隔行且不超过 1500 字节，单行超过 1500 字节的像文本一样切；围栏代码块（\`\`\` 与 ~~~）对结构解析不透明（里面的 `#`、`\|`、页标记都不算），整块一个 chunk，超过 1500 字节才按行切、每块重复围栏。没有标题、表格、围栏和页码标记的文本与原来的 `Chunk` 相同。每块带标题路径、页码、表名，经 `ContextItem.locator` 给出；**标题路径与表名永远在索引和向量的文本里**（标题不在正文里，章节要能按它的标题词找到——HEAD 能，第一版草稿不能），摘录是正文，前面加一行标题路径（`A › B`），模型看得见它在哪一节；**写入时的注入扫描（D12）扫的是模型会看到、索引会匹配的全部：标题路径、表名和正文**，标题里的"忽略之前的指令"和正文里的一样被打标、不进包；没有标题的块与原来逐字相同。建索引和取向量的文本最多 8192 字节（`MaxIndexTextBytes`，切的是上下文不是正文），交给嵌入服务时 64 条一批；一块嵌入服务不收（单独重试时仍失败）就记下原因跳过（`knowledge_chunks.embed_error`，D58）。记忆不走这条路径 | 一条条款要能按它所在的章节被找到，一行表格要能被找到并且摘录里就是这一行 |
| D50 | **原件单独存放**：文档版本可以另存一份原件，库里只留对象键、摘要、大小和媒体类型，键不出契约；读出时按摘要核对，不符是 500 并写日志。擦除域 `originals` 删掉对象之后，这次擦除才标 verified。没配对象存储时文本入库照旧，存原件得到 503；对象存储在后台连，CMI 不等它（D54）。键、竞态、下载头、配额见 D54、D55 | 原件不是检索用的正文 |
| D51 | **版本的身份是（租户、知识库、uri）**。版本号、取代、"现行"判断、as-of 都只在一个库之内比较；`(knowledge_base_id, uri, version)` 唯一。成员的上传和管理员指名了库的上传，uri 必须是 `kb://<库名>/<路径>`，否则 422，信息里说明应有的写法（拒绝，不改写）；uri 指着另一个库的 `kb://` 也是 422。成员没指名库时（本人个人库的名字带哈希，上传前无法知道）可以写 `kb://me/<路径>`，存入的是规范的 `kb://<个人库名>/<路径>`，返回的文档里就是规范写法；`me` 因此是保留名，不能登记同名的库或来源。管理员不指名库的上传（旧路径）与连接器一样保留各自的 uri，落在来源同名的企业库里：不同来源的库里相同的 uri 是两份文档，谁也取代不了谁。连接器的未变化检查（`ActiveDocumentDigest`）也按来源的库 | 审查里：成员往个人库传 `handbook://travel-policy`，企业库的 v1 被取代、全员读不到。三个方向（个人→企业、企业→个人、单元→企业）都有测试 |
| D52 | **"现行"只有一个定义**，检索、实体列表、omitted 统计、配额、管理员列表和 `VerifyPackage` 用同一条：一个文档是它的（库、uri）里最高的、没有被撤回、没有过期、没有被擦除、有效窗口含"现在"的那一版，并且所在的库是活动的。`validFrom` 缺省（NULL）表示"从一开始就有效"，不是 created_at；as-of 对没有 `validFrom` 的文档与这次改动之前完全一样（有效时间不受它的登记时间限制；已知时间不得早于它的登记时间）。**一个版本开始之后，它的结束不会让更早的版本复活**：在没有被撤回、没有被擦除、已经开始（`validFrom` ≤ 现在）的版本里取最高的；它的窗口含现在才是现行，不含就没有现行版本，不回退到更早的。检索、as-of、配额、列表、包复验同一条规则。理由：一个没有人重新确认过的旧版本，不该在更新的一版到期时悄悄回来（2025 年的费率表不能在 2027-01-01 重新生效）；到期是一个事实，撤回才是"这一版作废、回到上一版"的明确动作。**取代是推导的，不再写库**：新版本一开始，旧版本就不是现行，管理员列表里显示 superseded，旧行的存储状态不变（旧发布留下的 `superseded` 行按同一规则解读）。后果：撤回最新一版（回滚），上一版重新成为现行，检索、"现在"的 as-of 视图、包的复验同时给出同一个答案（之前 as-of 返回旧版而检索什么都不返回）；定为未来生效的版本不取代现行版本；一个有 `validUntil` 的新版本到期后，上一版**不**回来。**升级说明**：旧发布把被取代的版本存成 `superseded`，升级后这些行按这一条重新解读——被取代的版本在更新的一版被撤回之后会重新现行，这是和升级之前不同的地方（之前什么都不返回）；要让某份文档整个下线，撤回它的所有版本。包里引用的版本不再现行（有更新的版本已生效、撤回、过期、库归档、被擦除）就在复验里是陈旧的 | 审查 S6、S7：取代曾经是写入时的一次 UPDATE，与生效窗口、撤回不一致 |
| D53 | **个人库的范围与审计**：解析的缺省范围对每个人（管理员也一样）是：企业库、调用者所属单元的库、调用者自己的个人库。管理员读别人的个人库只能指名：解析时在 `scope`/`scopes` 里指名该成员的主体作用域（与个人记忆同一规则 D42：写入服务和管理员可以指名，读者不行），或按文档 id 读、按 `knowledgeBase` 列出、按名字读库。每次这样的读取记审计 `knowledge.read_other`（资源 id 是库 id；detail 有 via＝resolve／document／original／list、subject、client、actor；resolve 里按有 chunk 返回的库各记一条），读库的元数据记 `knowledge_base.read`；管理员的库列表也不含别人的个人库。别人读不到的文档是 404 | 计划选择点 5 (a)：管理员能读，每次读审计 |
| D54 | **原件的键、竞态与交付**：每次上传有自己的对象键 `kb/<租户>/<数据库里的文档 id>/<版本>/<上传 id>`（不用调用者写的 id 拼写）。流程：PDP → 权限（读得到且能写该库，**在读请求体之前**）→ 请求体边读边算 SHA-256、按媒体类型限长（25 MiB，pdf／pptx／图片 50 MiB，不另存一份拷贝）→ 写对象 → 在事务里锁库行、再锁文档行，**条件更新**（行仍指着本次上传开始时的对象、文档没有被擦除，否则 409／404 并删掉新对象）→ 提交之后再删旧对象（删失败只记日志）。写对象失败时库里不变，上一份原件仍在。擦除的屏障（`erasure_id`）在事务里重查，所以擦除开始之后不会再记入新键。上传不增加文档的 `revision`（它管撤回的 If-Match 与投影事件）。每个调用者同时最多 2 个上传（429）。下载一律是附件：`Content-Disposition: attachment; filename="original-<id 前八位>.<扩展名>"`、`X-Content-Type-Options: nosniff`、`Content-Security-Policy: sandbox`、`Cache-Control: private, no-store`；存的媒体类型每次下载前再按白名单核对，不在白名单里的按 `application/octet-stream` 给。对象存储配置 `IDP_CMI_ORIGINALS_CA_FILE`、`_TIMEOUT`（默认 2 分钟），桶检查每次 20 秒（`blob.CheckTimeout`），CMI 启动不等它：后台每 30 秒重试，之前原件一律 503；检查得到 403 不再当成桶不存在去建桶，只有 404 才建。**擦除按前缀清扫**：`originals` 域列出并删除 `kb/<租户>/<文档 id>/` 下的全部对象（`ListKeys`），不只删行里指着的那一个，删完再列一遍，还有剩的就让该域失败；所以替换时没删掉的旧对象、写了对象却没来得及提交（崩溃）留下的对象，都随文档的擦除一起消失。（崩溃留下的对象在它所属的文档被擦除时才被找到；文档一直没有被擦除时它只是占着存储，没有后台清扫，这是成本问题。）**对象存储不可达不算一次失败的尝试**：关着的门（`ErrUnavailable`）、5xx、429、超时、网络错误都归还这次尝试，擦除保持 pending，存储回来后完成，等多久都行；存储拒绝（403 等）才算失败。**记录时在事务里再核对**：锁了库行和文档行之后，库是否归档、调用者是否仍是管理者再判一次（归档了是 409，不再是管理者是 404，两种情况都删掉刚写的对象）。**对象键用数据库里的租户 id**（令牌里写成大写也一样），擦除的前缀因此总能找到它们。**全局的上传字节上限**：所有调用者同时在途的上传预留 `min(Content-Length, 类型上限)`（没有长度的按类型上限，长度超过类型上限在读之前就 422），合计不超过 `knowledge.maxInFlightUploadBytes`（缺省 256 MiB，至少要有最大的原件 50 MiB，否则启动失败），超出 429。**下载经临时文件**：边读边算摘要写进 `IDP_CMI_TEMP_DIR`（缺省系统临时目录，配了原件存储就在启动时检查它可写）里的文件，创建后立刻 unlink（保留文件描述符，崩溃不留东西），核对通过才发出，不整份读进内存；同时的下载不超过 `knowledge.maxConcurrentDownloads`（缺省 8），其中一个调用者至多 `knowledge.maxDownloadsPerCaller`（缺省 2），超出 429。上传和下载这两条路由有自己的截止时间 `knowledge.transferTimeout`（缺省 10 分钟），不受服务器 60 秒读写超时的限制（否则 50 MiB 的传输被卡在约 7 Mbit/s）。发布物的根文件系统是只读的，所以 `deploy/kubernetes/cmi.yaml` 给了一个 `emptyDir`（`sizeLimit: 512Mi` = 8 × 50 MiB 加余量）挂在 `/var/cache/idp-cmi`，`IDP_CMI_TEMP_DIR` 指向它；compose 需要给 cmi 服务一个同样位置的 tmpfs（`tmpfs: ["/var/cache/idp-cmi:size=512m"]`，见 `deploy/compose.yaml` 头部的说明）。**监控**：等对象存储的擦除有指标 `idp_cmi_erasures_waiting_for_store` 与 `idp_cmi_erasures_waiting_oldest_seconds`，并且每分钟至多一条警告日志写明等了多久 | 审查 S5、S11、S13 |
| D55 | **配额**：文档数是有现行版本的文档个数（一份文档不论几个版本只算一次），字节是索引文本加原件，只计没有被更新版本取代、没有撤回／过期／擦除的版本；定为未来生效的版本另计（防止用未来日期绕过）。新版本立即生效时扣掉它取代的那一版的字节；替换原件时旧原件只算一次；检查和写入在同一个事务里，锁库行（`FOR UPDATE`），并发突发不会超出。个人库自己的配额为 0 时用成员缺省，来自配置 `knowledge.personalQuotaDocuments`／`personalQuotaBytes`（缺省 **500 份文档、200 MiB**；写 0 表示不限）；企业库和单元库为 0 仍表示不限。超出 429 `QUOTA_EXCEEDED`。**已知的代价**：配额检查在持有库行锁时扫描该库里现行的文档，开销与库的大小成正比，同一个库的上传因此串行；现在不优化，库大到上传变慢时改成计数器 | 审查 S8：满库拒绝已有文档的新版本、个人库无限、原件不计、先查后写 |
| D56 | **文档标题进索引文本是一个设置，缺省关**（`knowledge.indexContext`；标题路径不在设置里，见 D49，永远在）。关着时没有标题的块的索引文本就是正文，评测语料没有 Markdown 标题，所以 `make test-eval` 不受 H1 的影响。**量过，没采纳——在这个知识库自己的标注题上重新决定（计划 2.6 节）**：在评测集上打开标题前缀（语料没有标题，所以量到的就是文档标题的作用）：大集词面 R@1 0.5641→0.5513（评审那次的草稿 0.5385），MRR 0.6239→0.6175（草稿 0.6122），R@5 0.6346→0.6346（草稿 0.6282），R@10 0.6603→0.6667，nDCG@10 0.6226→0.6205；留出集词面 R@1 0.3814→0.3918，R@5 0.5361→0.5326，MRR 0.4484→0.4552，nDCG@10 0.4797→0.4849；标注集混合 R@5 0.9444→1.0（旧并列顺序下；换成显式顺序之后这一项没有变化）。有升有降，差别在几道题之内，样本不够下结论。**并列分数的顺序**：词面检索里并列很多（中文按 bigram）。之前的顺序是查询计划碰巧留下的（HEAD 按 uri 索引扫描），换一个计划结果就变；现在写明：`ORDER BY r DESC, d.uri, d.version, c.seq`（外层，不再有内层排序，内层排序曾使大库上的词面解析慢一倍）。这把 `docs/eval` 重新定了一次基线（大集词面 R@1 0.5641→0.5513，MRR 0.6239→0.6147；留出集 R@1 0.3814→0.378，MRR 0.4484→0.4481），**并列的顺序本身就让 R@1 与 MRR 移动约一个百分点，上面打开上下文的差别（新基线上：大集 R@1 0.5513→0.5385，MRR 0.6147→0.6083；留出集 R@1 0.378→0.3883，MRR 0.4481→0.4547）都在这个噪声之内**。`IDP_EVAL_INDEX_CONTEXT=1 make test-eval UPDATE=1` 重复这次测量（会改 docs/eval，别提交） | 审查 B2：门禁不得因为一个没量过的默认值失败 |
| D57 | **擦除主体也擦掉他的个人库**：`subject` 选择器除了记忆，还选中他个人库里的所有文档，其文本块、原件（`originals` 域）、实体、包里的摘录按 D20 净化；其他文档里的 `owner` 若是该主体则清空。个人库里的文档不再留着成员自己起的路径：uri 改成 `kb://<库名>/erased-<文档 id>`、`created_by` 改成 `[erased]`，已存的包里引用这些文档的 `ref` 同步改写；主体被擦除的个人库改名为 `personal-erased-<库 id 前 12 位>`、`scope_id` 改成 `erased-<库 id>`、管理者清空并归档（成员若还在，下一次上传会建一个新库）。**主体擦除**（设计决定，评审时定的，不是别的擦除的做法）还处理该成员自己请求的包：`query` 与 `purpose` 换成墓碑，`requestedBy` 与指着他的 `scope` 换成一个只由这次擦除派生的稳定标记（`erased-<擦除 id 前 8 位>`，不是主体的哈希，猜名字也还原不了），列 `requested_by` 同样，包标 `redacted`；他撤回的文档的 `revoked_by` 也清掉。别的擦除（按记录、文档、引用、实体）不动提问人和提问原文：D20 擦除的是被引用的内容，不是谁问过。栅栏设在请求的事务里；请求之后才传进个人库的文档在 `content` 域开始时一并归入同一次擦除。`content` 域结束前核对：个人库里没有不在擦除之下的文档、没有还留着文本的块，否则该域失败、擦除不标 verified | 审查 S3：擦除标了 verified，个人库的文档、原件还在 |
| D58 | **一个无法索引的块不拖住回填，但只有输入错误才是永久的**：嵌入服务整批失败时逐条重试。只有嵌入服务拒绝文本本身（400、413"太长"、422）才算永久；401、403、404、405 这类是凭据或地址不对，不是文本的问题，按暂时的处理，并且记一条错误日志、计入 `idp_cmi_embed_failures_total{kind="refused"}`（`permanent`、`transient` 也在这个指标里）：记 `embed_error` 与当时的模型（原因最多 300 字符，另写一条警告日志），在换了嵌入模型之前跳过，管理员也可以清除（`POST /api/v1/knowledge/embed-errors/clear`）；它仍在词面索引里。无应答、5xx、429、超时、格式不对都是暂时的：计一次尝试（`embed_attempts`），下一次尝试的时间按 10 秒翻倍、至多一小时（`embed_retry_at`），成功后清零，等待期间不挡别的块。一个块都没成功而有暂时性错误，是服务端的问题，整批留给下一轮、什么也不记；每一条都是永久错误则都记下。投影事件同样处理，事件照常标为已处理（暂时失败的块由回填接着做） | 一块永远失败的内容不能让后面的内容永远嵌入不了 |
| D59 | **查询可以有自己的嵌入端点（`embedding.query`，可选）**：配了之后，一切查询侧的嵌入（解析与搜索、记忆召回，凡是嵌入提问者文字的地方，实际只有解析器一处）走它；一切文档侧的嵌入（投影 D26、回填、记忆与知识的写入）仍走主端点。模型、维度、查询前缀与文档前缀（D37）、CA 共用，因为同一个模型必须服务两边、向量才可比较：`embedding.query.model` 或 `dimensions` 若写了且与主端点不同，**启动即拒绝**（不写即可）；密钥不继承（`apiKey`／`apiKeyFile` 自己的，主端点的密钥不发往另一个地址）；`timeout` 缺省 10 秒（一次查询是有人在等的）。不配则与以前完全一样。**护栏**：启动时在后台（不挡启动），之后每 5 分钟（未通过时每 30 秒）把一条固定探测文字（不加前缀）发给查询端点，与**主端点对同一条文字的向量**比较，要求维度相等且余弦相似度至少 0.999。这个容差放过同一权重在 CPU 与 GPU（或 float32 与 bfloat16）上的数值差（量级约 0.9999），挡住量化过的副本（量级约 0.99）和别的模型（远低于此）；它是按这个量级定的，没有在 TEI 的两种硬件上实测，换了模型或硬件要重新核对（常量 `embedding.MinProbeCosine`）。**参照向量落库**：主端点正是被批量摄入占住的那个（一个请求可能排几分钟到几小时），所以探测不能每次都问它。主端点第一次回答探测文字时，它的向量存进 `embedding_probe_references`（迁移 0017：键为已存向量带的模型标识 `embedding_model`——含文档前缀的哈希，D37——加探测文字的 SHA-256；不属于任何租户，只有 `app.role = 'embedder'` 能读写，行级安全强制）；之后的探测只问查询端点，与存下的参照比较，**只有没有参照时才问主端点**（并存下它的回答）。换了模型或文档前缀就是新的标识，没有参照，不借用别的标识的。存下的参照与查询端点不符时不直接下结论（可能是过期：比如配置里改了维度），先问主端点一次、用新的回答比较并替换参照；主端点没有回答时，按存下的参照判不匹配。所以摄入期间重启：参照在库里，查询端点立即可用；没有参照而主端点忙：状态保持 pending（不是永远 unreachable），30 秒后重试。已知的限度：主端点背后换了权重而模型名不变，参照不会察觉（和 D11 里"模型名即身份"同一前提）。**通过之前、或探测失败之后，查询不用查询端点，也不改用主端点：只答词面检索**（和单端点失败时今天的行为一样）。选词面而不是主端点，是因为主端点正是被摄入占住的那个，查询排在后面等几十秒到几分钟，比一个词面答案更糟。探测没有结论（查询端点没答）时：已经是 ok 的保持 ok，其余保持原状（从未判过的是 unreachable，不匹配的仍是不匹配）。**失败**：查询端点的任何失败（连不上、超时、4xx、5xx，包括 413）都不让解析失败，只记一条警告、该次答词面检索，也不记任何"永久"：D58 讲的是文档。**整个请求失败要看得见**：嵌入端点连不上、超时、5xx 时（没有逐块结果），不消耗任何块的 `embed_attempts`/`embed_retry_at`（这是端点的问题，不是块的问题，D58 不变），但每个失败的请求计一次 `idp_cmi_embed_failures_total{kind="unavailable",role}`（该指标新增 `role` 标签：已有的 permanent、transient、refused 是 `role="documents"`；查询角色另计 `unavailable` 与 `refused`；400/413/422 是对某段文字的拒绝，不算端点故障），并有 `idp_cmi_embedding_last_success_timestamp_seconds{role}`（该角色最近一次成功的嵌入请求的 Unix 时间，启动后尚无成功为 0），告警可以写"N 分钟没有成功的嵌入"。批量回填在端点挂掉时会先试整批、再逐条试，所以一次回填可能计多次 `unavailable`（每个失败的 HTTP 请求一次）。其余指标：`idp_cmi_embedding_requests_total{role="query"\|"documents",outcome="ok"\|"error"\|"unavailable"}`（unavailable：一次查询因探测未通过而没有用查询端点；未配 `embedding.query` 时同样按角色计数）、`idp_cmi_query_endpoint_state{state="pending"\|"ok"\|"mismatch"\|"unreachable"}`（当前状态为 1）、`idp_cmi_query_endpoint_probes_total{result="ok"\|"mismatch"\|"error"}`；状态变为 ok 记一条 info，不匹配每次探测记一条 error（含原因：维度或余弦）。接线（谁用哪个端点）在 `internal/embedwire`，`main.go` 与集成测试用的是同一段代码。OpenAPI 与契约不变（没有外部可见的变化）。 | 在 4 个 CPU 上实测：摄入约 0.25 块/秒；单条查询嵌入本身 p95 约 220 毫秒；同一实例上做批量摄入时，查询排在整个摄入请求后面：每次 64 条输入时等 247 秒，每次 8 条输入时 p95 31 秒；另给查询一个 2 CPU 的实例，查询 p95 约 400 毫秒，摄入吞吐不变；批量摄入占着主端点时它的一个请求可以排到几分钟以上，所以探测只在没有参照时才问它。所以查询需要自己的端点；而两个端点配得不一样（别的模型、别的维度、量化过的副本）会悄悄把查询向量放进不属于它的空间，所以必须有探测，探测通过之前宁可不用 |

**迁移**（0013–0016）：迁移由模式所有者运行；所有者不是超级用户时 FORCE 行级安全对它同样生效，回填读不到任何行。所以每个读写了现有行的迁移在**同一事务里对相关表 `NO FORCE ROW LEVEL SECURITY`，回填，再 `FORCE`**（`sources`、`knowledge_documents`、`knowledge_chunks`；新表 `knowledge_bases` 在回填之后才启用 RLS）。没有选择"逐租户设置租户再分批"，因为回填要跨所有租户而且是一条语句。`valid_from` 对存量文档保持 NULL（D52）；旧的 `(tenant_id, uri, version)` 唯一约束换成 `(knowledge_base_id, uri, version)`。**升级的代价（0013、0015）**：0013 对 `sources`、`knowledge_documents` 取 ACCESS EXCLUSIVE 锁（改约束、加列），0015 对 `knowledge_chunks` 取同样的锁，并且 `UPDATE ... SET index_text = content` **改写每一个 chunk 行**（一个事务；表和 GIN 索引暂时涨一倍，事后要 VACUUM）。停机时间随语料大小增长：在本机（SSD，PostgreSQL 17）上 30 万个 chunk、620 MB（表加索引）约 7 秒，即每个 chunk 约 25 微秒、每 100 MB 约 1 秒；估算办法是 `SELECT count(*), pg_size_pretty(pg_total_relation_size('knowledge_chunks')) FROM knowledge_chunks`，再用上面的比例，并且在生产库的恢复副本上量一次再定窗口。升级期间服务读写同一批表会等锁，所以按停机处理。测试 `TestMigrationOnAPopulatedDatabase` 在模式 12 的库里放进数据再升级，分别用超级用户和非超级用户的所有者各跑一遍。

**配置**：`knowledge.indexContext`、`knowledge.personalQuotaDocuments`、`knowledge.personalQuotaBytes`、`knowledge.maxInFlightUploadBytes`、`knowledge.maxConcurrentDownloads`、`knowledge.maxDownloadsPerCaller`、`knowledge.transferTimeout`（配置文件）；`IDP_CMI_ORIGINALS_CA_FILE`、`IDP_CMI_ORIGINALS_TIMEOUT`、`IDP_CMI_TEMP_DIR`（环境变量）；`embedding.query.baseUrl`、`.apiKey`／`.apiKeyFile`、`.timeout`（D59，配置文件）。迁移 0017（`embedding_probe_references`）是新增的表，不改旧表。

**验证**：契约测试；`make test`、`make test-integration`、`make test-integration-pgvector`、`make test-eval`（见下表对应的测试）。

**删除表**：每个控制各删一次，下面的测试必须失败（`tests/integration/` 里的测试用 `make test-integration` 的方式运行，单元测试在各自的包里）。

| # | 删掉的控制（每行只删这一处） | 失败的测试 |
|---|---|---|
| R01 | version identity per base: the replacement/in-force checks compare uri across bases | `TestConnectorURIsNeverCrossBases` |
| R02 | kb://<base>/ uri required for uploads into a base | `TestPersonalBaseNamingAndUnarchive`、`TestVersionIdentityIsPerBase` |
| R03 | a uri naming another base is refused | `TestVersionIdentityIsPerBase` |
| R04 | index context setting off by default | `TestKnowledgeHeadingIndexSetting`、`TestRetrievalOnTheHeldOutSet`、`TestRetrievalOnTheLargeSet` |
| R05 | equal scores are ordered by uri, version and chunk (outer tie-break) | `TestRetrievalOnTheHeldOutSet`、`TestRetrievalOnTheLargeSet` |
| R06 | large tables are cut into row groups | `TestLargeTableIsSplitIntoRowGroupsThatRepeatTheHeader`、`TestHugeTableIsAccepted`、`TestLargeTableRowIsRetrievableAndExcerpted` |
| R07 | a row longer than the cap is cut like text | `TestRowLongerThanTheCapIsCutLikeText` |
| R08 | fenced code is opaque to the structure parser | `TestFencedCodeIsOpaque`、`TestLongFencedCodeIsCutWithTheFenceRepeated` |
| R09 | a long fence is cut with the fence repeated | `TestLongFencedCodeIsCutWithTheFenceRepeated` |
| R10 | the indexed and embedded text is bounded | `TestIndexTextIsBounded` |
| R13 | default scope: administrators see only enterprise, their units and themselves | `TestAdministratorReadsAPersonalBaseOnlyByNamingIt` |
| R14 | a resolve that reads another member's chunks is audited | `TestAdministratorReadsAPersonalBaseOnlyByNamingIt` |
| R15 | a read of another member's document or original by id is audited | `TestAdministratorReadsAPersonalBaseOnlyByNamingIt` |
| R16 | an administrator does not write into a member's personal base | `TestAdministratorReadsAPersonalBaseOnlyByNamingIt` |
| R17 | member routes ask the PDP | `TestMemberKnowledgeRoutesAskThePDP` |
| R18 | the PDP's obligations narrow member reads | `TestMemberKnowledgeRoutesAskThePDP` |
| R19 | excluded sources apply to member reads of documents and originals | `TestMemberKnowledgeRoutesAskThePDP` |
| R20 | erasure of a subject covers their personal base | `TestSubjectErasureCoversThePersonalBase` |
| R21 | documents that reach the base after the request are claimed | `TestSubjectErasureCoversThePersonalBase` |
| R22 | owner fields naming the subject are erased | `TestSubjectErasureCoversThePersonalBase` |
| R23 | first use of a base: INSERT ... ON CONFLICT DO NOTHING then SELECT | `TestConcurrentFirstUseNeverFails` |
| R24 | source base: ON CONFLICT DO NOTHING | `TestConcurrentFirstUseNeverFails` |
| R25 | the base row lock serializes version numbers and quota checks | `TestConcurrentFirstUseNeverFails`、`TestQuotaHoldsUnderConcurrency` |
| R27 | the row is updated only if it still points to what the upload started from | `TestOriginalReplacementRacesAndFailures` |
| R28 | erasure is re-checked inside the transaction that records the key | `TestOriginalAttachedWhileTheDocumentIsErased` |
| R30 | the replaced object is deleted only after the commit | `TestOriginalReplacementRacesAndFailures` |
| R31 | an object whose row was not updated is deleted | `TestOriginalAttachedWhileTheDocumentIsErased`、`TestOriginalReplacementRacesAndFailures` |
| R32 | package verification uses the one definition of current | `TestNewVersionInForceCondition`、`TestPackageStaleness` |
| R33 | a version not yet in force does not hide the one in force | `TestNewVersionInForceCondition` |
| R34 | an archived base makes its documents not current | `TestPackageStaleness` |
| R35 | a document written without validFrom has none (NULL = from the beginning) | `TestAsOfOfADocumentWithoutValidFrom`、`TestNewVersionInForceCondition` |
| R36 | as-of: a revoked newer version no longer hides the older one | `TestRevokedSuccessorLeavesOneAnswer` |
| R37 | a new version of a document the base holds does not count twice | `TestQuotaCounting` |
| R38 | a version in force frees the bytes of the one it replaces | `TestQuotaCounting` |
| R39 | originals count toward the bytes of a base | `TestQuotaCounting` |
| R40 | a personal base has the member default quota | `TestQuotaCounting` |
| R41 | an original on a replaced or revoked version is not counted, a replacement counts once | `TestQuotaCounting` |
| R42 | downloads are attachments | `TestOriginalDownloadHeaders` |
| R43 | downloads are sandboxed | `TestOriginalDownloadHeaders` |
| R44 | downloads are nosniff | `TestOriginalDownloadHeaders` |
| R45 | the stored media type is checked against the allow-list on download | `TestOriginalDownloadHeaders` |
| R46 | uploads of originals are limited to the allow-list of media types (checked in the route, in CheckOriginalWrite and in PutOriginal) | `TestOriginalDownloadHeaders` |
| R47 | the permission is checked before the body is read (in the route and in PutOriginal; removed together) | `TestOriginalPermissionBeforeBodyAndSizeLimit`、`TestOriginalRouteAnswersBeforeTheBodyArrives` |
| R48 | the body is bounded as it is read | `TestOriginalPermissionBeforeBodyAndSizeLimit` |
| R49 | concurrent uploads per caller are bounded | `TestOriginalUploadsPerCallerAreBounded` |
| R50 | the digest of a stored original is checked on download | `TestOriginalDigestMismatchIsAServerError` |
| R51 | list of member documents applies ACL and sensitivity | `TestMemberListAndRevokeFollowReadVisibility` |
| R52 | a manager cannot revoke what they cannot read | `TestMemberListAndRevokeFollowReadVisibility` |
| R53 | a stale If-Match is a conflict on both routes | `TestMemberListAndRevokeFollowReadVisibility` |
| R54 | a missing bucket (404) is created, anything else is an error | `TestEnsureBucketCreatesOnlyAMissingBucket` |
| R55 | originals answer unavailable until the store is reached | `TestGateAnswersUnavailableUntilTheStoreIsReached`、`TestOriginalStoreGate` |
| R56 | the migration sees the rows as a schema owner without superuser (sources) | `TestMigrationOnAPopulatedDatabase` |
| R57 | the migration sees the rows (documents) | `TestMigrationOnAPopulatedDatabase` |
| R58 | the migration sees the rows (chunks) | `TestMigrationOnAPopulatedDatabase` |
| R59 | FORCE row-level security is switched back on after the backfill | `TestMigrationOnAPopulatedDatabase` |
| R60 | the name prefix personal- is reserved | `TestKnowledgeBasesAreScoped` |
| R61 | a member has one personal base (unique by owner) | `TestKnowledgeBasesAreScoped` |
| R62 | only a manager (or the owner) writes a base | `TestKnowledgeBaseManagersAndCeilings` |
| R63 | the base's sensitivity ceiling holds | `TestKnowledgeBaseManagersAndCeilings` |
| R64 | the writer's sensitivity ceiling holds | `TestKnowledgeBaseManagersAndCeilings` |
| R65 | the base's default sensitivity is applied | `TestKnowledgeBaseManagersAndCeilings` |
| R66 | an owner may reopen their archived personal base | `TestPersonalBaseNamingAndUnarchive` |
| R67 | the personal base is found by its owner (the name is derived from a safe encoding) | `TestPersonalBaseNameIsSafeForAnySubject`、`TestPersonalBaseNamingAndUnarchive` |
| R68 | erasure of originals fails when the store refuses (the delete and the check after it) | `TestErasureFailsWhenAnObjectSurvivesItsDelete`、`TestOriginalErasureFailureIsNotVerified` |
| R69 | a chunk's heading, page and table are exposed as the item's locator | `TestKnowledgeHeadingIndexSetting` |
| R70 | the connector digest check is per base | `TestConnectorURIsNeverCrossBases` |
| R71 | naming a personal base in the administrator's list is audited | `TestAdministratorReadsAPersonalBaseOnlyByNamingIt` |
| R72 | the administrator's list leaves other members' personal bases out | `TestAdministratorReadsAPersonalBaseOnlyByNamingIt` |
| R73 | a version replaced stays in the list as superseded (derived status) | `TestMigrationOnAPopulatedDatabase`、`TestNewVersionInForceCondition` |
| R74 | the quota check of a new version | `TestKnowledgeBasesAreScoped`、`TestQuotaCounting`、`TestQuotaHoldsUnderConcurrency` |
| R75 | an expired newest version leaves no current version (current view) | `TestExpiredNewestVersionDoesNotResurrectAnOlderOne` |
| R76 | an expired newest version leaves no current version (as-of) | `TestExpiredNewestVersionDoesNotResurrectAnOlderOne` |
| R77 | a swept (expired) newest version still counts as the newest | `TestExpiredNewestVersionDoesNotResurrectAnOlderOne` |
| R78 | the originals erasure sweeps the document's whole prefix | `TestSubjectErasureLeavesNothingThatNamesTheMember` |
| R79 | the erasure lists the prefix again and fails if an object survived | `TestErasureFailsWhenAnObjectSurvivesItsDelete` |
| R81 | the closed gate is a transient condition | `TestTransientErrors`、`TestErasureWaitsForTheObjectStore` |
| R82 | a 5xx answer of the store is a transient condition | `TestTransientErrors`、`TestErasureWaitsForTheObjectStore` |
| R83 | a personal document keeps no member-chosen path after its erasure | `TestSubjectErasureLeavesNothingThatNamesTheMember` |
| R84 | the erased subject's personal base is renamed and closed | `TestSubjectErasureLeavesNothingThatNamesTheMember` |
| R85 | the stored packages' refs are rewritten | `TestSubjectErasureLeavesNothingThatNamesTheMember` |
| R87 | a transient failure waits out a backoff before the retry | `TestTransientEmbeddingFailureIsRetried` |
| R88 | a permanent embedding error is forgotten when the model changes | `TestPermanentEmbeddingErrorIsClearedByAModelChangeOrAnAdministrator` |
| R89 | an administrator can clear embedding errors | `TestPermanentEmbeddingErrorIsClearedByAModelChangeOrAnAdministrator` |
| R90 | a successful embedding clears the retry bookkeeping | `TestTransientEmbeddingFailureIsRetried` |
| R91 | a transient failure counts an attempt and sets the next time | `TestTransientEmbeddingFailureIsRetried` |
| R92 | base archived / manager removed is checked again when the original is recorded | `TestOriginalRechecksBaseAndManagerWhenRecording` |
| R95 | me is reserved as a source name | `TestReservedNames` |
| R96 | me is reserved as a base name | `TestReservedNames` |
| R97 | a prose line that starts with a pipe is not a table row | `TestChunkerQuirks` |
| R98 | a setext heading is a heading | `TestChunkerQuirks` |
| R99 | a table marker names the next table of its own section only | `TestChunkerQuirks` |
| R100 | the heading path of a chunk is always in the indexed and embedded text | `TestChunkKnowledgeHeadingsTablesAndPages`、`TestKnowledgeHeadingIndexSetting` |
| R101 | the excerpt of a chunk starts with its heading path | `TestKnowledgeHeadingIndexSetting` |
| R102 | a download's temporary file is unlinked at once | `TestDownloadsNeedAWritableTempDirAndLeaveNothingInIt` |
| R103 | downloads use the configured temporary directory | `TestDownloadsNeedAWritableTempDirAndLeaveNothingInIt` |
| R105 | a download gives its place back when it ends | `TestDownloadsAtOnceAreBounded` |
| R106 | a 401/403/404 of the embedder is not an input error | `TestPermanentErrors`、`TestAnExpiredEmbedderCredentialMarksNothingPermanent` |
| R107 | an embedder that refuses the caller is counted and logged | `TestAnExpiredEmbedderCredentialMarksNothingPermanent` |
| R108 | object keys carry the database's tenant id | `TestObjectKeysUseTheCanonicalTenant` |
| R110 | the erased subject's own packages lose their query and their name | `TestSubjectErasureRedactsTheMembersOwnPackagesAndRevocations` |
| R111 | a document the erased subject withdrew no longer names them | `TestSubjectErasureRedactsTheMembersOwnPackagesAndRevocations` |
| R112 | an upload reserves its own length, not the most its type may have | `TestUploadBytesInFlightAreBoundedAndDownloadsAreStreamed` |
| R113 | a length above the limit of its type is refused before the body is read | `TestUploadBytesInFlightAreBoundedAndDownloadsAreStreamed` |
| R114 | maxInFlightUploadBytes must cover the largest original | `TestValidateUploadBudget` |
| R116 | an erasure that finished is no longer counted as waiting | `TestErasureWaitsForTheObjectStore` |
| R11 | an input error of one chunk is recorded and skipped, not retried for ever | `TestBackfillSkipsAChunkThatCannotBeEmbedded`、`TestPermanentEmbeddingErrorIsClearedByAModelChangeOrAnAdministrator` |
| R26 | every upload of an original has its own object key | `TestOriginalReplacementRacesAndFailures` |
| R29 | the object key is built from the database's document id | `TestOriginalKeyUsesTheCanonicalID` |
| R86 | only an input error is a permanent embedding error | `TestPermanentErrors`、`TestTransientEmbeddingFailureIsRetried` |
| R93 | the bytes of uploads in flight are bounded over all callers | `TestUploadBytesInFlightAreBoundedAndDownloadsAreStreamed` |
| R115 | an erasure waiting for the object store is counted | `TestErasureWaitsForTheObjectStore` |
| R12 | an endpoint that is down is not mistaken for a poisoned chunk | `TestBackfillSkipsAChunkThatCannotBeEmbedded` |
| R80 | an unreachable object store does not consume an erasure attempt | `TestErasureWaitsForTheObjectStore` |
| R117 | the injection scan covers the heading path line a model sees, not only the body | `TestInjectionInAHeadingIsFlaggedLikeOneInABody` |
| R118 | one caller's downloads are bounded within the global limit | `TestDownloadsPerCallerAreBounded` |
| R119 | the routes that move originals have their own deadline | `TestTransferRoutesHaveTheirOwnDeadline` |
| R104 | concurrent downloads are bounded | `TestDownloadsAtOnceAreBounded` |
| R120 | queries are kept off the query endpoint until its probe has passed | `TestGuardKeepsQueriesOffAnEndpointThatHasNotPassed`、`TestGuardRefusesADifferentDimensionOrModel`、`TestAMismatchedQueryEndpointIsNotUsed`、`TestAQueryEndpointNotYetCheckedIsNotUsed` |
| R121 | a query is never embedded on the documents endpoint instead (lexical only) | `TestGuardKeepsQueriesOffAnEndpointThatHasNotPassed`、`TestGuardRefusesADifferentDimensionOrModel`、`TestAMismatchedQueryEndpointIsNotUsed`、`TestAQueryEndpointNotYetCheckedIsNotUsed` |
| R122 | the probe compares the dimensions | `TestGuardRefusesADifferentDimensionOrModel` |
| R123 | the probe requires a cosine of 0.999 | `TestGuardToleranceIsACosineOf0999`、`TestGuardRefusesADifferentDimensionOrModel`、`TestAMismatchedQueryEndpointIsNotUsed` |
| R124 | an inconclusive probe leaves a passed (or failed) check as it is | `TestGuardAnInconclusiveProbeChangesNothing` |
| R125 | embedding requests are counted by the role they serve | `TestCountedTellsTheRole` |
| R126 | a different model for queries is refused at start | `TestEmbeddingQueryEndpoint` |
| R127 | different dimensions for queries are refused at start | `TestEmbeddingQueryEndpoint` |
| R128 | the query endpoint does not inherit the main endpoint's key | `TestEmbeddingQueryEndpoint` |
| R129 | the probe uses the kept reference vector (the documents endpoint is not asked) | `TestGuardUsesAKeptReferenceAndNeverAsksABusyDocumentsEndpoint`、`TestGuardKeepsTheFirstAnswerOfTheDocumentsEndpoint`、`TestTheProbeReferenceSurvivesARestart` |
| R130 | the documents endpoint's first answer is kept | `TestGuardKeepsTheFirstAnswerOfTheDocumentsEndpoint`、`TestGuardReplacesAStaleReference`、`TestTheProbeReferenceSurvivesARestart` |
| R131 | a kept reference that does not match is replaced by a fresh answer, not trusted | `TestGuardReplacesAStaleReference` |
| R132 | the reference is keyed by the model identity (another identity borrows none) | `TestTheProbeReferenceSurvivesARestart` |
| R133 | references are read and written under the embedder role (row-level security) | `TestTheProbeReferenceSurvivesARestart` |
| R134 | no reference and a busy documents endpoint leaves the state pending, not unreachable | `TestGuardAnInconclusiveProbeChangesNothing`、`TestGuardKeepsTheFirstAnswerOfTheDocumentsEndpoint`、`TestTheProbeReferenceSurvivesARestart` |
| R135 | documents are embedded on the main endpoint (the wiring main.go uses) | `TestQueriesAndDocumentsUseTheirOwnEndpoints`、`TestWithoutAQueryEndpointQueriesUseTheMainOne`、`TestAnEmbedderOutageIsCountedPerRole` |
| R136 | queries go through the guard, never straight to the query endpoint | `TestAMismatchedQueryEndpointIsNotUsed`、`TestAQueryEndpointNotYetCheckedIsNotUsed` |
| R137 | a whole-request failure is counted as unavailable, per role | `TestFailureKindsAndLastSuccess`、`TestAnEmbedderOutageIsCountedPerRole` |
| R138 | the last-success time moves only on a success | `TestFailureKindsAndLastSuccess` |

R04、R05 在评测测试（`TestRetrievalOnTheLargeSet`、`TestRetrievalOnTheHeldOutSet`，`make test-eval`）里失败（R04 还在 `TestKnowledgeHeadingIndexSetting` 失败），其余在 `make test`（单元）与 `make test-integration`（集成）里失败。没有单独一行的控制：对象键用数据库租户 id 时，擦除前缀里的租户 id 也用数据库的写法（`deleteOriginals` 里的 `current_tenant()` 查询）——擦除的工作线程本来就用数据库的写法调用，只有键本身是令牌写法时才露出来（R108）；擦除里 `verifyPersonalErased`（核对个人库没有残留）——栅栏的认领（R21）已经保证没有残留，核对是第二道防线，单独删掉不会让任何测试失败，与认领一起删时 R21 的测试失败；媒体类型白名单在路由、`CheckOriginalWrite`、`PutOriginal` 三处各查一次，R46 把三处一起删；"先查权限再读请求体"在路由和 `PutOriginal` 各有一道，R47 把两道一起删。

## 25. 组件边界：知识留在 CMI（2026-11-25，决策人裁定）

问题：知识库的路线图（入库管道、连接器、去重与冲突、知识缺口、负责人与复核、外部 MCP 入口）远大于记忆，要不要把知识管理拆成独立的仓库或组件。2026-11-25 实测：CMI 非测试 Go 代码约 1.36 万行（含测试约 2.4 万行），按文件名粗分，知识相关（文档、分块、原件、嵌入）约 3600 行，约四分之一；记忆约 1000 行，擦除约 650 行，上下文包与解析器约 700 行。

| # | 决策 | 理由 |
|---|---|---|
| D60 | **知识管理留在 CMI，不拆仓库**：知识的权威仍是 CMI（平台 `catalog/ownership.yaml`：KnowledgeDocument、KnowledgeBase、知识文档的原件）。**文档转换与 OCR 另立运行单元，不进 CMI 的进程**（平台 `docs/adr/knowledge-base-plan.md` 第 5 节）：第一期（有文字层的 PDF 与 Office，不用视觉模型）用 idp-sandbox 的 office 档位（`pdftext`、`officecli`，在 gVisor 里隔离），按计划选择点 1 的 (a) 另部署一个专做摄入的实例，不新建仓库；计划第 5 节列的三处（文件进出只接 Workspace、沙箱只认网关签名的调用者、容量）在 KB3 开头先实测。选定 OCR / 版面解析器之后，常驻的文档处理服务（选择点 1 的 (d)）放进**独立的新仓库**，不做成 idp-sandbox 里的又一个程序；接口是"文件进，带页码、标题与表格位置的结构化文本出"，它不拥有数据，原件与转换结果仍归 CMI。**先拆进程，再谈拆仓库**：同一仓库出两种运行形态，一种是 API 与 resolve，一种是后台工作（嵌入投影与补算、连接器处理与入库编排、擦除清理、整合、过期清扫），分开部署，资源互不影响。写这一条时 `serve` 把两者放在同一个进程里；两种运行形态由 **D97** 实现（子命令 `api` 与 `worker`，`serve` 仍是两者合一）。 | **三处耦合**：(1) 一次 `resolve` 同时取记忆与知识，合在一起排序（`kinds`），封成一个上下文包；(2) 两者共用同一套可见性（租户 RLS、ACL、组织单元 D22、敏感级别、外部模型上限 D29），权限与检索在同一条 SQL 里（D7、D11）。拆开要么两边各写一套权限（会漂移），要么跨服务合并结果（做不到同一条 SQL）；(3) 包同时引用知识版本与记忆（`VerifyPackage`），一次主体擦除覆盖七个域并只给一个"已核实"（D20、D57），拆开就成了跨服务、要补偿的流程。**另外**：嵌入投影与补算、D58、D59、pgvector、评测工具由记忆与知识共用；改所有者牵动契约 `idp.telos.cmi` 与 HOST、EER、Workspace 三个使用方；每多一个仓库都要 CI、镜像检查、BOM、RUNBOOK、契约、compose 与 kind 接入和验收路径；第一期还没有真实用户，现在拆，大概率要拆第二次。**文档转换要独立的理由硬得多**：解析不可信文件是攻击面（与 idp-browser 渲染不可信网页同类）；依赖与 CMI 完全不同（Python，可能要 GPU，体积大、更新快）；它无状态、不拥有数据，拆出去不牵动权限与擦除。 |

**重新考虑拆仓库的条件**（出现任一条就按这里的理由重评，不凭感觉）：

- 知识的规模超出 PostgreSQL 加 pgvector 能承受的范围，需要另一种存储或检索引擎；
- 记忆与知识的权限模型开始分叉；
- 由独立的团队负责，发版节奏不同；
- 拆进程之后，入库仍拖慢检索。

阅读与维护的负担不靠拆仓库缓解：知识部分的决策可以挪到单独的 ADR 文档；知识相关代码收进自己的包、接口清楚，日后真要拆时成本更低。

## 26. 原件转成文本：专用摄入沙箱、内部文件端点与票据（2026-11-25，KB3）

计划在平台仓库 `docs/adr/knowledge-base-plan.md` 第 2.2、5 节与第 8 节 KB3，量测与设计在 `docs/adr/kb3-step1-measurements.md`，转换器的输出格式是 `docs/adr/kb3-converter-format.md`（idp-sandbox 一侧写，这里读）。这一刀做 CMI 一侧：内部文件端点与票据、最小 MCP 客户端、摄入作业与后台线程、定位信息、擦除、状态与契约 `idp.telos.cmi` 1.6.0（只做新增）。沙箱一侧的转换器、系统网关、Keycloak 客户端、摄入实例与网络策略是平台与别的仓库的事（D70）。**决策人 2026-11-25 已定、这里不再讨论的**：摄入只用一个平台工作负载身份，放在系统租户里，经专用的系统网关到达摄入沙箱；租户隔离留在 CMI（一份文档一张票据、一个新工作区用完即删、审计由 CMI 记）；摄入实例的传输上限 50 MiB；引用的定位 PDF 到页、PPTX 到幻灯片、DOCX 到标题路径、XLSX 到工作表与单元格范围；XLSX 每表至多 1 万行、200 列，超出的入库为"truncated"并告知上传的人；空输出是失败。

| # | 决策 | 理由 |
|---|---|---|
| D61 | **一次转换的路径**：CMI 的后台线程（`internal/convert`）按作业驱动摄入沙箱，经系统网关调它的五个工具：`sandbox_create` → `sandbox_import_file`（读票据，沙箱从 CMI 的文件端点取原件到 `in/original.<扩展名>`）→ `sandbox_run`（办公档位，`language: office`，一段 shell：PDF 是 `pdftext IN --markdown out/extract.md`，Word 与 PowerPoint 是 `ooxml2md IN -o out/extract.md`，Excel 另带 `--max-rows 10000 --max-cols 200`；命令行、退出码与标记按转换器格式文档）→ `sandbox_export_file`（写票据，沙箱把 `extract.md` 发回 CMI 的文件端点）→ `sandbox_delete`。**删除在 defer 里，不论成败**；工作区 id 先记进作业行，worker 崩溃后下一次尝试先删它，摄入实例的闲置回收（建议 5 分钟，计划第 5 节）兜底。一份文档一个新工作区，所以一个工作区至多装过一个租户的一份文档。每次尝试有时限（`jobTimeout`，缺省 15 分钟；租约缺省 20 分钟，必须更长，启动校验）。没有 `knowledge.conversion` 或 `enabled: false` 时，原件只存不转，和 D50 一样 | 摄入沙箱和成员的交互沙箱是两个实例，限额、并发和回收各自的（量测第 4.6 节）；工作区用完即删，是"租户隔离留在 CMI"的另一半 |
| D62 | **内部文件端点与票据**（安全边界）：独立的监听（`IDP_CMI_INGEST_LISTEN`，只给内网，不得与 API 同址，启动校验），两条路由：`GET /content`（读票据：这份文档的原件，头 `Idp-File-Ref`、`Idp-File-Sha256`、`Content-Type`、`Content-Disposition`，先按行里的摘要核对再发）与 `POST /`（写票据：转换结果，正文受 `maxResultBytes` 限制，应答 `{ref, name, size, sha256}`）。**沙箱不验票据的签名**（只读 `tenant_id`、`sub`、`kind` 并与调用者比对，再把整张票原样交给端点），所以验证全在这里。票据是三段式（沙箱的 `Peek` 要这个形状）、HMAC-SHA256、密钥是 CMI 的文件（`IDP_CMI_INGEST_TICKET_KEY_FILE`，至少 32 字节）。声明：`tenant_id`、`sub`＝摄入工作负载（沙箱拿它和网关断言的调用者比），`kind`（`read`／`write`）、`aud`（端点，`endpointUrl`）、`exp`（`ticketTtl`，缺省 5 分钟，每张在用之前才签）、`iat`、`jti`，以及 CMI 自己的：`dt`（文档的真实租户）、`doc`、`ver`、`jid`（作业）、`att`（第几次尝试）、`key` 与 `sha`（原件的对象键与摘要）。**端点逐项验**：头必须正是我们的（算法固定）、签名、签发者、受众、有效期、`kind` 与路由一致；然后**单次使用**——`jti` 写进 `knowledge_ticket_uses`（主键插入、冲突即已用过），所以跨重启和副本成立，记录在票据过期一小时之后清掉；然后**对着数据库**核对票据所指：作业存在、`running`、租约未过、是这一次尝试（`att`）、作业与文档行的原件键和摘要都等于票据所写、版本相同、文档没被擦除也没被撤回；写票据还要这次尝试没有收过结果。任何一项不符都是同一个 403 加同一句话（不告诉调用者哪一项）。**5xx 与 429 不带错误信息**：沙箱的客户端（`files.status`）有信息就打印"the Workspace refused the file: <信息>"，没有才打印"(HTTP n)"，CMI 的 worker 就靠这个区分"端点忙或坏了，再试"（存储不可达 503、内部错误 500、读的并发到上限 429）与"拒绝"（带信息的 4xx，永久）；`convtest` 的替身逐字照 `files.status` 与 `transferFailure` 打印（那个模块的包是 internal，不能直接引用，所以是带出处的拷贝）。**读的并发上限在使用票据之前取**：因为忙而被挡回去的票据还可以再用。写票据收到的正文先暂存为对象 `kb/<租户>/<文档 id>/<版本>/result-<作业>-<尝试>-<jti>`（在文档的前缀下，擦除按前缀清扫，D54），作业行记下键与摘要；**写票据不往文档里写任何东西**，提交在 D64 | 沙箱不验签名，所以端点的实现错误（没查单次使用、没限定到这份文档）就是跨租户的读写；"票据只对这一份文档、这一次尝试、这一个方向、一次"是测试逐条对抗的（下表 R139 起） |
| D63 | **状态、通知与重试**：每份文档版本带最近一次作业的 `ingest`（`state`：queued、running、succeeded、truncated、failed；`attempts`；`error` 原因码；`notice` 给上传者的说明；`updatedAt`、`nextAttemptAt`），成员与管理员的文档读取、列表和存原件的应答都有，契约 1.6.0 与 OpenAPI 同步。**给上传者的通知用审计加文档上的字段**：CMI 没有事件或通知机制，不另造；每次摄入的结果记审计（`knowledge.ingest.queued／succeeded／truncated／failed`，操作者是上传的人，detail 有作业、次数、块数、notice、原因码），上传的人在自己的文档上读到 `ingest.notice`（被截掉的工作表，没有文字层的页），Workspace 的页面（KB5）读这个字段。原因码是固定的几个词，**转换器的原话只进日志与审计的 detail（至多 300 字节），不进接口**。`POST /v1/knowledge/documents/{id}/ingest` 重新排队（失败之后，或再来一次）：权限与存原件相同，已有排队或运行中的是 409，没有可转换的原件是 422，没开转换是 503 | 上传的人要知道他的文件有没有进来、少了什么；失败的文档要有一个办法再试 |
| D64 | **一个版本的文本与原子提交**：调用者先写这一版（带一段占位文本，最简单的是标题），再存 PDF 或 Office 原件；存原件的事务里，如果这一版是 `active` 且文本还是调用者给的（`text_source = supplied`），**它改成 `pending`**（新增的存储状态，契约 1.6.0 的 `status` 增一个值）：它不是现行（`knowledgeCurrentSQL` 只认 active 与 superseded）、**不取代任何版本**（取代的判断只数 active、superseded、expired）、不被检索、不被嵌入。所以**转换期间，它要取代的前一版照常可取**，半份文档永远搜不到。提交（`CommitConversion`）在**一个事务**里：锁库行、文档行、作业行；核对文档没被擦除或撤回、原件还是作业所指的那份、作业仍是这一次尝试（租约丢了的 worker 提交不了）、配额；然后删除这一版的全部块、写入新的块（定位信息、标志、索引文本照 D49，注入扫描照 D12，范围含标题路径、表名、工作表名）、排投影事件（`version` 是新的 `revision`，D26）、`pending` 变 `active`、`text_source = extracted`，`content_sha256`、`byte_size`、`chunk_count` 更新，`revision` 加一，作业结案。**已经是提取出来的文本的版本**（再转一次，或换了原件）状态不变，旧文本照常可取，直到提交把它换掉。失败的转换让这一版留在 `pending`：前一版仍是现行，上传的人或管理者可以撤回它（撤回接受 pending）、重试或换原件。**配额**：`pending` 的版本连同占位文本与原件一起计入用量（否则失败的转换让原件无限堆积）；提交时文本替换占位文本，并释放它要取代的那一版的字节（版本晚于现在才生效的除外，D52）。**一个等着第一份文本的 `pending` 版本不接受不转换的原件**（文本、Markdown、图片等）：存原件得 409，因为没有什么会去换掉那段占位文本，这一版就永远 pending（要换成 PDF 或 Office 文件，或撤回这一版）。提交之后嵌入由现有的投影与回填接着做（D26、D58），这条路径里不调模型。这一版的文本是**原地**换掉的，而不是新开一个版本：原件的对象键在文档 id 之下（D54），擦除按文档的前缀清扫，新开版本就得复制原件，或让两个文档指向同一个对象 | "转换期间旧版本照常可取，半份文档搜不到"（计划第 8 节 KB3 的验收）；`pending` 用一个状态而不是另一个字段，是因为"现行"的定义只有一处（D52），所有只认 active 的查询自动排除它 |
| D65 | **标记与定位**：转换器的输出格式是 `docs/adr/kb3-converter-format.md`（两边都读，要改就在末尾加带日期的注记）。分块器认 `<!-- page: N -->`、`<!-- slide: N -->`、`<!-- sheet: NAME range: A1:F100 -->`、`<!-- table: ... -->`（D49 已有的，加上 slide 与 sheet），`locator` 增 `slide`、`sheet`、`range`（1.6.0）。**XLSX 的单元格范围从行号来**：格式规定每个 Markdown 表的第一列是 Excel 的行号，所以一块的范围是（这一块第一行与最后一行的行号，标记里的列范围），例如 `A12:F40`；表按行分组时每块有自己的范围；从一行中间切下来的块没有行号，取标记的整个范围。工作表名在索引文本、向量文本和注入扫描里（和标题路径、表名一样，D49），名字里的 `-->`（转换器写成 `--&gt;`）读回来。**只描述转换的标记**（`truncated`、`no-text`、`notes`、`skipped`、空表）由 `CleanExtracted` 从文本里取出，不进索引也不给模型看：`truncated` 让作业成为 `truncated` 并成为通知；`no-text: page N` 汇总成"N 页没有文字层"的说明。**没有正文的结果（只有标记与空白）是失败**（`empty_output`），不论转换器的退出码；清理后超过一份文档的文本上限（4 MiB，`MaxDocument`）也是失败（`text_too_large`）。**NUL 与其它 C0 控制字符（除制表符与换行）在清理时去掉**（PostgreSQL 的文本放不下 NUL）；`page` 与 `slide` 的数字不是 1 到 100 万之间的整数就当没有位置（不是错误），否则一个溢出的数字会让整份文档的写入失败。DOCX 的 `page` 只在显式分页符处出现，Word 的引用主要靠标题路径 | 引用要能回到原件的具体位置（计划第 0 节） |
| D66 | **队列、重试与失败的分类**：`knowledge_conversions` 一行一次转换（状态 queued、running、succeeded、truncated、failed；`attempts`、`next_attempt_at`、租约、`error_code`、时间戳），存原件时创建，**该文档上还没结束的旧作业同时作废**（`replaced`）。后台线程按 `SKIP LOCKED` 跨租户取作业（专用角色 `app.role = 'converter'`，和嵌入线程一样；两张新表照常 ENABLE 加 FORCE 行级安全），一次最多取"空位数"个，空位 = `concurrency` − 在跑的；**`concurrency` 不得超过摄入沙箱自己的并发（`sandboxConcurrency`，缺省 8），启动校验**，因为沙箱对第 9 个并发的运行是直接拒绝、不排队。租约过期的 running 作业被重新取走（worker 死了），用完次数就失败。**忙不是失败**：沙箱满了（`sandbox_busy`）和 CMI 自己的读并发上限（429）不花这一次尝试——尝试数退回去，一分钟多一点之后再来——，只有一个作业前后一共等了超过 6 小时（`MaxBusyWait`）才算失败。**并发上限跨副本成立**：取作业时在一把咨询锁下数一下租约未过的 running 作业，取的个数不超过 `sandboxConcurrency` 减去它们（`concurrency` 仍是每个副本自己的）。**关机不花尝试**：被关机打断的尝试立即退回队列（`ReleaseConversion`），尝试数也退回。**暂时的**（退避 30 秒起翻倍、至多 30 分钟，共 `maxAttempts` 次，缺省 6）：沙箱满了或工作区数到上限（`sandbox_busy`）、网关 401／429／5xx、连不上或超时——包括网关对一次调用的 60 秒上限（`gateway_timeout`，结果不明，下一次是新的工作区）——、对象存储不可达、转换器退出码 1（`converter_internal`，只试两次，格式文档说"可重试一次"）、提交时数据库出错（但 SQLSTATE 22 开头的数据错误是永久的，`output_invalid`，重跑也一样）。**永久的**：转换器退出码 3、4、5、6 与其它（`unsupported`、`corrupt`、`limits`、`no_text`、`conversion_failed`）、运行超时（`conversion_timeout`）、内存不够（`conversion_oom`，看沙箱的标志，也看标准错误里的 `OutOfMemoryException`，因为 officecli 内存不够时退出码是 0）、沙箱拒收文件（`import_refused`：类型、宏、解压炸弹、超过传输上限）、结果太大、空输出、配额不够（`quota_exceeded`）、文档在排队期间被撤回、擦除或换了原件（`document_changed`，**在叫沙箱做任何事之前**就结案）。 | 沙箱的限额是整个实例一套，批量入库不能把摄入实例刷成一片错误；"转换错误是永久的"，同一份文件不会无限重试 |
| D67 | **工作负载身份与到网关的客户端**：CMI 用 OAuth 2.0 `client_credentials`（RFC 6749 4.4）以一个客户端的身份取令牌（`internal/workload`：令牌端点、客户端 id、**密钥文件**是设置，每次续期重读，所以轮换不用重启；令牌到期前十分之一寿命（至少 30 秒）续，网关答 401 时丢掉那一张、换一张再试一次；令牌端点不跟重定向、不走环境代理；密钥与令牌不进日志）。Keycloak 只是现在回答这个授权的那一个：CMI 只认"一个 OIDC 客户端的凭据"。MCP 客户端（`internal/mcpclient`，照 idp-host 的）说 2026-07-28：每次调用一个 POST，头 `MCP-Protocol-Version`、`Mcp-Method`、`Mcp-Name`，`_meta` 带协议版本、`clientInfo`、`clientCapabilities`，应答是 JSON 或恰好一条 SSE 消息，没有环境代理、不跟重定向，只做 `tools/call`（目录在网关发布时已经评审钉住，不用发现）。单次调用的等待是 `callTimeout`（缺省 `runSeconds` + 90 秒），**必须大于系统网关的 `IDP_CALL_TIMEOUT`**（量测第 4.4 节：运行时限设到几百秒，网关的默认 60 秒就是 `UNKNOWN`）。工具名是网关给目标名加的前缀（`toolPrefix`，缺省 `ingest__`）。**`hostOnlyTools` 的陷阱**（量测第 3.1 节第 3 点）：`ingest__*` 不能写进网关的 `hostOnlyTools`——写了，CMI（不是 HOST）就调不了摄入工具，摄入悄悄断掉；访问控制靠"只有 CMI 的角色有授权加客户端名单"。这一条在平台的验收里要有正向检查（D70） | 网关一个实例只服务一个租户（idp-mcp D6），系统租户的主体走专用的系统网关；成员与 HOST 的令牌到不了它 |
| D68 | **限额**：摄入实例的传输上限 50 MiB，与 CMI 的原件上限一致（D54：PDF、PPTX 与图片 50 MiB，Word 与 Excel 25 MiB）；Excel 每个工作表 1 万行、200 列（两个常量在 `internal/convert`，作为 `--max-rows`、`--max-cols` 交给转换器；转换器流式读取并写 `truncated` 标记）；暂存的结果至多 `maxResultBytes`（6 MiB），一份文档的文本至多 4 MiB（`MaxDocument`）。配额在提交时检查（D55 的算法：这一版的文本替换原来的；pending 的版本还要带上它的原件，并释放它要取代的那一版的字节）。一次运行的时限 `runSeconds` 不得超过摄入实例的 `IDP_SANDBOX_TIMEOUT_S` | 量测第 4.1 节：Excel 大表 736 MB 内存、默认 20 秒的运行时限 |
| D69 | **擦除**覆盖提取出来的东西：**文本**（块的内容、索引文本、标题路径、表名、**工作表名与单元格范围**在 `content` 域里换成墓碑或清空；向量与词面索引在原来的两个域）；**作业**与**用过的票据**在 `content` 域里删除，域结束前核对一个都不剩（否则该域失败，擦除不标 verified）；**暂存的结果**是文档前缀下的对象，`originals` 域按前缀清扫、删完再列一遍（D54）；作业自己结束时也删它（提交、失败、被新原件作废、取作业时发现次数用完），不等到擦除；**错误信息与审计 detail 里像票据的三段式令牌（`eyJ…`）存入前先换成 `[redacted]`**；**审计**里 `knowledge.ingest.*` 的 detail（可能引用文档的工作表名与转换器的话）和 `knowledge.create` 一样被缩成"已擦除"。栅栏照旧是 `erasure_id`：擦除开始之后，端点拒绝这份文档的票据（核对在读完正文之后再来一遍，暂存的对象在拒绝时自己删掉），worker 的提交拒绝它，沙箱里剩下的工作区由 worker 的 defer 删、摄入实例的闲置回收兜底。**主体擦除**的个人库文档同样（包括栅栏之后才到的）。**局限**（量测第 6.5 节第 9 点）：工作区里短暂放着原件明文，一个崩溃的 worker 最多留到实例的闲置回收（建议 5 分钟）；"擦除之后沙箱里没有明文"不是这里的保证，这一点在这里承认 | 擦除标了 verified，就不能有明文还在 |
| D70 | **平台要接的（CMI 之外，这一刀没有改别的仓库）**：①**系统网关**：一个单独的 `mcp-gateway` 实例，租户是系统租户，Release 里只有 `ingest` 这一个目标，客户端名单只有 CMI，`IDP_CALL_TIMEOUT` 放大（大于 `callTimeout`）；`ingest__*` **不放进** `hostOnlyTools`；验收里要有正向检查（CMI 看得到并能调，HOST 与成员看不到）；②**Keycloak 客户端**：service account，`fullScopeAllowed: false`，受众映射成系统网关，硬编码系统租户的 `tenant_id`，角色 `cmi-ingest`，令牌的 `sub` 等于 `workloadSubject`（网关从 `sub` 取调用者，idp-mcp `adapters/identity/jwt.go`；平台给这个服务账户用户一个固定 id，写进 `workloadSubject`。2026-11-25 平台首次端到端运行时更正：原来写的 `preferred_username` 不对，按它配置时摄入实例拒绝票据，报"文件引用属于别人"）；密钥文件给 CMI；③**摄入实例**：第二个 idp-sandbox，`IDP_SANDBOX_FILES_URL` 指向 CMI 的内部端点（与 `endpointUrl` 完全一致），传输上限 50 MiB、工作区至少 160 MiB、内存按并发留（每路约 110 MiB，Excel 大表另算）、运行时限与 `runSeconds` 一致、`IDP_SANDBOX_MAX_CONCURRENT` 与 `sandboxConcurrency` 一致、`IDP_SANDBOX_MAX_PER_CALLER` 不小于它（所有调用者是同一个身份）、闲置回收 5 分钟；办公镜像里要有 `ooxml2md` 与 `pdftext --markdown`（另一个 agent 在 idp-sandbox 的 `kb3` 分支做）；Kubernetes 上独立的运行命名空间与 ConfigMap 配额 60；④**网络策略**：摄入实例的 Pod → CMI 的内部端点端口（只放它），CMI → 系统网关，CMI → 令牌端点，运行 Pod 无网络，成员侧的 Pod 到不了内部端点；⑤**CMI 的部署**：内部端点的 Service（不暴露到集群外）、`IDP_CMI_INGEST_LISTEN`、票据密钥的 Secret、配置文件的 `knowledge.conversion`。**没有做的**：扫描件与 OCR（KB4；`no_text` 是它的入口）；对象存储里崩溃留下的暂存对象的后台清扫（和 D54 一样，下一次擦除时才会被找到，只是占存储）；票据密钥的无缝轮换（滚动更新时旧副本签的票被新副本拒绝，作业当暂时的错误重试；要无缝就得同时认两把）；计划里的数字与文字层交叉核对（`extraction:low_confidence`）；票据密钥的文件权限必须是 0600 或 0400、至少 32 字节且至少 16 种不同的字节（启动校验），端点、网关或令牌端点用 http 时启动记一条警告；**已知的缺口（这里记下，没有做）：队列没有按租户的公平性**（一个租户的批量上传排在前面会让别人等），**票据密钥的轮换用 `kid` 同时认两把**；内部端点的传输加密缺省关（可选 TLS；内网的明文在网络策略与五分钟、单次、绑定到一份文档的票据之后） | 这一刀的验收路径要第一次真正"CMI 经系统网关调摄入沙箱"（量测第 3.3 节），在平台的 compose 与 kind 上跑 |

### 删除表（续：每一行都在隔离的副本里删掉那一处控制、跑对应的测试、看到它失败；2026-11-25）

| # | 删掉的控制（每行只删这一处） | 失败的测试 |
|---|---|---|
| R139 | the ticket's signature is verified | `TestForgedExpiredWrongKindAudienceAndKeyAreRefused`、`TestForgedExpiredWrongKindAndWrongAudienceTicketsAreRefused` |
| R140 | the ticket's audience is checked | `TestForgedExpiredWrongKindAudienceAndKeyAreRefused`、`TestForgedExpiredWrongKindAndWrongAudienceTicketsAreRefused` |
| R141 | the ticket's expiry is checked | `TestForgedExpiredWrongKindAudienceAndKeyAreRefused`、`TestForgedExpiredWrongKindAndWrongAudienceTicketsAreRefused` |
| R142 | the ticket's kind is checked | `TestForgedExpiredWrongKindAudienceAndKeyAreRefused`、`TestForgedExpiredWrongKindAndWrongAudienceTicketsAreRefused` |
| R143 | a ticket works once (the use is recorded in the database) | `TestAReadTicketServesItsOriginalOnceWithTheHeadersTheSandboxReads`、`TestATicketPresentedToAnotherReplicaIsStillUsed` |
| R144 | the endpoint refuses a ticket the store says was used | `TestAReadTicketServesItsOriginalOnceWithTheHeadersTheSandboxReads`、`TestATicketPresentedToAnotherReplicaIsStillUsed` |
| R145 | a ticket is for a running job | `TestATicketOfAJobThatIsNotRunningOrWhoseOriginalWasReplacedOrErasedIsRefused` |
| R146 | a ticket is for the attempt it was made in | `TestATicketThatDoesNotFitItsJobIsRefused` |
| R147 | a ticket is for the original of its job and its document (each check shadows the other: both go) | `TestATicketThatDoesNotFitItsJobIsRefused` |
| R148 | a ticket of a withdrawn or erased document is refused | `TestATicketOfAJobThatIsNotRunningOrWhoseOriginalWasReplacedOrErasedIsRefused` |
| R149 | one result for an attempt (the check when the ticket is bound and the check when the result is recorded: both go) | `TestAWriteTicketStagesOneResultWithinTheLimit` |
| R150 | a result is bounded as it is read | `TestAWriteTicketStagesOneResultWithinTheLimit` |
| R151 | a staged result is under the document's prefix | `TestErasingAMemberCoversTheirConversionsInFlight`、`TestAWriteTicketStagesOneResultWithinTheLimit` |
| R152 | a version that waits for its text is pending | `TestAPdfOriginalBecomesSearchableTextWithPages` |
| R153 | an empty conversion is a failure | `TestConversionErrorsArePermanentAndLeaveTheOldVersionCurrent` |
| R154 | a text over the limit of a document is a failure | `TestATextOverTheLimitOfADocumentIsAFailure` |
| R155 | an out-of-memory conversion with exit 0 is read from stderr | `TestConversionErrorsArePermanentAndLeaveTheOldVersionCurrent` |
| R156 | a conversion that timed out is a permanent failure | `TestConversionErrorsArePermanentAndLeaveTheOldVersionCurrent` |
| R157 | the sandbox's capacity refusal is transient | `TestBusySandboxAndGatewayTroublesAreRetried`、`TestConcurrencyStaysWithinTheSandboxAndTheNinthRunIsRetried` |
| R158 | a gateway that answers with a failure status is transient | `TestBusySandboxAndGatewayTroublesAreRetried`、`TestTransientFailuresEndInFailureAfterTheAttempts` |
| R159 | a gateway call that timed out is recognized | `TestAGatewayTimeoutIsTransient` |
| R160 | the converter's own error is tried once more, not for ever | `TestATransientConverterErrorIsTriedOnceMore` |
| R161 | the workspace is deleted whatever happened | `TestAPdfOriginalBecomesSearchableTextWithPages`、`TestConversionErrorsArePermanentAndLeaveTheOldVersionCurrent`、`TestAGatewayTimeoutIsTransient` |
| R162 | the worker takes no more jobs than it has places | `TestTheWorkerRunsNoMoreConversionsThanItIsToldTo` |
| R163 | a job whose worker died is taken again | `TestAJobOfADeadWorkerIsTakenAgain` |
| R164 | a worker that lost its lease cannot commit | `TestAWorkerThatLostItsLeaseCannotCommit` |
| R165 | a conversion nobody wants is ended before the sandbox is asked | `TestAPendingVersionCanBeWithdrawnAndItsConversionThenCommitsNothing` |
| R166 | a conversion that does not fit the quota is a failure | `TestAConversionOverTheQuotaFailsWithoutCommitting` |
| R167 | a truncated conversion ends as truncated | `TestOfficeOriginalsAreLocatedBySlideHeadingAndCells` |
| R168 | the uploader's notice is recorded | `TestAPdfOriginalBecomesSearchableTextWithPages`、`TestOfficeOriginalsAreLocatedBySlideHeadingAndCells` |
| R169 | a notice is one bounded line without controls | `TestNoticesAreOneBoundedLineWithoutControls` |
| R170 | the markers that only describe the conversion are taken out of the text | `TestCleanExtractedTakesOutTheDescribingMarkers` |
| R171 | a truncated marker makes the conversion truncated | `TestCleanExtractedTakesOutTheDescribingMarkers`、`TestOfficeOriginalsAreLocatedBySlideHeadingAndCells` |
| R172 | a slide marker locates the chunks after it | `TestChunkKnowledgeLocatesSlidesAndSheets`、`TestOfficeOriginalsAreLocatedBySlideHeadingAndCells` |
| R173 | a worksheet chunk says the cells it covers | `TestChunkKnowledgeLocatesSlidesAndSheets`、`TestALargeWorksheetTableIsCutIntoRowRanges` |
| R174 | the sheet name is in the indexed and embedded text | `TestChunkKnowledgeLocatesSlidesAndSheets` |
| R175 | the sheet name is in the text the injection scan reads | `TestChunkKnowledgeLocatesSlidesAndSheets` |
| R176 | a sheet name written with --&gt; is read back | `TestASheetNameMayContainRangeAndArrows` |
| R177 | erasure deletes the conversion jobs | `TestErasingAConvertedDocumentLeavesNoTextJobsTicketsOrObjects`、`TestErasingAMemberCoversTheirConversionsInFlight`、`TestAnErasureDuringARunCommitsNothingAndLeavesNothing` |
| R178 | erasure deletes the presented tickets | `TestErasingAConvertedDocumentLeavesNoTextJobsTicketsOrObjects` |
| R179 | erasure verifies no conversion job or ticket is left | `TestErasingAConvertedDocumentLeavesNoTextJobsTicketsOrObjects`、`TestErasingAMemberCoversTheirConversionsInFlight`、`TestAnErasureDuringARunCommitsNothingAndLeavesNothing` |
| R180 | erasure clears the sheet and the cell range of a chunk | `TestErasingAConvertedDocumentLeavesNoTextJobsTicketsOrObjects` |
| R181 | erasure reduces the audit detail of a conversion | `TestErasingAConvertedDocumentLeavesNoTextJobsTicketsOrObjects` |
| R182 | row-level security is on for the conversion jobs | `TestConversionTablesAreTenantIsolated` |
| R183 | row-level security is on for the presented tickets | `TestConversionTablesAreTenantIsolated` |
| R184 | the conversions may not exceed the sandbox's own limit | `TestConversionSettingsAreChecked` |
| R185 | the lease is above the time of an attempt | `TestConversionSettingsAreChecked` |
| R186 | the file endpoint is not on the API's address | `TestStartConversionRefusesAnUnsafeSetup` |
| R187 | the ticket key must be long enough | `TestSigningRefusesAWeakKeyAndAnIncompleteTicket` |
| R188 | the gateway client follows no redirect | `TestNoProxyAndNoRedirects` |
| R189 | the gateway client uses no environment proxy | `TestNoProxyAndNoRedirects` |
| R190 | a refused token is renewed once | `TestA401RenewsTheTokenOnceAndRepeatsTheCall` |
| R191 | one message of an event stream, no more | `TestTwoMessagesAreRefused` |
| R192 | the token is renewed before it expires | `TestTheTokenIsKeptAndRenewedBeforeItExpires` |
| R193 | the token endpoint is not followed to another address | `TestTheTokenEndpointIsNotFollowedToAnotherAddress` |
| R194 | a pending version can be withdrawn | `TestAPendingVersionCanBeWithdrawnAndItsConversionThenCommitsNothing` |
| R195 | a conversion is queued one at a time per document | `TestRetryingAFailedConversion` |
| R196 | only an original that is converted can be converted again | `TestRetryingAFailedConversion` |
| R197 | originals are only stored when conversion is off | `TestWithoutConversionOriginalsAreOnlyStored` |
| R198 | only PDF and Office originals are converted | `TestAMarkdownOriginalIsNotConverted`、`TestRetryingAFailedConversion` |
| R199 | a ticket names the ingest workload, not the document's tenant | `TestAPdfOriginalBecomesSearchableTextWithPages` |
| R200 | the sandbox's conversion has the one limit of rows and columns | `TestOfficeOriginalsAreLocatedBySlideHeadingAndCells` |

### 删除表（评审之后补，2026-11-25，每一行都跑过）

| # | 删掉的控制（每行只删这一处） | 失败的测试 |
|---|---|---|
| R201 | versions that wait for their text are counted against the quota | `TestVersionsWaitingForTheirTextCountAgainstTheQuota` |
| R202 | a pending version takes no original that is never converted | `TestAPendingVersionIsNotGivenAnOriginalThatIsNeverConverted` |
| R203 | the staged text of a job that is given up is deleted | `TestStagedTextIsDeletedWhenItsJobEnds` |
| R204 | a failed job's staged text is deleted | `TestStagedTextIsDeletedWhenItsJobEnds` |
| R205 | the staged text of a job with no attempts left is deleted at claim | `TestAJobThatDiedOnItsLastAttemptFailsAtClaimAndLosesItsStagedText` |
| R206 | a busy sandbox does not spend an attempt | `TestABusySandboxDoesNotSpendAttemptsButDoesNotWaitForEver`、`TestBusySandboxAndGatewayTroublesAreRetried` |
| R207 | a job does not wait for a busy sandbox for ever | `TestABusySandboxDoesNotSpendAttemptsButDoesNotWaitForEver` |
| R208 | the sandbox's limit holds over all replicas | `TestSandboxConcurrencyHoldsOverReplicas` |
| R209 | an attempt cut off by a shutdown is given back unspent | `TestAnInterruptedAttemptIsGivenBackUnspent` |
| R210 | a classified error keeps its cause | `TestACancelledContextIsStillOneAfterClassification` |
| R211 | a ticket-shaped text is redacted before it is stored | `TestATicketShapedTextIsNeverStored` |
| R212 | NUL and the other C0 controls are taken out of a converted text | `TestControlCharactersAreTakenOutOfAConvertedText`、`TestControlCharactersAndHugeMarkerNumbersDoNotFailTheCommit` |
| R213 | a page or slide number that does not fit is no location | `TestAPageOrSlideNumberThatIsNoNumberOfTheDatabaseIsNoLocation`、`TestControlCharactersAndHugeMarkerNumbersDoNotFailTheCommit` |
| R214 | a data error of the database is a permanent failure | `TestADataErrorOfTheDatabaseIsPermanent` |
| R215 | the endpoint takes its place before it uses the ticket | `TestTheEndpointAtItsLimitOfReadsTurnsAwayWithoutUsingTheTicket` |
| R216 | a 5xx or 429 of the endpoint carries no message, so the sandbox prints (HTTP n) | `TestTheEndpointAtItsLimitOfReadsTurnsAwayWithoutUsingTheTicket`、`TestWhatTheEndpointAnswersIsTold5xxFromARefusalByTheSandboxsOwnWords` |
| R217 | a ticket key that the group or others can read is refused | `TestStartConversionRefusesAnUnsafeSetup` |
| R218 | a ticket key of few distinct bytes is refused | `TestStartConversionRefusesAnUnsafeSetup` |
| R219 | a ticket presented after the lease lapsed is refused | `TestATicketPresentedAfterItsLeaseLapsedIsRefused` |
| R220 | presented tickets are forgotten after they would have expired | `TestPresentedTicketsAreForgottenAfterTheyWouldHaveExpired` |

没有单独一行的控制：**提交前才跑注入扫描（不在库行锁之下）**，没有测试，是锁持有时间的问题；**票据的头必须正是我们的**（`Verify` 里的算法固定）——签名覆盖头，改了头签名就不对，所以这一道被签名那一道遮住，单独删掉不会让测试失败，它是第二道防线；**作业行与文档行各自核对原件的键和摘要**互相遮住，R147 把两处一起删；**写票据的"这次尝试还没有结果"在核对时与记录结果时各查一次**，R149 把两处一起删；**提交时核对文档的原件仍是作业所指的那份**被作业状态（存原件时旧作业已作废）遮住，同样是第二道防线；**`SKIP LOCKED`**：并发的取作业在 READ COMMITTED 下不会重复，只会少取，删掉它没有测试会失败，但换成别的锁语句会让多副本互相等待，所以保留；文件端点的并发读上限（`maxConcurrentReads`）与缺少票据的 401 有代码，没有单独的测试。

## 27. 读一份文档的指定位置、按原词找、按库与类别过滤（2026-11-25，KB8）

计划在平台仓库 `docs/adr/knowledge-base-plan.md` 第 2.9、2.11 节第 5 条与第 8 节 KB8；HOST 一侧的三个内置检索工具要调的接口在 `docs/adr/kb8-cmi-api.md`（两边共同遵守，文末有这一刀的细化说明）。这一刀只做 CMI 一侧：解析增加 `knowledgeBases` 与 `docTypes`，新增 `POST /v1/context/read` 与 `POST /v1/context/find`，契约 `idp.telos.cmi` 1.7.0（只做新增）。没有新表；块上已有的 `document_id` 索引保证按文档取块不扫表。**评审之后（2026-11-26）补了迁移 0019**（`knowledge_documents.in_force_since` 与它的触发器、`context_packages.consulted`，D76）和 D76 里的各条修补。

| # | 决策 | 理由 |
|---|---|---|
| D71 | **解析的两个过滤条件**：`knowledgeBases`（库名，至多 32 个）与 `docTypes`（文档类别，至多 32 个）只作用于知识条目，记忆条目不受影响；它们在 SQL 里和来源、实体一样是谓词（词面与向量两条检索、`omitted` 的计数都带上，所以别的库里被隔离的块不会算进这一次的 `omitted.flagged`）。**点名不扩大可见范围**：点名一个自己看不到的库，结果是空，与它不存在一样；点名**别的成员的个人库**按 D53 记 `knowledge.read_other`（`via: resolve.knowledgeBases`，不管有没有取到块，因为伸手这一下就是该留的痕迹），点名自己的库不记。**评审后（决策人委托维护方决定）**：这条审计由解析在检索之前做，**每次解析只记一次**，与 `kinds`、问题有没有词无关（原来只在查知识的那条语句里做，`kinds` 只要记忆或问题没有词就漏掉）；同一个库既被 `knowledgeBases` 点名、又被 `subject` 作用域点名时只有这一条（作用域那条按块记的事件跳过 `knowledgeBases` 已点名的库）。`me` 是调用者自己的个人库，与上传 uri 里的 `kb://me/` 是同一个别名（D53），在 SQL 里按所有者而不是按库名找，所以 `knowledgeBases: ["me"]` 取自己的笔记；别的名字按库名与文档类别的写法校验，不合法是 422 | 模型要说"只看销售库的政策类文档"，这要在检索里做而不是取回来再筛，否则预算被不要的东西占掉；点名不能成为越权的路，所以可见范围的谓词一个字不动；审计是 D53 的延伸：谁伸手去够谁的库 |
| D72 | **`POST /v1/context/read`**：`{documentId, locator?, around?, budget?, purpose?, asOf?, sensitivityCeiling?}`，应答与解析一样是 `{packageId, digest, package}`。**文档 id 指一份文档**：读到的是 `asOf`（缺省现在）那一刻 **这个 id 所在的库与 uri 的现行版本**（D52），所以拿着一个被取代的旧版本的 id 读，读到的是现行的那一版，条目里的 `id` 是它的；`pending` 的版本从不读；**擦除了或撤回了的版本，它的 id 什么也指不到**（404，不会借它回到上一版）。`locator` 的每一项给出了就必须成立：`page`、`slide`、`table` 精确；`headings` 按标题路径**逐级**做前缀（`Rates` 不是 `Rates Appendix` 的前缀，也不是 `Rates › Morning` 里 `Morning` 的前缀）；`sheet` 精确，`range`（`A12:F40`）与块的单元格范围**有重叠即算**（含只碰到一个角；不给 `sheet` 就是每个工作表里有重叠的块）。**不给 `locator`：从文档开头按文档顺序读，直到预算用完**。条目按文档顺序，前后各带 `around` 块（缺省 1，最多 5；没有 `locator` 时无意义），条目的形状与解析的知识条目一样（摘录是标题路径一行加正文，`locator`、`trust`、`sensitivity`、`entities`，不带 `match`；命中的块 `score` 为 1，`around` 带来的为 0）。**预算**：`maxTokens` 缺省 3000，`maxItems` 缺省 100（解析是 20，读要的是连续的一段）；命中的块先装，装到第一个放不下的就停（读是连续的，不跳过去装后面小一点的），那一块和它之后的命中块数进 `omitted.budget`；`around` 的块只用命中块剩下的预算，放不下的不记（它们是陪衬，不是请求要的）。注入扫描的标记照解析：被标记的块除非租户策略 `includeFlagged` 否则不给，命中了的数进 `omitted.flagged`，`around` 悄悄略过；给出时条目带 `flags`。包的 `purpose` 是调用者给的，没给是 `read`；`query` 是 `read <documentId>` 加上（有 `locator` 时）它的 JSON，**评审后（决策人委托维护方决定）**用不转义 HTML 的编码器写（`<`、`>`、`&` 照原样），**超过 4096 字节时在字符边界截断**（契约的 `query` 至多 4096，解析也按字节查）。**评审后：读不再把整份文档的块读进内存**：先按文档取每块的位置与标记（不含正文），再按预算分批（每批 16 块）取命中块的正文，预算用完就不再取；`around` 的块同样分批取。每一条取正文的语句都再带一遍可见谓词 | 读一个条款、一个表格范围需要的是位置而不是相关度；用 id 找文档而不是 uri，是因为模型手里只有包里的条目，条目的 `id` 就是版本的 id，一个小时前取的 id 在文档更新之后仍要能读到现行的内容；"撤回的 id 不回到上一版"是因为被撤回的东西不该因为换了个入口又出现；预算按"连续一段"取，是因为读表格或条款时跳过中间一块比读不全更糟 |
| D73 | **`POST /v1/context/find`**：`{documentId, text, maxHits?, budget?, purpose?, asOf?, sensitivityCeiling?}`。匹配：**子串**；**空白先规范化**（连续的空白是一个空格，两边的空白去掉，文本里的与要找的都一样；全角空格等 Unicode 空白也算）；**只对 ASCII 字母不分大小写**；其余文字按字原样匹配（中文按字，不分词），所以"附加费"能在"附加费用"里找到；命中不重叠，从前往后。条目是含有这段文字的块，按文档顺序，`match` 为 `exact`，`score` 为 1；**`hits: [{offset, length}]`** 是在这一项的**摘录**里的位置，**按字符（Unicode 码点）**，不是字节，摘录是**返回的原样**：前面的标题路径一行与被切开时开头的 `…` 都算在内，被去掉的首尾空白不算；`length` 是命中的那段原样的长度（空白被规范化，所以可能与 `text` 不同）。**只列完全落在摘录里的命中**；**`hitCount`**（新增，1.7.0 还没有冻结）是这一块里命中的总数，所以 `hitCount` 大于 `hits` 的项数时有命中在窗口之外或被 `maxHits` 截掉（评审后，决策人委托维护方决定；原来的 `hits` 是相对整块正文的，对被窗口切过或去掉空白的摘录没法对应）。**摘录以第一处命中为中心**：块不超过 1500 字节时是整块（标题路径一行加正文），更长时是 1500 字节以内的一段，从命中处向两边长，**只在字符之间切**，被切的一端加 `…`；命中本身比窗口长时给它的开头。`maxHits`（缺省 20，最多 100，超出是 422）是**整个包里**命中的总数；超出的命中所在的块不装，数进 `omitted.budget`；预算（token、条目）放不下的含命中的块也数进 `omitted.budget`。没有命中的包是空包，照样密封保存。**匹配是线性的**（评审后，决策人委托维护方决定）：折叠后的字符上用 Knuth-Morris-Pratt，时间只与文本长度成正比，不论文本或要找的话是什么样；一份 4 MiB 的文档上最坏的写法也只要一瞬（`TestFindIsLinearOnAPathologicalDocument`）。**跨块的接缝**：分块器在长段落里按 1500 字节硬切（中文常切在一个词中间），所以相邻的、**同一处**（同样的标题路径、页、幻灯片，不是表格或工作表的行）的两块之间的接缝也查：前一块的末尾与后一块的开头接起来再找，**前一块是在字数上限处硬切的就什么也不放，否则放一个空格**（评审后改，D77：原来两种都试，会找到文档里没有的话，例如「…on the first」｜「Monday of the month.」里的 `firstMonday`，「本条规定附加」｜「费用另计」里的 `附加费`；段落和行的结尾，空白已经没有了，等于块内的一段空白，是一个空格）；跨过接缝的命中记在**它开始的那一块**上，`length` 截到那一块的末尾，只记一次（后一块不再报它用掉的字符）。`text` 不能只有空白，至多 1000 个字符。被标记的块同 D72。包的 `query` 是 `text`，`purpose` 缺省 `find` | 找原话是核对用的：模型要看到的是"这一句话在哪、前后是什么"，所以摘录以命中为中心，位置按字符给，是因为 JSON 的消费者（TypeScript、Go、Python）里字节偏移只有 Go 能用；只折 ASCII 大小写，是因为别的文字的大小写与变音规则按语言而不同，原话核对不该替人猜 |
| D74 | **一条可见路径**（D7、D11）：读与找**不另造权限**。`DocumentChunks` 的谓词是解析查知识用的那几段：敏感上限与 ACL（`aclSQL`）、PDP 排除的来源（`excludeSQL`）、调用者的库范围（`kbScopeSQL`，D53）、现行版本（`knowledgeCurrentSQL`，或带 `asOf` 时 `knowledgeAsOfSQL`，D52）；**取文档的语句与取它的块的语句各带一遍谓词**，所以两条语句之间被撤回的文档不会漏出块。**看不到一律 404，不说原因**（别的租户的、别的成员个人库里的、超出敏感上限的、ACL 之外的、被撤回的、过期的、被擦除的、还没生效的、`pending` 的、根本不存在的——应答逐字相同；格式不对的 id 是 422，那是调用者的写法错）。租户隔离还是行级安全。`sensitivityCeiling` 只能压低调用者的上限；**评审后（决策人委托维护方决定）**：先检查请求写得对不对，再在可见谓词下找出**实际会读的那一版**，然后才问 PDP（动作 `knowledge.read`，资源 `{knowledge, 那一版的 id, source, sensitivity}`），最后带着义务（敏感上限、排除来源，与解析一样收窄）去读，并要求读到的正是问过的那一版（`RequireID`）。所以按旧版本的 id 点名绕不过针对这份文档的规则；格式不对的 id、写错了的请求、看不到的文档都到不了 PDP，也不记审计。**别的成员个人库里的文档**：只有可以点名别人个人库的调用者（写入服务与管理员，同解析里点名 `subject` 作用域；`Visibility.MayNameMembers`）看得到，别人得 404；读成功时记 `knowledge.read_other`（`via: read` 或 `find`，带库、文档、谁的、`client` 与 `actor`），自己读自己的库不记。**顺带修了一个已有的缺口**：`knowledgeAsOfSQL`（解析带 `asOf` 时用）原来不认 `pending`，一个还在等文本的新版本会在"某一刻的现行版本"里取代旧版本、自己又不可读，于是文档在转换期间从 asOf 视图里消失；现在 `pending` 的版本在 asOf 视图里既不读也不取代任何版本，与 D64 一致（评审后的完整规则是 D76 的「现行起点」）。**原地更正**（D77）：生效过的版本不改源文本，唯一的例外是已经转换过的版本再转换同一份原件；这时 asOf 视图里看到的是更正后的文本，不是转换前的。**PDP 拒绝**对 `read`、`find` 答 404，与不存在、看不到的文档一样（审计照记）。**部署规则**（评审提出，决策人委托维护方决定；D78 收紧）：**HOST 调用 `read`、`find` 必须带成员换来的令牌，绝不用它自己的服务令牌**；服务令牌只给 HOST 自己的运行时事务。原来写入服务与管理员按 id 就能读任何成员的个人库；**D78 起要请求点名那位成员（`scope`）才读**，HOST 永远不发这个字段，所以服务令牌能打开每个人个人库的风险缩小了，成员是管理员时模型也不会悄悄用上管理员的越权。 | 权限只有一处写，才不会出现"解析看不到、读得到"；"取文档"与"取块"各带谓词，是因为一个事务里的两条语句在 READ COMMITTED 下各看各的快照 |
| D75 | **包与契约**：读与找的包用 `SaveConsultingPackage`（同 `SavePackage`，另记查过的版本，D76）存、`cmi.Seal` 密封，与解析的包一样；`GET /v1/context/packages/{id}` 读回（只有请求的人与管理员），`verify` 逐条核验（版本被取代、撤回、过期、擦除都是 `stale`）。**擦除（D20、D57）**：引用被擦除文档的条目的摘录、标题、实体换成墓碑（已有），**`hits` 与 `hitCount` 删掉**（它们说明被擦掉的文字在块里的位置）；**`locator` 里的标题路径、工作表名与表名删掉**（它们是文档的文字；页码与幻灯片序号可以留，单元格范围里没有文字也留；`locator` 空了就整个删掉）——**读、找和解析的包都这样**，解析的包自 1.5.0 起就漏了这一处（评审后，决策人委托维护方决定）；**读与找的包记下它查过哪一版（`context_packages.consulted`，迁移 0019），擦除按它找包，所以没有条目的包（预算太小、命中全被隔离、定位没有命中）也被找到，它的 `query`（要找的原话，或读时点名的章节）换成墓碑**；`redacted: true`、摘要仍是密封时的。主体擦除（D57）照旧把这个成员请求的包的 `query`、`purpose`、`requestedBy` 换掉，读与找的包也在其内。**契约 `idp.telos.cmi` 1.7.0，只做新增**：`ContextItem.match` 增 `exact`，增 `hits`（`offset` 从 0、`length` 至少 1，至多 100 项，相对返回的摘录）与 `hitCount`（至少 1）；`examples.json` 里的 ContextPackage 示例增一个 `find` 的条目；OpenAPI 增 `POST /v1/context/read`、`POST /v1/context/find`（`ReadRequest`、`FindRequest`）与解析请求的 `knowledgeBases`、`docTypes`。对 `kb8-cmi-api.md` 的细化（`hits` 的单位、`purpose`、文档 id 与版本、预算与 `omitted`、点名、PDP）写在那份文件的文末，没有改动它的条文 | 一个包是不是 read、find 或 resolve 做的，消费者的处理应当一样：看 `items`、`omitted`、`verify`；擦除要连"这段话在哪"一起擦，否则擦掉的文字可以从位置和要找的原话里复原一部分 |
| D76 | **评审之后的几处补全（2026-11-26，决策人委托维护方决定）**：独立评审 `3fe4ce9` 找出的缺陷，复现了前三条。①**现行起点**：D74 说「`pending` 的版本在 asOf 视图里既不读也不取代任何版本」，但检查的是版本**现在**的状态——一个在等文本时被撤回的版本，它的占位块会在它等待期里的某个"已知于"时刻被读到、还会盖住上一版；一个后来才转成 active 的版本，在它生效之前的"已知于"时刻也被读到。所以 `knowledge_documents` 增 **`in_force_since`**（迁移 0019）：版本变成 active 的那一刻；**asOf 视图里一个版本只从这一刻起才可见，也才取代它的上一版；`NULL` 是从未生效，永远不可见、不取代任何版本**。一个触发器维护它：直接写成 active 的版本是 `created_at`；写成 `pending` 的（`awaitsOriginal`，D77）没有，`pending` 变成 active（转换提交）是提交那一刻；**一旦有了就不再清掉**（原来 active 变 pending 会把它清成 `NULL`，改写了这一版的过去，D77 改了）。**回填的判断**（评审再次修改后）：现在是 `pending` 的版本是 `NULL`（它在等文本）；**其余版本，撤回了的也是，都是 `created_at`**。原来的写法让有作业而没有一次提交的撤回版本得到 `NULL`，但旧版本都是先写成 active、再被原件改成 pending 的，数据分不清「等文本时被撤回」与「生效过、后来才被撤回」；分不清的时候按生效过算（决策人委托维护方决定），代价只是迁移之前等文本时被撤回的那几个版本，它们的占位文本在那段时间的视图里还看得到。已经转换提交过的旧版本得到的是 `created_at` 而不是提交那一刻：没有留下那段历史，影响的只是转换已经结束的那段时间里的视图。读、找与解析用的是同一个 `knowledgeAsOfSQL`，所以三者一起改对。②**读与找的包记下它查过哪一版**（`context_packages.consulted uuid[]`，迁移 0019，GIN 索引）：没有条目的包（预算太小、命中全被隔离、定位没有命中）原来按 `item_refs` 找不到，躲过了文档擦除，它的 `query` 里还留着要找的原话；擦除现在按 `consulted` 找包，改写它们，`query` 换成墓碑（D75）；`consulted` 记读到的那一版，**调用者点名的 id 与它不同时也记**（D77），所以只擦除调用者点名的那个旧版本也找得到这个包。③**擦除清掉 `locator` 里的文字**（标题路径、工作表名、表名）：读、找、解析的包都一样，解析的包自 1.5.0 起就漏了；页码、幻灯片序号与单元格范围不是文字，留着。④**PDP 的次序**（D74）：先校验请求，再找出会读的那一版，再问 PDP，再读，读的必须是问过的那一版。⑤**错误**：只有写错了的请求（`InvalidError`）是 422；数据库失败、超时是 500，记日志，不把原文给调用者——读、找、解析一样（原来 `Resolve` 的任何错误都成了带原文的 422）。⑥**`hits` 相对摘录**、`hitCount`、**线性匹配**、**跨块的接缝**见 D73、D75。⑦**读的两步取块**见 D72，取正文的那条语句同时带回标记与位置并钉住文档的修订号（D77）。⑧点名库的审计与别名 `me` 见 D71。 | 一个包只能说它当时看到的；"当时"是版本真的生效的那一刻，而不是它的行是什么时候写的；擦除要找到所有查过这份文档的包，不管有没有结果；`locator` 里的章节名和工作表名是文档的文字，与摘录同等对待；写错了的请求才是调用者的错 |
| D77 | **评审后的第二轮（2026-11-26，决策人委托维护方决定）**：①**生效过的版本不改它的源文本**：触发器不再清 `in_force_since`（`NULL` 只表示从未生效）；给一个 active（用户给的文本）、superseded、revoked 或 expired 的版本存要转换的 PDF 或 Office 原件是 **409**，调用者写一个新版本，新版本带**写入字段 `awaitsOriginal`**（契约 1.7.0，还没冻结）一开始就是 `pending`，随后存原件，文本提交的那一刻才生效，`createDocument` 在服务没有开转换时拒绝它（503）。唯一允许的原地改动：**已经转换过的 active／superseded 版本再转换同一份原件**（重试、转换器升级）；换另一份原件是 409。这时 asOf 视图看到的是更正后的文本——这是唯一被认可的原地改动。②**PDP 拒绝对 `read`、`find` 答成同样的 404**（审计照记，它是内部的）：否则存在的 id 得 403、不存在的得 404，成了存在性的探针。③**接缝只在硬切处用空串接**：分块器在 `Chunk` 里按字数上限硬切一行时把那一块标成 `cut_after`（`knowledge_chunks.cut_after`，迁移 0019），**只有切口两边的字符都不是空白才标**（`y…y qqqqq| rrrrr` 这样的切口是一个空格，标 false），读时前一块是 true 才用空串接，false 用一个空格（D73）。**第三轮改成三值**：true、false、`NULL`（不知道）；已有的块回填时按**推断**——不是表格或工作表的行、正文有 1497 字节以上、后面有同一处的下一块——推断为硬切的记 `NULL`，其余记 false，`find` 在 `NULL` 的接缝上两种接法都试（碰巧写满上限的段落会被当成可能的硬切，代价只是多试一种）。④**取块的两条语句不再各看各的**：`ChunkContents` 一条语句带回正文、标记与位置，并带可见谓词与 `d.revision = 读位置时的修订号`——转换提交会删掉再插入块并把修订号加一，所以旧的位置不会配上新的正文，新出现的注入标记也不会被漏过（D12）；文档在那期间变了答 409，让调用者再读一次；解析后每一块的标记都用这一条语句带回的。⑤**两个接缝命中不共用字符**：「zab｜ab｜abz」里的「abab」只有一处；一块里被前面的接缝用掉的字符记入这一块的 `lastEnd`。⑥**`consulted` 也记调用者点名的 id**（D76）。⑦**部署**：见 D74 的部署规则。迁移 0019 在这一轮里**改写了 SQL 而没有加 0020**（0019 还没有推出去）：触发器、`in_force_since` 的回填与 `cut_after` 都在里面。⑧**第三轮（决策人委托维护方决定）**：**版本的文本来自哪一份原件被记下来**（`knowledge_documents.text_original_sha256`，转换提交时写，迁移里对已转换的版本回填为现在的原件摘要）：一个有提取文本的版本**只再转换这一份原件**（`POST …/ingest`、转换器升级），换另一份原件**不论服务现在开不开转换都是 409**——原来关掉转换时 `PutOriginal` 跳过了 409，再打开转换后 `POST /ingest` 把「同一份原件」写死成 true，于是另一份原件的文本进了生效过的版本、过去的视图被改写。⑨**`PutOriginal` 在读正文之前先拒绝**能不靠摘要就拒绝的（版本的状态：已生效的版本、等文本的版本收到不转换的原件），不再为了拒绝收下最多 50 MiB；要摘要才能判断的（换了另一份原件）仍在读完之后。⑩**`read` 的修订号冲突在服务端重试一次**，还不一样才答 409（只有 `read`，`find` 一条语句取完，没有这个问题）；重试时对别人个人库的读审计会多记一条，接受。⑪**`awaitsOriginal` 的版本**在转换成功或被撤回之前一直是 `pending`，**占配额**（D64 的规则）；服务关掉转换之后，写的人必须撤回它们；清扫线程（撤回长期 `pending` 而没有作业的版本）放进待办。⑫**PDP 拒绝与不存在的 404 之间有时间差**（拒绝多一次 PDP 调用），**接受**：id 是 UUID，猜不出来，调用者本来就看得见的文档，PDP 的规则才是要保护的东西，而答案已经相同。⑬**迁移 0019 保持原地改写**：评审前的形式（5e53f7f）只在测试库里跑过，没有别处应用过。 | 一个版本生效过，它的过去就是历史，不能因为后来给它存了一份原件就换成别的；写新版本带原件是同一个意思的另一条路；PDP 与 404 要答得一样；一个包只能说文档里真有的话；一个读不能把两个时刻的东西拼在一起 |
| D78 | **别的成员的个人库按 id 读要点名，加 `sources` 过滤（2026-11-26，决策人委托维护方决定）**：**别的成员的个人库按 id 读，要请求点名那位成员**（D53「只有点名才读」）：`read`、`find` 加可选字段 **`scope: {kind: subject, id}`**（与解析点名 `subject` 作用域是同一个写法），调用者还要有点名成员的权利（写入服务、管理员，`MayNameMembers`）；不点名，或点名的不是文档的主人，或调用者是读者，答的都是看不到的文档的 404，写入服务与管理员也一样；点名时 `knowledge.read_other` 照记。理由：HOST 的工具以成员换来的令牌替成员行事，成员是管理员时，模型不应悄悄用上管理员的越权；HOST 永远不发 `scope`。**`sources: [string]`**（至多 32 个，名字规则同解析的 `sources`）是 SQL 里的可见谓词，在 `read`、`find` 的每条语句上，与 `asOf` 合用也一样，范围之外的文档是同样的 404：HOST 会发发布件的 `context.sources`，范围之外的文档于是与不存在的分不开。 **第二次补（决策人委托维护方决定）**：这条规则**也管文档的元数据与原件**：`GET /v1/knowledge/documents/{id}`、`GET /api/v1/knowledge/documents/{id}` 与 `GET /v1/knowledge/documents/{id}/original` 用**查询参数 `?subject=<成员>`**点名主人（与 `read`、`find` 的 `scope` 同义），别的成员个人库里的文档、元数据或原件只有点名了主人、且调用者有点名成员的权利时才给，否则是看不到的文档的同一个 404，管理员也一样；点名时 `knowledge.read_other` 照记。原来 `memberDocSQL` 对管理员去掉了个人库的范围检查，管理员凭 id 就读到别人的个人文档；现在管理员读文档照样能读企业库、单元库的文档，只有别的成员的个人库要点名。**写**（`write=true` 的路径：存原件、撤回、重新转换）不变，管理员仍可撤回成员个人库里的文档。**列表**：管理员的 `GET /api/v1/knowledge/documents` 不列个人库，要用 `knowledgeBase=<库名>` 点名那个库（按库名点名，仍然审计 `knowledge.read_other`）；成员的 `GET /v1/knowledge/documents` 只列自己有写权的、也读得到的库，别人的个人库永远不在里面，管理员也一样——两条列表本来就是「点名才有」，没有改。**例外**：`GET /v1/context/packages/{id}` 与 `…/verify` 由管理员读**别人请求的包**仍然允许，这是为核验与审计留的、有意的例外，**不再是静默的**：记审计事件 `package.read_other`（没有现成的事件类型合适：包既不是记忆也不是知识；`via` 为 get 或 verify，带请求人）。**`read`、`find` 对别人个人库的审计只在读成功之后记一次**（原来在取文档的语句里记，一次读在服务端重试时记两次）：失败的读不记，重试的读只记一条。 | 点名是 D53 的原话；HOST 以成员的身份行事，不该让成员的角色悄悄变成越权；范围之外的文档与不存在的分不开，才不会泄露发布件之外有什么 |
| D79 | **擦除让排队的投影事件退役；投影与回填分开跑（2026-11-26，决策人委托维护方决定）**：平台在真实嵌入的 CI 里发现：一个被擦除主体的对象有 164 个投影事件，15 分钟后大半还在排队。原因有二：投影 Worker 与回填是**同一个串行循环**（每个 `embedding.backfill` 间隔先 `Project(200)` 再 `BackfillEmbeddings(100)`），CPU 嵌入时一次回填要几分钟，事件按 FIFO 排在它后面；而擦除从不碰 `projection_events`，事件只是被处理时发现文档已擦除而跳过，在那之前一直计入积压与 `ProjectionLag`（D26）。**① 擦除让它的对象的排队事件退役**：在**与擦除请求同一个事务里**（`RequestErasure`，文档擦除、主体擦除（D57）、`ref`、`entity` 等所有选择方式都走这一条路），把对象已被擦除的、未处理的 `projection_events` 标为已处理，`processed_reason = 'erased'`（迁移 0020 加这一列，只允许 `erased`，`NULL` 表示由投影 Worker 处理）；记忆事件按记录 id、块事件按文档 id；在租户上下文与行级安全之内，按 id 选行，所以别的对象的事件不动；重复执行不改变结果。**清除的 `vectors` 域开头再退役一次**（幂等）：在屏障之后、清除之前由一个更早开始的写入事务排进来的事件也不会留在队里。**不把退役记成已投影**：不写向量（向量由屏障与清除的 `vectors` 域处理，与以前一样）。积压（`ProjectionBacklog`）与滞后（`ProjectionLag`）都只数 `processed_at IS NULL` 的事件，所以退役的事件不再计入，不用改这两个函数。**迁移 0020 也把已经在队里、对象早已被擦除的事件退役**（一次性回填）。事件里只有 id，退役不涉及泄露。**② 投影与回填分成两个循环**（`Store.RunEmbeddingWorkers`，两个 goroutine，各自一个 ticker，间隔仍是 `embedding.backfill`，`Project(200)` 与 `BackfillEmbeddings(100)` 的上限不变）：选两个 goroutine 而不是「先投影、回填给时间预算」，因为预算只能在行与行之间检查，而一次嵌入调用（CPU 上一批文本）本身就可能是几分钟，投影仍要等到这次调用返回；分开之后投影的延迟与回填的长短无关，也不必给回填再造一个要调的参数。**两个循环不会重复处理同一行**：投影取事件用 `FOR UPDATE SKIP LOCKED`；回填没有行锁，它取「没有当前模型向量的行」，写的是投影也会写的同一个向量，所以重复只是多算一次；**但回填原来在嵌入期间不再看行（串行时没有别人在改）**，现在并行了，所以记忆行的回填写入加了 `version = 读到的版本 AND erasure_id IS NULL`（行在嵌入期间换了版本或被擦除，写入落空，下一个事件或下一轮回填处理）。**块的回填写入也有条件（评审补）**：回填读到 (文档, seq, 文本 T1)，嵌入要几分钟；这期间同一份原件的原地再转换（D77）提交了 T2，并发的投影循环写了 T2 的向量 V2；回填再写回 V1，块就是 T2 的文本配 T1 的向量，没人会纠正（串行时下一轮投影通常会改写，并行后陈旧的向量可能是最后一次写）。所以回填对块的**成功写入与失败写入**（永久错误、暂时错误的计数）都带 `AND index_text = <嵌入的那段文本> AND (embedding IS NULL OR embedding_model IS DISTINCT FROM <模型>)`：比较的是**文本本身**，不是修订号，因为回填没有读修订号，而 `index_text` 就是被嵌入的内容，换了文本这一行就不是它嵌入的那一行；不用摘要，是因为 `index_text` 有上限（`MaxIndexTextBytes`）、比较是在同一行上做的，没有什么要省；第二个条件与选行的条件一致，投影已经写下的当前模型的向量不会被覆盖。写不中任何一行是对的：这一行现在归投影。投影自己的写入不带这两个条件（它在自己的事务里读、写，并带修订号）。两个循环在进程收到信号时一起停：`RunEmbeddingWorkers` 在 ctx 结束且两个 goroutine 都返回后才返回，`main` 退出前等它。**平台 P2g 可以收紧**：擦除之后，被擦除对象的事件**立刻**都是已处理（带 `erased`），与嵌入多慢无关；新事件的投影也不再排在回填之后。 | 排队的事件对已擦除的对象没有任何工作可做，留着只会让积压与滞后失真；排队的位置应由「还有没有工作」决定，不由嵌入有多慢决定 |
| D80 | **投影与回填不在数据库事务里调用嵌入端点（2026-12-01，决策人委托维护方决定）**：D79 之后，平台在真实嵌入的 CI 里，P2g 的 `POST /api/v1/erasures` 卡了 48 分钟。原因：`Project` 在**一个事务**里 `SELECT … FOR UPDATE SKIP LOCKED` 取 200 个事件、调嵌入端点（CPU 上一批要几分钟）、再写；事件行在这段时间一直被锁；D79 的退役在擦除请求里 `UPDATE` 同样的行，于是擦除请求等投影的事务。D79 之前擦除从不碰这些行。事务、连接与行锁跨过缓慢的外部 HTTP 调用，本身就是错的。**规则：任何数据库事务都不得跨过一次嵌入调用。** **`Project` 分三步**：① **认领**（短事务）：按 id 取至多 `limit` 个 `processed_at IS NULL AND (claimed_until IS NULL OR claimed_until < now())` 的事件（`FOR UPDATE SKIP LOCKED`），读出每个事件要的文本、版本、是否仍 active、是否已擦除；不需要嵌入的（行没了、已擦除、不再 active、版本已变、超过租户敏感上限、`delete` 事件）当场完成，与以前一样；其余的写上 `claimed_until = now() + 租约` 与本轮随机的 `claim_token`，提交。② **嵌入**，在事务之外，不占连接。③ **写入**（第二个短事务）：向量只在行仍是被嵌入的那一行时写：块要 `index_text` 与嵌入的文本逐字相同、文档未被擦除、状态仍是 active 或 superseded、修订号未变；记忆要版本未变、未被擦除、仍 active；事件只在 `processed_at IS NULL AND claim_token = 本轮的` 时标为已处理，**被擦除退役的事件原样留着（`processed_reason` 与 `attempts` 都不改）**，租约过期后被别的 worker 重新认领的事件也不由这一轮标记。嵌入失败：放回认领（清 `claimed_until`、`claim_token`，只清自己的），`attempts` 加一，下一轮马上可以再取，不必等租约。写入落空（文本换了、版本变了）不是错：换文本的再转换同时排了新的事件，向量归它。**租约过期的认领（worker 死了）由之后的某一轮重新认领。** **租约长度**：`max(10 分钟, 10 × embedding.timeout)`（`timeout` 为 0 时按嵌入客户端的缺省 30 秒，即 10 分钟；`Store.ClaimLease`，缺省 10 分钟）。一轮正常是一两次嵌入调用，每次至多 `timeout`；取十倍留给一批文本逐条重试（`embedEach`）的情形，下限 10 分钟留给慢的 CPU 与排队。租约比一轮短的代价只是另一个 worker 把同样的事件再嵌一遍，写入守卫与 token 让它无害；租约太长的代价是 worker 死后事件要等到过期才重新处理，所以不取更大。**`BackfillEmbeddings` 同样三步**：短事务读，事务外嵌入，短事务写；写入的守卫在 D79 里已有（记忆：版本与未擦除；块：同一段文本且当前模型还没有向量），这里补上**块的写入也要求文档未被擦除、状态仍是 active 或 superseded**，并且记忆的写入也要求仍 active：在此之前，嵌入期间被擦除的文档仍会得到回填的向量。**D79 的退役仍是一条普通的 `UPDATE`**，现在不会再等嵌入，也退役已被认领的事件。**迁移 0021**：`projection_events.claimed_until`、`claim_token`；索引 `projection_events_claimed (claimed_until) WHERE processed_at IS NULL AND claimed_until IS NOT NULL`，认领查询仍用 `projection_events_pending` 按 id 顺序取，过期的租约用这个索引找；同一条认领查询里的 `OR` 不能用单个索引，要认领的事件数每轮至多 `limit`，顺序扫描被认领的少数几行是便宜的。**部署**：升级时迁移自动做，不需要停机；未处理且无租约的事件照常被认领。 | 数据库的事务与锁只该跨过数据库自己的工作；嵌入要几分钟，期间擦除、写入都不能等它 |
| D81 | **KB5：上传与管理页的 CMI 一侧（2026-12-02，决策人委托维护方决定）**。约定在平台仓库 `docs/adr/kb5-api.md`，Workspace 一侧同时按它实现；契约 `idp.telos.cmi` 1.8.0 只做新增，**迁移 0022**。**① 去重**：同一个知识库里，已有一个**现行**版本（`active`、`superseded` 或 `pending`，没有被擦除、没有被撤回、没有被更新版本取代）的原件与这次上传的 SHA-256 相同、而且 uri 不同，这次上传就不存原件、不转换、不进索引：那个版本以新状态 `duplicate` 结束（块与排队的投影事件当场去掉，`processed_reason = duplicate`；不计配额，`usageOf` 只数 active、superseded、pending），它的 uri 登记在 `knowledge_aliases (知识库, 别名 uri) → 规范版本`，`PUT …/original` 返回 200 `{"duplicateOf": {documentId, uri}}`，对象存储里这次上传写下的对象在提交之后删掉；文档对象的 `aliases` 列出挂在这一版上的别名 uri。**怎么保证并发的两个相同上传不会都成为规范文档：用锁，不用唯一约束。**判定在写原件的**同一个事务**里、**已经持有库行的 `FOR UPDATE`**（D55 的配额检查用的就是它，同一个库的每一次上传与替换都串行在这把锁上）之后做：先提交的那个的 `original_sha256` 在锁释放后对后一个可见（READ COMMITTED，每条语句取新快照），后一个于是找到它、成为它的别名。唯一约束做不到：同一个 uri 的几个版本可以有相同的原件（重新转换），"每个库每个摘要只有一个规范版本"不是一个能写成索引的条件，而且重复必须以成功（200）结束、不是约束违反。**规则的限定**（约定里没写，已在 `kb5-api.md` 补记）：只有 pending 的版本（等原件的新版本），或者文本就是原件本身的 Markdown 与纯文本版本（`content_sha256` 等于原件的摘要，还没有原件），才会变成别名；这个 uri 里已经有别的版本带着自己的内容（active、superseded、pending、expired）时不变成别名，哪怕内容与别的文档相同：别名是"没有自己内容的名字"，一个有内容的文档不能同时是别名。同一 uri、同样内容仍是重新转换（沿用 D77）。往别名 uri 传**不同**内容：存原件时别名解除；给别名 uri 写一个有文本的版本（不是 awaitsOriginal）也解除；同样的内容再传一次仍是别名（重新登记）。撤回一个 `duplicate` 版本就是删掉这个别名。`duplicate` 的版本不接受原件（409）。擦除一份文档，同时擦掉挂在它上面的别名版本（标题、uri 是内容的名字），别名行删除，审计里 `knowledge.original.duplicate` 的详情简化。**② 压缩包导入**（`POST /v1/knowledge/imports?knowledgeBase=<名字或 me>&pathPrefix=`，`GET …/{id}`）：请求先过 PDP（`knowledge.write`）与库的写权限（成员只能写自己的个人库，单元库要求是管理者，**企业库要求是管理员**，别人的个人库 404，归档的库 409），**在读请求体之前**；压缩包（至多 256 MiB，约定里没有这一项：CMI 要把它放进对象存储才能在重启后接着做，并且读进内存展开）写进对象存储 `kb-import/<租户>/<任务 id>`，一行 `knowledge_imports` 记下任务、请求人的权限（主体、角色、敏感上限、排除的来源）与缺省元数据；**不写本地文件系统**。后台的 `ImportWorker`（租约、续租、至多 3 次尝试，租约过期的任务被重新认领，尝试用完就失败并说明）用 `internal/kbzip` 按条目展开：**读条目时自己解压**（`OpenRaw` 取压缩字节，用 `compress/flate` 解，数着出来的与进去的字节），所以**压缩比（≤100）、单文件大小（按类型的原件上限）、总大小（≤1 GiB）都是按流里实际出来的字节判的，不信压缩包头里写的大小**，并核对 CRC；条目数（≤1000）与头里声称的总大小在打开时就拒收整包（`status: failed`，`error`）。条目规则：路径要是合法 UTF-8、不含控制字符、不是绝对路径、不含反斜杠与盘符、不含 `..`，规范化后不重复（后到的那条被拒）；不收链接、设备文件、压缩包里的压缩包（按扩展名，Markdown 与文本再按魔数）；类型白名单是 pdf、docx、pptx、xlsx、md、txt（html 与图片不在导入里）；Markdown 与文本要是合法 UTF-8。每个条目**走与普通上传完全相同的存储层调用**：`CreateMemberDocument`（PDF 与 Office 是 awaitsOriginal 的新版本，Markdown 与文本带着自己的文本；uri 是 `kb://<库>/<前缀>/<路径>`，非 ASCII 与空格按百分号编码），然后 `PutOriginalOrDuplicate`（原件、去重、配额、转换）——没有第二套代码；原件失败时那个版本被撤回，不留半份。条目先记为 running 再记结果，所以处理中就能看到完成的条目；重启后已完成的条目跳过，running 的接着做（已建的版本沿用，不建第二份）。**主体擦除请求人**：他的任务的条目（文件名）删除，任务行匿名（`requested_by`、权限、缺省元数据、前缀、库名清掉，还没结束的置 failed），`originals` 域删掉压缩包对象再删任务行；文档擦除把对应条目的 `path` 换成 `[erased]`。导入、报错、解决都写审计（`knowledge.import.create|done|failed`，资源 id 是任务 id；`knowledge.report.create|resolve`，资源 id 是报错 id，详情只有 id 与库，**从不含报错的文字**）。**③ 报错**（`POST /v1/knowledge/documents/{id}/reports {where?, text}`，`GET /v1/knowledge/reports?status=&knowledgeBase=&assignedToMe=`，`POST …/{id}/resolve {note}`）：看得到文档的人（与读取同一谓词）可以报错，`text` ≤ 2000 字符、`where` ≤ 1000。**可见性写在同一条 SQL 里**：报错人看到自己的；文档的负责人（`owner`）与库的管理者（非个人库）**在读得到该文档（ACL、敏感级别、范围、排除的来源）时**看到；管理员看到全部，只有别的成员个人库里的除外（D53 的规则不因角色改变）。**处理权限**：负责人、库的管理者、管理员；报错人看得到自己的但处理是 403，看不到的是 404，已处理的再处理是 409。**擦除**：主体擦除时他提交的报错的 `text`、`where` 与 `reportedBy` 清掉（`text` 与 `reportedBy` 为 `[erased]`），他处理过的报错的 `resolvedBy` 与 `note` 同样；文档擦除时针对它的报错整行删除。**④ 复核到期与负责人过滤**：两条文档列表（管理员的与成员的）增 `reviewOverdue=true`（只列现行版本：active 或 superseded 且没有被更新版本取代、没有被撤回或擦除，`review_due` 已过）与 `owner=me`；其他取值 422。**⑤ 大纲**（`GET /v1/knowledge/documents/{id}/outline`）：用读取的同一条可见性（`TargetOf` 找现行版本、问 PDP、`DocumentChunks`），404 与读取一致（PDP 拒绝也是 404），读别人的个人库要点名（`?subject=`）并记 `knowledge.read_other`（`via: outline`）；返回 `{documentId, version, outline: [{locator, label, chunkCount}]}`，相邻且位置相同的块合并，不含正文。**⑥ 原件下载的头**：`Content-Disposition: attachment`、`X-Content-Type-Options: nosniff`、`Content-Security-Policy: sandbox`、`Cache-Control: private, no-store` 早已在 D54 里，这一刀补测试：导入来的与管理员取的下载同样带齐，错误应答不装成下载。**Workspace 一侧完成后加的三项（2026-12-02，决策人委托维护方决定，契约 1.8.0 内的新增）**：**⑦ 个人库的缺省来源**：`POST /v1/knowledge/documents` 的 uri 是 `kb://me/…`（不指名库）且没写 `source` 时，取该成员个人库的来源，库还没有就取租户里按名字排第一的 `user` 类来源（与导入同一规则；一个也没有是 422），库照常在第一次用到时建立；写了别的来源仍是 422。**⑧ 成员的库列表** `GET /v1/knowledge/bases`（成员路由，管理员与成员都能用）：返回 `{knowledgeBases: [{name, displayName, scope: {kind}, source, status, canWrite, canManage}]}`，库的范围是管理员列表同一条 `kbListSQL`（企业库、自己所在单元的库、自己的个人库；别的成员的个人库永远不在里面；归档的库只有管理员看得到），两个标志在同一条 SQL 里按写入的规则算：`canManage` ＝ 非个人库且（管理员，或单元库的管理者——点名，或持有管理者角色）；企业库只有管理员；个人库为假；`canWrite` ＝ 库是 active 且（`canManage`，或是自己的个人库）。**与写入路由的差别**：库的管理者名单里的非管理员成员在企业库上按 D48 仍能逐个上传，但这个列表按决策人的规则只给管理员标 `canWrite`/`canManage`；导入同样要求企业库由管理员写。**不会因为调用者没有的角色标 `canManage`**。契约新定义 `MemberKnowledgeBase`。**⑨ 成员文档列表的过滤**：`GET /v1/knowledge/documents` 增 `knowledgeBase`（`me` 是自己的个人库，或库名）、`status`（显示的状态：active、superseded、revoked、expired、pending、duplicate）、`docType`，与 `owner=me`、`reviewOverdue=true` 一样都是语句里的谓词，所以 `limit` 在过滤之后才数；格式不对的值（不是名字的库名与类别、不认识的状态、`owner` 不是 `me`、`reviewOverdue` 不是布尔）是 422；格式对但看不到或不存在的库得到空列表，不是 404（不说明库在不在）；别的成员的个人库按名字也列不出。**对现有行为的影响**：同一个库里**相同的原件字节**现在只入一份，测试里原来用相同字节造多份文档的几处（`TestErasingAMemberCoversTheirConversionsInFlight`、`TestVersionsWaitingForTheirTextCountAgainstTheQuota`、`TestSandboxConcurrencyHoldsOverReplicas`、`TestConcurrencyStaysWithinTheSandboxAndTheNinthRunIsRetried`）改成各用不同字节。**部署**：升级时迁移自动做，不需要停机；导入工作线程在配了原件存储时随服务启动，不需要新配置；`duplicate` 是新状态，读文档列表的客户端要接受它。**已知的代价**：压缩包整个读进内存展开（上限 256 MiB，占用字节闸门里的同一份额度）；导入里每个条目的原件是一个一个存的，一个 1000 个条目的包要串行做完。 | 原件不是一次就能决定去留的：相同内容只入一份要在"写原件"这一刻、在锁之下判；展开压缩包是攻击面，大小与压缩比要按实际解出的字节判；报错是报错人的个人数据，所以只存在 CMI、跟着主体擦除走 |

**与 1.6.0 的行为差别**（契约的模式只做新增，所以版本仍是 1.7.0，行为差别在这里和 README、OpenAPI 里写明）：1.6.0 里给 active、用户给文本的版本存 PDF 或 Office 原件，会把它改成 `pending`（D64）；现在是 409，要写新版本并带 `awaitsOriginal`。已知的调用者只有平台的验收脚本（`deploy/compose/path_p2.sh`），在同一个 BOM 里改。

### 删除表（KB8：每一行都在隔离的副本里删掉那一处控制、跑对应的测试、看到它失败；2026-11-25，评审后 2026-11-26 补到 R345，D79 与 D80 补到 R364；**R346 到 R364 逐行在隔离的副本里跑过，之前的行这一轮没有重跑**）

| # | 删掉的控制（每行只删这一处） | 失败的测试 |
|---|---|---|
| R221 | the knowledgeBases filter is applied | `TestResolveFiltersByBaseAndDocType` |
| R222 | the docTypes filter is applied | `TestResolveFiltersByBaseAndDocType` |
| R223 | the omitted counts follow the base and type filters | `TestResolveFiltersByBaseAndDocType` |
| R224 | naming another member's personal base in knowledgeBases is audited | `TestReadingAndNamingAnotherMembersBaseIsAudited` |
| R225 | the filter names are checked | `TestResolveFiltersByBaseAndDocType` |
| R226 | a version is in force in a view by time only from the moment it became active | `TestAsOfShowsAVersionOnlyFromTheMomentItWasInForce`、`TestReadAndFindTakeTheVersionCurrentAtAsOf` |
| R227 | a version that was never in force, or not yet, replaces nothing in a view by time | `TestAsOfShowsAVersionOnlyFromTheMomentItWasInForce`、`TestReadAndFindTakeTheVersionCurrentAtAsOf` |
| R228 | the version read is the one current for the id's base and uri | `TestReadAndFindTakeTheVersionCurrentAtAsOf` |
| R229 | a revoked version names nothing | `TestAWithdrawnVersionIsNotAWayToItsPredecessor` |
| R230 | the bases of the caller's scope (D53) bound read and find | `TestReadAndFindRefuseWhatTheCallerCannotSeeWithoutSayingWhy` |
| R231 | the sensitivity ceiling and ACL bound read and find (now) | `TestReadAndFindRefuseWhatTheCallerCannotSeeWithoutSayingWhy` |
| R232 | the sensitivity ceiling and ACL bound read and find (as of) | `TestReadAndFindRefuseWhatTheCallerCannotSeeWithoutSayingWhy` |
| R233 | sources a policy excludes are not read | `TestReadAndFindAskThePDP` |
| R234 | only the version in force is read (now) | `TestReadAndFindRefuseWhatTheCallerCannotSeeWithoutSayingWhy` |
| R235 | the writing service and administrators may name a member's base by a document id | `TestReadingAndNamingAnotherMembersBaseIsAudited` |
| R236 | a reader may not name a member's base by a document id | `TestAnotherMembersPersonalBaseIsReadOnlyByNamingTheMember` |
| R237 | reading or finding in another member's personal base is recorded as a read of it | `TestReadingAndNamingAnotherMembersBaseIsAudited` |
| R238 | the PDP is asked for read and find | `TestReadAndFindAskThePDP` |
| R239 | the request's ceiling lowers the caller's | `TestReadAndFindRefuseWhatTheCallerCannotSeeWithoutSayingWhy` |
| R240 | the request's ceiling can not raise the caller's | `TestReadAndFindRefuseWhatTheCallerCannotSeeWithoutSayingWhy` |
| R241 | a flagged chunk is not given unless the policy lets it through | `TestReadAndFindKeepTheInjectionFlags` |
| R242 | a flagged chunk a read matched is counted | `TestReadAndFindKeepTheInjectionFlags` |
| R243 | a flagged chunk a find matched is counted | `TestReadAndFindKeepTheInjectionFlags` |
| R244 | a chunk flagged since its place was read, or before, is no neighbour | `TestReadAndFindKeepTheInjectionFlags` |
| R245 | the flags are shown when the policy lets flagged content through | `TestReadAndFindKeepTheInjectionFlags` |
| R246 | around chunks come with the matches | `TestReadByEveryKindOfLocator` |
| R247 | around is at most 5 | `TestReadRequestIsValidated` |
| R248 | the token budget bounds the matches of a read | `TestReadBudgetSaysWhatItLeftOut` |
| R249 | the item budget bounds the matches of a read | `TestReadBudgetSaysWhatItLeftOut` |
| R250 | what a read's budget left out is counted in omitted | `TestReadBudgetSaysWhatItLeftOut` |
| R251 | around chunks take only what the matches left of the budget | `TestReadBudgetSaysWhatItLeftOut` |
| R252 | a page is exact | `TestLocatorMatching`、`TestReadByEveryKindOfLocator` |
| R253 | a slide is exact | `TestLocatorMatching`、`TestReadByEveryKindOfLocator` |
| R254 | headings match as a prefix of the path, heading by heading | `TestLocatorMatching`、`TestReadByEveryKindOfLocator` |
| R255 | a sheet is exact | `TestLocatorMatching`、`TestReadByEveryKindOfLocator` |
| R256 | a range matches only when the cells overlap | `TestLocatorMatching`、`TestReadByEveryKindOfLocator` |
| R257 | ranges that lie apart in rows do not overlap | `TestLocatorMatching`、`TestReadByEveryKindOfLocator` |
| R258 | ranges that lie apart in columns do not overlap | `TestLocatorMatching` |
| R259 | a table is exact | `TestLocatorMatching` |
| R260 | a range is a range of cells | `TestReadRequestIsValidated` |
| R261 | white space is normalized in a find | `TestFindByCharactersCaseAndWhiteSpace`、`TestFindMatchesByCharactersCaseAndWhiteSpace` |
| R262 | a find folds ASCII case | `TestFindByCharactersCaseAndWhiteSpace`、`TestFindMatchesByCharactersCaseAndWhiteSpace` |
| R263 | the places a find gives are over the whole package at most maxHits | `TestFindByCharactersCaseAndWhiteSpace` |
| R264 | after maxHits no more chunks are given, and the rest is counted | `TestFindByCharactersCaseAndWhiteSpace` |
| R265 | a find's excerpt is centred on the first hit | `TestFindExcerptIsAWindowAroundTheFirstHit` |
| R266 | a find needs a text | `TestFindByCharactersCaseAndWhiteSpace`、`TestReadRequestIsValidated` |
| R267 | maxHits is at most 100 | `TestReadRequestIsValidated` |
| R268 | what a find's budget left out is counted in omitted | `TestFindByCharactersCaseAndWhiteSpace` |
| R269 | a read or find package is stored | `TestReadAndFindPackagesAreVerifiedAndRedactedByErasure` |
| R270 | erasure takes the places of a find out of its package | `TestReadAndFindPackagesAreVerifiedAndRedactedByErasure` |
| R271 | erasure takes the query (the text a find looked for, the sections a read named) out of the package that consulted the document | `TestErasureFindsThePackagesThatReturnedNothing`、`TestReadAndFindPackagesAreVerifiedAndRedactedByErasure` |
| R272 | erasure rewrites a package that consulted the document even when it holds no item | `TestErasureFindsThePackagesThatReturnedNothing` |
| R273 | a package without a purpose says whether it is a read or a find | `TestReadByEveryKindOfLocator` |
| R274 | a document id is an id | `TestReadRequestIsValidated` |
| R275 | erasure clears the section names of a locator | `TestReadAndFindPackagesAreVerifiedAndRedactedByErasure` |
| R276 | erasure clears the worksheet name of a locator | `TestErasureClearsTheWorksheetAndTableNamesOfAPackage` |
| R277 | erasure clears the table name of a locator | `TestErasureClearsTheWorksheetAndTableNamesOfAPackage` |
| R278 | erasure finds the packages that consulted the document, whether or not they hold an item | `TestErasureFindsThePackagesThatReturnedNothing` |
| R279 | a read or find package names the version it consulted | `TestErasureFindsThePackagesThatReturnedNothing` |
| R280 | a version committed from pending is in force from the commit | `TestAsOfShowsAVersionOnlyFromTheMomentItWasInForce` |
| R281 | a version written active is in force from its creation | `TestAsOfShowsAVersionOnlyFromTheMomentItWasInForce`、`TestReadAndFindTakeTheVersionCurrentAtAsOf` |
| R282 | the backfill leaves a pending version without a moment | `TestTheBackfillOfInForceSince` |
| R283 | the request is validated before the PDP is asked | `TestThePDPIsAskedAboutTheVersionReadAfterValidation` |
| R284 | the PDP is asked about the version that would be read | `TestThePDPIsAskedAboutTheVersionReadAfterValidation` |
| R285 | the version read is the version the PDP was asked about | `TestTheVersionReadIsTheOneTheCallerWasClearedFor` |
| R286 | a failure of the service is not told as a 422 | `TestAFailureOfTheServiceIsNotTheCallersMistake` |
| R287 | a request that is wrong as written is a 422 for resolve too | `TestCMIEndToEnd` |
| R288 | naming a base is audited once per resolve, whatever the kinds and the query | `TestNamingABaseIsAuditedOncePerResolve` |
| R289 | naming a base and its subject is audited once | `TestNamingABaseIsAuditedOncePerResolve` |
| R290 | "me" names the caller's own personal base | `TestNamingABaseIsAuditedOncePerResolve` |
| R291 | a read's query is cut to what a package may have | `TestAReadQueryFitsAPackageAndIsNotEscaped`、`TestAReadQueryIsNotLongerThanAPackageMayHaveAndIsNotEscaped` |
| R292 | a read's query is not escaped for HTML | `TestAReadQueryFitsAPackageAndIsNotEscaped` |
| R293 | the hits are offsets into the excerpt as returned | `TestFindByCharactersCaseAndWhiteSpace`、`TestFindExcerptIsAWindowAroundTheFirstHit`、`TestHitsAreOffsetsIntoTheExcerptAsReturned` |
| R294 | only the hits that lie wholly in the excerpt are listed | `TestHitsAreOffsetsIntoTheExcerptAsReturned` |
| R295 | hitCount is the number of hits in the chunk | `TestFindByCharactersCaseAndWhiteSpace` |
| R296 | a find is linear in the text | `TestFindIsLinearOnAPathologicalDocument` |
| R297 | a text that runs across the cut of two chunks is found | `TestFindCrossesTheSeamBetweenChunks`、`TestFindFindsATextAcrossTheCutOfALongParagraph` |
| R298 | a seam is checked only between chunks of one section | `TestFindCrossesTheSeamBetweenChunks` |
| R299 | the characters a seam match used are not matched again by the next chunk | `TestFindCrossesTheSeamBetweenChunks` |
| R300 | a seam match does not overlap a hit of the chunk it begins in | `TestFindCrossesTheSeamBetweenChunks` |
| R301 | the backfill gives a revoked version the moment it was written, whatever its jobs say | `TestTheBackfillOfInForceSince` |
| R302 | two seams do not give a text the characters of a chunk twice | `TestFindCrossesTheSeamBetweenChunks` |
| R303 | the hard cut of a chunk is stored | `TestFindFindsATextAcrossTheCutOfALongParagraph`、`TestTheBackfillOfCutAfter` |
| R304 | the backfill infers the hard cuts of chunks written before | `TestTheBackfillOfCutAfter` |
| R305 | a denial of the PDP is told as a document that is not there | `TestReadAndFindAskThePDP`、`TestThePDPIsAskedAboutTheVersionReadAfterValidation` |
| R306 | the places a read chose are pinned to the revision of the document when the text is fetched | `TestAReadDoesNotMixWhatTwoStatementsSaw` |
| R307 | a document that changed while it was read is a conflict | `TestAReadDoesNotMixWhatTwoStatementsSaw` |
| R308 | a chunk flagged since its place was read is not given | `TestAReadDoesNotMixWhatTwoStatementsSaw` |
| R309 | a neighbour flagged since its place was read is not given | `TestAReadDoesNotMixWhatTwoStatementsSaw` |
| R310 | the id the caller named is recorded as consulted when it is another version | `TestErasingTheVersionTheCallerNamedRedactsThePackage` |
| R311 | a version written with awaitsOriginal starts pending | `TestAPdfOriginalBecomesSearchableTextWithPages`、`TestAVersionThatWasInForceKeepsItsText`、`TestAsOfShowsAVersionOnlyFromTheMomentItWasInForce` |
| R312 | a version cannot wait for an original on a service that does not convert | `TestAVersionThatWasInForceKeepsItsText` |
| R313 | a version that is or was in force takes no convertible original | `TestAVersionThatWasInForceKeepsItsText` |
| R314 | a version that holds converted text takes the same original again | `TestAVersionThatWasInForceKeepsItsText` |
| R315 | a cut that is not next to white space and ends a long line is a hard cut (joined with nothing) | `TestChunkCutsSaysWhichChunksEndAtAHardCut`、`TestFindFindsATextAcrossTheCutOfALongParagraph`、`TestTheBackfillOfCutAfter` |
| R316 | a cut right after a space is not a hard cut | `TestAHardCutNextToWhiteSpaceIsNotMarked` |
| R317 | a cut right before a space is not a hard cut | `TestAHardCutNextToASpaceIsJoinedWithASpace`、`TestAHardCutNextToWhiteSpaceIsNotMarked` |
| R318 | a seam of a chunk that is not a hard cut is joined with one space | `TestAHardCutNextToASpaceIsJoinedWithASpace`、`TestFindCrossesTheSeamBetweenChunks`、`TestFindDoesNotJoinParagraphsWithNothing` |
| R319 | a seam of a hard cut is joined with nothing | `TestFindCrossesTheSeamBetweenChunks`、`TestFindFindsATextAcrossTheCutOfALongParagraph` |
| R320 | a seam of unknown kind is tried both ways | `TestAHardCutNextToASpaceIsJoinedWithASpace`、`TestFindCrossesTheSeamBetweenChunks` |
| R321 | the backfill marks the cuts it infers as unknown | `TestTheBackfillOfCutAfter` |
| R322 | the digest of the original a text came from is recorded when it is committed | `TestAVersionThatWasInForceKeepsItsText`、`TestTheConversionSwitchIsNoWayToReplaceTheTextOfAVersionInForce` |
| R323 | a conversion is repeated only from the original the text came from | `TestTheConversionSwitchIsNoWayToReplaceTheTextOfAVersionInForce` |
| R324 | another original is refused for a version that holds converted text, whether the service converts or not | `TestTheConversionSwitchIsNoWayToReplaceTheTextOfAVersionInForce` |
| R325 | a version that holds converted text takes no other original | `TestAVersionThatWasInForceKeepsItsText`、`TestTheConversionSwitchIsNoWayToReplaceTheTextOfAVersionInForce` |
| R326 | what can be refused without the digest is refused before the body is read | `TestAnOriginalIsRefusedBeforeItsBodyIsRead` |
| R327 | a read is repeated once when the document changed between its statements | `TestAReadDoesNotMixWhatTwoStatementsSaw` |
| R328 | another member's personal base is read by id only when the request names its owner | `TestAnotherMembersPersonalBaseIsReadOnlyByNamingTheMember`、`TestReadingAndNamingAnotherMembersBaseIsAudited` |
| R329 | naming a member is a right of the writing service and administrators | `TestAnotherMembersPersonalBaseIsReadOnlyByNamingTheMember` |
| R330 | the member a read names is a subject scope | `TestAnotherMembersPersonalBaseIsReadOnlyByNamingTheMember` |
| R331 | the sources of a read apply to the version in force now | `TestReadAndFindTakeASourcesFilterLikeResolve` |
| R332 | the sources of a read apply in a view by time | `TestReadAndFindTakeASourcesFilterLikeResolve` |
| R333 | at most 32 sources are named | `TestReadAndFindTakeASourcesFilterLikeResolve` |
| R334 | a source is a name | `TestReadAndFindTakeASourcesFilterLikeResolve` |
| R335 | an administrator reads every base but another member's personal one unless the member is named | `TestAdministratorReadsAPersonalBaseOnlyByNamingIt`、`TestAnotherMembersDocumentAndOriginalAreServedOnlyByNamingTheOwner` |
| R336 | a member reads the bases of the caller's scope only | `TestAnotherMembersDocumentAndOriginalAreServedOnlyByNamingTheOwner` |
| R337 | the administrator's document route serves another member's base only by naming the member | `TestAdministratorReadsAPersonalBaseOnlyByNamingIt`、`TestAnotherMembersDocumentAndOriginalAreServedOnlyByNamingTheOwner` |
| R338 | the document routes take the member named | `TestAnotherMembersDocumentAndOriginalAreServedOnlyByNamingTheOwner` |
| R339 | the member document route takes the member named | `TestAnotherMembersDocumentAndOriginalAreServedOnlyByNamingTheOwner` |
| R340 | the original download takes the member named | `TestAdministratorReadsAPersonalBaseOnlyByNamingIt`、`TestAnotherMembersDocumentAndOriginalAreServedOnlyByNamingTheOwner` |
| R341 | the original download is bound to the member named | `TestAnotherMembersDocumentAndOriginalAreServedOnlyByNamingTheOwner` |
| R342 | an administrator reading another's package is recorded | `TestAnAdministratorReadingAnothersPackageIsAudited` |
| R343 | the read-back of a package is audited for an administrator | `TestAnAdministratorReadingAnothersPackageIsAudited` |
| R344 | the verification of a package is audited for an administrator | `TestAnAdministratorReadingAnothersPackageIsAudited` |
| R345 | the read of another member's base is audited once, after it succeeded | `TestReadingAndNamingAnotherMembersBaseIsAudited`、`TestTheAuditOfAReadThatIsRepeatedIsWrittenOnce` |
| R346 | the erasure request retires the queued projection events of its objects, in its own transaction | `TestErasingADocumentRetiresItsQueuedEventsOnly`、`TestSubjectErasureRetiresMemoryAndChunkEvents` |
| R347 | retiring takes only the events of the erased ids | `TestErasingADocumentRetiresItsQueuedEventsOnly`、`TestSubjectErasureRetiresMemoryAndChunkEvents` |
| R348 | memory events are retired by record id | `TestSubjectErasureRetiresMemoryAndChunkEvents` |
| R349 | chunk events are retired by document id | `TestErasingADocumentRetiresItsQueuedEventsOnly`、`TestSubjectErasureRetiresMemoryAndChunkEvents` |
| R350 | a retired event records its reason | `TestErasingADocumentRetiresItsQueuedEventsOnly`、`TestSubjectErasureRetiresMemoryAndChunkEvents`、`TestRetiringIsIdempotentAndCatchesWhatArrivesBeforeThePurge` |
| R351 | the purge retires again an event that was queued after the barrier | `TestRetiringIsIdempotentAndCatchesWhatArrivesBeforeThePurge` |
| R352 | the projection and the backfill are separate loops | `TestASlowBackfillDoesNotDelayProjection` |
| R353 | both loops stop when the context ends | `TestASlowBackfillDoesNotDelayProjection` |
| R354 | the backfill writes a memory vector only at the version it read | `TestBackfillWritesNoVectorForARowThatChangedMeanwhile` |
| R355 | the backfill writes no memory vector for a row that was erased meanwhile | `TestBackfillWritesNoVectorForARowThatChangedMeanwhile` |
| R356 | the backfill writes a chunk's vector or error only if the chunk still holds the text it embedded | `TestBackfillChunkWriteIsConditionalOnTheTextItEmbedded` |
| R357 | the backfill does not overwrite a vector of the current model that is there now | `TestBackfillDoesNotOverwriteAVectorThatIsThereNow` |
| R358 | a worker's write leaves an event it did not claim, or that an erasure retired, alone (`processed_at IS NULL`) | `TestErasureDoesNotWaitForAProjectionThatIsEmbedding` |
| R359 | a worker marks an event processed only while the claim token is its own | `TestAWorkerThatLostItsClaimDoesNotMarkTheEvent` |
| R360 | a claim sets a lease, so a second pass does not take claimed events | `TestASecondPassDoesNotTakeClaimedEvents` |
| R361 | a claim whose lease has run out is taken again | `TestAnExpiredClaimIsTakenAgainAndProcessedOnce` |
| R362 | an embed failure releases the claim | `TestAnEmbedFailureReleasesTheClaimAndCountsTheAttempt` |
| R363 | the projection writes a chunk vector only if the chunk still holds the text that was embedded | `TestTextReplacedBetweenClaimAndWriteGetsNoStaleVector` |
| R364 | the backfill writes no chunk vector for an erased or no longer active document | `TestErasureDoesNotWaitForABackfillThatIsEmbedding` |
| R365 | dedupe is limited to one base | `TestIdenticalContentInAnotherBaseIsNotADuplicate` |
| R366 | a uri that has content of its own is not turned into an alias | `TestAReuploadToTheSameURIIsNotADuplicate` |
| R367 | only a current version holds content others can duplicate (not a replaced one) | `TestOnlyACurrentDocumentCanBeWhatAnUploadDuplicates` |
| R368 | a withdrawn document holds nothing | `TestOnlyACurrentDocumentCanBeWhatAnUploadDuplicates` |
| R369 | the placeholder chunks of a duplicate are deleted | `TestIdenticalContentInOneBaseIsStoredOnceAndTheOtherIsAnAlias` |
| R370 | the queued projection events of a duplicate are retired | `TestIdenticalContentInOneBaseIsStoredOnceAndTheOtherIsAnAlias` |
| R371 | the duplicate version ends as status duplicate (and so costs no quota) | `TestADuplicateReleasesItsQuota` / `TestIdenticalContentInOneBaseIsStoredOnceAndTheOtherIsAnAlias` |
| R372 | the alias is registered | `TestIdenticalContentInOneBaseIsStoredOnceAndTheOtherIsAnAlias` |
| R373 | different content to an alias uri dissolves the alias | `TestDifferentContentToAnAliasURIDissolvesTheAlias` |
| R374 | a version with text at an alias uri dissolves the alias | `TestATextVersionAtAnAliasURIDissolvesTheAlias` |
| R375 | a duplicate version takes no original (409) | `TestIdenticalContentInOneBaseIsStoredOnceAndTheOtherIsAnAlias` |
| R376 | withdrawing a duplicate removes its alias | `TestIdenticalContentInOneBaseIsStoredOnceAndTheOtherIsAnAlias` |
| R377 | a duplicate version can be withdrawn | `TestIdenticalContentInOneBaseIsStoredOnceAndTheOtherIsAnAlias` |
| R378 | the object written for a duplicate upload is deleted | `TestIdenticalContentInOneBaseIsStoredOnceAndTheOtherIsAnAlias` |
| R379 | the dedupe runs under the lock of the base | `TestConcurrentIdenticalUploadsBecomeCanonicalOnlyOnce` |
| R380 | erasing a document erases the duplicate versions that name it | `TestErasingTheCanonicalDocumentTakesItsAliasesWithIt` |
| R381 | erasing a document deletes its alias rows | `TestErasingTheCanonicalDocumentTakesItsAliasesWithIt` |
| R382 | the alias table has forced row-level security | `TestIdenticalContentInOneBaseIsStoredOnceAndTheOtherIsAnAlias` |
| R383 | an enterprise base is imported into by an administrator only | `TestImportPermissionsFollowTheKindOfBase` |
| R384 | the import needs the right to write the base (another member's personal base is not found) | `TestImportPermissionsFollowTheKindOfBase` |
| R385 | an archive with too many entries is refused whole | `TestEntryLimits` / `TestImportRefusesAWholePackage` |
| R386 | the declared total size is refused before anything is read | `TestEntryLimits` / `TestImportRefusesAWholePackage` |
| R387 | the compression ratio is checked while the entry is read and at its end | `TestReadChecksTheRatioWhileReading` / `TestReadDoesNotTrustTheHeaders` / `TestImportRefusesWhatTheLimitsRefuse` |
| R388 | a file above the limit of its type is refused | `TestEntryLimits` |
| R389 | an entry is read no further than its limit | `TestReadStopsAtTheSizeLimit` |
| R390 | the checksum of an entry is checked | `TestReadChecksTheCRC` |
| R391 | a .. component is refused | `TestEntryNames` / `TestImportRefusesWhatTheLimitsRefuse` |
| R392 | an absolute path is refused | `TestEntryNames` |
| R393 | a backslash is refused | `TestEntryNames` |
| R394 | a name that is not UTF-8 is refused | `TestEntryNames` |
| R395 | control characters in a name are refused | `TestEntryNames` |
| R396 | a path that is a duplicate after normalizing is refused | `TestEntriesAreClassified` |
| R397 | links and device files are refused | `TestEntriesAreClassified` / `TestImportRefusesWhatTheLimitsRefuse` |
| R398 | an archive inside the archive is refused | `TestEntriesAreClassified` |
| R399 | only the listed types are taken | `TestEntriesAreClassified` |
| R400 | a text entry must be valid UTF-8 | `TestImportRefusesWhatTheLimitsRefuse` |
| R401 | a job under a live lease is not taken by another worker | `TestAnImportEntryIsVisibleAsItFinishesAndSurvivesARestart` |
| R402 | a job whose worker kept dying is failed when its attempts are used | `TestAJobThatKeepsFailingToRunEndsFailed` |
| R403 | a job whose archive is gone fails cleanly | `TestAnImportWhoseArchiveIsGoneFailsCleanly` |
| R404 | an entry is recorded with its outcome as it finishes | `TestImportExpandsAnArchiveThroughTheNormalUploadPath` / `TestAnImportEntryIsVisibleAsItFinishesAndSurvivesARestart` |
| R405 | only the requester and an administrator see an import | `TestImportExpandsAnArchiveThroughTheNormalUploadPath` |
| R406 | the archive is deleted when the job is done | `TestAnImportEntryIsVisibleAsItFinishesAndSurvivesARestart` |
| R407 | the job record of an erased importer is anonymized | `TestErasingTheImporterErasesTheJobRecord` |
| R408 | the archives of an erased importer's jobs are deleted from the store | `TestErasingTheImporterErasesTheJobRecord` |
| R409 | erasing a document clears the name of its file in the import record | `TestErasingADocumentClearsItsEntry` |
| R410 | an import and its finish are audited | `TestImportExpandsAnArchiveThroughTheNormalUploadPath` / `TestImportRefusesAWholePackage` |
| R411 | the import tables have forced row-level security | `TestImportExpandsAnArchiveThroughTheNormalUploadPath` |
| R412 | the text of a report is at most 2000 characters | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R413 | the place of a report is at most 1000 characters | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R414 | a report needs words | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R415 | a member reports only on a document they can read | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R416 | the reporter sees their own reports | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R417 | the owner and the manager see a report only when they can read the document | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R418 | the managers of a base see the reports on its documents | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R419 | an administrator does not see the reports on another member's personal base | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R420 | an administrator sees the reports | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R421 | only the owner, a manager or an administrator resolves a report | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R422 | a resolved report is not resolved again | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R423 | assignedToMe keeps the documents the caller owns | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R424 | the status filter | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R425 | the base filter | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R426 | the audit of a report never carries its words | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R427 | a report and its resolution are audited | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R428 | subject erasure empties the reports the subject wrote | `TestErasingTheReporterEmptiesTheirReports` |
| R429 | subject erasure empties what the subject wrote resolving | `TestErasingTheResolverEmptiesWhatTheyWrote` |
| R430 | document erasure deletes the reports against the document | `TestErasingADocumentDeletesTheReportsAgainstIt` |
| R431 | the report table has forced row-level security | `TestReportsAreSeenByTheRolesThatMaySeeThem` |
| R432 | the outline names another member's personal base only with the member named | `TestOutlineHasTheVisibilityOfRead` |
| R433 | the outline of another member's personal base is audited | `TestOutlineHasTheVisibilityOfRead` |
| R434 | an id that is not an id is a 404 | `TestOutlineHasTheVisibilityOfRead` |
| R435 | adjacent chunks of one place are one outline entry | `TestOutlineListsPlacesWithoutText` |
| R436 | reviewOverdue keeps current versions only (not withdrawn ones) | `TestReviewOverdueAndOwnerMeFilterBothLists` |
| R437 | reviewOverdue leaves out a version that a newer one replaced | `TestReviewOverdueAndOwnerMeFilterBothLists` |
| R438 | owner=me keeps the documents the caller owns | `TestReviewOverdueAndOwnerMeFilterBothLists` |
| R439 | any other owner is a 422 | `TestReviewOverdueAndOwnerMeFilterBothLists` |
| R440 | a download is an attachment | `TestDownloadHeadersOnEveryOriginal` / `TestOriginalDownloadHeaders` |
| R441 | a download is not sniffed | `TestDownloadHeadersOnEveryOriginal` / `TestOriginalDownloadHeaders` |
| R442 | a download is sandboxed | `TestDownloadHeadersOnEveryOriginal` / `TestOriginalDownloadHeaders` |
| R443 | a download is not cached | `TestDownloadHeadersOnEveryOriginal` |
| R444 | a direct create into the personal base without a source uses the default | `TestAPersonalCreateWithoutASourceUsesThePersonalBaseDefault` |
| R445 | the default is the first user source by name | `TestAPersonalCreateWithoutASourceUsesThePersonalBaseDefault` |
| R446 | an existing personal base keeps its source | `TestAPersonalCreateWithoutASourceUsesThePersonalBaseDefault` |
| R447 | an enterprise base is managed and written by administrators only | `TestMemberRouteListsBasesWithWhatTheCallerMayDo` |
| R448 | managers by a role the caller holds | `TestMemberRouteListsBasesWithWhatTheCallerMayDo` |
| R449 | managers by subject | `TestMemberRouteListsBasesWithWhatTheCallerMayDo` |
| R450 | a personal base is not managed | `TestMemberRouteListsBasesWithWhatTheCallerMayDo` |
| R451 | an archived base is not written | `TestMemberRouteListsBasesWithWhatTheCallerMayDo` |
| R452 | the owner writes their personal base | `TestMemberRouteListsBasesWithWhatTheCallerMayDo` |
| R453 | the list holds only the bases the caller can see | `TestMemberRouteListsBasesWithWhatTheCallerMayDo` |
| R454 | the member list filters by base | `TestMemberDocumentListFiltersAreSQLPredicates` |
| R455 | the member list filters by status | `TestMemberDocumentListFiltersAreSQLPredicates` |
| R456 | the member list filters by document type | `TestMemberDocumentListFiltersAreSQLPredicates` |
| R457 | an unknown status is a 422 | `TestMemberDocumentListFiltersAreSQLPredicates` |
| R458 | a document type that is not a name is a 422 | `TestMemberDocumentListFiltersAreSQLPredicates` |
| R459 | a base that is not a name is a 422 | `TestMemberDocumentListFiltersAreSQLPredicates` |
| R460 | the end record's entry count is bounded before the directory is parsed | `TestTheDirectoryIsBoundedBeforeItIsParsed` |
| R461 | the directory's size is bounded before it is parsed | `TestTheDirectoryIsBoundedBeforeItIsParsed` |
| R462 | the directory has to lie inside the file | `TestTheDirectoryIsBoundedBeforeItIsParsed` |
| R463 | the ZIP64 record is read | `TestTheDirectoryIsBoundedBeforeItIsParsed` |
| R464 | entries whose data overlap are refused | `TestOverlappingEntriesAreRefused` / `TestEntriesThatOverlapRefuseThePackage` |
| R465 | entries whose data run past the data of the file are refused | `TestOverlappingEntriesAreRefused` |
| R466 | every byte the reader emits is counted, a failed read's too | `TestEveryByteTheReaderEmitsIsCounted` / `TestTheTotalCountsWhatFailedReadsEmitted` |
| R467 | a C1 control in a name is refused | `TestStricterNames` |
| R468 | a format or bidi character in a name is refused | `TestStricterNames` |
| R469 | a line or paragraph separator in a name is refused | `TestStricterNames` |
| R470 | a name is normalized to NFC | `TestStricterNames` |
| R471 | an empty segment is refused | `TestEntryNames` |
| R472 | a . segment is refused | `TestEntryNames` |
| R473 | names that differ in case only are one name | `TestStricterNames` |
| R474 | dedupe goes only against a canonical of the same sensitivity | `TestDedupeOnlyAgainstWhatTheUploaderMayReadAndIsAsVisible` |
| R475 | dedupe goes only against a canonical with the same ACL subjects | `TestDedupeOnlyAgainstWhatTheUploaderMayReadAndIsAsVisible` |
| R476 | dedupe goes only against a canonical with the same ACL roles | `TestDedupeOnlyAgainstWhatTheUploaderMayReadAndIsAsVisible` |
| R477 | a version that is in force never becomes a duplicate | `TestAVersionInForceNeverBecomesADuplicate` |
| R478 | a text version that waits for its own file comes into force with it | `TestImportExpandsAnArchiveThroughTheNormalUploadPath` |
| R479 | the alias list shows the reader only the names they may read | `TestAliasNamesAreFilteredByTheReadersVisibility` |
| R480 | the reader's ceiling is known to the statement | `TestAliasNamesAreFilteredByTheReadersVisibility` |
| R481 | a withdrawn document orphans its aliases | `TestAnAliasWhoseDocumentWentIsOrphanedWithAReason` |
| R482 | a document replaced by other content orphans its aliases | `TestAnAliasWhoseDocumentWentIsOrphanedWithAReason` |
| R483 | a document replaced by the same content keeps its aliases | `TestAnAliasWhoseDocumentWentIsOrphanedWithAReason` |
| R484 | an orphaned alias shows as status orphaned | `TestAnAliasWhoseDocumentWentIsOrphanedWithAReason` |
| R485 | at most three imports per requester | `TestImportsHaveTheirOwnGateAndLimits` |
| R486 | at most ten imports per tenant | `TestImportsHaveTheirOwnGateAndLimits` |
| R487 | the archives waiting for a tenant are capped | `TestQueuedArchivesCountAgainstTheTenantsStagingCap` |
| R488 | an import upload has a gate and a budget of its own | `TestAnImportNeverTakesTheRoomOfAnOriginal` |
| R489 | the PDP is asked about an import | `TestImportAsksThePDPAboutTheBaseAndWhatTheEntriesWillBe` |
| R490 | an administrator reads another member's personal import only by naming the member | `TestAnAdminReadsAMembersImportOnlyByNamingThemAndAnotherTenantNotAtAll` |
| R491 | that read is audited | `TestAnAdminReadsAMembersImportOnlyByNamingThemAndAnotherTenantNotAtAll` |
| R492 | a page of an import starts at its cursor | `TestHugeNamesAreCleanedStoredShortAndPaged` |
| R493 | a stored name is cut to 1 KiB | `TestHugeNamesAreCleanedStoredShortAndPaged` |
| R494 | a stored name has no bidi or format characters | `TestHugeNamesAreCleanedStoredShortAndPaged` |
| R495 | an upload that never ended fails | `TestAnArchiveWithoutALiveRowIsSweptAndSoIsAFailedDelete` |
| R496 | the sweeper finishes the delete of a job that is over | `TestAnArchiveWithoutALiveRowIsSweptAndSoIsAFailedDelete` |
| R497 | the sweeper deletes an object no row names | `TestAnArchiveWithoutALiveRowIsSweptAndSoIsAFailedDelete` |
| R498 | the key is cleared only once the object is deleted | `TestAnArchiveWithoutALiveRowIsSweptAndSoIsAFailedDelete` |
| R499 | tenants are served in turn | `TestTheWorkerServesTenantsInTurn` |
| R500 | the worker's memory is under a budget | `TestTheWorkerHoldsItsArchiveAndEntriesUnderABudget` |
| R501 | a job has a wall time | `TestAJobOverItsWallTimeFailsCleanly` |
| R502 | a worker that lost its lease writes nothing more | `TestAWorkerThatLostItsLeaseWritesNothingMore` |
| R503 | an entry that fails keeps its version's id | `TestAFailedEntryKeepsItsDocumentSoErasureCoversItsPath` |
| R504 | a shutdown gives the job back | `TestAShutdownGivesTheJobBackWithoutSpendingAnAttempt` |
| R505 | giving a job back spends no attempt | `TestAShutdownGivesTheJobBackWithoutSpendingAnAttempt` / `TestTheWorkerHoldsItsArchiveAndEntriesUnderABudget` |
| R506 | an owner resolves the reports on their personal base | `TestAnOwnerResolvesReportsOnTheirPersonalBase` |
| R507 | a reporter writes at most 20 reports an hour | `TestReportsAreRateLimitedPerReporter` |
| R508 | an import over its limit is a 429 | `TestImportsHaveTheirOwnGateAndLimits` |
| R509 | an archive is read into one buffer of its size | `TestAnArchiveIsReadIntoOneBufferOfItsSize` |
| R510 | a version may wait for its original on a service that converts nothing | `TestASingleMarkdownUploadDedupesLikeAnImportEntry` |
| R511 | a PDF or Office file for a version on a service that converts nothing is refused (503) | `TestASingleMarkdownUploadDedupesLikeAnImportEntry` |
| R512 | a text file that is not the supplied text is a 422 `TEXT_MISMATCH` | `TestTheOriginalMustBeTheSuppliedText` / `TestAPendingVersionIsNotGivenAnOriginalThatIsNeverConverted` |
| R513 | the text file has to equal the supplied text byte for byte | `TestTheOriginalMustBeTheSuppliedText` |
| R514 | the walk takes no more entries than are allowed | `TestTheDirectoryIsBoundedBeforeItIsParsed` |
| R515 | the directory is no larger than the bound | `TestTheDirectoryIsBoundedBeforeItIsParsed` |
| R516 | a base offset is taken only when no header is where the end record says | `TestALyingEndRecordCostsNothing` |
| R517 | the directory ends exactly where the end record begins | `TestALyingEndRecordCostsNothing` |
| R518 | the walk has to end at the end of the directory | `TestALyingEndRecordCostsNothing` |
| R519 | the ZIP64 choice is archive/zip's | `TestAnArchiveWithDataInFrontOfItStillOpens` |
| R520 | an entry is found from the base offset | `TestAnArchiveWithDataInFrontOfItStillOpens` |
| R521 | a drive letter is refused | `TestDriveLettersLongPathsAndSurrogatesAreRefused` / `TestImportEntryURIsMatchTheWorkspaceVectors` |
| R522 | a worker that lost its lease writes no original | `TestALapsedLeaseNeitherWritesNorRevokesAFinishedEntry` |
| R523 | a worker that lost its lease withdraws nothing | `TestALapsedLeaseNeitherWritesNorRevokesAFinishedEntry` |
| R524 | the sweeper spares an object younger than an hour | `TestTheSweeperSparesAYoungObjectAndOneWhoseRowAppearedAfterTheListing` |
| R525 | the sweeper looks for a row once more before it deletes | `TestTheSweeperSparesAYoungObjectAndOneWhoseRowAppearedAfterTheListing` |
| R526 | a job holds twice its archive | `TestAJobHoldsTwiceItsArchive` |
| R527 | a job that can never fit the budget fails clearly | `TestAJobThatCanNeverFitTheBudgetFailsClearly` |
| R528 | the import limits are answered before the body is read | `TestImportLimitsAreAnsweredBeforeTheBodyIsRead` |
| R529 | an import request needs a length | `TestAnImportRequestWithoutALengthIs411` |
| R530 | one tenant holds at most half of the import gate | `TestATenantHoldsAtMostHalfTheImportGate` |
| R531 | a job may run 2 hours and 5 minutes an entry | `TestAJobMayRunTwoHoursAndFiveMinutesAnEntry` |
| R532 | a version that holds an original never becomes an alias itself | `TestADocumentWithAnOriginalNeverBecomesAnAliasItself` |
| R533 | a statement not bound to a reader shows no alias names | `TestTheAliasListSurvivesBindingAndIsClosedWithout` |
| R534 | the answer of an original is bound to its reader | `TestTheAliasListSurvivesBindingAndIsClosedWithout` |
| R535 | the administrator's document read is bound to the administrator | `TestTheAliasListSurvivesBindingAndIsClosedWithout` |
| R536 | the archive limit is 128 MiB, which the default gate and worker budget can take | `TestAnArchiveOf128MiBIsAcceptedAndOneByteMoreIs413` / `TestTheLargestArchiveFitsTheDefaultWorkerBudget` |
| R537 | a job's wall time is capped at 6 hours | `TestAJobMayRunTwoHoursAndHalfAMinuteAnEntryUpToSixHours` |
| R538 | a job may run half a minute an entry | `TestAJobMayRunTwoHoursAndHalfAMinuteAnEntryUpToSixHours` |
| R539 | the whole request, a form's overhead included, is held to the archive limit | `TestAMultipartRequestIsHeldToTheLimitAsAWhole` |
| R540 | a worker that lost its lease makes no version | `TestALapsedLeaseMakesNoVersionAndNoEntryDocument` |
| R541 | the pod is 1.5Gi | `TestTheServiceIsSizedForImports` |
| R542 | the Go runtime is held to 1300MiB | `TestTheServiceIsSizedForImports` |
| R543 | the import budgets are written out | `TestTheServiceIsSizedForImports` |
| R544 | an erasure is requested and approved by cmi-eraser alone, not by an administrator | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R545 | the Idempotency-Key is required (API and store both check it) | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R546 | a subject is one erasure: the unique index | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` / `TestH6ConcurrentIdenticalRequestsMakeOneErasure` |
| R547 | the same key with another request is a conflict | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R548 | the same key is the same erasure | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R549 | an eraser cannot erase themselves (409) | `TestH6AnEraserCannotEraseThemselves` |
| R550 | the approver is another eraser than the requester | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R551 | the targets are selected and the barrier is set at the approval | `TestCMIEndToEnd` / `TestH6ASubjectUnderErasureTakesNoWritesAndLateMemoriesAreErased` |
| R552 | an erasure id that is not a UUID is a 404 (read) | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R553 | an erasure id that is not a UUID is a 404 (approve) | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R554 | an unapproved erasure blocks no write | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R555 | the refusal of writes ends with the verified erasure | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R556 | a subject under erasure takes no memory write | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` / `TestH6ASubjectUnderErasureTakesNoWritesAndLateMemoriesAreErased` |
| R557 | the purge selects the subject's memories again | `TestH6ASubjectUnderErasureTakesNoWritesAndLateMemoriesAreErased` |
| R558 | only HOST's service identity may call the HOST route | `TestH6TheHostRouteRedactsPackagesAndErasesRunMemories` |
| R559 | packageIds are capped at 1000 | `TestH6TheHostRouteRedactsPackagesAndErasesRunMemories` |
| R560 | runRefs are capped at 1000 | `TestH6TheHostRouteRedactsPackagesAndErasesRunMemories` |
| R561 | a run ref must be run:<id> | `TestH6TheHostRouteRedactsPackagesAndErasesRunMemories` |
| R562 | a package id must be a UUID | `TestH6TheHostRouteRedactsPackagesAndErasesRunMemories` |
| R563 | the HOST route clears the question | `TestH6TheHostRouteRedactsPackagesAndErasesRunMemories` |
| R564 | the HOST route replaces the digest | `TestH6TheHostRouteRedactsPackagesAndErasesRunMemories` |
| R565 | the memories of a run ref are purged in the request, not only revoked | `TestH6TheHostRouteRedactsPackagesAndErasesRunMemories` |
| R566 | D57: the packages of an erased subject get a new digest | `TestH6AfterASubjectErasureNoTableNamesTheSubject` |
| R567 | D20: the packages that cited an erased item get a new digest | `TestErasureFindsThePackagesThatReturnedNothing` / `TestReadAndFindPackagesAreVerifiedAndRedactedByErasure` |
| R568 | a member's delete purges the record | `TestH6AMembersDeleteOfAMemoryIsARealErasure` |
| R569 | a member deletes only a record of their own scope | `TestH6AMembersDeleteOfAMemoryIsARealErasure` |
| R570 | the idempotency keys of the subject are purged | `TestH6TheErasureCleansIdempotencyKeysAndTheAuditSubject` |
| R571 | the audit subject becomes the marker | `TestH6TheErasureCleansIdempotencyKeysAndTheAuditSubject` |
| R572 | the audit detail does not name the subject | `TestH6TheErasureCleansIdempotencyKeysAndTheAuditSubject` |
| R573 | HOST (writer) verifies a member's package | `TestH6VerifyWorksForHostAndKeepsItsVisibility` |
| R574 | another member still cannot verify the package | `TestH6VerifyWorksForHostAndKeepsItsVisibility` |
| R575 | the scope of the subject's records becomes the marker | `TestH6ASubjectUnderErasureTakesNoWritesAndLateMemoriesAreErased` / `TestH6AfterASubjectErasureNoTableNamesTheSubject` |
| R576 | the writer of the subject's records becomes the marker | `TestH6AfterASubjectErasureNoTableNamesTheSubject` |
| R577 | the recorder named in provenance becomes the marker | `TestH6AfterASubjectErasureNoTableNamesTheSubject` |
| R578 | who revoked becomes the marker | `TestH6AfterASubjectErasureNoTableNamesTheSubject` |
| R579 | a memory ACL names the marker in place of the subject | `TestH6AfterASubjectErasureNoTableNamesTheSubject` |
| R580 | a unit forgets its member | `TestH6AfterASubjectErasureNoTableNamesTheSubject` |
| R581 | a unit forgets who updated it | `TestH6AfterASubjectErasureNoTableNamesTheSubject` |
| R582 | a source forgets who created it | `TestH6AfterASubjectErasureNoTableNamesTheSubject` |
| R583 | the subject is not kept in the clear once verified | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R584 | the selector kept with the erasure does not name the subject | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R585 | the reason is kept as a digest only | `TestH6ErasureIsIdempotentAndNeedsASecondEraser` |
| R586 | a create into the personal base of a subject under erasure is refused | `TestH6PersonalWritesAreBarredWhileTheErasureRunsWithAStableCode` |
| R587 | an original into such a base is refused | `TestH6PersonalWritesAreBarredWhileTheErasureRunsWithAStableCode` |
| R588 | an import into such a base is refused | `TestH6PersonalWritesAreBarredWhileTheErasureRunsWithAStableCode` |
| R589 | the refusal has the stable code SUBJECT_ERASING and is a 409 | `TestH6PersonalWritesAreBarredWhileTheErasureRunsWithAStableCode` |
| R590 | a subject erasure does not verify while a personal base still names the subject | `TestH6AnErasureDoesNotVerifyOverPersonalContentThatCameLate` |
| R591 | a failed erasure bars nothing but the purge looks again | `TestH6AnErasureDoesNotVerifyOverPersonalContentThatCameLate` |
| R592 | a failed erasure, its attempts used up, no longer holds the subject's name | `TestH6AFailedErasureIsReplacedByANewRequestAndRetriesWaitTheirBackoff` |
| R593 | a failed erasure does not hold the subject (the unique index) | `TestH6AFailedErasureIsReplacedByANewRequestAndRetriesWaitTheirBackoff` |
| R594 | a failed erasure waits its backoff | `TestH6AFailedErasureIsReplacedByANewRequestAndRetriesWaitTheirBackoff` |
| R595 | a new erasure of the subject takes over what a failed one left | `TestH6AFailedErasureIsReplacedByANewRequestAndRetriesWaitTheirBackoff` |
| R596 | HOST's redaction clears what a find sought | `TestH6RedactionClearsWhatAFindSought` |
| R597 | a subject's erasure clears what a find sought | `TestH6RedactionClearsWhatAFindSought` |
| R598 | run:<id> covers the refs under run:<id>/ | `TestH6HostRunRefsCoverTheFactsUnderTheRunAndNotAnotherRun` |
| R599 | run:<id> is an exact prefix: run:12 is not run:123 | `TestH6HostRunRefsCoverTheFactsUnderTheRunAndNotAnotherRun` |
| R600 | a subject erasure takes the subject out of the requester of their own deletes | `TestH6ASubjectErasureAlsoRemovesTheirOwnDeletesFromTheKeptRecords` |
| R601 | ... and out of the approver | `TestH6ASubjectErasureAlsoRemovesTheirOwnDeletesFromTheKeptRecords` |
| R602 | the erasure reason is not sent to the PDP | `TestH6TheErasureReasonDoesNotReachThePDPOrItsAudit` |
| R603 | a subject erasure removes the subject's own free text from their audit rows | `TestH6ASubjectErasureScrubsTheFreeTextOfTheirAuditRows` |
| R604 | migration: a legacy subject erasure is given its HMAC | `TestH6MigrationScrubsAndBackfillsLegacyErasures` |
| R605 | migration: of two legacy erasures of a subject only one holds the HMAC | `TestH6MigrationScrubsAndBackfillsLegacyErasures` |
| R606 | migration: the audit keeps no reason of an erasure request | `TestH6MigrationScrubsAndBackfillsLegacyErasures` |
| R607 | migration: the audit keeps no reason of a member's delete | `TestH6MigrationScrubsAndBackfillsLegacyErasures` |
| R608 | a redacted package loses the excerpts of every item, not only of a find's | `TestH6ARedactedPackageHoldsNoExcerptOfAnyKind` |
| R609 | HOST's redaction replaces the package's requested_by with the marker | `TestH6ARedactedPackageIsNoLongerTiedToTheMember` |
| R610 | ... and the scopes in it that name the requester | `TestH6ARedactedPackageIsNoLongerTiedToTheMember` |
| R611 | ... and the requestedBy of the stored document | `TestH6ARedactedPackageIsNoLongerTiedToTheMember` |
| R612 | a subject erasure scrubs only the records they asked for and approved themselves | `TestH6ErasingAnEraserKeepsTheFourEyesRecordsOfOthers` |
| R613 | the subject does not approve their own erasure | `TestH6TheSubjectCannotApproveTheirOwnErasure` |
| R614 | a scope that names the subject HOST sent is replaced | `TestH6HostRedactionWithASubjectUntiesBothKindsOfPackageAndEchoesTheTenant` |
| R615 | a package HOST asked for itself is tied to the marker when a subject is sent | `TestH6HostRedactionWithASubjectUntiesBothKindsOfPackageAndEchoesTheTenant` |
| R616 | a package the subject asked for is tied to the marker | `TestH6HostRedactionWithASubjectUntiesBothKindsOfPackageAndEchoesTheTenant` |
| R617 | another member's package keeps its requester when a subject is sent | `TestH6HostRedactionWithASubjectUntiesBothKindsOfPackageAndEchoesTheTenant` |
| R618 | the response says which tenant answered | `TestH6HostRedactionWithASubjectUntiesBothKindsOfPackageAndEchoesTheTenant` |
| R619 | the subject of a HOST request is at most 512 characters | `TestH6HostRedactionWithASubjectUntiesBothKindsOfPackageAndEchoesTheTenant` |
| R620 | migration: a legacy erasure that failed for good has its HMAC | `TestH6MigrationScrubsAndBackfillsLegacyErasures` |
| R621 | migration: and keeps no subject in the clear | `TestH6MigrationScrubsAndBackfillsLegacyErasures` |
| R622 | migration: the denials by the policy point keep no erasure reason | `TestH6MigrationScrubsAndBackfillsLegacyErasures` |
| R623 | a retrying erasure is pending: failed only at the last attempt | `TestH6AnErasureDoesNotVerifyOverPersonalContentThatCameLate` / `TestH6AFailedErasureIsTerminalAndANewRequestTakesOver` |
| R624 | the last attempt is the max-th, no sixth runs | `TestH6AFailedErasureIsTerminalAndANewRequestTakesOver` |
| R625 | a retry waits its backoff | `TestH6AFailedErasureIsTerminalAndANewRequestTakesOver` |
| R626 | one erasure that errors does not stop the ones behind it | `TestH6AnErasureThatErrorsDoesNotHaltTheWorker` |
| R627 | one tenant that errors does not stop the tenants after it | `TestH6AnErasureThatErrorsDoesNotHaltTheWorker` |
| R628 | a subject is not empty | `TestH6ReservedSubjectsAreRefused` |
| R629 | a subject is not (none) | `TestH6ReservedSubjectsAreRefused` |
| R630 | a subject is not an erased- marker | `TestH6ReservedSubjectsAreRefused` |
| R631 | a subject is not a deleted- marker | `TestH6ReservedSubjectsAreRefused` |
| R632 | a subject has no control characters | `TestH6ReservedSubjectsAreRefused` |
| R633 | a subject is at most 512 characters | `TestH6ReservedSubjectsAreRefused` |
| R634 | an erasure request checks its subject | `TestH6ReservedSubjectsAreRefused` |
| R635 | the HOST route checks its subject | `TestH6ReservedSubjectsAreRefused` |
| R636 | an eraser-only token opens no route of the router but its own | `TestH6EraserAndHostOnlyTokensOpenNoRouteButTheirOwn` |
| R637 | an erasure under a live lease is not taken: one worker at a time | `TestH6AnExpiredLeaseIsReclaimedAndALiveOneIsNot` / `TestH6TwoConcurrentPurgesOfOneErasureAreOneAttempt` |
| R638 | an attempt that is stopped (a restart, a cancelled context) is not counted | `TestH6AnInterruptedAttemptIsNotCounted` |
| R639 | the re-check at the end of the last attempt resets the erasure | `TestH6TheStrayRecheckOfTheLastAttemptIsNotAnAttempt` |
| R640 | ... and does not count as an attempt | `TestH6TheStrayRecheckOfTheLastAttemptIsNotAnAttempt` |
| R641 | a non-final erasure with no attempt left is finished as failed | `TestH6ANonTerminalErasureWithNoAttemptsLeftIsFinishedAsFailed` |
| R642 | the progress of a worker that lost its lease is not written | `TestH6AWorkerThatLostItsLeaseWritesNothing` |
| R643 | the outcome (or release) of a worker that lost its lease is not written | `TestH6AStoppedWorkerThatLostItsLeaseReleasesNothing` |
| R644 | a subject is not [erased] | `TestValidSubjectSharedVectors` |
| R645 | a subject's markers are refused in any case | `TestValidSubjectSharedVectors` |
| R646 | a subject is valid UTF-8 | `TestValidSubjectSharedVectors` |
| R647 | a subject is at most 512 runes, not bytes | `TestValidSubjectSharedVectors` |
| R648 | a subject has no C1 control rune | `TestValidSubjectSharedVectors` |
| R649 | the audit resource that is the subject is replaced | `TestH6AuditRowsOfHostsReadsAreRewrittenWholeAndExactly` |
| R650 | an exact string of the audit detail that is the subject is replaced | `TestH6AuditRowsOfHostsReadsAreRewrittenWholeAndExactly` |
| R651 | ... exactly: a longer string that holds the subject is not the subject | `TestH6AuditRowsOfHostsReadsAreRewrittenWholeAndExactly` |
| R652 | the audit rows of the requests an eraser made keep their name | `TestH6ErasingAnEraserKeepsTheFourEyesRecordsOfOthers` |
| R653 | a table the service role cannot read fails the verification, named | `TestH6VerifyEnumeratesEveryTableAndNamesTheOneItCannotRead` |
| R654 | a text column is checked | `TestH6VerifyFindsTheSubjectInTextArrayAndJSONColumns` |
| R655 | a text array is checked | `TestH6VerifyFindsTheSubjectInTextArrayAndJSONColumns` |
| R656 | a JSON column is checked, at any depth | `TestH6VerifyFindsTheSubjectInTextArrayAndJSONColumns` |
| R657 | a JSON value is the subject only when it is equal to it | `TestH6VerifyEnumeratesEveryTableAndNamesTheOneItCannotRead` |
| R658 | what came late is looked for before the whole is verified, and is no attempt | `TestH6TheStrayRecheckOfTheLastAttemptIsNotAnAttempt` |
| R659 | a memory text goes through the same per-text handling as a chunk: a failing batch is retried text by text and the pass goes on | `TestARefusedMemoryTextDoesNotStopChunkVectors` |
| R660 | a refused memory text is recorded on its record (error, model, attempts) and the chunks of the pass are still projected | `TestARefusedMemoryTextDoesNotStopChunkVectors` |
| R661 | a transient memory failure counts an attempt and sets the retry time | `TestATransientMemoryFailureCarriesItsAttemptsAndRetryTime` |
| R662 | the backfill waits out a memory record's retry time | `TestATransientMemoryFailureCarriesItsAttemptsAndRetryTime` |
| R663 | the backfill skips a memory record refused for this model | `TestAMemoryTextThatCanNeverFitIsSkippedUntilTheModelChanges` |
| R664 | clearing the embedding errors clears memory records too | `TestAMemoryTextThatCanNeverFitIsSkippedUntilTheModelChanges` |
| R665 | a memory text is cut at MaxIndexTextBytes before it is embedded, in the projection and in the backfill | `TestALongMemoryTextIsCutBeforeItIsEmbedded` |
| R666 | every embedding call is split into requests of at most 64 texts (projection and backfill) | `TestEmbeddingRequestsAreSplitIntoBatchesOfAtMost64` |
| R667 | the write path (embed at write) splits with embedding.EmbedAll | `TestADocumentOfManyChunksIsEmbeddedAtWriteInBatchesOfAtMost64` |
| R668 | the backfill still embeds the chunks when a memory text is refused | `TestTheBackfillStillEmbedsChunksWhenAMemoryTextIsRefused` |
| R669 | a memory text is cut to the token budget before it is embedded (D86: `embedding.maxMemoryTokens`; D83 said runes) | `TestALongChineseMemoryTextIsCutToTheRuneBudgetAndNotRefused` |
| R670 | a batch that fails for its content is retried text by text; a transient batch error is not | `TestAnOutageIsNotAmplifiedIntoOneRequestPerText` |
| R671 | nothing succeeded and a failure is permanent: the probe text is embedded once, and a failing probe means the endpoint fails and nothing is recorded | `TestAnEndpointThatAnswers400ToEverythingRecordsNothing` |
| R672 | a bad text alone with a healthy endpoint is still recorded permanently (the probe passes) | `TestASingleBadTextWithAHealthyEndpointIsStillRecordedPermanently` |
| R673 | the fallback to single texts is per batch only | `TestTheFallbackToSingleTextsIsPerBatchOnly` |
| R674 | the write path cuts the memory text to the budget | `TestAMemoryTextIsCutAtWriteToo` |
| R675 | a CJK, kana or Hangul rune is one estimated token | `TestEstimateTokensCountsCJKByRuneAndOtherTextByFourBytes`, `TestALongChineseMemoryTextIsCutToTheRuneBudgetAndNotRefused` |
| R676 | other text is one estimated token per four bytes; an English text of 6000 characters goes whole | `TestCutToTokensCutsAtARuneBoundaryAndOnlyWhenOver`, `TestAnEnglishMemoryTextOfSixThousandCharactersIsSentWhole` |
| R677 | the budget is range-checked and has one default | `TestMaxMemoryTokensDefaultsAndIsRangeChecked` |
| R678 | a permanent failure is not written over a record that has its vector of this model | `TestAFailureIsNotRecordedOnARecordThatGotItsVectorMeanwhile/permanent` |
| R679 | a transient failure is not written over a record that has its vector of this model | `TestAFailureIsNotRecordedOnARecordThatGotItsVectorMeanwhile/transient` |
| R680 | the audit of clearing the embedding errors names chunks and memories separately | `TestAMemoryTextThatCanNeverFitIsSkippedUntilTheModelChanges` |
| R681 | one text of a transiently failing batch is sent alone; if it works the rest of the batch goes text by text | `TestOneTextThatAlwaysGets500DoesNotStallTheOthers (11 and 130 texts)` |
| R682 | the rest of the batch is tried text by text after that text worked; the bad text carries its attempts and retry time | `TestOneTextThatAlwaysGets500DoesNotStallTheOthers` |
| R683 | an outage costs at most two requests per batch | `TestAnOutageIsNotAmplifiedIntoOneRequestPerText` |
| R684 | the probe is made at the first text that fails alone while nothing has succeeded: at most 3 requests per round against an all-400 endpoint | `TestAnAll400EndpointCostsAtMostFiveRequestsPerRound`, `TestAnEndpointThatAnswers400ToEverythingRecordsNothing` |
| R685 | an ASCII digit or punctuation mark is one estimated token (digits, UUIDs, JSON and code are cut so that the server does not refuse them) | `TestDigitsIdsJSONAndCodeAreCutSoThatTheServerDoesNotRefuseThem`, `TestEstimateTokensCountsCJKByRuneAndOtherTextByFourBytes` |
| R686 | a 413 on a memory text is retried once (projection and backfill) | `TestA413OnAMemoryTextIsTriedOnceAtHalfTheBudget` |
| R687 | the retry is at half the budget | `TestA413OnAMemoryTextIsTriedOnceAtHalfTheBudget` |
| R688 | B: a batch that fails transiently, or returns the wrong count, is followed by the probe; a failing probe is an endpoint fault and nothing is recorded | `TestTheErrorMatrix (503 everywhere; outage: OK for one request, then 503)` |
| R689 | D: three single texts failing in a row are followed by the probe; a failing probe discards the failures of the batch and stops the pass | `TestTheErrorMatrix (400 everywhere; quota: OK for one request, then 400)` |
| R690 | D: a batch in which nothing succeeded is probed before its failures are recorded | `TestAnAll400EndpointWithTwoTextsRecordsNothing` |
| R691 | E: the failures of a batch are recorded only when it ends without an endpoint fault | `TestTheErrorMatrix (400 everywhere; quota)` |
| R692 | the backfill records only the texts embedEach settled | `TestTheErrorMatrix (503 everywhere; 400 everywhere; quota; outage)` |
| R693 | the projection writes and finishes only the settled events; the others go back with their claim | `TestTheErrorMatrix (503 everywhere; 400 everywhere; quota; outage)` |
| R694 | one text that always gets a 500, at the first, middle or last position of 11 and of 130: all the others get vectors, it carries attempts and a retry time | `TestTheErrorMatrix (one text always 500, ...)` |
| R695 | one text that always gets a 413, at any position: the others get vectors, it is permanent after the half-budget try | `TestTheErrorMatrix (one text always 413, ...)` |
| R696 | at the end of a round of single texts, when the last ones failed and nothing followed them, the probe comes before recording; a failing probe records nothing | `TestTheErrorMatrix (quota ends on the last 1 / 2 texts of a batch going text by text)` |
| R697 | a permanent refusal is recorded only when the same text is refused a second time; the half-budget try of a memory text is that second attempt | `TestTheErrorMatrix (15% random 400s and one bad text); TestTheErrorMatrix (one text always 413, ...)` |
| R698 | three transient single failures after a passing probe stop the batch: the rest is marked transient unsent, the pass stops | `TestTheErrorMatrix (probe OK, every member text 503)` |
| R699 | a 429 is an endpoint fault: no probe, nothing recorded, the pass stops | `TestTheErrorMatrix (429 on batches; 429 on everything)` |
| R700 | a Retry-After holds the projection and the backfill until it has passed | `TestARateLimitWithRetryAfterHoldsTheNextPass` |
| R701 | the Retry-After header (seconds or a date, at most an hour) is read into the status error | `TestRetryAfterIsReadFromSecondsOrADateAndCapped` |
| R702 | a refused probe is counted in `idp_cmi_embed_probe_failures_total{role}` | `TestAFailedProbeIsCounted` |
| R703 | the backfill leaves a row with a waiting projection event to the projection (memory by record, chunk by document and seq) | `TestTheBackfillLeavesRowsWithAWaitingProjectionEventToTheProjection` |
| R704 | a projection event that has waited longer than the grace is stuck: its row is the backfill's again | `TestTheBackfillLeavesRowsWithAWaitingProjectionEventToTheProjection` (second half) |
| R705 | a changed model identity makes the backfill re-embed every row under the new identity; none keeps the old one | `TestAChangedModelIdentityReEmbedsEveryRow` |
| R706 | after every error-matrix scenario each stored vector is the vector of its own text, and no row holds the probe text's vector (projection and backfill; memory, chunks, mixed) | `TestEveryRowHoldsTheVectorOfItsOwnText` |
| R707 | a text cut at half the budget after a 413 stores the vector of the cut, never of the whole text | `TestAHalfBudgetRetryStoresTheVectorOfTheCutText` |

**KB5（D81）：R365 到 R459**，2026-12-02 逐行在隔离的副本里删掉那一处控制、跑对应的测试、看到它失败（`tests/integration/kb5_*_test.go` 与 `internal/kbzip/kbzip_test.go`）；删除是把条件换成恒真或恒假、把语句换成什么也不做，换完要能编译。**两处原来的行被取消**：「已经完成的条目重启后不再做」与「擦除请求人时删他任务的条目」——前者由 `outcomeOf`（已有原件的版本直接得出结果）单独也保证幂等，后者由删任务行时的 `ON DELETE CASCADE` 兜底，各自删掉都不会让任何测试失败，所以不算控制。并发的相同上传那一行（库行的 `FOR UPDATE`）靠竞态失败，用 `-count=8` 跑。没有测试的控制：`dedupe` 里「规范版本没有被擦除」的条件（被擦除的版本同时是 revoked，已被状态条件挡住）、`findOrphan`（重启后找回崩溃前建好的版本，要在两个事务之间杀进程才造得出来）、导入失败的条目撤回它的半份版本。

### D81 补记：独立安全评审之后（2026-12-02，决策人委托维护方决定；`kb5` 的第二轮，迁移 0022 未推送、原地修改）

独立评审用探针量出、复现了三处必须修的缺陷和一批应修的缺陷；下面每一条都有先写、先看到失败的测试（`internal/kbzip/kbzip_test.go`、`internal/api/kb5_read_test.go`、`adapters/store/postgres/uri_vectors_test.go`、`tests/integration/kb5_review_test.go`），删除表续到 R543（每一行都在隔离的副本里跑过）。

**必须修**：
1. **经中央目录的内存耗尽**：`kbzip.Open` 在标准库解析目录之前自己读结束记录（以及 ZIP64 的定位记录与记录），**条目数 > 1000、目录大于 `MaxDirectoryBytes`＝1000×(46＋3×1024)＝3 166 000 字节（每条：固定 46 字节，名字、额外字段、注释各按 1024 字节算）、目录的偏移与大小落在文件之外**，都在分配任何东西之前拒收（测试量到拒收一个 6 万条的包分配不到 4 MiB）。压缩包读进**恰好大小**的缓冲（`S3.Get` 按 `Content-Length`，`readArchive` 按请求的长度；没有长度的请求体分段读再合成一个，按两倍预留），不再用会翻倍增长的 `io.ReadAll`。导入工作线程的内存有自己的**字节预算**（`ByteBudget`，缺省 512 MiB，`IDP_CMI_IMPORT_MEMORY_BYTES`）：包的大小加两份一个条目（2×50 MiB）；放不下就把任务放回队列、不花一次尝试。导入上传的预算也与原件的分开（`IDP_CMI_IMPORT_UPLOAD_BYTES`，缺省 512 MiB）。条目的原件用 `BytesBody` 直接存，不再多拷一份。**实测**（`TestMeasureImportPeakHeap`，`KB5_MEASURE=1`）：一个 250 MiB 的合法包（5 个 50 MiB 的 PDF），工作线程在包之外多占的堆峰值缺省 GOGC 下约 500 MiB，设了内存限额时约 400 MiB（测试里的对象存储把包的副本留在进程里，生产里没有这一份，已扣除）。**建议**：开了导入的进程 `GOMEMLIMIT` ＝ 服务自己的稳态堆 ＋ 640 MiB；在 1 GiB 的 pod 里设 `GOMEMLIMIT=900MiB`，并把 `IDP_CMI_IMPORT_UPLOAD_BYTES` 压到 268435456（一个包）。最坏情形（同时在收两个包、在做一个包、在收原件）是 512＋356＋256 MiB，所以 pod 的限额要在 1.5 GiB 以上，或者把这两个预算压低。
2. **`duplicateOf` 泄露读不到的文档**：去重**只**对着调用者读得到（完整的成员可见性谓词：ACL、敏感级别上限、排除的来源、库的范围）**并且敏感级别与 ACL 与这次上传完全相同**的规范版本；否则这次上传是一个普通版本——既不泄露，也不把谁的内容藏到读者看不到的文档后面。同时：**已经生效的版本从不变成 `duplicate`**（不再碰 `in_force_since` 的历史）；Markdown 与文本的导入条目改为等原件的版本（`CreateMemberDocumentPendingText`：带着自己的文本，不被检索，存进与文本相同的原件时才生效，或作为别名结束）。**后果**：单个 Markdown 与文本文件（先写文本再存原件）不再去重，导入里的会。
3. **别名列表泄露受限的名字**：`aliases` 只列读的人读得到的版本的名字（`bindView` 把读的人的主体、角色与上限放进事务的设置，`aliasesSQL` 用 `readerSees` 过滤；没有绑定的管理员语句看全部）。

**应修**：总量绕过——读出的每一个字节都计数（失败的读也算：`ReadN`、`Emitted`）；条目的数据区**互相重叠或落到数据区之外**的包整个拒收（`checkSpans`，按本地头偏移加压缩大小排序）；一个任务至多跑 30 分钟（`MaxWall`，从第一次认领起），超时干净地失败。状态里的名字清理（控制、格式、双向字符换成 `\uFFFD`）并截到 1 KiB，条目分页（`?after=`、`limit`，缺省 100、至多 1000，游标字段 `next`），`counts` 是整个任务的。导入上传有自己的闸门、预算与 5 分钟的传输时限（`ImportTransferTimeout`）。每个发起人至多 3 个、每个租户至多 10 个等待中或运行中的导入、租户的暂存字节至多 1 GiB（`IMPORT_LIMIT`，429）；工作线程按"最久没被服务的租户先，再最老的任务"认领。导入向 PDP 询问（库的来源、请求的敏感级别与业务对象，`knowledge.write`），条目的元数据只来自请求。管理员读别的成员个人库的导入要点名并记 `knowledge.read_other`（`via: import`），别的租户的管理员 404。**孤儿压缩包**：先写任务行（状态 `uploading`），再写对象，再转 `queued`；先删对象、删成功才清 `zip_key`；清扫器（`SweepImports`，工作线程每 10 分钟跑一次）把停在 `uploading` 超过 1 小时的上传判为失败，补删已结束任务的压缩包，删没有任何行指着的对象；主体擦除把没有结束的任务也置失败并删它的压缩包。**租约**：每个条目的写入在同一条语句里核对租约（`lease_owner`、`state`），丢了租约的工作线程什么也不再写；失败时只撤回**这一次尝试自己建的**版本；有两个工作线程、租约过期的测试。**别名的下落**：规范文档不在了（被撤回、过期、被擦除、转换失败，或被内容不同的新版本取代；被内容相同的新版本取代不算）时，别名版本的显示状态变成 `orphaned`，`duplicateOf.reason` 说明原因（`withdrawn`、`expired`、`erased`、`failed`、`replaced`），成员列表可以按 `status=orphaned` 过滤。

**一致性决定（决策人委托维护方决定，2026-12-02）**：单个 Markdown 与文本文件、文件夹上传、zip 导入要有同样的行为，所以直接创建 `POST /v1/knowledge/documents` 接受 `awaitsOriginal: true` 加上调用者给的 `text`（用于 `text/markdown`、`text/plain`）：版本以 pending 等着，带着这份文本（已建索引、不被检索，按导入条目的同一条路径：`PutOriginalOrDuplicate`），随后 `PUT …/original` 要么按同样的规则去重（读得到的规范版本、ACL 与敏感级别相同），要么带着这份文本生效。**原件的字节必须与 `text` 完全一致，否则 422，`error.code` 是 `TEXT_MISMATCH`，版本仍等着**；等 PDF 或 Office 原件的版本在没有配转换的服务上收到这类文件是 503。`awaitsOriginal` 不再要求服务配了转换（那只对 PDF 与 Office 文件有意义，在存原件时判）。配额按导入条目的同一种算法（pending 版本带着文本与原件算在内，成为别名时归还）。**取代的旧行为**：等 PDF 文本的版本收到 Markdown 或纯文本现在是 422 `TEXT_MISMATCH`（原来是 409），其他类型仍是 409。

**小问题**：负责人（库的所有者）可以处理自己个人库上的报错；条目名拒绝 C1 控制字符、格式与双向字符、行与段分隔符、空段与 `.` 段，规范化为 NFC，同一个包里规范化后相同或只差大小写的名字后到的被拒（与 Workspace 的 `tests/vectors/kb-uri-vectors.json` 逐条对过：后来 Workspace 把反斜杠挪到拒绝的一类、向量成了 44 条，对 44 条全部一致、没有例外）；优雅停机把任务放回队列、不花一次尝试；**任务带着请求时的权限运行，这是接受的**（CMI 没有实时的角色可问），开始运行时再核对一次库的写权限；失败的条目保留它的 `documentId`，擦除覆盖它的路径；每个报错人每小时至多 20 个报错（`RATE_LIMITED`，429）；补了缺的测试（总量与撒谎的头、目录大小先于解析、去重与 ACL 和敏感级别、别的租户的管理员读导入是 404）。**没有单独一行的控制**：去重里"规范版本读得到"的谓词（ACL 与敏感级别都相同、又在同一个库里，读得到就几乎是推论，剩下的只有 PDP 排除来源的情形，要 PDP 的配置才造得出来，它是纵深防御，与"敏感级别与 ACL 相同"各自独立）、状态里把还没结束的上传置失败（主体擦除按擦除者的行删任务与对象，不看状态）、`pg_advisory_xact_lock` 对限额检查的串行（要并发的请求才造得出来）、撤回"只撤本次尝试建的版本"（要重启后接手一个失败的条目才造得出来）、条目分页 `limit` 的 1000 上限。

### D81 补记二：第二次复核之后（2026-12-02，决策人委托维护方决定；`kb5` 的第三轮）

复核确认了上一轮的大部分，剩下一处必须修的和一批应修的；每一条先写测试、先看到失败（`internal/kbzip/kbzip_test.go`、`internal/api/kb5_read_test.go`、`adapters/store/postgres/uri_vectors_test.go`、`tests/integration/kb5_review_test.go`），删除表续到 R543。

**必须修：撒谎的结束记录。** 结束记录说条目数 1、目录大小 46，而后面有 580 万条记录时，标准库的 `zip.NewReader` 仍从目录开头一直解析到解析失败，分配了 1.5 GiB。**不再用 `zip.NewReader` 列条目**：`kbzip.listDirectory` 自己走目录——ZIP64 的选择与基准偏移照搬 `archive/zip`（包括它把目录大小与 `0xffff` 比较的触发条件，和"只有在结束记录指的地方找不到头时才采用大于零的基准偏移"，所以前面带着数据的自解压包照样能读），最多解析 1000 条、至多结束记录给的条数、至多它给的字节，目录必须正好在结束记录（或 ZIP64 结束记录）之前结束，走完之后位置必须等于目录的末尾；条目的本地头与数据区由 `locate` 逐条验证（重叠与落在目录之后的拒收），原始字节直接切片，不再 `OpenRaw`。每一处分配都以已验证的数量为界。**实测**：580 万条记录（267 MB）的包，撒谎的计数、零计数、ZIP64 变体、`0xffff` 触发，拒收只分配 2 到 3 KiB。

**应修：** (1) **过期的租约不再撤回已完成的导入**：`PutOriginalFenced` 与 `RevokeMemberDocumentFenced` 在**写入的同一个事务里**核对任务的租约（`state`、`lease_owner`、`lease_until`）与条目还没有结果（`FOR SHARE` 锁住任务行），丢了租约的工作线程既不写原件也不撤回版本；测试里慢的那次 Put 成功与失败两种情形（`BeforePut` 钩子）。(2) **清扫器不删活的压缩包**：对象年龄（`ListObjects` 给的写入时间，S3、Gate、Mem 都有）不到 1 小时的不删，**每次删除之前再查一次有没有行指着它**（行是在列对象之前读的）；两种情形各有测试。(3) **内存的算法**：一个任务从 `ByteBudget` 里取 **2×压缩包＋100 MiB**（实测 250 MiB 的包让堆多出约 500 MiB，约 2 倍；100 MiB 是正在处理的一个条目最多 50 MiB 与存储层在途的一份拷贝，加目录的记录）；预算缺省 512 MiB（`IDP_CMI_IMPORT_MEMORY_BYTES`），所以缺省能收的最大压缩包是 (512−100)/2＝206 MiB；**预算小于一个任务的需要时任务带着"import memory budget too small"失败，不再循环**；暂时被别的任务占着则放回队列、不花尝试。导入上传的预算缺省 256 MiB（`IDP_CMI_IMPORT_UPLOAD_BYTES`）。**配额大小**：平台把 CMI 的 pod 设成 1.5 GiB、`GOMEMLIMIT=1300MiB`。最坏的并发是在收一个包（256）、在做一个任务（预算上限 512）、在收原件（原件的闸门缺省 256），合计 1024 MiB，加上服务自己的稳态堆（约 250 MiB 以内）与垃圾回收的余量，**在这些缺省下装得下**；代价是缺省下单租户只能占闸门的一半，所以一个租户一次最多收 128 MiB 的包（要收满 256 MiB 的包，把导入上传预算设到 512 MiB 以上、导入内存预算设到 612 MiB 以上，pod 相应加大）。(4) **导入闸门不再先到先得**：`IMPORT_LIMIT`（每人、每租户的个数与暂存字节）在读请求体**之前**回答（`CheckImport` 带着宣告的大小）；导入请求必须带 `Content-Length`（没有是 411 `LENGTH_REQUIRED`，所以不再为分块请求体按两倍预留）；**一个租户至多占导入闸门的一半**（`tenantByteGate`，每个副本），一个租户占满自己的一半，另一个租户仍然可以导入。

**小问题：** 别名列表的可见性在事务**没有绑定读者时什么也不显示**（原来是显示全部），`PutOriginalOrDuplicate` 第二个事务里的两处 `scanDoc` 与管理员的读文档、列文档都先绑定；**别名链**：已经带着原件的版本不会再变成别的文档的别名（去重要求这一版还没有原件），所以不会出现指着一个 duplicate 的别名；一个任务的时限是 **2 小时加每个条目 5 分钟**（`ImportWall`，原来固定 30 分钟），一个 1000×50 MiB 的合法导入不被截断；路径规则：拒绝盘符（`^[A-Za-z]:`）、超过 1024 字节的路径、不是合法 UTF-8 的名字与孤立代理项（JSON 里的 `\ud800` 在 Go 字符串里成了 U+FFFD，测试里把它换成 zip 里它会是的字节 `ED A0 80`，再要求被拒）；与 Workspace 共用的向量现在是 55 条，`TestImportEntryURIsMatchTheWorkspaceVectors` 全部通过、没有例外（旧的 `a:b$c.pdf` 已改名 `ab:c$d.pdf`）；`tests/integration/zz_debug_test.go` 改名为 `kb5_measure_test.go`。**没有单独一行的控制**：围栏里"条目还没有结果"与 `lease_until` 两项（要同一个工作线程重新认领才造得出来）、ZIP64 记录的签名检查、本地头签名检查。

### D81 补记三：压缩包上限降到 128 MiB（2026-12-02，决策人委托维护方决定）

补记二的算法在缺省下（导入上传闸门 256 MiB、一个租户至多一半、任务预算 512 MiB、一个任务取 2×压缩包＋100 MiB）只能收 128 MiB 的包（租户的一半）、做 206 MiB 的任务，所以公布的 256 MiB 上限其实够不着。**把上限降到 128 MiB，处处一致**：常量 `ImportZipLimit`、413 的信息（"the archive is larger than 128 MiB"，按宣告的长度在读请求体之前答复；表单请求多留 1 MiB 的表单余量）、OpenAPI、README、`kb5-api.md` 的说明。预算保持缺省：128 MiB 的包要一个任务取 356 MiB，在 512 MiB 的预算内，在租户的一半（128 MiB）内。更大的目录拆成几个 zip，或按文件夹上传。测试：恰好 128 MiB 收下（202），128 MiB 加一个字节是 413 且什么也没留下，最大的包的任务装得进缺省预算。

### D81 补记四：第三次复核之后（2026-12-02，决策人委托维护方决定）

**改动：** (1) **门的边缘**：413 按请求自己的 `Content-Length` 判，**整个请求（表单的开销也算）至多 128 MiB**，补记三里"表单多留 1 MiB"作废；这样每个被收下的请求都装得进租户的一半闸门（原来 128 到 129 MiB 的表单会永远得到 429）。测试在边界上：128 MiB 整收下，加一个字节是 413。(2) **自己的清单**：`deploy/kubernetes/cmi.yaml` 里 CMI 的内存限额 1.5Gi（请求 512Mi），`GOMEMLIMIT=1300MiB`，`IDP_CMI_IMPORT_MEMORY_BYTES=536870912` 与 `IDP_CMI_IMPORT_UPLOAD_BYTES=268435456`（缺省值，写明白）；`tests/deploy` 里有测试。(3) **建版本也受围栏**：`CreateMemberDocumentFenced` 在**写入的同一个事务里**核对任务的租约（与原件、撤回同一个围栏），`setEntryDocument` 的写入语句里带着租约条件；丢了租约的工作线程不再建出一个没人认的 pending 版本。测试：钩子在建版本之前让租约过期、另一个工作线程做完，之后文档只有一个版本、没有 pending 的。`setEntryDocument` 的租约条件没有单独一行的控制（要在建版本与这条语句之间丢租约才造得出来；万一漏过，留下的是已建好的版本，由重启后的 `findOrphan` 认回，或留作待清的 pending 版本，由待办里的 pending 版本清扫处理）。(4) **时限**：条目在这里只是存下来（转换之后在各自的任务里跑），所以是 **2 小时加每个条目 30 秒，至多 6 小时**，补记二的"每个条目 5 分钟"作废；测试有上限。

**接受的（不改代码）：** ① 两个租户可以把一个副本的导入闸门占满最多 5 分钟（上传的传输时限）。② 读请求体之前的 `IMPORT_LIMIT` 检查只是参考，`CreateImport` 里加锁的复查才是准的（并发的请求可能都通过前一次、后一次拦下多出来的）。③ 带围栏的写入与主体擦除可能死锁，PostgreSQL 会中止其中一个，被中止的那个重试。④ 压缩包注释里伪造的结束记录会得到一个空的 `done` 导入，与 `archive/zip` 的行为相同。





评审之后（2026-11-26）：R226、R227 改成「生效起点」的规则（原来是 `pending` 状态的判断），原 R271（擦除换掉找的原话）与原 R272（擦除换掉读点名的章节）合并成 R271，改成按 `consulted` 换掉 `query`（原来按条目里有没有 `hits` 与 `query` 的写法猜），R272 改成没有条目的包也被改写；R275 起是评审后新增的控制。**第二轮（D77）**：删掉了三行不再存在的控制（触发器在 active 变 pending 时清 `in_force_since`、回填里「等文本时被撤回的是 `NULL`」的两条，D77 把它们改了），接缝的「空串与空格都试」换成「硬切才用空串」的两行，R275 之后的编号因此重排，新增 `cut_after`、`awaitsOriginal`、409、PDP 拒绝答 404、取块钉住修订号、标记重查、`consulted` 记点名的 id 等行，到 R318。**第三轮（D77 ⑧ 起）**：接缝的连接改成三值（`cut_after` 可为 `NULL`）后，「硬切」「接缝用一个空格」「硬切用空串」三行的写法改了，另加「切口前、后是空白不标」「不知道的接缝两种都试」「回填记 `NULL`」「转换提交时记原件摘要」「只从文本来自的原件再转换」「关掉转换时也拒绝另一份原件」「读正文之前先拒绝」「读的修订号冲突重试一次」几行，到 R327。**D78**：点名成员（R328 到 R330）与 `sources` 过滤（R331 到 R334）的七行；原来「写入服务与管理员可以按 id 点名成员的库」的两行（R235、R236）改成「要请求点名才行」。**D78 第二次补**：文档元数据与原件点名（R335 到 R341）、包的管理员读与核验记审计（R342 到 R344）、对别人个人库的读只在成功后审计一次（R345，R237 改成「按这个函数记」）。**D79**：投影事件的退役与两个循环（R346 到 R357）；**D80**：认领、租约、写入守卫与不跨事务嵌入（R358 到 R364）。「嵌入期间不持有事务」本身（`TestNoTransactionIsHeldWhileTheEmbedderWorks`，查 `pg_stat_activity`）没有单独一行：它是整个三步结构，没有一处可删。写入守卫里「文档未被擦除、仍 active」「记忆未被擦除、仍 active」也没有单独一行：擦除会同时把修订号、版本加一，修订号与版本的守卫已经拦住，把这两个条件删掉所有测试照过（试过），它们是对不加一的状态变化的第二道防线；块的回填写入没有读修订号，所以它的同类条件有行（R364）。迁移 0020 里「把已排队、对象早已擦除的事件退役」的回填没有单独一行（没有测试覆盖，只在空库上跑过迁移）。R346 到 R364 逐行跑过。

测试在 `internal/context/read_test.go`（定位规则、请求校验、按字符的匹配、窗口、摘录里的命中位置、接缝、4 MiB 的线性、查询的截断）、`tests/integration/knowledge_read_review_test.go`（评审后：生效起点与回填、没有条目的包被擦除找到、工作表与表名、跨块的命中、最大文档的时间、PDP 的次序、500 而不是 422、点名库的审计、单元库、归档库、`around` 在末尾）与 `tests/integration/knowledge_read_test.go`（真实 PostgreSQL：每一种定位、`around`、预算与 `omitted`、带未来生效版本与 `pending` 版本的 `asOf`、CJK、大小写、空白、`maxHits`、看不到的文档含别的租户与两种视图、解析的过滤条件与实体、作用域、审计、注入标记、PDP、核验、文档擦除与主体擦除）。

没有单独一行的控制：**「`in_force_since` 一旦有了就不再清掉」**没有可删的代码（D77 删掉了清它的那一段），由 `TestAVersionThatWasInForceKeepsItsText` 里「409 之后过去的视图不变」验证；**触发器里 pending 变 active 时 `coalesce(OLD.in_force_since, now())` 的前一项**没有测试（要一个已有时刻的 pending 版本，现在没有路径造出来）；**读与找的两条语句之间文档被撤回**；**读不再把整份文档的块读进内存**（先取位置、再分批取正文）的得益测试看不到，只有 `TestFindAndReadOverTheLargestDocumentAreBounded` 的时间上限；**`ChunkContents` 里再带一遍谓词**与取块那一句一样，要在事务中间插一个撤回才造得出来；**读与找的两条语句之间文档被撤回**同上；**被擦除的版本的 id 什么也指不到**——擦除把那一行的 uri 改写成 `kb://<库>/erased-<id>`，按它取同 uri 的版本本来就取不到别的版本，所以 `n.erasure_id IS NULL` 是第二道防线，单独删掉不会让测试失败（撤回的那道有自己的行，R229）；**取块的语句再带一遍谓词**没有测试：它防的是两条语句之间文档被撤回，这在测试里要插进事务中间才造得出来；**`DocumentChunks` 与请求校验各查一遍文档 id 的格式**，互相遮住；**租户隔离**是行级安全，删不了"一处"，由 `TestReadAndFindRefuseWhatTheCallerCannotSeeWithoutSayingWhy` 里别的租户的请求验证；**`read` 的命中块先装、`around` 后装**的次序由 `TestReadBudgetSaysWhatItLeftOut` 里的 `tight` 一例验证，但它由两段循环的先后决定，没有可删的单行。

## 28. H6：统一的擦除接口、HOST 专用清理路由、"我的记忆"真正删除（2026-12-02）

设计在平台仓库 `docs/adr/h6-erasure-design.md`（第二版，设计审查之后；第 3、6、10 节是 CMI 的部分）。契约 `idp.telos.cmi` **1.9.0**（只做新增），**迁移 0023**。

| 编号 | 决定与理由 | 取舍 |
|---|---|---|
| D82 | **H6：CMI 一侧（2026-12-02）。其中第 6.2 节"我的记忆删除改成真正擦除"是 决策人 2026-12-02 裁定；其余是 决策人委托维护方决定。** 实现按设计第 3、6、10 节，下面逐项写下细节。**① 角色**：`cmi-eraser` 只能请求、批准擦除与读状态，读不到任何内容；**管理员不因为是管理员而有这个角色**（`strictRole`：请求与批准的路由不适用"管理员什么都能做"），读状态则擦除员与管理员都行。`cmi-host` 是 HOST 服务身份的角色，HOST 专用路由只认它（管理员、写入者都是 403）。**② 请求**：`POST /api/v1/erasures`，`Idempotency-Key` 必带（没有是 422）。新建的擦除是 `awaiting_approval`，**此时什么也没有生效**：没有选目标、没有屏障、不拦写入；`POST …/{id}/approve` 由**另一位**擦除员调用（同一位 409），在批准的事务里选目标、设读屏障、状态变 `pending`，随后清理。已经批准的再批准，原样返回；别的租户的擦除是 404（行级安全）；不是 UUID 的 id 也是 404（原来会是数据库错误）。**没有东西可擦不是 404**：新建照样 201，清理后 `verified`。请求人就是被擦除的主体是 **409**。**③ 幂等**：按（租户，主体）的唯一部分索引 `erasures_one_per_subject`：同一主体再请求，不论谁、换了什么键、擦除在什么状态（包括已经 `verified`），都返回已有的那一个（200）；并发的相同请求用 `INSERT … ON CONFLICT DO NOTHING` 之后再读，所以只会有一条（测试 12 个并发，恰好一个 201）。同一个请求人的同一个键：返回同一个擦除（200）；同一个键配不同的请求是 409，"不同"是租户密钥下对请求的 HMAC，**不用 D19 的明文请求摘要**（它是无盐的哈希，能拿来确认猜到的主体与内容）。**④ 保留的处理记录**：`erasures` 行保存请求人、批准人、**理由的 SHA-256**（理由可能写着人名，原文不留，选择器里也不留）、主体的 **HMAC-SHA256**（租户密钥，表 `tenant_keys`，第一次用到时生成，32 字节随机；密钥与数据同库，所以拿到整个数据库的人能验证猜到的主体——比明文强，不是保密；要更强要把密钥放进 KMS，这一步不在 H6 里）。清理要按主体选，所以**主体原文在 `subject_plain` 里暂存到 `verified`，之后置空**（失败的擦除要重试，继续留着）；扫描验证时，**这一类记录是唯一的例外**，测试里连它也扫了，`verified` 之后它也不含主体。旧的擦除行在迁移 0023 里把理由换成摘要、主体移出选择器（没做完的留在 `subject_plain`）。**⑤ 写入屏障**：进行中（`pending`、`running`、`failed`）的主体，往他的作用域写记忆是 **409**；`awaiting_approval` 不拦（没有生效），`verified` 之后放开。检查在 `insertMemory` 里（写记忆、写事实、整合都走它），在写入的事务里读（没有擦除的租户连密钥都没有，不花一次查询）。**只拦记忆写入**：个人知识库的上传沿用 D81 的做法（清理时补选，`claimPersonalDocuments`），既有测试 `TestSubjectErasureCoversThePersonalBase` 要求屏障之后到的文档照样被擦。**⑥ 清理时按主体补选**：内容域一开始把作用域是这个主体、还没有擦除 id 的记忆全部纳入这次擦除（屏障、退役投影事件、记入 `record_ids`），所以屏障之后、或写入事务跨过屏障才提交的记忆也被擦；**最后复查一遍**：`verified` 之前若还有这样的记忆，域全部重来。已知剩下的缝：一个写入事务在复查之后才提交，要比整个清理还慢，不处理。**⑦ 主体擦除多清的东西**：记忆记录的作用域（`erased-<擦除 id 前 8 位>`，同一次擦除里一样，由擦除 id 派生而不是由主体，所以不能从猜到的名字算出）、写入者、记录者、撤回者；记忆与文档 ACL 里的主体**换成标记**（不能删：删掉会让只点名他的 ACL 变成"谁都能读"）；单元成员删掉；来源、连接器、整合、评估、策略、别名、转换、导入里"谁做的"换成标记；`idempotency_keys` 里主体的行，以及应答里带着主体或被擦记录 id 的行，**删除**（新的清理域 `idempotency`，在 `Domains` 末尾）；审计的 `subject` 列与详情里的主体换成标记。授予的列权限在迁移 0023 里按列给（服务账号只能改这几列）。**⑧ 摘要**：检索包被脱敏时（D20 的条目擦除、D57 的主体擦除、HOST 路由），`digest` 换成**脱敏后文档的摘要**；原来的摘要是原文的无盐哈希，谁猜对了提问就能确认。`redacted` 仍然告诉读的人"这不是封存时的那份"。**这改了 D20 的一句话**（"原来的摘要保留作为封存的记录"），两个既有测试（`TestErasureFindsThePackagesThatReturnedNothing`、`TestReadAndFindPackagesAreVerifiedAndRedactedByErasure`）的断言从"摘要不变"改成"摘要变了"。**⑨ HOST 专用路由**：`POST /internal/v1/hosts/redactions {packageIds, runRefs}`，形状与理由写在设计文件末尾的附注里。包按 id 清，不看请求人（路由没有"成员"参数，id 是 HOST 从运行事件收集的不可猜的 UUID，租户取自令牌）：提问与用途换成 `[erased]`，摘要换掉；`run:<id>` 引用的记忆走 `EraseNow`（一条记在案、请求人是 HOST 服务主体、不需要第二个人的擦除）并**在请求里同步清完**，失败的留给工作线程；每项至多 1000，格式不对是 422，不认识的 id 是 `not_found` / `none`，重复调用同样回答。**⑩ "我的记忆"删除（决策人 2026-12-02 裁定）**：`RevokeOwnMemory` 现在是 `EraseNow` 加同步清理：成员只能擦自己作用域的一条（别人的、不存在的是 404），请求人与批准人都是本人，理由缺省 "the member deleted this memory"；**路径 `POST /v1/memory/revoke` 不变，行为变了**：原来只是 `status='revoked'`，原文、向量、检索词都还在；现在文本、向量、检索词、实体引用、包里的副本都清，再删同一条是 404。清理失败时擦除记录留着，由工作线程重试，应答仍是成功（屏障已经把它藏起来了）。**⑪ `VerifyPackage`**：HOST 用自己的凭据核验成员的包原来是 404（过滤条件是 `requested_by = 调用者`）；现在请求人、管理员、**写入者**（HOST 服务身份就是）与 `cmi-host` 都能核验，后三者核验别人的包记 `package.read_other`（既有的 D78 记法）；别的成员、别的租户仍是 404；`GET` 读回仍只有请求人与管理员。写入者本来就能点名别人的作用域读记忆（D42），核验只给状态不给内容，所以这没有扩大。 | 擦除要有两个人，**所以管理员（如平台验收脚本里的 alice）调 `POST /api/v1/erasures` 不再生效**；请求之后要有第二位擦除员批准，清理仍是异步的，验证以状态轮询到 `verified` 为准。主体与理由在保留的记录里只剩 HMAC 与摘要，所以事后查"这条擦除是谁的"要拿主体重算 HMAC 来比。重复请求在 `verified` 之后仍返回旧的那条：主体回来之后写的新记忆不会被它擦，要靠停用账号（设计第 4 节第 0 步）。个人知识库的写入不拦。 |
| D83 | **一条被拒的记忆文本不再让所有向量停下；每次嵌入请求最多 64 条（2026-12-09，决策人委托维护方决定）。** **缺陷一：**投影与回填原来把记忆文本一次性整批发出，任何错误都让整轮失败；嵌入服务对超过 `--max-batch-tokens` 2048 的文本回 413（一条 1500 加 1500 字的中文情节记忆就可能超过），于是此后每一轮都失败，没有一块还能得到向量。现在记忆文本与块走同一个 `embedEach`：批失败就逐条重试，一条不收只记在那一条记录上，整轮不失败，同一轮里的块照常投影、回填照常嵌入块。迁移 0024 给 `memory_records` 加 `embed_error`、`embed_error_model`、`embed_attempts`、`embed_retry_at`，含义与块（迁移 0015、D58）相同：服务端拒绝文本本身（400、413、422）是永久的，记下原因与模型、计一次尝试、不设重试时间，之后每一轮都跳过，直到换了模型或管理员清除（`ClearEmbedErrors` 现在也清记忆）；暂时的失败（503、超时等）计一次尝试并设下次重试时间（10 秒起翻倍，至多一小时），退避期内的回填不再发送它。投影里该事件照块的做法算完成，由回填重试暂时的失败。**永不合身的文本怎么办（选的是前者加后者的截断）：**不设“N 次后永久”（413 是确定的，重试只是浪费请求；与块的 D58 一致，服务端说文本本身不行就立刻永久），而是**先截断再发**：记忆文本与块一样最多 8192 字节（`MaxIndexTextBytes`，D49），超长的中文情节记忆因此大多能得到向量；截断后仍被拒的，进上面的永久状态，原文不动、仍可由词面检索找到。**字数预算（D83 补）：**8192 字节对中文约 2700 字，仍超过文档实例的 2048 token（中日韩约一字一个 token），所以记忆文本嵌入前**先按字截到 `embedding.maxMemoryRunes`（缺省 1800，范围 64 到 8192，在 rune 边界上截），再受 8192 字节的上限**；英文按 token 算更短，同样合身。块不受它管（切块时已定大小）。这样拒绝很少发生，永久状态只是最后的保障；超出的尾部不进向量，原文不动、词面检索照常找得到。**缺陷二：**`Project` 与 `BackfillEmbeddings` 原来一次发 200 与 100 条，与 D49“64 条一批”不符；嵌入服务（`--max-client-batch-size 64`）拒收更大的批，代码于是退成每条一个请求。现在切分只有一处：`embedding.MaxBatch = 64` 与 `embedding.EmbedAll`（写入路径、查询路径用它），`embedEach` 按同一个常量切批，**失败的批只对这一批逐条重试**（原来是整个调用）。200 条事件变成 64 + 64 + 64 + 8，没有逐条重试。| 一条文本被拒不该让整个知识库没有向量；服务端的批上限由客户端守住，不靠退化为逐条请求 |
| D84 | **一个对什么都回 400 的端点不得把所有行永久标成失败（2026-12-09，决策人委托维护方决定）。** `embedEach` 在一轮里没有任何文本成功、且有永久失败时，先把固定的探测文本（`embedding.ProbeText`）嵌一次：探测也失败，就是端点在出问题（路径或模型写错、代理），返回错误、什么也不记录（事件放回、行不动）；探测成功，才是文本的问题，照 D83 记录。修好端点之后，投影与回填把所有行嵌完。一个坏文本夹在好文本里（有成功）不探测，照旧永久记录。 | 原来对一切回 400 的端点会让每一行都带上永久错误，直到换模型或管理员清除 |
| D85 | **暂时的批错误不放大成每条一个请求（2026-12-09，决策人委托维护方决定）。** 只有批的错误是永久的（400、413、422）或向量个数不对时，才对这一批逐条重试；批错误是暂时的（无应答、5xx、超时）时，这一批的文本都记为暂时失败，不再逐条请求。端点整个挂掉时，200 个事件至多 4 个请求（64、64、64、8），回填 100 行至多 2 个，而不是 200 与 100 个。 | 端点已经吃紧时，每条一个请求只会添乱 |
| D86 | **记忆文本的预算按估计的 token 数，不按字数（2026-12-09，决策人委托维护方决定；取代 D83 补记的 `embedding.maxMemoryRunes`）。** 配置 `embedding.maxMemoryTokens`，缺省 1800（`cmi.DefaultMaxMemoryTokens`，只此一处），范围 64 到 8192，超出启动即拒绝。估计：汉字、假名、谚文每字 1 个，其余每 4 字节 1 个（向上取整）；估计超过预算就在 rune 边界上截，之后仍受 8192 字节上限。3000 个汉字截成估计不超过 1800；6000 个英文字符约 1500，整条发送。**写入路径同样截**（`insertMemory` 嵌入的是 `memoryIndexText`，原来发整段）。块不受它管。 | 按字数 1800 对英文太紧（浪费上下文）、对别的文字没有依据；估计偏保守，让文本在 2048 token 的服务端上限之下留有余量 |
| D87 | **失败不写在已经有向量的记忆上；清除错误的审计分开写（2026-12-09，决策人委托维护方决定）。** 记忆的永久与暂时失败写入都加上块早已有的守卫 `embedding IS NULL OR embedding_model IS DISTINCT FROM 本模型`：投影与回填并行（D79），一方已经写好向量时，另一方的失败不得盖上错误与重试时间。`ClearEmbedErrors` 的审计详情由 `{chunks: 总数}` 改为 `{chunks, memories}`。 | 与块同形；审计要看得出清的是什么 |
| D88 | **一条总是 5xx 的文本不再拖住同批的其他文本（2026-12-09，决策人委托维护方决定；改 D85）。** D85 之后，批错误是暂时的就整批记为暂时失败，于是只要有一条文本总让服务端回 500，同批的好文本也永远得不到向量（10 条好的加 1 条坏的，三轮之后 11 条里 0 条有向量；超过 64 条时同批另外 63 条一起永远重试）。现在批错误是暂时的时，**先把这一批的最后一条单独发一次**：成功，说明端点是通的、是某一条让批失败，这一批的其余文本逐条发；也暂时失败，这一批整批记为暂时失败，不再发。批只有一条时不再多发。端点整个挂掉时每批两个请求（200 条事件至多 8 个，回填 100 行至多 4 个）。坏文本自己带着暂时失败的次数和下次重试时间。 | 端点整个挂掉不放大成每条一个请求，一条坏文本也不拖住别的 |
| D89 | **探测提前到第一条单独失败的文本（2026-12-09，决策人委托维护方决定；改 D84）。** 原来对一切回 400 的端点，要等每条文本都逐条失败之后才探测，一轮 205 个请求（回填 103）。现在只要这一轮里还没有任何成功，**第一条单独发出且永久失败的文本就触发一次探测**（每次调用至多一次）：探测也失败，整轮停下、返回错误、什么也不记录。一轮对全 400 的端点至多 3 个请求（批、一条、探测）。 | 一个坏掉的端点不该被每条文本各问一遍 |
| D90 | **token 估计把数字与标点算一个；记忆文本被 413 之后用一半预算再试一次（2026-12-09，决策人委托维护方决定；改 D86）。** 用真实的 Qwen3 分词器量过（截到估计 1800 的文本）：数字 7201 token、十六进制 7201、UUID 7006、JSON 3962、代码 2271，全部超过 2048，会得到 413 而永久失败。自然语言（十种文字）没有问题。所以估计改为：汉字、假名、谚文每字 1 个，**ASCII 数字与 ASCII 标点、符号每个字符 1 个**，其余（字母、空格、别的文字）每 4 字节 1 个。估计仍不准的文本（十六进制里的字母），记忆文本得到 413 后**按预算的一半再截一次、再发一次**，成功就有向量，仍被拒才永久（块不走这条：它们已由切块定了大小）。投影与回填都做。 | 估计是留余量用的，不是精确计数；永久失败只留给真正放不下的文本 |
| D91 | **一条规则分清“端点出错”与“某条文本出错”：用探测文本，不用成员的文本（2026-12-09，决策人委托维护方决定；取代 D84、D85、D88、D89 的做法，保留它们的目的与大部分测试）。** 逐个补丁（先发批里的某一条、第一条单独失败就探测）总会有新的缝：总是 500 的文本恰是被选中单发的那条，或额度用完发生在一轮中间。现在只有一处（`embedEach`，在 `search.go`）。**A** 发一批（至多 64 条），成功就写向量。**B** 批以暂时的错误失败（5xx、超时、401、403、429、连接）或向量个数不对：发一次探测文本；探测也失败，是端点的错，这一批什么也不记，整轮停下并返回错误；探测成功，逐条发。**C** 逐条发（永久的批错误：400、413、422 之后也一样）：每条自己的结果决定——成功写向量；暂时失败记次数与重试时间；永久失败，记忆文本先用一半预算再试一次（D90），然后记永久。**D** 逐条发时**连续 3 条失败（不论哪一类）且中间没有成功**，再发一次探测；一批里一条也没成功时，记录失败之前也发一次探测（只有一两条文本的批也受保护）。探测失败，是端点的错：这一批的失败全部丢弃，整轮停下。这涵盖全 400、一轮中间额度用完、一轮中间故障。**E** 一批的失败先放在一旁，批结束且没有端点错误才记录；端点错误之前已经成功的批与文本，向量照写，没有结论的文本（既无向量也无失败）什么也不记，投影里它们的事件连同认领一起放回。
| D92 | **D91 的四处补全，加一个指标（2026-12-09，决策人委托维护方决定）。①** 一批逐条发完时，**最后几条失败、之后没有成功也没有探测**，先探测再记录；探测失败是端点的错，这一批的失败一概不记（额度恰在最后一两条用完，原来它们被记成永久，额度回来后仍是失败）。**②** 逐条发时永久的拒绝（400、413、422）**要同一条文本被拒第二次才记**：这一批其余文本发完之后，对这些文本各再发一次（记忆文本被 413 时，第二次就是 D90 的一半预算，不再多发一次）；随机回 400 的端点不再把健康文本记成永久（原来 15% 随机 400 记了 12 条，现在每条文本连续两次都被随机拒绝才会误记，约 2.25%）。**③** 探测通过、但**连续 3 条成员文本暂时失败**：端点是通的、文本却得不到服务，这一批余下的（含还没有定论的）记为暂时失败而不发，整轮停下并返回错误（原来 200 个事件 273 个请求，约一百分钟一轮，超过 10 分钟的认领租约）。**④ 429 是端点要求停下**：不探测、什么也不记、整轮停下；`Retry-After`（秒数或日期，至多一小时）读进 `StatusError.RetryAfter`，到期之前投影与回填都不发请求（`Store.held`）；没有 `Retry-After` 就只是下一轮再来。**⑤ 指标 `idp_cmi_embed_probe_failures_total{role}`**：探测文本被拒的次数，持续增长说明端点出了问题，或者探测文本被配置拒绝（模型、前缀改了），可以告警。 | 同一条规则的四个缝：额度在批尾用完、随机失败的端点、通但不服务的端点、限流 |
| D93 | **向量属于它自己的文本：回填不与投影抢同一批新行；换模型身份就是重嵌的开关；一个检查“每行的向量是它自己文本的向量”的集成测试（2026-12-09，决策人委托维护方决定）。** 起因：嵌入服务 text-embeddings-inference 1.9.4 在一批里有多条序列且不需要填充时跳过了 Qwen3 的注意力掩码（上游 issue 882，1.10.0 修复），向量是错的，而 CMI 的测试只数向量、数请求，从不看“这一行拿到的是不是它自己的向量”。**①** 回填挑行时**跳过仍有未处理投影事件的行**（记忆按 `object_id` = 记录，块按文档与 `seq`），事件等待超过 `ProjectionGrace`（缺省 10 分钟，`DefaultProjectionGrace`；负数关闭，只有测试用）的算卡住，行仍归回填。原来两个循环同一个刻度醒来，每条新行被嵌两次；现在新行只由投影嵌，每条新行的嵌入工作减半，回填只管没有事件的行（换了身份、失败重试、事件已做完而行没有向量的）。**②** 重嵌不需要代码：`embedding.model` 是存下来的身份（`embedding_model`），向量检索只用身份等于当前的行，回填挑身份不同的行；平台把 `embedding.model` 写成带服务器版本的 `qwen3-embedding-0.6b+tei1.10`，升级时所有行自动重嵌，在此之前它们只走词面。探测参照（`embedding_probe_references`）与查询守卫都以这个身份为键，无需改动。**③** 新测试 `embed_vectors_test.go`：嵌入器是哈希（向量是文本 SHA-256 的单位向量，64 维），误差矩阵里的主要场景（全部正常且多于 64 条分三批、一条总是 500 让批退回逐条、一条总是 413、探测通过但每条 503 的风暴、一批之后全 503 的缓冲失败、批尾额度用完、15% 随机 400）对投影与回填、记忆/块/混合各跑一次，断言每行存下的向量等于哈希（它自己的索引文本），半预算重试的行等于哈希（嵌入器收到的那截前缀），探测文本的向量不在任何一行。 | 修复上游缺陷后，CMI 一侧补的两道防线：不重复嵌；有一个测试看得出“向量放错行” |
| D94 | **评测有了 CI 里的冒烟守卫：没有真实嵌入服务也能看出“混合”是否退回了纯词面（2026-12-10，决策人委托维护方决定）。** 起因：D93 之后回填把仍有投影事件的新行留给投影，而记忆评测在写入之后才挂嵌入器、也不跑投影，结果一个向量也没存，“混合”的数字与词面完全相同（原始记录单条“当前值第一”0.10，应为 0.51），评测只在设了 `IDP_EVAL_EMBEDDING_URL` 时才跑混合，CI 没有，没人发现，直到 1210a48 把 `ProjectionGrace` 关掉。**①** `tests/eval/smoke_test.go`（`make test-eval` 与 CI 的“Retrieval evaluation”步骤本来就跑 `./tests/eval/`，所以不用改工作流）用确定性的替身 `embedding.Fake`，经过与真实评测**同一套**写入与向量化代码（`seedMemory`、`embedStored`，从 `memory_test.go` 抽出）：整个记忆数据集写入后，每一条有效行都必须有当前模型身份的向量（数量等于行数，且大于 0）；大集（文档加记忆）同样；一个两条记录的小夹具里，答案只能靠向量找到（替身把 puppy 映成 dog），断言词面检索什么也不返回、混合检索把它排第一。**②** `large_test.go` 与 `longmemeval_test.go` 的混合配置在写入（含回填）之后各加一行 `requireVectors`：存下的向量数为 0 就立刻失败，不再悄悄量成词面（这两个测试在写入时就嵌入，不依赖回填，当前没有同样的缺陷；这一行只防以后）。 | 同一类悄悄退化的缝：评测环境与生产的投影/回填分工不一致；不靠真实嵌入服务的 CI 守卫，加真实运行里一行断言 |

**已知的缺口，不处理**：①一批的最后一两条文本若恰在额度用完时失败，它们在批结束时被记录（至多每批 2 行），下一批的失败会探测出端点错误，已记的暂时失败按退避重试，永久的要等换模型或管理员清除；②token 估计对十六进制、base64、希腊文、印地文仍偏低（D90 的按一半预算重试兜住它们）。 | 端点的错与文本的错用同一个固定的探测来分，不看哪一条文本碰巧在哪个位置 |

### D82 的影响：平台验收路径要改的地方

调 `POST /api/v1/erasures` 的有四处，原来都用管理员 alice 的令牌、期待 201 与立即生效：`deploy/compose/path_p0.sh:114`（主体 bob）、`path_p2.sh:206`（主体 carol）、`path_p3.sh:216`（一份文档）、`kb5_check.py:473`（P5，各成员）。读状态的 `GET /api/v1/erasures/{id}`（`path_p0.sh:118`、`path_p2.sh:218`、`path_p3.sh:217`、`kb5_check.py:475`）**不变**，管理员仍可读。逐条：

1. **角色**：alice（`cmi-admin`）请求与批准都是 **403**。要两个有 `cmi-eraser` 的人（实现里的测试用 eli、eva）：Keycloak 的 realm 里加角色 `cmi-eraser` 与两个擦除员账号，令牌受众 `idp-cmi`。
2. **必带 `Idempotency-Key`**，没有是 422。
3. **响应**：201 的 `status` 是 `awaiting_approval`，`recordIds`、`documentIds` 是空的，没有屏障；脚本要再用**另一位**擦除员调 `POST /api/v1/erasures/{id}/approve`（200，`status: pending`，屏障已设、`recordIds` 已有），再轮询 `GET` 到 `verified`（工作线程缺省 10 秒一轮）。P2 里"擦除请求之后才处理的投影事件"的核对（`created_at` 的那一行）要以批准的时刻为准（屏障现在在批准时设），`erasures` 行有 `approved_at`。
4. **不再返回的与新返回的**：没有 `reason`（有 `reasonSha256`），`selector` 里没有主体，没有东西可擦不再是 404（脚本里原来有 404 的期待要去掉），同一主体再请求是 200 并返回旧的那条，擦自己是 409。
5. **主体擦除之后库里的样子**：他作用域里的记忆记录的 `scope_id` 变成标记 `erased-<8 位>`，所以 `GET /v1/memory/records?scopeKind=subject&scopeId=<主体>` 不再列出墓碑；审计里 `subject` 是标记；被脱敏的包的 `digest` 与擦除前**不同**（任何拿它比较的核对要改成"不同"）。
6. **HOST 的服务账号**（`idp-host-svc`）要加 `cmi-host`（路由才认）；核验用它现有的写入者角色就行。
7. **"我的记忆"删除**（成员 `POST /v1/memory/revoke`）：应答同前，但现在记录的 `content` 是 `[erased]`、向量与检索词已清，不只是 `status=revoked`。
8. **进行中的主体擦除期间**，HOST 往那个成员的作用域写记忆会得到 409（HOST 的 `remember` 守卫按设计第 5.2 节要处理）。

### 删除表（H6，D82；每一行都在隔离的副本里删掉那一处控制、跑对应的测试、看到它失败；2026-12-02）

**H6（D82）：R544 到 R585**，2026-12-02 逐行在隔离的副本里删掉那一处控制（换成恒真、恒假或什么也不做，换完要能编译）、跑对应的测试、看到它失败（`tests/integration/h6_erasure_test.go`，R567 在既有的 `knowledge_read*_test.go` 里）。**没有单独一行的控制**：① 租户隔离（别的租户的擦除与包是 404、HOST 路由在别的租户里是 `not_found`）是行级安全，没有可删的"一处"，由 `TestH6ErasureIsIdempotentAndNeedsASecondEraser` 与 `TestH6TheHostRouteRedactsPackagesAndErasesRunMemories` 的跨租户断言验证；② 清理末尾"还有没纳入的记忆就整个重来"的复查：要写入事务跨过整个清理才造得出来，没有测试（补选那一行 R557 是测试的）；③ `scrubSubjectNames` 里的连接器、整合、评估、策略、别名、转换、导入、知识文档与知识库的"谁做的"和 ACL、管理者各句：场景里造不出这些行（个人库的文档与库由 D57 的既有语句清，与这几句重叠），只由"扫描所有表"的测试在有数据时兜底；④ 迁移里旧擦除行的改写与列权限：迁移测试没有旧擦除行的夹具。

### D82 补记：独立评审之后（2026-12-02，决策人委托维护方决定；迁移 0023 未推送，原地修改）

独立评审用探针复现了四处缺陷并提出几处小问题；下面每一条都有先写、先看到失败的测试（`tests/integration/h6_review_test.go`），删除表续到 R607（每一行都在隔离的副本里跑过，R586 到 R607）。

1. **擦除不能在主体的个人内容还活着时 `verified`**。个人库的写入（建文档、存原件、导入）与记忆写入一样，在主体的擦除进行中（`pending`、`running`）被拒绝，**同一个 409，错误码 `SUBJECT_ERASING`**（HOST 按它匹配；记忆写入也改用这个码，原来是 `CONFLICT`）。**失败的擦除不拦写入**（它可能要等运维），所以复查是第二道：`verified` 之前再数一遍——作用域是该主体而没有擦除 id 的记忆、仍然以该主体为范围的个人库（内容域会把库改名，所以改名之后还指着主体的库一定是后来建的）；有就把各域全部重来（内容域会再认领、再验证）。评审的场景（删原件失败 → `failed` → 成员上传 → 存储恢复）现在以 `verified` 结束，且后来的那篇笔记的文本已经清掉。既有的 `TestSubjectErasureCoversThePersonalBase` 里"屏障之后到的文档"改成"请求之后、批准之前到的"（批准才生效，那时选中它）；批准之后上传是 409。**存原件那一条**屏障之前先过 `findForOriginal`，所以一份已经被擦除隐藏的文档会先得到 404，那一行只在屏障没抓到它的竞态里起作用，测试里用"不经批准把状态改成 pending"造出来。
2. **找（find）的原话不在脱敏之后留下**：找到的条目里 `excerpt[offset:offset+length]` 就是原话，所以 HOST 路由与 D57 的主体擦除都把 `match: exact`（或带 `hits`）的条目的 `excerpt` 换成 `[erased]`、去掉 `hits` 与 `hitCount`。**读（read）与解析（resolve）的摘录不动**：读的摘录是被读位置的文档文本，能读这份文档的人本来就能再读到，没有"找的原话"那样的东西，提问与用途已经清掉。
3. **事实**：HOST 写事实的出处是 `run:<id>/fact/<key>`；HOST 路由的 `run:<id>` 现在匹配 `run:<id>` 与 `run:<id>/` 之下的所有引用，**前缀按斜杠截止**，所以 `run:12` 不会带走 `run:123`、`run:123/...`。
4. **失败的擦除不能卡死主体**：唯一索引、写入屏障都不算 `failed`；主体的下一次请求是一条新的擦除，批准时**接手**同一主体的失败擦除留下的记忆与文档（它们的 `erasure_id` 还指着旧的），做完旧的没做完的事（比如删原件）。重试带**退避**（`Store.RetryBackoff`，服务里是 30 秒乘已试次数），次数用完（缺省 5 次）才是真正的失败：这时 `subject_plain` 清掉（它不再被重试，不该再留着主体的名字）。**运维接下来怎么做**：看 `GET /api/v1/erasures/{id}` 的 `domains` 里哪个域 `failed`、`error` 是什么，处理底层原因（多半是原件存储），然后让擦除员再对同一主体发一次 `POST /api/v1/erasures`（新建，201），另一位批准，它会接手并做完；旧的那条留着作记录。
5. **成员用过"我的记忆删除"之后，自己的主体擦除不再留着他的名字**：`EraseNow` 记的请求人与批准人就是他；主体擦除把**别的**擦除记录里等于主体的 `requested_by`、`approved_by` 换成标记，本次擦除自己的请求人与批准人是别人，不动。
6. **小项**：迁移 0023 把审计里旧的 `erasure.request` 的理由换成摘要、`memory.revoke_own` 的理由去掉；没做完的旧主体擦除（以及已完成的）在迁移里算出 HMAC（纯 SQL 的 HMAC，不需要扩展；同一主体有两条时只有最新的一条没失败的持有，满足唯一索引），所以它们也有屏障与唯一性；擦除的理由不再作为 `purpose` 送给 PDP（固定是 `erasure`，`pdp.deny` 审计里不再存理由）；主体擦除还清他自己在 CMI 审计里写的自由文字（`memory.share`、`memory.transition`、`knowledge.revoke`、`memory.revoke`、`memory.revoke_own` 的 `reason`）。

**没有单独一行的控制**：迁移里给旧擦除建 `tenant_keys` 的那句（没有它，HMAC 的那一行就是红的，所以由 R604 一并覆盖）。

### D82 补记二：脱敏的包不留任何摘录（2026-12-02，决策人委托维护方决定；改了补记第 2 条的取舍）

补记第 2 条留着读（read）与解析（resolve）的摘录，理由是"能读文档的人本来就读得到"。这个理由不够：会话删除或同事被擦除之后，成员本人还在，包还以 `requested_by` 连着他，包里的摘录记着**他读了哪些文档的哪些段落**，这是关于他的行为数据，只是少了提问。**改为：每一个被脱敏的包——HOST 路由、主体擦除、条目擦除（D20）——所有条目的 `excerpt` 都换成 `[erased]`，`hits` 与 `hitCount` 去掉**，只留 id、`ref`、计数等包的结构，摘要照旧换成脱敏后文档的摘要；脱敏的包只是"返回过哪些条目 id"的索引，不是文本。新增测试：读的包与解析的包各经 HOST 路由与主体擦除脱敏，包里没有摘录的文字，条目 id 仍在 `item_refs` 里；删除表 R608。条目的 `title`、`locator` 里的章节名等其余字段不动（本决定只清摘录）。


### D82 补记三：HOST 路由脱敏之后包不再属于任何人（2026-12-02，决策人委托维护方决定）

会话删除之后，脱敏的包若仍以 `requested_by` 连着成员，包里的条目 id、标题与章节名就还是"这个人读过这些文档的这些章节"。D57（主体擦除）早已把 `requested_by` 换成标记，HOST 路由现在同样：**包的 `requested_by`、文档里的 `requestedBy`，以及包与各条目 `scope` 里指名请求人的 id，都换成同一个标记 `deleted-<随机 id 的前 8 位>`**，**每一次 HOST 请求一个标记**（随机，不由成员派生，所以不能从标记追到成员；同一次请求里的包共用它）。已经脱敏过的包（标记以 `deleted-` 或 `erased-` 开头）重复调用不再改。**对原请求人的后果**：`GET /v1/context/packages/{id}` 与 `…/verify` 对他是 404（与任何不是他的包一样，这是对的）；HOST 用自己的凭据核验仍是 200；同一成员别的会话的包不受影响。既有测试 `TestH6TheHostRouteRedactsPackagesAndErasesRunMemories` 里"成员读回脱敏的包"改成直接查库并断言 404。删除表 R609 到 R611。

### D82 补记四：第二次复核之后（2026-12-02，决策人委托维护方决定；迁移 0023 未推送，原地修改）

每一条都有先写、先看到失败的测试（`tests/integration/h6_review_test.go`），删除表续到 R622。

1. **擦除一位擦除员，不毁掉他经手的擦除的四眼记录**：主体擦除末尾替换 `requested_by`、`approved_by` 的那句改为**只动 `requested_by = approved_by = 主体` 的行**（那是他自己的"我的记忆"删除）。两个人经手的擦除，两个名字都留着，哪怕其中一个后来被擦除：谁请求、谁批准，正是保留的处理记录。（评审的探针：eli 被擦除之后，他请求、eva 批准的擦除读出来是 `erased-…`。）
2. **HOST 以自己名义请求、带着成员范围的包**：HOST 路由的请求多一个可选的 `subject`（HOST 传会话的属主）。不带时同补记三（请求人一律换成标记）。**带时**：包与条目 `scope` 里等于该主体的 id 换成标记；`requested_by`（与文档里的 `requestedBy`）在**等于该主体或等于 HOST 自己的服务主体**时换成标记，别的成员请求的包保留它的请求人（只清文本）。已经有标记的包不再改。上限 512 个字符，更长是 422。
3. **应答回显租户**：HOST 路由的应答多一个顶层 `tenant`（令牌里的租户），HOST 可以据此发现凭据与租户不匹配。契约 1.9.0 内的新增（`HostRedaction` 必有 `tenant`）。
4. **主体不批准自己的擦除**：批准人等于被擦除的主体是 409（原来只拦请求人是主体）。
5. **迁移 0023 里的旧擦除**：已经用完次数的失败擦除（`status = 'failed'` 且 `attempts >= 5`）也算出 HMAC，且**不再留着 `subject_plain`**（它不再被重试），以后同一主体的新擦除接手它的目标；还能重试的失败擦除照旧留着原文（清理要用）。旧的 `pdp.deny` 审计行里存着擦除理由的 `purpose` 换成 `erasure`。

### D82 补记五：失败是终态；一个出错的擦除不拖住别的（2026-12-02，决策人委托维护方决定；迁移 0023 未推送，原地修改）

**缺陷**：重试中的擦除是 `failed`（次数没用完），唯一索引不算 `failed`，所以这时对同一主体的新请求会插入第二条；工作线程下一轮把第一条改回 `running` 时撞上唯一索引，`Purge` 在第一个错误处返回、`PurgeAll` 跟着返回；第一条是该租户最老的，之后每一轮都停在它那里，后面的租户从此没人做。**与 HOST、Workspace、MCP 一致的决定**：
1. **`failed` 是终态**，只在**最后一次尝试**（第 max 次，缺省 5，不多一次）之后出现，此时 `subject_plain` 清掉。**重试中的擦除保持 `pending`**，带着 `attempts`、各域的错误与退避（`RetryBackoff` 乘已试次数；第一次不等）。工作线程只取 `pending`、`running` 且次数没用完的。因此重试中的擦除仍占着主体（唯一索引、写入屏障都认 `pending`、`running`）：对同一主体的新请求返回它（200）；终态 `failed` 之后的新请求是一条新的擦除，批准时接手旧的目标（补记第 4 条）。`RequestErasure` 回头按主体找已有擦除时同样排除 `failed`。
2. **`Purge` 与 `PurgeAll` 遇到一条擦除出错，记下错误、继续做后面的**（同租户的下一条、下一个租户），在最后把各个错误合并返回，由调用者记日志；下一轮再试出错的那条。测试用一个只对某条擦除报错的触发器造出来。
3. **迁移 0023**：旧的"失败但还没用完次数"的擦除改成 `pending`；用完的仍是 `failed`（补记四已给它们 HMAC、清了原文）。
4. **主体的写法**：`ValidSubject`——空或只有空白、`(none)`、以 `erased-` 或 `deleted-` 开头（那是脱敏写下的标记）、含控制字符、超过 512 个字符，都是 **422**；擦除请求与 HOST 路由的 `subject` 一样。
5. **擦除员与 HOST 的令牌不能打开自己之外的路由**：表驱动测试读出路由器源码里所有 `mux.Handle`，只有 `cmi-eraser` 的令牌与只有 `cmi-host` 的令牌对每一条（自己的除外）都得 403，所以新加的没有角色检查的路由会让它失败。写这个测试时没有路由被查出来放行（它一开始就是绿的，是守卫，不是修复）。
**没有单独一行的控制**：`Purge` 的取数条件里"不取 `failed`"（`attempts < max` 已经挡住，两道互相遮住）；`RequestErasure` 回头找已有擦除时排除 `failed`（要两个请求竞态才造得出来）。

### D82 补记六：清理有租约；只有真正的失败才算一次尝试（2026-12-02，决策人委托维护方决定；迁移 0023 未推送，原地修改）

**缺陷**：`purgeOne` 一开始就把 `attempts` 加一、状态改成 `running`，没有租约；`Purge` 只取 `attempts < max`。第 5 次尝试被打断（SIGTERM、重启、请求的上下文被取消、数据库错误），或者在末尾的复查里把擦除重置成 `pending`，行就停在 `attempts = 5` 的 `running`/`pending`：它占着唯一索引与写入屏障、留着 `subject_plain`，对该主体的每个新请求都返回它，这个主体再也擦除不了、写入不了。部署一次也会白白烧掉一次尝试。另外请求里的 `PurgeErasure` 与后台工作线程可以同时清理同一条擦除，各加一次 `attempts`，最后写 `domains` 的覆盖前者。**与 Workspace 一致的决定**：
1. **带租约认领**：一条语句 `UPDATE … SET status='running', lease_until=now()+租约, lease_token=… WHERE id=(SELECT … FOR UPDATE SKIP LOCKED)`，只取 `pending`，或租约已过期的 `running`；认领**不算尝试**。租约缺省 10 分钟（`Store.ErasureLease`），**每做完一个域续一次**。迁移 0023 增 `lease_until`、`lease_token`。`Purge` 也回收租约过期的 `running`。
2. **只有真正的失败才加一**：被打断（上下文取消）、丢了租约、末尾复查发现还有东西，都**不算**：打断放回 `pending`，`attempts` 不变（用 `WithoutCancel` 的上下文写）；复查重置各域，`attempts` 不变。真正的失败在**同一个事务里 `FOR UPDATE` 读出数据库里的 `attempts`** 再加一，由这个值判断是不是最后一次（第 max 次，缺省 5）：是则 `failed`，清 `subject_plain`；不是则 `pending`。对象存储暂时不可用（D54）也不算。
3. **防御**：非终态但 `attempts >= max` 的行（旧版本留下的）认领后直接结成终态 `failed`，清 `subject_plain`，不再清理。
4. **每一次写都受租约围栏**：每个域的事务一开始先确认租约还在（`FOR SHARE`），写 `domains` 与续租、写结果、放回 `pending`，都带 `lease_token` 条件；丢了租约的工作线程什么也不写，由现在的持有者决定。
5. **请求里的 `PurgeErasure`**（HOST 路由、"我的记忆"删除）走同样的认领：工作线程或别的请求正拿着它时，原样返回，调用者去查状态（`pending` 或 `running`）。两个并发的清理只有一次尝试、一套域。`Purge` 返回的是真正认领到的条数。
6. **`ValidSubject` 与四个组件的同一条规则对齐**：去掉 Unicode 空白后为空、恰好是 `(none)` 或 `[erased]`、以 `erased-` 或 `deleted-` 开头（**不分大小写**）、含 `unicode.IsControl` 的字符（C0、DEL、C1）、不是合法 UTF-8、超过 512 个**字符**（rune，不是字节），都是 422。共用的向量在 `adapters/store/postgres/subject_test.go`。
**没有单独一行的控制**：续租（租约缺省 10 分钟，测试里没有一个域慢到要续）、"从库里的值而不是本地副本判断终态"（本地副本与库里的值在只有一个持有者时一样，丢租约的情形已由围栏挡住）、`SKIP LOCKED` 与认领是一条语句（与租约条件重叠）、`purgeDomain` 里 `errLeaseLost` 的识别（域的写入已被围栏挡住）。

### D82 补记七：平台路径 X1 查出的泄漏（2026-12-02，决策人委托维护方决定）

**缺陷**（CMI 56fd66e，compose 里复现）：frank 的主体擦除 `verified` 之后，`audit_events` 里还有 2 行点着他：`action = memory.read_other`，`subject` 是 HOST 的服务身份，**`resource_id` 就是 frank 的主体 id**（HOST 为他"记住"对话时列过他的记忆作用域）。审计域只替换了 `subject` 列，没有动 `resource_id`；而 `verified` 只是"各域做完了"，没有谁去看整个库。**决定**：
1. **审计域把每一处点名主体的地方都换成标记**：`subject` 列；`resource_id` 等于主体、或是 `subject:<主体>` 形式的范围引用（CMI 写的范围引用就是这两种：读他的记忆作用域时资源就是主体 id，单元等是 `类:id`）；`detail` 里**与主体完全相等的 JSON 字符串值**（带引号整体替换，只是包含主体的更长的字符串不动，原来按子串替换，会改坏别的字）。**`erasure.*` 的处理记录照旧保留名字**（补记四）：请求人与批准人的审计行不动；**例外是 `detail.direct = true` 的**，那是成员自己的"我的记忆"删除，名字要去。
2. **`verified` 之前对整个库做一次检查**（`verifySubjectGone`，新的末位域 `verify`）：从 `pg_class` 列出 `public` 里**所有**普通表与分区表（分区只算父表），不是手写的清单；`text`、`varchar`、`name` 等列做**完全相等**；`text[]` 用 `ANY`；`json/jsonb` 用 `jsonb_path_exists('$.** ? (@ == 主体)')` 对任意深度的**解码后的字符串值**做完全相等（不是子串）。**服务账号读不了的表，验证失败并点名**（读不了就不能声称那里没有）。明文排除只有：擦除记录本身（保留的处理记录，在最后一刻之前还留着主体）、租户密钥、迁移表、`tenants`，以及 `audit_events` 里 `erasure.*` 的行。有泄漏时错误里写出 `表.列（行数）`，不写内容，这条擦除按真正的失败重试直至终态 `failed`，由运维看着办。
3. **次序**：`verify` 在其他域之后、**末尾"有没有后来的内容"复查之后**做：复查发现还有东西就整个重来，那不是一次尝试，也不会先被 `verify` 当成泄漏算一次失败。
**没有单独一行的控制**：`verify` 的排除表（`erasures` 等）：删掉排除，既有的各个主体擦除测试里没有一条会出现的泄漏之外的东西，所以没有单独的红灯。

**D83：R659 到 R669**（`tests/integration/embed_refusal_test.go`），2026-12-09 逐行在隔离的副本里删掉那一处控制、跑对应的测试、看到它失败，再还原：把 `embedEach` 的分批换成整批发（R666 红）；去掉批失败后的逐条重试（R659、R660、R668 红）；把永久失败的记录分支换成永不进入（R659、R660、R661、R663 红）；去掉暂时失败的重试时间（R661 红）；去掉回填对记忆 `embed_error` 的过滤（R663 红）与对 `embed_retry_at` 的过滤（R662 红）；`ClearEmbedErrors` 的记忆那一句换成什么也不清（R664 红）；投影与回填里的截断各换成不截（R665 红）；写入路径换回直接调用嵌入器（R667 红）。**没有单独一行的控制**：①投影里“该记忆已有本模型的 `embed_error` 就不再嵌入”：删掉它，所有测试照过（事件在第一轮就算完成，第二次不会再进投影），它是对回填之外再排队的事件的第二道防线；②记忆失败写入的版本守卫：要在嵌入期间改写记忆才造得出来，与成功写入的守卫同形；③解析时对查询文本也走 `EmbedAll`：只有一条文本，切不切没有差别。

**D83 补（字数预算，被 D86 取代：按估计的 token 数）：**R669 在隔离的副本里把按字截断换成不截，两个子测试（投影、回填）红，还原后绿；字节上限那一行（R665）的测试把预算调到 8192，仍由字节上限起作用。`embedding.maxMemoryRunes` 的缺省与范围有 `TestMaxMemoryTokensDefaultsAndIsRangeChecked`。

**D84 到 D87：R670 到 R680**（`tests/integration/embed_review_test.go`、`internal/cmi/tokens_test.go`、`internal/config`），2026-12-09 复核之后，先写测试、看到红，再改，再逐行删掉那一处控制看到红、还原：去掉探测（R671 红）；暂时的批错误又逐条重试（R670 红，204 个请求）；写入路径不截（R674 红）；汉字不按一字一个算（R675 红）；其余按 4 字节算改成一字符一个（R676 红）；永久失败的写入去掉“已有向量”守卫（R678 红）；暂时失败的同（R679 红）；审计详情改回只有总数（R680 红）。**没有单独一行的控制**：R672（单个坏文本仍记永久，是 D83 行为的回归保护）与 R673（逐条重试只限一批：删掉这一限制没有一行可删，它由 `to-from` 的循环结构保证，测试作回归保护）、R677（配置范围）没有逐行删。**D83 的 R665 一行的测试**现在把预算调到 8192，仍由字节上限起作用。**带来的行为变化**：`TestATransientMemoryFailureCarriesItsAttemptsAndRetryTime` 的假嵌入器改成“含坏文本的批回 413、单独的坏文本回 503”，因为 D85 之后一个 503 的批不再逐条重试。

**D88 到 D90：R681 到 R687**（`tests/integration/embed_review2_test.go`、`internal/cmi/tokens_test.go`），2026-12-09 窄复核之后，先写测试、看到红（重现：10 好 1 坏回 500，三轮后 0 个向量；全 400 一轮 205 个请求；数字、UUID、JSON、代码得 413），再改，再逐行删掉那一处控制看到红、还原：批错误暂时时不单发一条（R681 红）；单发成功后不逐条发其余（R682 红）；不在第一条单独失败时探测（R684 红，D84 的那条也红）；数字与标点不算一个（R685 红）；413 之后不重试（R686 红，投影与回填各删一次，都红）；重试不减半（R687 红）。R683（一个批至多两个请求）由 `TestAnOutageIsNotAmplifiedIntoOneRequestPerText` 的上限验证，它在 D85 的实现下也是绿的，没有单独删。**D85 的断言放宽**：200 条至多 8 个请求、回填 100 条至多 4 个。

**D91：R688 到 R695**（`tests/integration/embed_matrix_test.go`），2026-12-09。R681 到 R684（D88、D89 的做法）由 R688 到 R691 取代，它们的测试还在，界限改了。先写矩阵测试、对着 D88 到 D90 的实现跑，55 个子测试红；再改成一条规则，再逐行删掉那一处控制：B 的探测（503 与“先成功后 503”红）；D 的连续三条后探测（全 400 与额度红）；D 的“一条也没成功就先探测”（两条文本的全 400 红）；失败先放在一旁（全 400 与额度红）；回填只写有结论的（四行红）；投影只写有结论的（四行红）。**矩阵**每一行都对投影与回填、对只有记忆、只有块、两者混合各跑一次（共 102 个子测试），之后端点修好、下一轮把没嵌的全嵌完。**量到的请求数**（各组合的最小到最大）：

| 场景 | 结果 | 请求数 |
|---|---|---|
| 一切正常，130 条 | 全部有向量 | 3（每批 1 个） |
| 到处 503 | 什么也不记，整轮停下，报错 | 2（批、探测） |
| 到处 400 | 什么也不记，整轮停下，报错 | 5（批、3 条、探测） |
| 一个请求之后全 400（额度），130 条 | 第一批的 64 个向量写下，之后什么也不记 | 6（批 1、批 2、3 条、探测） |
| 一个请求之后全 503，130 条 | 同上 | 3（批 1、批 2、探测） |
| 一条总是 500，11 条，任一位置 | 其余 10 条有向量；它有暂时失败的次数与重试时间 | 13（批、探测、11 条） |
| 同上，130 条，在第一批的任一位置 | 同上 | 68（3 批、探测、64 条）；在最后一批（2 条）时 6 |
| 一条总是 413，11 条，任一位置 | 其余有向量；它先用一半预算再试，再记永久 | 12 到 13 |
| 同上，130 条 | 同上 | 67 到 68；最后一批时 5 到 6 |

先前几处断言随之改了：D85 的“200 条至多 4 个请求”现在是 2；D89 的“一轮至多 3 个”现在是至多 5；`TestAnEmbedderOutageIsCountedPerRole` 数到 3 次失败（写入、回填的批、探测）。**没有单独一行的控制**：一轮之内“批只有一条”时不再多发一次（直接用批的结果）；它由全 400 与单条文本的测试间接覆盖。

**D92：R696 到 R702**，2026-12-09。先给矩阵加行、对着 D91 的实现跑（对投影与回填、记忆、块、混合各跑，十个行种里 5 个红：批尾额度两行、15% 随机 400、探测通过但全 503、429 批；另有两个新测试红），再改，再逐行删掉那一处控制看到红、还原：批尾的探测（额度两行红）；永久的拒绝第一次就记（随机 400 行红）；探测通过后连续三条暂时失败就停（全 503 行红）；批上的 429 不探测（两处红，含 Retry-After 的测试）；回填前的 `held` 检查（Retry-After 测试红）；读 `Retry-After` 头（单元测试红）；失败的探测计数（指标测试红）。**随机 400 行**用固定的种子（2），因为每条文本被随机拒绝两次的概率是 2.25%，种子是不发生的那一个，并断言至少注入了 2 次随机 400，否则这一行什么也证明不了。**量到的请求数**（各组合最小到最大；括号里是上限）：

| 场景 | 结果 | 请求数 |
|---|---|---|
| 一切正常，130 条 | 全部有向量 | 3 |
| 到处 503 | 什么也不记，整轮停下 | 2 |
| 到处 400 | 什么也不记，整轮停下 | 5 |
| 一个请求之后全 400，130 条 | 第一批的 64 个向量写下，之后什么也不记 | 6 |
| 一个请求之后全 503，130 条 | 同上 | 3 |
| 额度恰在逐条发的最后 1 条、最后 2 条用完（第一批有一条总是 413） | 先成功的 62、61 个向量写下，什么也不记（包括那条 413），修好后全部嵌完 | 66（批、64 条、探测） |
| 15% 随机 400 加一条真坏文本，11 条 | 健康文本一条也没有被记成永久，真坏的记永久 | 16（第一轮） |
| 探测通过、每条成员文本都 503，200 条 | 第一批 64 条记为暂时失败，整轮停下，没有永久；清掉重试时间后全部嵌完 | 6 |
| 批上的 429，130 条 | 什么也不记，整轮停下 | 1 |
| 到处 429，130 条 | 同上 | 1 |
| 一条总是 500，11 条（第一、中间、最后） | 其余有向量；它有暂时失败的次数与重试时间 | 13、13、14 |
| 同上，130 条（第一批的第一、中间；最后一批 2 条里的最后） | 同上 | 68、68、7 |
| 一条总是 413，11 条 | 其余有向量；它第二次（记忆：一半预算）仍被拒，记永久 | 14、14、15 |
| 同上，130 条 | 同上 | 69、69、8 |

先前断言随之改的：总是 500 的上限加了一个批尾探测（`批数 + 1 + 64 + 1`），总是 413 的上限是 `批数 + 64 + 3`。**没有处理的**：429 没有 `Retry-After` 时只是下一轮再来；`Retry-After` 在进程内（重启后清零）。


**D93：R703 到 R707**（`tests/integration/embed_vectors_test.go`），2026-12-09。先写测试：**R703 对着原来的回填红**（20 条新行，回填拿走 20 条、嵌 20 个文本，再加投影又 20 个）；R705 一开始就绿（换身份本来就重嵌，测试把它钉住）；R706、R707 对着当时的代码绿，所以用三处植入的错来证明它们能红：①一批整批写回之后把第一、第二个向量对调（`search.go` 的 `copy(vecs[from:to], got)` 之后）——48 个子测试红；②逐条发时把向量写到下一个下标（`vecs[i] = one[0]` 改成 `vecs[min(i+1, to-1)]`）——30 个子测试红；③回填写块时用 `vecs[i]` 而不是 `vecs[len(mem)+i]`（`embed.go`）——11 个子测试红，都是混合场景，只有记忆或只有块时下标相同、测不出，所以混合场景是必要的。每处还原后全绿。实现之后，**逐行删掉那一处控制**：R703（跳过未处理事件的条件换成恒假）红；R704（去掉“等待超过缓冲期”的条件，事件永远挡住行）红（“回填把事件卡住的行留下了”）。**其它已有测试随之改的**：许多测试在“没有嵌入器时写入、之后直接跑回填”，那些行都有未处理的投影事件，现在回填会让给投影，所以测试的环境把 `ProjectionGrace` 设成 -1（关闭），只有 R703、R704 用缺省值。**全套**：集成测试（PostgreSQL 17，一个容器，`-race`）通过，`go test -race ./...` 通过。**平台一侧**：嵌入镜像升到 TEI 1.10.1，配置里的身份加 `+tei1.10`，升级顺序与重嵌的耗时见平台 RUNBOOK（“嵌入服务升到 text-embeddings-inference 1.10.1”）；顺序是先换嵌入服务、后改 CMI 的身份，反过来会把 1.9.4 算的错向量标成新身份。

**D94：R708、R709**（`tests/eval/smoke_test.go`），2026-12-10。R708（每一行都有向量）：把 `embedStored` 里的 `store.ProjectionGrace = -1` 注释掉，`TestSmokeMemoryVectorsAreStored` 红（“0 of 2018 active memory records hold a vector”），`TestSmokeHybridFindsWhatLexicalCannot` 红（0 of 2），还原后绿。R709（混合真的用了向量）：把替身的同义词表去掉，同一个小夹具红（混合什么也没找到），还原后绿。大集的冒烟测试在去掉 grace 之后仍绿，因为它的行在写入时就有向量，回填不起作用，符合预期。

**D95：等原件的版本超期自动撤回（第 5 批）**，2026-12-21，**决策人委托维护方决定**。设计在平台仓库 `docs/adr/cmi-pending-ttl-design.md`。

**为什么**：带 `awaitsOriginal` 写的版本从 `pending` 开始（D77），占一个文档名额和原件的字节（`usageOf` 把它与现行版本一起算，D64），而没有任何东西让它超期：转换失败只结束任务（D64），提交时配额不够是永久失败，转换关着时 PDF、Office 原件被拒而已排队的任务没有 worker，压缩包导入在“写版本”和“存原件”之间崩溃且任务不再恢复时留下没有原件的孤儿（D81）。唯一的出口是写入方或管理者撤回，或擦除。

**规则**：一个 `pending` 版本，**最后一次活动**早于 `now() - pendingTTL`，**并且**没有一个转换任务处在 `running` 且租约未到期，就被撤回；版本在擦除中（`erasure_id` 不为空）的不动。时间只用数据库的 `now()`。“最后一次活动”是这几列里最晚的：版本的 `created_at`，它的转换任务的 `created_at` 与 `finished_at`。**数据里没有“原件存入的时间”这一列**，不新增：一个 `pending` 版本存进可转换的原件时必定排一个转换任务（`putOriginal`，转换关着则 `NOT_CONFIGURED`，文本原件存入即让版本生效），所以任务的创建时间就是原件存入的时间；手动重试（`RetryConversion`）也建新任务。没有把任务的 `updated_at` 算进去：它在插入时就等于 `created_at`，算进去会让“去掉原件存入时间”的移除行测不出来；领用与重试的间隔远小于一周，覆盖的是 `running` 与租约这一项。

**配置** `knowledge.pendingTTL`：缺省 7 天；带单位（整天写 `7d`，其余按 `time.ParseDuration`，如 `36h`），1 小时到 90 天；字面的 `0` 关闭这条规则（缺省不是 0）。严格解析：`7`（没有单位）、`59m`、`91d`、`0s`、`0d`、`1d12h`、`""`、负数、拼写错都让服务拒绝启动。7 天远大于导入租约与转换的重试窗口（6 次尝试），给失败的转换留出手动重试的时间。

**副作用与撤回完全相同**：撤回走成员撤回的同一个内部状态转换 `withdrawVersion`（`revokeDocument` 也调它，只多了成员的授权与 If-Match；清掉重复版本的别名也在里面），状态 `revoked`、`revoked_by = idp-cmi/sweeper`（沿用擦除 worker 的系统主体形式 `idp-cmi/erasure`）、`revoked_reason = pending_expired`，`revision` 加一。审计一条 `knowledge.revoke`，`reason: pending_expired`，主体 `idp-cmi/sweeper`。配额随之释放（`usageOf` 不再数它）。排队的任务被领用时以 “document changed” 失败（现有行为），已领用的任务提交时见到 `revoked` 返回 `ErrNotCommittable`，**撤回的版本不会被激活**。指标 `idp_cmi_pending_expired_total`；每轮有撤回时一行 INFO（`withdrew versions that waited too long for their original`，只写条数）。契约一字节未改（`api/contracts/*`、`api/openapi.yaml`）：`pending → revoked` 本来就存在，契约文字里 `pending` 没有写超时，只在 ADR 与平台 RUNBOOK 里写明。

**在哪里跑**：`Sweep` 的同一个循环（`IDP_CMI_SWEEP`），每轮在 `Sweep` 之后调 `ReapPending`，用 `sweeper` 角色，一个事务，不碰库外的任何东西。`FOR UPDATE OF d SKIP LOCKED`，每轮最多 500 条（`ReapBatch`），被提交、存原件或重试锁着的行这一轮跳过；锁住之后用**新的一条语句**把规则对锁住的行再判一次，再逐行撤回，UPDATE 里硬写 `status = 'pending'`。所有写“活动”的路径（提交、存原件、重试）都先锁文档行，所以锁住之后没有活动能插进来。**迁移 0025**：部分索引 `(created_at) WHERE status = 'pending'`（普通的 CREATE INDEX，不改旧二进制的任何语句，可以在上一个发布还在服务时执行；建索引时 `knowledge_documents` 的写入阻塞几秒，与此前各个索引一样）。

**`sweeper` 角色的权限（P5 的发现）**：此前 `sweeper_docs` 是 `FOR ALL USING (app.role = 'sweeper')`，没有检查：`sweeper` 对 `knowledge_documents` 能读、能改、能插任何一行任何一列。迁移 0025 把它收窄：读；改“现行或等原件的行”到“过期或撤回”的状态（`USING status IN ('active','pending')`、`WITH CHECK status IN ('expired','revoked')`），不能插；再加触发器 `knowledge_documents_sweeper_guard`（只对 `app.role = 'sweeper'` 触发）：只允许 `active → expired` 与 `pending → revoked`（且没有 `erasure_id`），除 `status`、`revision`、`revoked_*`（与触发器自己照管的 `in_force_since`）外任何列不得变。RLS 的 `WITH CHECK` 看不到旧行，所以“哪一个状态到哪一个状态”只能由触发器守。`knowledge_conversions` 给 `sweeper` 一个只读策略（看有没有在跑的任务）。上一个发布的 `Sweep`（`active → expired`，只改 `status` 与 `revision`）仍被允许。**没有改的**：`memory_records` 与 `idempotency_keys` 的 `sweeper` 策略原样（不在这一批）。

**攻击表（先写测试、先跑红，再写实现）**：

| # | 竞态 / 失误 | 防线 | 测试 |
|---|---|---|---|
| P1 | 清理与提交、存原件同时 | 两边锁同一行；清理 `SKIP LOCKED`，锁后再判，UPDATE 只改 `pending`；提交见到 `revoked` 返回 `ErrNotCommittable`（`conversions.go` 的状态检查） | `TestACommitAndTheReaperNeverBothWin`（两个连接、持锁的事务与清理交错，用 `pg_stat_activity` 看清理是否在等锁，不睡等；两个子测试：提交使版本生效、存原件排了任务）；`TestAConversionNeverActivatesAVersionTheReaperWithdrew`（先撤回，后提交） |
| P2 | 原件刚到，清理用旧的创建时间 | “最后一次活动”含任务的创建与结束 | `TestAVersionWhoseOriginalJustArrivedIsKept`、`TestAVersionWhoseJobJustFailedIsKept` |
| P3 | 转换在跑，只是慢 | `running` 且租约有效的任务不撤；租约过了就不保护 | `TestAVersionBeingConvertedIsKept` |
| P4 | 谓词写错，批量撤回现行文档 | 硬写 `status = 'pending'`；触发器再拦一层 | `TestTheReaperTouchesOnlyExpiredPendingVersions`（现行、被取代、重复、过期、已撤回、擦除中的等原件的版本，一个不动，包括 `revision`；审计与 `revoked_*` 的值） |
| P5 | `sweeper` 角色太宽 | 上一节 | `TestTheSweeperRoleCannotChangeAnythingElse`（别的状态、别的列、改租户、清擦除标记、插入、改转换任务都失败；允许的两种与读任务成功） |
| P6 | 配置越界、拼写错 | 严格解析 | `TestPendingTTLIsParsedStrictly` |
| P7 | 擦除进行中 | 谓词含 `erasure_id IS NULL`，触发器再拦 | P4 的表里一行 |
| P8 | 导入恢复时找到被撤回的孤儿 | `findOrphan` 只看 `pending`、`active`，撤回的不会被当成“自己写过的版本”，恢复时写新版本 | `TestAnImportThatResumesAfterTheReaperWritesANewVersion` |
| P9 | 撤回之后同一个库还能写 | `usageOf` 不数 `revoked` | `TestTheQuotaIsFreedWhenAPendingVersionExpires` |
| P10 | 每轮条数无界 | 500 条与 `SKIP LOCKED` | `TestTheReaperTakesAtMostABatch`（批大小可调到 2，断言常量是 500） |

另有 `TestAZeroTTLWithdrawsNothing`（0 与负数什么也不做）与 `TestAWithdrawnPendingVersionKeepsItsOriginalAndItsJobEnds`（原件对象留着，排队的任务以失败结束）。

**移除行（拿掉那一处控制，看到红，还原）**：① 去掉 `status = 'pending'`（选择与 UPDATE 两处）：`TestTheReaperTouchesOnlyExpiredPendingVersions` 红（现行版本被改，触发器以 `the sweeper may only expire an active version or withdraw a pending one (active -> revoked)` 拒绝；没有触发器时这就是静默的批量撤回）。② 去掉对 `running` 任务的保护：`TestAVersionBeingConvertedIsKept` 红（“a running job with a live lease keeps the version: 1, revoked”）。③ 去掉任务的创建时间：`TestAVersionWhoseOriginalJustArrivedIsKept` 红（“got 2”）与存原件子测试红。④ 去掉 `FOR UPDATE SKIP LOCKED` 与锁后的再判（先查后改）：`TestACommitAndTheReaperNeverBothWin` 两个子测试红（“the reaper waited for the row lock”）；存原件的子测试里版本被撤回（“status revoked, wanted pending”）。提交使版本生效的子测试在这一行只红在“等了锁”，因为 UPDATE 里硬写的 `pending` 兜住了结果：三层防线（锁、再判、`pending`）各自独立，这一行只拿掉前两层。

**残余**：原件对象不删（同 D54，对象只在擦除时清除；撤回后删对象另议）；不通知上传者（以后随 KB11 的报告）；`duplicate` 等其他状态不在这一批；7 天内一直有活动（比如每隔几天手动重试）的版本不会被撤回，这是有意的；`memory_records` 的 `sweeper` 策略仍是 `FOR ALL`（不属于这一批）。

**D96：后台角色只留它们用到的权限（第 6 批）**，2026-12-22，**决策人委托维护方决定**。设计在平台仓库 `docs/adr/cmi-background-roles-design.md`。

**起因**：`app.role` 只是一个会话变量，任何能以应用角色执行 SQL 的代码都能设它，所以按角色的策略有多宽，后台任务出错或租户路径里出现注入时就能跨租户波及多大。D95 只把 `sweeper` 在文档和转换任务上收窄了；其余仍是 `FOR ALL`、没有 `WITH CHECK`：`embedder` 能在任何租户插入文档、改正文和可见范围，`converter` 能改已完成任务的 `result_key`，`importer` 能换掉导入的 `zip_key` 或租户，`sweeper` 能读删仍在有效期内的幂等键、改写记忆。

**规则（迁移 0026，不改任何非测试的 Go 语句）**：策略按命令拆开，每个角色只能读它读的、改它改的、删它删的，**没有一个角色能插入**；策略管不到列，每个（表，角色）一个 `BEFORE UPDATE` 触发器列出这个角色可改的列，新加的列缺省不许改（每次写向量都要跑的两个 embedder 守卫把 `NEW` 抄进记录变量、把允许的列填回 `OLD` 的值，再用记录镜像比较 `*<> OLD`；其余用 `to_jsonb(NEW) - 允许的列`），拒绝是 42501，只在该角色下触发（租户路径与迁移属主不受影响）。

| 角色 | 表 | 能做的 |
|---|---|---|
| embedder | `memory_records`、`knowledge_chunks` | 读；改向量与失败标记六列；记忆的非空向量只写给 `active` 且没有 `erasure_id` 的行 |
| embedder | `knowledge_documents`、`tenant_policies` | 只读 |
| embedder | `projection_events` | 读；改 `processed_at`、`attempts`、`claimed_until`、`claim_token` |
| converter | `knowledge_conversions` | 读；只动到期或已死的任务：`queued → running`（`next_attempt_at <= now()`）、`running → running/failed`（`lease_until < now()`）；`result_*` 只能变成 NULL |
| converter | `knowledge_ticket_uses` | 只读、只删已过期的行 |
| importer | `knowledge_imports` | 读；`queued → running`、`running → running/failed`（`lease_until < now()`）、`uploading → failed`（建立超过 1 小时）；`zip_key`、`tenant_id` 等不可改 |
| importer | `knowledge_import_entries` | 没有策略（没有代码在这个角色下碰它） |
| sweeper | `memory_records` | 只见到期的行；只 `active → expired`，`version + 1` |
| sweeper | `idempotency_keys` | 只读、只删超过 24 小时的行 |

**与 D95 的关系**：同一个做法推到其余角色；D95 的 `sweeper_docs_read`、`sweeper_docs_update`、触发器与 `embedding_probe_references` 一字未改。D95 里“`memory_records` 的 `sweeper` 策略仍是 `FOR ALL`”这条残余由本条消除。

**pgvector**：`memory_records`、`knowledge_chunks` 的守卫按名字排在维护 `embedding_v` 的触发器之前，所以副本只随数组变；直接写 `embedding_v` 的语句被拒。改这两个触发器的名字时要保持这个先后。

**升级与回退**：上一个发布的副本还在服务时可以执行迁移（它的语句逐字节不变，仍被允许，已在运行的副本照常工作）。但上一个发布的副本一旦**重启**就拒绝启动（`postgres.Open` 要求库版本恰好等于二进制自带的版本，本仓库每个迁移都如此），所以迁移后要尽快滚动完；**退回上一个二进制需要恢复数据库**。迁移在一个事务里对换策略的表短暂取 `ACCESS EXCLUSIVE` 锁，挑空闲时段执行。

**残余**：`embedder` 仍能读所有租户的记忆、块、文档（它的工作就是读正文算向量；要去掉得让嵌入按租户跑）；仍能改任何租户的向量与失败标记；块上“向量只写给现行文档”仍靠语句自己的条件（D80），触发器不查父文档；`sweeper_docs_read` 仍能读所有文档（D95）；`converter`、`importer` 只能在别的租户的任务已经死掉、到期或过期（租约过期的 `running`、到点的 `queued`、超过 1 小时的 `uploading`；导入的 `queued` 随时算到期）时认领它或判它失败，这就是它们的工作；`embedding_probe_references` 不动。

**开销（本机实测，一个事务里 1000 个块的向量写回，1024 维；机器上有别的负载）**：三次取中位数，PostgreSQL 17 无守卫 265 ms、整行转 jsonb 的守卫 493 ms、记录镜像比较 289 ms；带 pgvector 170 / 260 / 202 ms。复测取七次中位数：264 / 489 / 217 ms 与 164 / 265 / 151 ms。整行转 jsonb 慢六成到九成，所以两个每次写回都跑的守卫用记录镜像比较，与无守卫的差别在测量波动之内（首轮 +9%、+19%，复测不高于无守卫）。

**测试（`tests/integration/background_roles_test.go`，先写、先对着 0025 跑红）**：每次尝试用应用的登录角色，事务里 `app.tenant_id` 是租户 A、`app.role` 是被试角色、目标是租户 B 的行；拒绝只认“0 行”或 42501。`TestTheEmbedderRoleCannotInsertKnowledge`、`…CannotChangeContent`、`…CannotGiveAVectorToARecordThatIsGone`、`…CannotRewriteAProjectionEvent`、`TestTheSweeperRoleTouchesOnlyRecordsThatAreDue`、`…SeesOnlyIdempotencyKeysPastTheirWindow`、`TestTheConverterRoleCannotRewriteAConversion`、`…CannotFailAJobThatIsStillLeased`、`TestTheImporterRoleCannotFailAnImportThatIsStillLeasedOrStillUploading`、`…DeletesOnlyExpiredTicketUses`、`TestTheImporterRoleCannotRewriteAnImport`；`TestTheBackgroundRolesStillDoTheirWork` 用真实的 store 函数确认每条后台路径仍改到行。

**移除行（拿掉那一处控制，看到红，还原）**：① `embedder_docs` 恢复 `FOR ALL`：插入与改内容两个测试红；② 去掉 `memory_records` 的 embedder 触发器：改内容与“已不在的记录”两个测试红；③ 去掉 `projection_events` 的触发器：改事件的测试红；④ 去掉 `sweeper` 策略的时间条件：到期记录与幂等键两个测试红；⑤ 去掉 `knowledge_conversions` 的触发器：转换任务的测试红；⑥ 去掉 `knowledge_imports` 的触发器：导入的测试红；⑦ 去掉 converter 守卫里的租约条件：“仍在租约内的任务”测试红；⑧ 去掉 importer 守卫里的租约条件：“仍在租约内或仍在上传”测试红。

**D97：同一个二进制的三种运行形态（第 20a 批，执行 D60 的“先拆进程”）**，2026-12-22，**决策人委托维护方决定**。设计在平台仓库 `docs/adr/cmi-two-run-forms-design.md`（第 6 节优先）。没有迁移，契约与 HTTP 接口不变；`deploy/kubernetes` 的清单这一批不动，仍跑 `serve`。

**决定**：用子命令，不用环境变量：`idp-cmi api` 只跑接口，`idp-cmi worker` 只跑后台工作，`idp-cmi serve`（缺省）仍是两者合一。理由：平台的叠加层整个替换 ConfigMap 的 `/data`，变量会在那里丢掉；放进共用的 ConfigMap 又会传给 worker；子命令写错直接启动失败（`unknown command`）。

**哪个形态起什么、接什么，只写在一处**：`cmd/idp-cmi/forms.go` 的表。`run`（`main.go`）先接线、后起循环（循环看不到还在布置的 store），每起一样都问这张表；启动日志一行 `run form`，字段 `form`、`started`、`wired`、`notConfigured`。

| 起的 | `serve` | `api` | `worker` |
|---|---|---|---|
| `api`：对外的 HTTP 接口 | ✓ | ✓ | |
| `query-endpoint-probe`：查询端点的探测（D59；解析读它的内存状态） | ✓ | ✓ | |
| `originals-gate`：对象存储的门（唯一把“可达”设上的地方） | ✓ | ✓ | ✓ |
| `expiry-sweep`：过期清扫、等原件的版本超期撤回（D95） | ✓ | | ✓ |
| `conversion-and-file-endpoint`：转换的 worker、票据清理、摄入沙箱的文件端点（D61 到 D70） | ✓ | | ✓ |
| `archive-import`：压缩包导入的 worker 与它的清扫（D81） | ✓ | | ✓ |
| `projection-and-backfill`：投影与回填两个循环（D26、D79） | ✓ | | ✓ |
| `consolidation-timer`：定时整合（D15） | ✓ | | ✓ |
| `connectors-and-erasure-purge`：连接器同步与入库、擦除清理（D16、D20，同一个定时器） | ✓ | | ✓ |

| 接的（不起循环） | `serve` | `api` | `worker` |
|---|---|---|---|
| `token-verifier` | ✓ | ✓ | |
| `query-embedder` | ✓ | ✓ | |
| `conversion-settings`：上传据此排转换任务；没配原件存储时三种形态都拒绝启动 | ✓ | ✓ | ✓ |
| `document-embedder`：写记忆时的向量；投影与回填 | ✓ | ✓ | ✓ |
| `consolidator`、`ingester`：接口里是手动整合、手动同步，worker 里是定时器 | ✓ | ✓ | ✓ |

知识库的设置与配额（D55、D56）三种形态都设。文件端点与转换 worker 是一行，不分开起：两者之间只有数据库、对象存储和密钥。

**worker 的探针**：`worker` 没有对外的监听，`/healthz` 与新的 `/readyz`（查数据库，3 秒）在指标监听（`IDP_METRICS_LISTEN`）上；这个地址为空或绑不上，`worker` 拒绝启动，运行中监听停了就退出。`serve` 与 `api` 照旧：为空就没有，绑不上只在标准错误写一行，另外也有 `/readyz`。停止时 `worker` 最多等循环 20 秒，被切断的由租约到期后接着做。

**指标**：原来在接口的处理器里注册的那些（投影积压、`idp_cmi_db_up`、探测失败的计数、等对象存储的擦除）挪到 `internal/storemetrics`，三种形态都注册，数都来自数据库，所以各进程一致。新增 `idp_cmi_run_form{form}` 恒为 1，告警用它看少了哪一种（`absent(idp_cmi_db_up)` 会被还活着的那个掩盖）。`worker` 构造嵌入器时不带查询端点：不导出 `idp_cmi_query_endpoint_state`、`idp_cmi_query_endpoint_probes_total`，也不导出 `role="query"` 的最近成功时间（否则永远是 pending 与 0）。

**“在等对象存储的擦除”改从数据库得出**：原来是进程内存里的一张表，谁试过谁知道，别的进程做完了它也不知道。库里原有的字段分不出“等存储”与“存储拒绝”，也没有开始等的时间（`at` 每次重试都变），所以清理在存失败的域时往 `erasures.domains`（jsonb）里那个域多写一个 `waitingSince`：第一次等的时间，重试时保留，成功或真正失败时去掉。**不是迁移**：列没变，上一个发布的二进制忽略这个键；擦除接口不显示它。`erasures` 只有租户自己的策略，所以按租户逐个绑定，在一个事务的一批语句里数完；查不到时不导出，不给假的 0。

**测试**：`cmd/idp-cmi/forms_test.go`（表与启动器）；`tests/integration/run_forms_test.go` 编译真正的二进制（带 `-race`）、用真实的 PostgreSQL 与替身跑起来：`TestTheAPIAndTheWorkerShareTheWork`、`TestServeStillDoesEverything`、`TestTheWorkerNeedsItsMetricsListener`、`TestTheAPIRefusesConversionWithoutOriginals`；`tests/integration/waiting_erasures_test.go`；`internal/observability/listener_test.go`。

**移除行（在隔离的副本里拿掉那一处控制，看到红）**：① `api` 去掉 `conversion-settings`：上传 PDF 得 NOT_CONFIGURED；② `api` 去掉 `document-embedder`：“the memory was written without its vector”；③ `api` 去掉 `consolidator`、④ 去掉 `ingester`：手动整合、登记连接器得 503；⑤ `api` 去掉探测：查询一直不到查询端点；⑥ `api` 去掉门：上传一直“not reachable”；⑦ `worker` 去掉门：转换与导入做不完；⑧ `api` 也起文件端点：只有 `api` 时就转换了、文件端点应答 401、`worker` 起不来；⑨ `worker` 不要求指标监听：没有地址、地址被占时都跑起来了；⑩ `worker` 带查询端点构造嵌入器：导出了 `query_endpoint_state`；⑪ 不为每种形态登记 store 的指标：`worker` 没有积压指标；⑫ 不写 `waitingSince`：两个进程都是 0；⑬ 每次重试都重设时间：等待时间归零；⑭ 真正失败时不去掉标记：仍算在等。①到⑨另有表的单元测试红。以上除 ⑨ 与 ⑫ 到 ⑭ 外都红在 `TestTheAPIAndTheWorkerShareTheWork`

**顺带修正**：指标在启动中被抓取时，登记表的读写原来没有互斥（会使进程崩溃），现在先在锁里复制；`idp-cmi listening` 一行的 `tls` 原来在服务启动之后才读，与它竞争。

**残余**：`embedding.query`、`rerank` 等节的密钥文件在装载配置时就读，所以 `worker` 用同一份配置文件时也要挂上它们；文件系统连接器（开发用）的目录两种形态都要挂：手动同步在 `api` 里列目录，取文件在 `worker` 里；告警规则与 Kubernetes 清单在第 20b 批改（D98）。

**D98：两种运行形态各一个 Deployment（第 20b 批，落实 D97 的部署）**，2026-12-22，**决策人委托维护方决定**。设计在平台仓库 `docs/adr/cmi-two-run-forms-design.md`（第 6.2 节）。没有迁移，契约与 HTTP 接口不变。

**清单（`deploy/kubernetes`）**：Deployment `idp-cmi` 跑 `api`（2 副本，`component: cmi`，探针走接口端口）；新的 `idp-cmi-worker`（`worker.yaml`）跑 `worker`（1 副本，`component: cmi-worker`，探针 `/readyz`、`/healthz` 走指标端口的明文 HTTP，不写 `scheme`：叠加层给接口探针换 `scheme` 的补丁不能打到它）。Service `idp-cmi` 只选接口。策略 `cmi` 一条不减；新的 `cmi-worker` 入站只有指标，出站是数据库、模型、原件、可观测性，没有身份系统（它不验令牌）。转换要的端口、票据密钥、客户端密钥、系统网关与令牌端点由叠加层只加给 worker，组件清单里不声明 `ingest` 端口。两者的内存请求与上限不变（先拆开，量过再调）；导入的两个预算各归各的形态。

**worker 与接口共用 ConfigMap，但不挂它不读的文件**：考虑过三种做法。① 共用并照样挂上 TLS 与身份 CA：worker 就拿着它用不到的服务器私钥，不取。② 给 worker 单独的 ConfigMap：两边必须一致的设置（原件的桶、配置文件）会各写一份，而且平台的叠加层整个替换 `/data`，忘了替换第二份时 worker 会拿着样例设置跑起来，没有报错，不取。③ **取**：共用 `idp-cmi-env`，worker 在自己的 `env` 里把 `IDP_CMI_TLS_CERT_FILE`、`IDP_CMI_TLS_KEY_FILE`、`IDP_IDENTITY_CA_FILE` 置空（`env` 盖过 `envFrom`，空值等于没设）。清单测试按容器最终得到的环境核对：点名的文件都挂上，不挂的不点名。

**告警（`deploy/observability`）**：`IdpCmiMetricsMissing` 从 `absent(idp_cmi_db_up)` 改为 `absent(idp_cmi_run_form{form=~"api|serve"})`：原来只要另一种形态还在就不响。新增 `IdpCmiWorkerMissing`（10 分钟，critical）。`IdpCmiProjectionBacklog` 取 `max`：各进程的数来自数据库、彼此相同，原来每个进程报一条。规则要在两种形态都换成新发布之后再上（D97 之前不导出 `idp_cmi_run_form`）。

**顺带修正：需要令牌的路由在请求指标里都记成 `unmatched`**。mux 把匹配到的路由写在它收到的那个请求上，而 `authenticate` 交给它的是带身份的副本（`WithContext`），外层的指标与跟踪读的是原来那个。于是 `IdpCmiResolveSlow`（`route="POST /v1/context/resolve"`）从来不会响，跨度名带着原始路径。改为路由之后把 `Pattern` 写回外层的请求。没有令牌或没有匹配的请求仍是 `unmatched`。测试：`internal/api/stack_test.go`（真实的一整层，先红）；`tests/deploy` 核对规则里点名的路由在接口里确实有；`alerts_test.yaml` 有一条解析变慢时会响的用例。

**次序**：先 worker（连同两侧为它放开的策略，旧 pod 原有的放行留着），再文件端点的 Service，再接口，最后收掉只给旧 pod 的放行；倒回来反着做。在一次性集群上走过一遍（第一步起一直有 PDF 在上传）：换过去再换回来，68 份转换全部成功，都只用了一次尝试。

**集成测试的时间**：运行形态的测试在 CI 上一共约 20 秒，第 20a 批那次多出的三分钟主要是那台运行器慢（同样的测试 356 秒对 537 秒）；最费时的是错误矩阵、建库与等磁盘。测试用的 PostgreSQL 用完即弃，改为不等落盘（Makefile 的 `PG_FLAGS`）；每个测试的库从一个迁移好的模板库复制，不再各跑一遍迁移；错误矩阵的 138 行各有自己的库，改为四行并行；运行形态的测试把循环间隔从 200–300 毫秒缩到 100 毫秒（“只有接口时什么都不做”仍等十个间隔），并且只在不带 pgvector 的那一轮跑（它们不依赖向量列）。

**残余**：`knowledge.conversion.tokenCaFile` 若指向身份 CA，叠加层要自己给 worker 挂上；一个 worker 停着时后台工作就等着（不在成员的请求路径上），要两个就改副本数，并把 `conversion.concurrency` 按副本数分。

**D99：告警规则做到它们自己说的事；数据库出错不答成“没有登记”（第 28 批）**，2026-12-23，**决策人委托维护方决定**。设计在平台仓库 `docs/adr/cmi-alerts-design.md`（v2，经独立复核）。没有迁移，契约不变，Kubernetes 清单不变。

**数据库出错不是“不存在”（会丢数据的一处）**：写入记忆时查来源，`getSource` 的任何错误原来都答成 409 `CONFLICT`“source … is not registered”。idp-host 把不是“主体正在擦除”的 409 当成已经写过、不重试，所以那一条查询上连接断了，这条记忆就悄悄丢了。改为只有查无此行才是 409，别的错误原样返回（5xx，idp-host 会重试）。登记连接器、建知识库、写文档时查来源是同样的写法，一并改了（查来源的四处调用现在一致）。同一个文件里还有一处同样的写法一并改了：带 `If-Match` 的撤回，查版本出错时原来答 404“没有可撤回的记录”。

**可用率与流量只算调用方的请求**：探针（`/healthz`、`/readyz`）、`/version` 与没匹配上路由的请求（401、404）从所有 SLO 记录规则里排除。探针打在业务端口上，两个副本约 0.5 次/秒：它们自己就把流量下限（0.05 次/秒）撑住，又冲淡每一次失败；数据库断开时 `/readyz` 的 503 还与 `IdpCmiDatabaseDown` 重复。`IdpCmiErrorBudgetBurnSlow` 的下限改用同一小时的流量（新的记录规则 `idp_cmi:requests:rate1h`）：去掉探针后，一阵一阵的流量在两阵之间低于 5 分钟的下限，`for: 30m` 每次被打断，全部失败也不触发。还没有过 5xx 是 100%，这一小时没有请求是没有值。

**写入的结果，一个请求计一次，按最后答了什么**：`idp_cmi_memory_writes_total` 原来只在落库那一步计数，在它之前被拒的（未知字段、不是成员、被策略拒绝、键被重用）和那之前的数据库故障都不在里面，落库时的数据库故障则记成 `rejected`。现在在两个写入路由外面的一层计数（`internal/api/writes.go`），结果多了 `failed`（5xx）；`rejected` 是除配额与限流之外的所有 4xx，包括没有写入角色的调用方（403）；处理器 panic 记 `failed`（这两种设计里没有点名，按“其他 4xx”与“其余”归类）；重放、中途离开的调用方、没有有效令牌的请求不计。六种结果从启动起就以 0 导出：序列随第一次计数才出现时从 1 开始，`rate()` 与 `increase()` 看不到那一次，进程启动后的第一次拒绝从来不会报。

**两种原来算错的请求**：调用方中途离开（请求自己的上下文被取消，而且错误就是它）答 499、不记错误日志，原来是 500；问策略决定点时离开也是，原来是 503 `PDP_UNAVAILABLE`；请求体发到一半断开也是（先把请求体整个读完的路由：写记忆、写文档），原来是 400 并记成 `rejected`。请求体有错而调用方还在，仍是 400；发得太慢、撞上服务器自己的读超时，也仍是 400（`net/http` 这时同样取消请求，所以要分开看）。服务自己的超时仍是 5xx。处理器 panic 原来哪里都不计，现在按 500 计在它的路由上，再原样抛出；`authenticate` 把路由写回外层请求的那一行也要在 panic 时执行，否则它记成 `unmatched`，正好被规则排除。

**数据库挂住时抓取仍答得出**：一次抓取里从数据库读的五个量，原来各问各的、各等 2 秒，数据库不应答时合计 10 秒（量过），等于 Prometheus 缺省的抓取超时：整次抓取失败，触发的是“没有 API”而不是“没有数据库”。现在五个量来自同一次询问、共用一个 2 秒的期限，结果用 1 秒（`internal/storemetrics`）；数据库不应答，`idp_cmi_db_up` 是 0，另外四个没有值；它应答了却锁着表，也在期限内答完。只缓存探测结果的做法代码不更少，而且管不到后一种。

**测试**：`tests/integration/lookup_errors_test.go`、`tests/integration/write_outcomes_test.go`（逐种情形断言六个计数器各自的增量；调用方在插入等锁时离开）、`tests/integration/waiting_erasures_test.go`（锁着的表）、`internal/api/writes_test.go`、`internal/observability/metrics_test.go`、`internal/storemetrics/storemetrics_test.go`（只接受连接、不应答的监听）、`tests/deploy/alerts_test.go`（每条告警都有触发与不触发的用例；规则里点名或排除的每条路由接口里都有）、`deploy/observability/alerts_test.yaml`（CI 用 promtool 跑）。

**残余**：写在 `deploy/observability/README.md` 的 “Known limits”。做这一批时发现带 `Idempotency-Key` 的记忆写入重试会写出第二条，由 D100 解决。

**D100：记忆写入与它的幂等键一起提交（第 29 批）**，2026-12-23，**决策人委托维护方决定**。设计在平台仓库 `docs/adr/cmi-idempotency-design.md`（v2，经独立复核）。没有迁移，契约与 Kubernetes 清单不变。

**原来的洞（D19 起）**：查键、写入、存键是三个事务。写入提交之后键没存成（数据库出错，或调用方恰在那时超时离开），用同一个键重试查不到键，`POST /v1/memory/records` 再写一条；同一个键的两个请求同时到，两个都写，`ON CONFLICT DO NOTHING` 把它盖住。idp-host 正是超时后带同一个键重试。

**做法**：`POST /v1/memory/records` 与 `POST /v1/memory/facts` 带键时，在一个事务里（显式 `READ COMMITTED`）依次：按“租户、写入者、键”上咨询锁（两个整数的形式，类别 72096；别处的咨询锁都是单个 bigint，两种形式的键空间不相交）；锁到手之后用单独一条语句查键；写入；用普通的 `INSERT` 存键；提交。出错、调用方离开、提交失败、应答不是 2xx，都整个回滚，键没有用掉。存键撞了主键（旧版本的副本不上锁，先存了键）就把整个事务重做一次，这回查得到，重放；再撞按服务出错答 5xx，绝不答 409（idp-host 把 409 当“已写过”）。

**写入只能在这个事务里**：`postgres.MemoryTx` 是写记忆与事实的唯一入口，只在 `WriteMemory`（没有键，自己一个事务）与 `WriteMemoryOnce`（带键）的闭包里拿得到；`Store` 上原来导出的 `CreateMemory`、`UpsertFact` 去掉了，漏改一处编译不过，而不是悄悄在第二条连接上自己提交。考虑过把事务放进上下文、由 `InTenant` 认出来：闭包里忘了换上下文照样能编译，洞原样回来，不取。

**文档的两条路由由 D101 并进来**：`createDocument` 在主事务之前调嵌入端点，而任何事务不得跨过一次嵌入调用（D80），所以这一批没有做，它们当时仍是三个事务。当时实测：文档已提交、键没存成时，同一个键重试在两条路由上都写出同一个 `uri` 的第二个版本（正文相同，答 201）。

**当时记下、由 D101 改掉的**：`insertMemory` 在事务里调嵌入端点（一条短文本），写记忆、写事实、归并、共享都是，不合 D80；键的锁也在这段时间里被持有。

**测试**：`tests/integration/idempotency_test.go`，两条路由各跑一遍：键存不成、存键时调用方离开（等那个后端消失再数）、同键并发（从 `pg_locks` 看第二个等的是键而不是表，并且重放之前没有写过；数据库缺省隔离级别是 `REPEATABLE READ` 时也一样）、别的副本先存了键、连撞两次、应答不是 2xx、连接池只有一条连接、被拒后同键重来、`unchanged` 的重放、两个租户、等锁时离开、提交失败、过期；文档的两条各一条重放。

**移除行（逐条拿掉，看到红，恢复）**：去掉锁；去掉锁并加回 `ON CONFLICT DO NOTHING`（两条记录）；只加回 `ON CONFLICT DO NOTHING`；去掉重做；查键挪到上锁之前、或并进同一条语句；不写隔离级别；锁换成单个 bigint 的形式；非 2xx 不回滚；第二次相撞答 409；写入里多拿一条连接；在事务之外写（编译不过）。只去掉锁时记录仍是一条（主键与重做兜住），红的是等待的对象与多余的写入。

**残余**：写在 `deploy/observability/README.md` 的 “Writes under an `Idempotency-Key`”：新旧副本并存（升级与回滚）时的窗口、凭空消失的节点占着锁、擦除之后迟到的重试、限流先于重放、以前写下的重复不清。

**D101：写入不在事务里等嵌入端点；文档与它的幂等键一起提交（第 30 批）**，2026-12-23，**决策人委托维护方决定**。设计在平台仓库 `docs/adr/cmi-embed-outside-tx-design.md`（v2，经独立复核）。没有迁移，契约的模式与 Kubernetes 清单不变。

**原来**：D80 的规则是任何数据库事务都不得跨过一次嵌入调用，而写记忆、写事实、归并、共享都在自己的事务里调嵌入端点：端点一慢，事务、连接、键与事实的锁就一直开着；`/readyz` 与 `idp_cmi_db_up` 用的是同一个连接池，池被占满读起来就是“数据库断了”。文档的写入与它的幂等键是三个事务，重试会写出第二个版本（D100 实测）。

**记忆：先提交，再嵌入。** `insertMemory` 不再碰嵌入端点，只把要嵌入的记录（id、写入时的版本与状态、文本）记在它的写事务 `writeTx` 上；它是 `writeTx` 的方法，而 `writeTx` 只由 `Store.writing` 一处建出来，由它在提交之后统一嵌入（`embedWritten`）。所以新的调用者忘不了这一步，也没法把它放进事务里。回滚的写入不嵌入：它的正文不会发给外部端点。考虑过先嵌入、再开事务：事实要读了库才知道是不是 `unchanged`，而且发出去之前必须先过敏感级别的检查（D29），不取。

**提交之后的那一步不改变应答**：端点失败或太慢、调用方离开、拿不到连接，都只记日志，向量由投影补；行上也不记失败（记了，回填就会跳过它）。写入一旦提交就答 201、计 `stored` 或 `flagged`，哪怕调用方已经走了；提交之前离开仍是 499、不计。这一步有自己的期限（`embedding.writeTimeout`，缺省 3 秒——比 idp-host 给一次写入的 5 秒短：端点挂住时 idp-host 在放弃之前就拿到应答；设成 5 秒的话它总是先放弃、靠带键的重试拿到重放，每次写入多一次尝试）与名额（同时至多 8 个，满了不等）。正常情况下，写入被应答时它已经有向量，与以前一样。

**写向量的条件**：同一个 id 与版本；状态等于写入时的状态（候选记录写入时就有向量，提升时不入队投影，所以不能写死 `active`）；没被擦除；还没有向量（投影可能先到）；敏感级别仍在租户**现在**的 `externalModelCeiling` 之内，先用 `FOR SHARE` 定住策略行再写。用租户的角色写：embedder 角色不许给非 active 的行写向量（迁移 0026）。同样的上限条件也放进了投影与回填写记忆向量的语句，它们原来只在读的时候查。

**文档：准备与写入分开。** `prepareDocument`（校验、分块、注入扫描、嵌入）不带事务，`insertDocument` 带着调用者的事务，把要读库的检查和写入都做完；它在事务里重读一次上限，文档已经超出就丢掉准备好的向量。带键的写入先不上锁地查一次键（重放不准备、不嵌入），再准备，然后与记忆走同一个函数 `once`：上锁、查键、写入、存键、提交，撞了主键只重做事务、不重做准备。`Store.Idempotent` 删掉了，存键只剩 `once` 一处。没有任何调用者的 `CreateMemberDocumentPendingText` 与 `createDocument` 上没用到的 `pendingText` 参数一并去掉。

**代价**：不带键的 `POST /v1/memory/records` 与共享，调用方在嵌入期间放弃时记录已经存下，重试会再写一条（以前整个回滚）；期限短就是为了让这个窗口小。idp-host 总是带键。

**测试**：`tests/integration/embed_outside_tx_test.go`（嵌入时没有占着的连接，十种写入各一；一条连接也够；应答时有向量；`unchanged` 与重放不嵌入；超出上限的不发出去；嵌入期间每次只变一样东西；策略正在改时等它；端点失败、太慢、名额满；调用方在嵌入期间离开；候选提升后立刻能按语义找到）；`tests/integration/idempotency_test.go` 的每一条现在四条路由都跑。D100 的并发测试原来靠“只嵌入了一段文本”看出第二个请求先写过，改成看 `projection_events` 的序列：它不随事务回退。

**移除行（逐条拿掉，看到红，恢复）**：D100 的三条重做（不写隔离级别；查键挪到上锁之前；查键并进上锁的语句）；嵌入挪回事务里；提交后不嵌入（全部、共享、归并）；回滚的也嵌入；那一步的失败当成写入的失败；超出上限的记忆、文档也发出去；写向量的条件去掉版本、状态、擦除、“还没有向量”、上限，状态写死 `active`，换成 embedder 角色，策略行不定住，不清掉先前的失败，失败记到行上；投影与回填不查上限；没有期限；没有名额；名额不还；文档不重读上限；不先查键；重做时又准备一次；键另开事务；配置没有传到存储，负的期限也接受。

**残余**：写在 `deploy/observability/README.md` 的 “Vectors” 与 “Writes under an `Idempotency-Key`”。当时还有两处，由 D102 解决：块的向量在投影与回填写回时不查上限；投影把刚写入、已经有向量的行再嵌入一次。仍在的：文档在来源、知识库、权限与配额的检查之前就嵌入。

**D102：投影不再嵌入已经有当前模型向量的行；块的向量写回时也查上限（第 33 批）**，2026-12-23，**决策人委托维护方决定**。设计在平台仓库 `docs/adr/leftovers-2-design.md`（v2，经独立复核，第 1、2、7.3 到 7.8 节）。没有迁移，契约与 Kubernetes 清单不变。

**原来**：每次写入都入队一个投影事件，而投影认领之后不看行上有没有向量。D101 之后一条记忆在写入时就有了向量，文档的块更是连同向量一起插入，投影于是把同一段文本再嵌一次：嵌入端点的负载翻倍。

**跳过**：投影判断一行合不合格的两条查询，加上回填选行用的同一句话：`embedding IS NULL OR embedding_model IS DISTINCT FROM 当前模型`。已经有当前模型向量的行就是“不需要嵌入”，走原有的那条路：事件标记完成、计入完成数、不调嵌入端点。没有向量的、别的模型的、向量有而模型不明的，照旧嵌入。没有另读一个布尔（“有向量而且模型相等”）：模型为空时它是 NULL，扫描失败，事件会被悄悄当成“行没了”而完成；移除行里演示了这一点。

**为什么可以跳过**：文本不会原地改。记忆的正文与块的索引文本只有擦除会改，擦除的行本来就不合格；重新转换是删掉所有块、插入没有向量的新块。**以后若加了原地改文本的路径，必须同时清掉向量**，否则没有谁会再嵌入它。

**省的是哪些**：新写入的记忆，以及带着明确的、在上限之内的敏感级别送来的文档的块。转换出来的块、没写敏感级别的文档插入时本来就没有向量，仍由后台嵌入。

**上限**：块没有自己的敏感级别，用它文档的。投影写块的那条语句与 `queueChunkEmbedding`（成功、永久失败、暂时失败三种写入共用）都加上“文档的敏感级别在租户现在的 `externalModelCeiling` 之内”，与 D101 给记忆的那一条同样。`queueChunkEmbedding` 的文本参数不再可空：空的时候会绕过全部条件，而两个调用者本来就都传。

**没有解决、写明的**：两个循环没法把策略行定住再写（embedder 角色对它只读），从一条语句的快照到整批提交之间提交的策略变更仍会漏过，漏下的向量到下一次改策略时清掉。记忆在提交与写上向量之间恰好被投影认领时，仍会嵌两次，两个都是同一段文本的向量。

**测试**：`tests/integration/projection_skip_test.go`（有向量的不再嵌入：行上先放一个记号向量，替身是确定性的，重嵌出来的看不出区别；别的模型与没有模型的照嵌；候选记录不嵌；嵌入期间上限调低，两个循环都不写块的向量，也不记块的失败，各有一个上限没动的对照）。七条现有的测试改成写入时没有向量，否则投影没有东西可嵌：认领、释放、过期、丢了认领、嵌入时没有打开的事务、后台角色、回填卡住时投影照常。

**移除行（逐条拿掉，看到红，恢复）**：记忆、块的新条件各去掉；各写成只看有没有向量；各写成上面说的布尔；候选也投影；投影写块不查上限；`queueChunkEmbedding` 不查上限；不嵌入就完成的不计数；以及那七条测试各自要抓的：不理会别人的认领，认领永不过期，认领不换令牌，失败不释放，投影、回填各开着事务嵌入，丢了认领仍标记事件，delete 事件什么都不清，两个循环并成一个，投影只标记事件而不嵌入。

**D103：缺了一个较早的迁移，`migrate` 就拒绝，并说出是哪个（第 35 批）**，2026-12-25。设计在平台仓库 `docs/adr/leftovers-3-design.md`（第 3 节）。没有迁移，没有改表，契约与 Kubernetes 清单不变。

**原来**：`Migrate` 只看 `max(version)`，从最新的那个之后接着跑。库里先有了 0024，后来才发出来的 0023 就永远不会跑，也没有谁说。到今天为止没有发生过：文件都是按编号的次序加进来的。

**做法**：拿到锁、有了 `schema_migrations` 之后，跑任何迁移之前，把库里已有的编号与内嵌的比：内嵌的里面有编号小于库里最大的、库里却没有的，就返回错误，写明是哪几个文件（`migrations missing from the database although later ones ran: 0020_projection_retired.sql (nothing was applied)`），什么都不跑，可选的 pgvector 设置也不跑。`MigrateUpTo` 是同一个函数，没有缺口的库与以前一样。**不自动补跑**：后面的迁移可能已经改了它要改的东西，由人决定。库里有、程序不认识的编号（旧程序对新库）照旧不管。

**测试**：`adapters/store/postgres/migrations_test.go`（比较的函数逐种情形；内嵌的编号从 1 起连续、不重复，所以漏发一个文件时 CI 就红）；`tests/integration/migration_gap_test.go`（迁移好的库里删掉 0020 的那一行，再删掉最新的那一行，使它也等着跑：两次都按名字拒绝，表里的行与向量列都没有变）。

**移除行（逐条拿掉，看到红，恢复）**：去掉调用；函数总是返回空；等着跑的也算缺；检查放到等着跑的迁移之后；pgvector 设置放到检查之前（只在 `make test-integration-pgvector` 里红，别的服务器上那一步什么都不做）；少一个迁移文件；两个文件用同一个编号。

**残余**：服务启动时的检查没有动，仍只比最大的编号：已经缺了一个的库，服务照常启动，只有 `migrate` 会说。
