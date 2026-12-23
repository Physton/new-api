# 本地分支说明与上游合并指南

> 本文件说明本仓库（`Physton/new-api`）相对上游 `QuantumNous/new-api` 做了哪些改动、怎么实现的，以及以后上游更新时如何安全合并。
>
> 状态基线（2026-12-23 核实）：上次同步合并提交为 `e3d35fc4e`（`git describe --match 'v2.*'` 为 `v2.0.6-15-ge3d35fc4e`），同步点 `69b6fd004`（2026-12-23 合并 10 个上游提交，1 处冲突 `model/channel_cache.go`）；当前上游 `main @ 69b6fd004`，本地落后 0 个提交、领先 31 个提交。数字每次同步后请更新本段与第 4.1 节；第 3 节的文件数按「相对上次同步点」统计，避免上游继续前进时口径漂移。

---

## 1. 本地做了什么

**一句话：给渠道加"命名空间"，让 `a/gpt-4` 这种带前缀的模型名精确路由到指定渠道，而不是在多个同模型渠道之间随机/按权重选。**

### 1.1 解决什么问题

同一个模型名（如 `gpt-4`）往往同时存在于多个渠道（不同上游、不同账号、不同价格）。上游的选路是「分组 + 模型名 + 优先级/权重」，无法表达"这个请求必须走 A 渠道的 gpt-4"。命名空间路由把"选哪个渠道"变成模型名的一部分：

- 客户端请求 `a/gpt-4` → 只命中注册了 namespace `a` 的渠道
- 发给上游的模型名是 `gpt-4`
- 计费按 `gpt-4` 的倍率
- 日志同时记录 `a/gpt-4`（请求）与 `gpt-4`（计费）

### 1.2 行为契约

| 场景 | 行为 |
| --- | --- |
| `a/gpt-4`，`a` 已注册 | 拆分：namespace=`a`，上游模型=`gpt-4` |
| `a/provider/model` | 只按**第一个** `/` 拆分，上游模型=`provider/model` |
| `meta/llama-3`，`meta` 未注册 | 不拆分，按普通模型处理（保护原生带斜杠模型名） |
| `a/`（空前缀模型） | 不拆分，按普通模型处理 |
| 对外模型列表 | 出现 `a/gpt-4`，`owned_by=a`、`root=gpt-4`；普通模型排在带前缀模型之前 |
| 渠道不可用 | 直接失败（503），**不回退**到其他同模型渠道、**不重试** |
| 会话亲和 | namespace 请求**跳过**亲和粘滞 |
| 计费 | 用去掉前缀的 `gpt-4` |
| 日志 | `model_name=gpt-4`，`requested_model=a/gpt-4` |
| namespace 唯一性 | 全局唯一，写渠道时校验；格式 `^[a-z0-9_-]+$`，自动转小写 |

### 1.3 关键设计取舍

1. **复用 abilities 表**，不新建路由表：把渠道能力复制一份 `{namespace}/{model}` 行，选路/鉴权/分组过滤全部走既有逻辑，不绕过任何检查。
2. **只在"已注册 namespace"时拆分**：避免把 `meta/llama-3`、`deepseek/deepseek-v4-flash` 这类正常模型名误判。
3. **指针字段**：`Namespace *string`、`NamespaceEnabled *bool`，避开 GORM `default:true` 在不同数据库下的归一化差异，nil 即"未启用"。
4. **钩子式改造**：尽量不改上游函数体，只在末尾加一行钩子（`AddAbilities`/`UpdateAbilities`/`InitChannelCache`/`Distribute`），降低以后合并成本。
5. **双模型名贯穿全链路**：`RoutingModel`（选路用，保留前缀）与 `OriginalModel`（计费/上游请求体用，去前缀）。

---

## 2. 实现详解

### 2.1 数据模型（`model/channel.go`）

```go
Namespace        *string `json:"namespace" gorm:"type:varchar(64);index"`
NamespaceEnabled *bool   `json:"namespace_enabled"`
```

配套方法：

- `GetNamespace()`：nil 安全，返回字符串
- `IsNamespaceEnabled()`：nil 视为 false
- `SearchChannels(keyword, group, model, namespace, idSort, ...)`：多一个 `namespace` 参数，非空时 `namespace LIKE %kw%`（注意 `*string` 为 NULL 时 LIKE 不匹配，正是期望行为）
- 迁移：`model/main.go` 的 `AutoMigrate(&Channel{})` 自动加列，无需手写 SQL

校验在 `controller/channel.go` 的 `validateChannel`：

- `NormalizeNamespace`：`strings.ToLower(strings.TrimSpace(...))`
- 启用时：非空 + `^[a-z0-9_-]+$`
- `model.ValidateNamespaceUniqueness(ns, excludeId)`：`namespace = ? AND id != ?` 计数，保证全局唯一

### 2.2 能力注册（`model/ability_namespace.go`）

- `GetNamespacedModels()`：返回 `ns/model` 列表；已带本渠道前缀的跳过（防重复前缀）；深层斜杠保留
- `appendNamespaceAbilities(tx, useDB)`：
  - 生成 `(group, ns/model, channelId)` 交叉组合，去重
  - 按 50 条一批 `OnConflict{DoNothing}` 写入，避免重复主键报错
  - 参与调用方事务，失败可回滚
- 挂载点：`AddAbilities` / `UpdateAbilities` **末尾各一行**。这意味着创建渠道、编辑渠道、`FixAbility`、按 tag 编辑、上游模型同步等所有既有路径自动保持 namespace 能力行同步，不需要逐个改调用方。

> 关闭 namespace 后旧行会消失：`UpdateAbilities` 本身是"先删该渠道全部 abilities 再重建"，重建时 `GetNamespacedModels()` 返回 nil，前缀行自然不再写入。

### 2.3 内存缓存（`model/channel_cache.go`）

`InitChannelCache` 里在遍历 `group → model` 时，额外注入 `GetNamespacedModels()` 的结果到 `group2model2channels`。

原因：abilities 表只服务 DB 回退路径；热路径 `CacheGetRandomSatisfiedChannel` 读内存缓存。只写表不写缓存会出现「`/v1/models` 能看到 `a/gpt-4`，但请求报 No available channel」。

### 2.4 请求解析与选路（`middleware/distributor.go`）

在 `getModelRequest` 之后立刻解析：

```go
service.ResolveNamespaceModel(c, modelRequest.Model)
routingModel := common.GetContextKeyString(c, constant.ContextKeyRoutingModel)   // a/gpt-4
originalModel := common.GetContextKeyString(c, constant.ContextKeyOriginalModel) // gpt-4
namespace := common.GetContextKeyString(c, constant.ContextKeyNamespace)        // a
```

- 选路统一用 `routingModel`（传 `RetryParam.ModelName` / `SelectChannelForRequest`）
- namespace 非空时**跳过亲和**（亲和是"同模型粘同一渠道"，namespace 已经钉死渠道，无意义）
- 最后 `SetupContextForSelectedChannel(c, channel, originalModel)`：把 `c.Set("original_model", ...)` 写成去前缀模型，后续重试/计费/请求体都拿到 `gpt-4`

`service/namespace.go`：

- `ParseNamespaceModel(name, registered)`：`strings.Index(name, "/")`，首段必须是已注册 namespace，且剩余部分非空
- `ResolveNamespaceModel(c, name)`：只写 3 个 context key，无返回值，调用点保持一行

`model/channel_namespace.go`：

- `GetRegisteredNamespaces()`：优先扫内存 `channelsIDM`（读锁），内存缓存关闭时回退 `SELECT id, namespace, namespace_enabled`，返回 `namespace → channelId`

### 2.5 禁止回退（`controller/relay.go`）

`shouldRetry` 开头、**在渠道错误分类之前**短路：

```go
if common.GetContextKeyString(c, constant.ContextKeyNamespace) != "" {
    return false
}
```

放在 `types.IsChannelError` 之前是关键：渠道错误默认会触发换渠道重试，晚判断就会被覆盖。

### 2.6 计费与日志

- `relay/common/relay_info.go`：新增 `RelayInfo.RoutingModelName`，在 `genBaseRelayInfo` 里从 context 读
- 计费仍用 `OriginModelName`（已去前缀），只把**日志字段** `RequestedModel` 设为 `RoutingModelName`：
  - `service/quota.go`、`service/text_quota.go`、`service/violation_fee.go`、`service/task_billing.go`
  - `controller/relay.go`、`relay/mjproxy_handler.go`、`controller/channel-test.go`
- `model/log.go`：
  - `Log.RequestedModel string \`gorm:"index;size:128;default:''"\``
  - `RecordConsumeLog` 参数加 `RequestedModel`，为空时回退 `ModelName`（保证老调用点也写入）

### 2.7 对外模型列表（`controller/model.go`）

三处改动，缺一不可：

1. **计费配置过滤要剥前缀**：`HasModelBillingConfig(a/gpt-4)` 会失败，先用 `ParseNamespaceModel` 取 `gpt-4` 再判断，否则前缀模型被静默过滤
2. **`buildOpenAIModel`**：命中 namespace 时设 `OwnedBy=ns`、`Root=upstream`（`Root` 字段加在 `relaykit/dto/pricing.go` 的 `OpenAIModels`，`json:"root,omitempty"`）
3. **排序**：`sortOpenAIModelsByNamespace`，普通模型在前、带前缀模型在后，组内大小写不敏感字典序；OpenAI/Anthropic/Gemini 三种输出共用

### 2.8 管理端前端

| 文件 | 改动 |
| --- | --- |
| `web/src/features/channels/types.ts` | `Channel` 增加 `namespace?`、`namespace_enabled?` |
| `web/src/features/channels/lib/channel-form.ts` | zod：`namespace` 正则校验、`namespace_enabled` 布尔；默认值；`toFormData` 双向映射；关闭时提交 `null` 并清空 |
| `.../drawers/channel-mutate-drawer.tsx` | 高级设置新增 "Namespace Routing" 分区（`ADVANCED_SETTINGS_SECTION_IDS.namespaceRouting`），Switch + Input，带"已配置"高亮与滚动锚点 |
| `.../components/channels-table.tsx` | 新增 `namespace` 列与防抖筛选，搜索请求带 `namespace` 参数（tag 聚合模式同样过滤） |
| `web/src/features/usage-logs/*` | `requested_model` 进 schema；`format` 仅在 `requested_model != model_name` 时暴露；`model-badge` 展示原始请求模型、弹层显示计费模型 |
| `web/src/i18n/locales/*.json` | 7 种语言各约 9 个 key |

### 2.9 测试

- `model/ability_namespace_test.go`
  - `TestNamespaceAbilitiesPreserveSlashInUpstreamModel`：`a/deepseek/deepseek-v4-flash` 不被二次拆分
  - `TestNamespaceChannelSelectionViaMemoryCache`：只写缓存不写表时仍能选中
- `controller/model_list_test.go`
  - `TestListModelsIncludesNamespacePrefixedModelWhenUpstreamHasBillingConfig`：计费过滤剥前缀
  - `TestListModelsSortsBareBeforeNamespaced`：普通模型排序在前

---

## 3. 本地改动清单（59 文件，口径 `git diff --name-only 69b6fd004..HEAD`，等同 `upstream/main..HEAD`）

| 层 | 文件 |
| --- | --- |
| 核心 | `service/namespace.go`、`model/ability_namespace.go`、`model/channel_namespace.go`、`model/ability_namespace_test.go` |
| 数据 | `model/channel.go`、`model/ability.go`、`model/channel_cache.go`、`constant/context_key.go` |
| 请求/选路 | `middleware/distributor.go`、`controller/relay.go`、`service/channel_select.go`（namespace 跳过亲和）、`service/relay_error.go`（禁止回退短路）、`relay/common/relay_info.go` |
| 计费/日志 | `service/quota.go`、`service/text_quota.go`、`service/violation_fee.go`、`service/task_billing.go`、`model/log.go`、`relay/mjproxy_handler.go`、`controller/channel-test.go` |
| 模型列表 | `controller/model.go`、`controller/model_list_test.go`、`controller/model_owned_by_test.go`（`buildOpenAIModel` 多一个 namespace 参数）、`relaykit/dto/pricing.go` |
| 渠道管理 | `controller/channel.go`、`controller/channel_authz.go`（namespace 字段列入非敏感字段）、`relaykit/dto/channel_settings.go`（sync 状态字段） |
| 管理端前端 | `web/src/features/channels/` 的 `types.ts`、`lib/channel-form.ts`、`components/channels-table.tsx`、`components/drawers/channel-mutate-drawer.tsx`；`web/src/features/usage-logs/` 10 个文件（`data/schema.ts`、`lib/format.ts`、`components/columns/common-logs-columns.tsx`、`components/model-badge.tsx` 及 6 个测试） |
| i18n | `web/src/i18n/locales/{en,zh,zh-TW,fr,ru,ja,vi}.json`，另含 `_reports/{fr,ja,ru,vi}.untranslated.json` 4 个未翻译报告 |
| CI | `.github/workflows/{docker-build,docker-image-branch,electron-build,release}.yml` 推 `physton/new-api` 镜像、关闭原生构建 |
| 其它 | `.gitignore` 增加 `/ai`、`web/pnpm-lock.yaml`、本文件 `local_vs_upstream.md` |

---

## 4. 上游这 3 个月改了什么（对本地的直接影响）

上游没有命名空间能力，但**把本地挂过钩子的几个位置重构掉了**：

| 本地钩子 | 上游现状（2026-12-03） | 合并影响 |
| --- | --- | --- |
| `middleware/distributor.go` 内联 pin + 亲和块 | 选路下沉：`service/channel_select.go` 的 `SelectChannelForRequest`（亲和在其 ~334 行）、`CacheGetRandomSatisfiedChannel`；distributor 变薄，只做解析/委派 | 本地钩子要**搬家**，不是解冲突 |
| `controller/relay.go` 的 `shouldRetry` | 迁到 `service/relay_error.go` 的 `DecideRelayRetry`（返回 `PolicyDecision`），`ShouldRetryRelayError` 包装 | 同上 |
| `model/log.go` 内组装日志 | 新增 `service/log_info_generate.go` 统一构造 | `RequestedModel` 要接到新构造器 |
| `InitChannelCache` 注入前缀模型 | 仍在该文件，新增 `channelCacheReloadLock` 与日志文案 i18n | 钩子可保留，注意加锁后的时序 |
| `AddAbilities` / `UpdateAbilities` 末尾钩子 | 函数签名未变；上游在能力查询侧新增 `RoutingMatchModelName` 回退，`FixAbility` 末尾新增 `BumpSyncTopic(SyncTopicChannels)` | 钩子可直接保留；`FixAbility` 会经 `AddAbilities` 自动带上前缀行 |
| 渠道前端抽屉 | 整体重写（+4277/−3767） | namespace 表单区块需按新结构重做 |

上游同期新增了 `pluginkit/`、`tokenkit/`、`pkg/cachex`，以及大量计费/插件能力，和本地功能不冲突，但会放大文本冲突面。

### 4.1 当前冲突面

- 2026-12-23 同步 `69b6fd004`（+10 提交）：`git merge-tree --write-tree` 预演与实合并均只有 `model/channel_cache.go` 一处冲突（上游 #8675 给 `InitChannelCache` 补 group map 的 nil 守卫、abilities/channels 读取失败日志）。解决方式是采用上游新结构（`abilitiesErr`、`model2channels == nil` 时补建并记日志、`append` 免预置空切片），把本地钩子嵌进同一个 group 循环：外层保留本地 `channel.GetGroups()` / `channel.GetModels()` 归一化解析（本地提交 `44954bd30`）与 hoist 的 `namespacedModels`，前缀模型改用同一个 `model2channels` 追加。合并提交 `e3d35fc4e`，合并后领先 31、落后 0。上游这 10 个提交为渠道配置按权限投影并隐藏短密钥（#8735，`controller/channel.go` + 前端 channels-columns/抽屉/表单）、Gemini 按成品图数量结算（#8736）、绑定与登录共用一次性验证码（#8734）、渠道缓存补建 group 映射（#8675）、结算钱包/订阅原子性（#8733）、Linux amd64 无 AVX 启动崩溃（#8732）、订阅退款事务原子性（#8713）、发布前校验插件市场同步、Vidu 1.2.1 水印、阿里语音转写（plugins）。语义复核：`service/quota.go`、`service/text_quota.go`、`service/violation_fee.go`、`service/task_billing.go`、`relay/mjproxy_handler.go`、`controller/channel-test.go` 的 `RequestedModel: relayInfo.RoutingModelName` 全部保留；上游新增的 `channelForReader` 只清空 Key/HeaderOverride/ParamOverride/Setting，`namespace`、`namespace_enabled` 仍在 `channelNonSensitiveFields` 内，列表与详情仍返回命名空间字段；`middleware/distributor.go`、`service/relay_error.go`、`service/channel_select.go` 的钩子未被本轮上游改动触及。
- 2026-12-14 同步分两轮：先合 26 个上游提交（上游 tip `75bc8dcf8`，合并提交 `8ce5168cb`），再合 `65e80c796`（#8639，仅调整 web channel-configuration 测试的 switch 计数，合并提交 `2bf7388c0`），两轮均无冲突。
- 2026-12-19 同步 `014325359`（+4 提交）：`git merge-tree --write-tree` 预演与实合并均无冲突，合并提交 `38f6bd49c`，合并后领先 27、落后 0。上游这 4 个提交为「插件并发/驻留上限/空闲池可配置」（`pluginkit/engine.go`、`pluginkit/meta.go`、`middleware/task_plugin.go`）、「relaykit Chat-to-Responses 接受扁平 custom tools / tool_choice」（`relaykit/relayconvert/internal/toolconv/decode.go`）、「任务路由收集 miss 并透传错误」（#8434，`relay/relay_task.go`、`dto/task.go`）、「豆包视频单张参考图与百炼图片模型映射修复」（#8622，`plugins/tasks/{doubao,alibaba}/plugin.js`）。这些文件与本地钩子无交叠：`relay_task.go` 新增的是插件结构化上游错误（`TaskUpstreamError`），不涉及命名空间选路，`service/task_billing.go` 的 `RequestedModel` 与 `pluginReadScope` 共用 `modelListPolicy` 的可见性规则均未受影响。
- 2026-12-18 尝试同步时，因工作区仅有本文件未提交改动而按规则中止，未 fetch/merge；本轮开始前工作区干净、无未完成的 merge/rebase/cherry-pick。
- 2026-12-15 至 2026-12-17 复查：上游 `main` 一直停留在 `65e80c796`，连续三轮无新增提交，均未合并；冲突面与上一轮相同（见下条），下轮上游前进后需重新预演并更新本节。
- 2026-12-13 同步 `bc4b67acf`（#8616 插件只读 GET 路由，上游改动 35 个文件）：`git merge-tree --write-tree HEAD upstream/main` 预演即报 `controller/model.go` 一处冲突，实合并也只有这一处。上游把 `ListModels` 内联的 token 模型限制与计费可见性抽成 `modelListPolicy` / `requestModelListPolicy` / `allows`，供新增的 `controller/plugin_read.go` 复用；解决方式是把本地命名空间逻辑并入该策略本身——新增 `registeredNamespaces` 字段（在 `requestModelListPolicy` 内 hoist `model.GetRegisteredNamespaces()`）与 `billingName()` 剥前缀，`allows()` 用它判断计费配置，`ListModels` 改为 `policy.allows(modelName)` 并复用 `policy.registeredNamespaces` 驱动 `OwnedBy/Root` 与排序。副作用需知悉：插件本机模型发现（`pluginReadScope`）与 `/v1/models` 现在共用同一套 namespace 可见性规则。
- 2026-12-11 同步 `bdad0460`（#8602）与 2026-12-10 同步 `7572c7598`（#8595）均无冲突。
- 以下为更早一轮（2026-12-04 同步 `5911c8cca`，合并提交 `e791fda99`）的预演清单，冲突已全部解决，仅作历史参考，不代表当前冲突面：
  - **后端核心 6**：`controller/channel-test.go`、`controller/model.go`、`controller/relay.go`、`middleware/distributor.go`、`model/channel.go`、`model/log.go`
  - **Relay/DTO 2**：`relay/common/relay_info.go`、`relaykit/dto/channel_settings.go`
  - **前端 5**：`channels-table.tsx`、`channel-mutate-drawer.tsx`、`common-logs-columns.tsx`、`model-badge.tsx`、`lib/format.ts`
  - **i18n 7**：7 个语言 JSON

上述 2026-12-04 那轮另有 37 个双方都改过的文件**文本可自动合并但语义需复核**（历史数据）：`model/ability.go`、`model/channel_cache.go`、`service/{quota,text_quota,violation_fee,task_billing}.go`、`relay/mjproxy_handler.go`、`constant/context_key.go`、`controller/{channel,channel_authz}.go`、前端 `types.ts` / `channel-form.ts` 等。

### 4.2 语义陷阱（比文本冲突重要）

1. **`ContextKeyOriginalModel` 同名不同义**：本地=去前缀的计费模型；上游=客户端原始请求模型（`relay/common/response_model.go`、task 原渠道回填）。合并后必须逐处确认取的是哪个语义，任务/插件路径尤其危险。
2. **`RoutingModelName` 与上游 `RoutingMatchModelName` 撞名**：后者是去 `@reasoning` 修饰符/gemini thinking 后缀的归一化，与命名空间无关。建议本地后续把 `RoutingModelName` 改名为 `NamespaceRoutingModelName` 之类，减少误读（可选，但推荐）。
3. **上游能力查询的归一化回退**：`GetRandomSatisfiedChannel` / `IsModelConfiguredForGroups` 在精确名无结果时会用 `RoutingMatchModelName` 再查一次。对 `a/gpt-4@high` 这类请求，归一化后仍是 `a/gpt-4`，能命中本地前缀行——这是"恰好正确"，加测试锁住。
4. **日志生成迁移**：只改 `model/log.go` 不够，新链路走 `service/log_info_generate.go`；消费日志、错误日志两条路径都要覆盖 `requested_model`。
5. **重试顺序**：namespace 短路必须放在"渠道错误 → 重试"分支之前，否则渠道故障仍会换渠道。
6. **缓存同步主题**：上游新增 `BumpSyncTopic(SyncTopicChannels)` 机制，本地的能力行变更要确认同样触发刷新（多节点/多进程场景）。
7. **数据库**：三列（`channels.namespace`、`channels.namespace_enabled`、`logs.requested_model`）依赖 `AutoMigrate`，需在 SQLite / MySQL / PostgreSQL 分别验证；`Namespace` 保持指针类型，改成值类型会踩默认值归一化。
8. **错误文案 i18n**：上游后端文案已 `i18n.T` / `common.LogText` 化，本地新增的 `namespace already in use...` 等错误若要面向前端，应补 `i18n` 消息常量（en/zh）。

---

## 5. 以后如何合并上游（操作手册）

### 5.1 原则

- **小步快跑**：每 4–6 周同步一次，别攒到 400+ 提交。
- **保钩子、弃内联**：上游重写过的文件（distributor、抽屉）优先取上游版本，再把本地逻辑以钩子形式重新插入，不要在旧结构上强行解冲突。
- **一次只做一层**：每层合完立即 `go build`，不要全部解完再编译。
- **不确定就回滚**：合并过程随时可 `git merge --abort`，不要在半成品上继续叠改动。

### 5.2 同步前

```bash
git status                     # 工作区必须干净；.workbuddy/ 不提交
git fetch upstream --prune
git log --oneline -1 upstream/main
git rev-list --count HEAD..upstream/main          # 落后多少
git rev-list --count upstream/main..HEAD          # 本地领先多少
```

预演冲突（不改工作区）：

```bash
git merge-tree --write-tree --name-only HEAD upstream/main | head -40
```

建议先打备份点：

```bash
git tag backup/pre-sync-$(date +%Y%m%d) HEAD
git branch backup/main-$(date +%Y%m%d) HEAD
```

### 5.3 开分支合并

```bash
git switch -c sync/upstream-$(date +%Y%m%d)
git merge upstream/main
# 建议解冲突时能看到共同祖先：
git config merge.conflictStyle zdiff3
```

冲突标记语义：`ours` = 本地（含 namespace 逻辑），`theirs` = 上游。

### 5.4 冲突处理顺序

| 阶段 | 内容 | 做法 | 验收 |
| --- | --- | --- | --- |
| 1 | i18n 7 个 JSON | 取上游版本，`cd web && bun run i18n:sync`，再补本地 key | `bun run i18n:sync` 无新增未翻译项 |
| 2 | `model/channel.go` | 保留上游全部改动，重新加两个字段 + 三个方法 + `SearchChannels` 的 namespace 参数 | `go build ./model/...` |
| 3 | `model/ability.go` / `channel_cache.go` / `log.go` | 保留本地末尾钩子；`log.go` 只保留列定义与参数，组装逻辑等第 5 阶段接 | `go test ./model/...` |
| 4 | `middleware/distributor.go` | **取上游版本**，然后：① `getModelRequest` 后插 `ResolveNamespaceModel`；② 选路传 `routingModel`；③ `SetupContextForSelectedChannel` 传 `originalModel`；④ 亲和跳过移到 `service.SelectChannelForRequest` 内用 `namespace != ""` 守卫 | 编译 + 手动请求能选中 namespace 渠道 |
| 5 | `relay/common/relay_info.go` + 日志生成 | 加 `RoutingModelName` 字段与赋值；在 `service/log_info_generate.go` 的消费日志构造里填 `RequestedModel`（空回退 `ModelName`） | `go test ./service/... ./relay/...` |
| 6 | `controller/relay.go` + `service/relay_error.go` | `shouldRetry` 已被 `DecideRelayRetry` 取代：在 `IsChannelError` 之前加 `Action:"stop", Reason:"namespace_pinned"` 分支 | 渠道故障时不换渠道 |
| 7 | `controller/model.go` + `controller/channel.go` | 重贴三处（剥前缀判计费、`OwnedBy/Root`、排序）与渠道校验、namespace 查询参数 | 单测 + `/v1/models` 人工核对 |
| 8 | 前端 | 先 `types.ts`/`channel-form.ts`（多可自动合并），再 `channels-table.tsx`，最后按上游新抽屉结构重做 namespace 区块 | `bun run build && bun run lint` |
| 9 | CI/杂项 | `.github/workflows/*` 保留 physton 镜像配置；`.gitignore` 保留 `/ai` | 触发一次构建 |

### 5.5 前端特别注意

`channel-mutate-drawer.tsx` 上游是整体重写，**不要逐行解冲突**。正确做法：

1. 取上游文件（`git checkout --theirs -- <file>`）
2. 在新结构里重新放：`ADVANCED_SETTINGS_SECTION_IDS.namespaceRouting`、`SubHeading`（`Route` 图标）、`Switch`（`namespace_enabled`）、`Input`（`namespace`）、已配置高亮
3. 复用现有 `form.watch` 与 `t(...)` 文案，确保 7 语言 key 都在

### 5.6 验证清单

```bash
go build ./...
go test ./model/... ./service/... ./middleware/... ./controller/... ./relay/...
cd web && bun install && bun run build && bun run lint
```

手工回归（缺一不可）：

1. `/v1/models` 同时出现 `gpt-4` 与 `a/gpt-4`，后者 `owned_by=a`、`root=gpt-4`，且普通模型排在前面
2. 请求 `a/gpt-4` 只走 A 渠道；停用 A 后返回 503，**不落到** B 渠道
3. 用量日志：`model_name=gpt-4`、`requested_model=a/gpt-4`，计费按 `gpt-4` 倍率
4. `meta/llama-3`（未注册前缀）仍按普通模型走
5. `a/provider/model` 只切第一个斜杠，上游收到 `provider/model`
6. 关闭内存缓存（`MEMORY_CACHE_ENABLED=false`）后，namespace 路由仍生效（DB 回退路径）
7. 关闭渠道的 namespace 开关并保存 → 前缀能力行消失，`/v1/models` 不再列出
8. 第二个渠道启用相同 namespace → 保存报"已被占用"
9. SQLite / MySQL / PostgreSQL 各起一次，确认三列自动迁移成功

### 5.7 回滚与发版

```bash
git merge --abort                      # 合并中
git reset --hard backup/pre-sync-YYYYMMDD   # 合并后发现问题
```

- 本地 tag 体系（`v2.0.x`）与上游 `v1.0.0-rc.*` 独立，合并后按本地规则递增，不要跟上游 tag 对齐
- 同步完成后更新本文件第 1 节基线数字与第 4.1 节冲突清单

---

## 6. 长期维护建议

1. **给本地代码打标记**：所有本地新增/改动处统一用 `// LOCAL PATCH(namespace): ...` 注释，合并时 `grep -rn "LOCAL PATCH"` 即可定位全部钩子。
2. **继续收敛钩子**：目前核心钩子只有 6 处（`AddAbilities`、`UpdateAbilities`、`InitChannelCache`、`getModelRequest` 之后、`DecideRelayRetry` 开头、日志构造）。保持"每个上游函数最多一行调用"，不要往上游函数体里塞业务逻辑。
3. **钩子位置跟着上游走**：上游把 pin/亲和/重试/日志都下沉到 `service/`，本地钩子也应随之迁移；每次同步后检查 `service/channel_select.go`、`service/relay_error.go`、`service/log_info_generate.go` 是否又变了。
4. **合并上游同类能力**：若上游未来实现"模型名前缀/渠道固定路由"，优先迁移到上游实现并删除本地分叉，而不是两套并存。
5. **测试即契约**：第 2.9 节的 4 个测试是本地行为的护栏，合并时不要为了通过编译而删改断言；新增行为先加测试。
6. **同步节奏**：每 4–6 周一次；上游发 `v1.0.0-rc.*` tag 后是较好的同步点（有 tag 便于回退与对比）。

---

## 7. 变更记录

| 日期 | 内容 |
| --- | --- |
| 2026-12-23 | 同步 `69b6fd004`（+10 提交，1 处冲突 `model/channel_cache.go`，合并提交 `e3d35fc4e`，合并后领先 31、落后 0）；验证：`go build ./...`、27 个 Go 包测试（model/service/middleware/controller/relay）、`plugins`/`router` 测试、三个子模块 `GOWORK=off` 构建与 `pluginkit` 测试、`bun run build` 全部通过；`bun run lint` 仍为上游既有 64 warnings / 297 errors；`bun run test` 仍因 `web/node_modules` 里 `.pnpm` 混合布局导致 151 文件 / 1616 用例 `Invalid Chai property` 假失败（与上轮同一环境问题）。更新第 1 节基线、第 3 节口径与第 4.1 节冲突面 |
| 2026-12-19 | 同步 `014325359`（+4 提交，无冲突，合并提交 `38f6bd49c`，合并后领先 27、落后 0，本文件提交后领先 28）；验证：`go build ./...`、27 个 Go 包测试（model/service/middleware/controller/relay）、`plugins`/`router` 测试、三个子模块 `GOWORK=off` 构建与 `pluginkit` 测试、`bun run build` 全部通过；`bun run test` 在干净 bun 安装下 243 文件全通过（主仓库 `web/node_modules` 有 pnpm 遗留会导致 151 文件假失败），`bun run lint` 仍为上游既有 64 warnings / 297 errors。更新第 1 节基线、第 3 节口径与第 4.1 节冲突面 |
| 2026-12-17 | 更新第 1 节基线（本地 `7b738d5d8` / 上次同步点 `65e80c796` / 当前上游 `65e80c796`，领先 25、落后 0）、第 4.1 节复查记录；第 3 节口径不变，仍为 `65e80c796..HEAD` 的 59 个文件（+14472/−179）。2026-12-16、2026-12-17 两轮复查上游均无新增提交，未合并、未验证 |
| 2026-12-15 | 更新第 1 节基线（本地 `2bf7388c0` / 上次同步点 `65e80c796` / 当前上游 `65e80c796`，领先 24、落后 0）、第 3 节口径（改为 `65e80c796..HEAD`，仍 59 文件）与第 4.1 节冲突面；复查上游无新增提交，本轮未合并、未验证 |
| 2026-12-14 | 同步两轮均无冲突：26 个上游提交（合并提交 `8ce5168cb`）+ `65e80c796`（#8639，合并提交 `2bf7388c0`）；`go build`、27 个 Go 包测试、三个子模块 `GOWORK=off` 构建/测试、`bun run build`、`bun run test`（243 文件 / 2983 用例）通过，`bun run lint` 仍为上游既有问题 |
| 2026-12-14 | 更新第 1 节基线（本地 `81c5300b9` / 上次同步点 `bc4b67acf` / 当前上游 `75bc8dcf8`，领先 21、落后 26）、第 3 节清单（53 → 59 文件，口径改为相对上次同步点）与第 4.1 节冲突面 |
| 2026-12-13 | 同步 `bc4b67acf`（+1 提交 #8616，1 个冲突 `controller/model.go`，合并提交 `81c5300b9`）；把 namespace 计费可见性并入上游新的 `modelListPolicy`；`go build`、五包 Go 测试、三个子模块 `GOWORK=off` 构建/测试、`bun run build` 通过，`bun run lint` 仍为上游既有 66 warnings / 145 errors |
| 2026-12-04 | 同步 `080997bf2`（+1 提交，无冲突，合并提交 `7e917d179`）；更新第 1 节基线与第 4.1 节冲突面；`go build`、Go 测试与前端构建通过，前端 lint 失败为上游既有问题（147 错误，上游 CI 未执行 lint） |
| 2026-12-03 | 首次成文：基线 e3e0f4318 / 上游 5911c8cca，落后 418 提交，预演冲突 20 文件 |
