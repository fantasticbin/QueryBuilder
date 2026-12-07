# QueryBuilder 技术点清单

本文对照仓库中的实现，梳理具有教学价值的语言特性、设计模式、查询能力与工程实践，并标注**项目出处**与**理论/社区出处**，便于阅读源码与深入研究。

> 参考入口：`README.md`、`docs/README_zh.md`，以及核心包 `builder` / `core` / `agg` / `middleware` / `util`。

---

## 目录

1. [项目概览](#1-项目概览)
2. [语言与 API 设计](#2-语言与-api-设计)
3. [设计模式](#3-设计模式)
4. [查询能力](#4-查询能力)
5. [工程化能力](#5-工程化能力)
6. [附录：技术点速查表](#6-附录技术点速查表)

---

## 1. 项目概览

**QueryBuilder** 是一个面向多数据源的类型安全列表/聚合查询库：在统一 `Querier[R]` 门面下，为 GORM、MongoDB、Elasticsearch 提供专属 Builder，并配套中间件、缓存、可观测性、游标分页与聚合 DSL。

| 维度 | 说明 | 出处 |
| --- | --- | --- |
| 语言版本 | Go **1.26+**（自引用泛型约束） | `go.mod`；README 安装说明 |
| 模块路径 | `github.com/fantasticbin/QueryBuilder/v2` | `go.mod` |
| 核心数据源 | GORM / MongoDB driver v2 / olivere elastic v7 | `go.mod` `require` |
| 测试与并发 | `testing` + `go.uber.org/mock` + `golang.org/x/sync/errgroup` | `go.mod`；`mock_querier.go`；`util/util.go` |

架构上可概括为：

```text
Querier[R]  ──►  GormBuilder / MongoBuilder / ElasticSearchBuilder
                     │
                     ▼
              builder[B, R]   （公共模板：分页、游标、钩子、中间件）
                     │
                     ▼
           DBProxy + DataSourceAdapter
```

出处：`README.md` 架构图；`builder.go` 中 `builder` 与 `Querier` 定义。

---

## 2. 语言与 API 设计

### 2.1 自引用泛型 / CRTP 风格的链式调用

**定义**  
用「构建器类型自己作为类型参数」约束接口，使基类方法返回**具体子类型**而非接口，从而在无需类型断言的前提下保持流式 API（fluent API）。

**项目中的形态**

```go
type selfBuilder[B any] interface {
    self() B
}

type queryBuilder[B selfBuilder[B], R any] interface {
    selfBuilder[B]
    doQuery(ctx context.Context) ([]*R, int64, error)
    doCursorQuery(...) ([]*R, []any, int64, bool, error)
    cleanupCursorQuery(result *core.CursorPageResult[R], err error)
}

type builder[B queryBuilder[B, R], R any] struct { /* ... */ }
```

例如 `GormBuilder[R]` 内嵌 `builder[*GormBuilder[R], R]`，`SetLimit` 等返回 `B`（即 `*GormBuilder[R]`），可继续调用 `SetFilter`。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `builder.go`：`selfBuilder`、`queryBuilder`、`builder[B, R]` | C++ 的 **CRTP**（奇异递归模板模式，Curiously Recurring Template Pattern）；Go 1.18+ 泛型；Go 1.26 对自引用约束的强化（README 明确依赖） |
| `gorm_builder.go`：`GormBuilder` + `setSelf` | 同上；流式接口（Fluent Interface，Martin Fowler） |

### 2.2 Go 1.23+ Push 迭代器（`iter.Seq2`）与零协程 Pull 状态机（`Cursor[R]`）

**定义**  
同时提供推送（Push）与拉取（Pull）两种流式消费模型：Push 风格使用标准库 `iter.Seq2[V, E]` 成对 yield 值与错误；Pull 风格使用纯状态机 `Cursor[R]`（无后台 goroutine、无 `iter.Pull2` 协程切换开销），支持逐条与按批主动拉取、双流归并、直接读取 `Total()` / `CursorValues()` 与显式 `Close()`。

**项目中的形态**  
- `Cursor[R]`（`cursor.go`）是统一的底层状态机：`Next/Item` 与 `NextBatch/Batch` 共享当前批缓冲（混用时自动交出本批剩余尾部，不丢不重），并在自然 EOF、出错或 `Close()` 时幂等释放资源；nil 与零值接收器均安全。
- `builder.QueryCursor` 延迟委托给 `b.OpenCursor(ctx)`：仅构造 `iter.Seq2` 而不迭代时不会修改构建器状态或触发钩子/申请 PIT，且同一 `Seq2` 可安全重复迭代。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `cursor.go`：`Cursor[R]`、`CursorOpener[R]`、`Next` / `NextBatch` / `Close` | 数据库驱动游标模型（`database/sql.Rows`、`mongo.Cursor`）；有限状态机（FSM）零协程 Pull 迭代器 |
| `builder.go`：`OpenCursor`、`QueryCursor` | Go 1.23 [Range over function / iterators](https://go.dev/blog/range-functions)；Push 复用 Pull 状态机的统一流式架构 |

### 2.3 函数选项模式（Functional Options）

**定义**  
用 `func(*Options)` 配置默认结构体，避免过长的参数列表与布尔值陷阱（boolean trap），新增选项时不破坏既有调用方。

**项目中的形态**

```go
type QueryOption func(options *BaseQueryListOptions)

func LoadQueryOptions(opts ...QueryOption) BaseQueryListOptions { /* 先取默认值，再依次应用各选项 */ }
// WithLimit / WithFields / WithPITID 等选项函数
```

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `option.go`：`QueryOption`、`LoadQueryOptions`、`With*` | Rob Pike / Dave Cheney 推广的「函数选项」（[Functional Options](https://dave.cheney.net/2014/10/17/functional-options-for-friendly-apis)）；Uber Go Style Guide |

### 2.4 泛型结果抽象

**定义**  
用接口统一「列表结果 / 游标页结果 / ES PIT 页结果」，中间件与缓存只依赖 `Result[R]`，不关心底层后端实现。

**项目中的形态**

- `Result[R]`：`GetItems` / `GetTotal` / `GetHasMore` / `GetNextCursorValues` / `GetResultKind`
- 实现：`ListResult[R]`、`CursorPageResult[R]`、`ESPITPageResult[R]`（内嵌游标结果并附加 `PitID`）

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `core/result.go` | 泛型接口；接口隔离原则（ISP）+ 策略统一返回值 |
| `middleware/cache.go`：按 `ResultKind` 序列化 | 同上 |

### 2.5 接口拆分与组合（接口隔离原则，ISP）

**定义**  
把「列表 / 游标 / Explain / Meta」拆成小接口，再组合成 `Querier[R]`，调用方可以只依赖自己需要的能力。

```go
type QuerierList[R any] interface { QueryList(...) }
type QuerierCursor[R any] interface { QueryCursor(...); QueryPage(...) }
type QuerierExplain interface { Explain(...) }

type Querier[R any] interface {
    Use(...) Querier[R]
    // ... setters ...
    QuerierList[R]
    QuerierCursor[R]
    QuerierExplain
    core.QuerierMeta
}
```

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `builder.go`：`QuerierList` / `QuerierCursor` / `QuerierExplain` / `Querier` | SOLID：**接口隔离原则（ISP）**；Go 惯用的「小接口 + 组合」 |
| `cursor.go`：`CursorOpener[R]`、`CursorValueOverlayer` | **可选能力接口（Optional Capability Interface）**：与标准库 `io.WriterTo` / `http.Flusher` 同源，扩展 Pull 游标与游标覆盖能力而不破坏既有 `Querier[R]` / `MockQuerier[R]` |
| `core/meta.go`：`QuerierMeta` | 同上 |

### 2.6 结构体嵌入（组合优于继承，Composition over Inheritance）

**定义**  
通过匿名嵌入复用字段与方法，而非类继承。

**项目中的形态**

- `builder` 内嵌 `queryConfig`、`cursorConfig`、`hookChain[R]`
- `GormBuilder` 内嵌 `builder[*GormBuilder[R], R]`
- `ESPITPageResult` 内嵌 `CursorPageResult`

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `builder.go`；`gorm_builder.go`；`core/result.go` | Go 官方 Effective Go 中的 Embedding；组合优于继承 |

### 2.7 哨兵错误（Sentinel Errors）与错误链

**定义**  
包级 `var ErrXxx = errors.New(...)` 作为可判定的哨兵错误（sentinel error）；panic 恢复路径用自定义类型实现 `Unwrap`，保留 `errors.Is` / `errors.As` 的能力。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `builder.go`、`core/data.go`、`agg/spec.go` 中的 `Err*` | Go blog：[Working with Errors](https://go.dev/blog/go1.13-errors)；Dave Cheney 等关于哨兵错误（sentinel）与错误包装（wrapping）的讨论 |
| `util/util.go`：`PanicToError`、`panicError.Unwrap`、`panicValueError` | 同上；通过具名错误类型保留错误链并避免 `fmt.Errorf` 反射装箱 |

### 2.8 状态枚举与位掩码标志（Enum + Bitmask Flags）

**定义**  
将**互斥生命周期阶段**收拢为单向递增枚举（`iota`），将**独立正交的布尔特征**压缩进位掩码（`1 << iota`），替代「一堆 bool 字段」的结构体——既节省对齐空间，又在类型层面消除互斥状态同时为 `true` 的非法组合。

**项目中的形态**

```go
// 1) 聚合执行计划特征位（agg/spec.go）
type PlanFlags uint64
const (
    PlanHasDistinctMetrics PlanFlags = 1 << iota
    PlanHasConditionalMetrics
    PlanHasDateGroups
    PlanUsesMongoDistinctSet
    // ...
)

// 2) Pull 游标：互斥生命周期枚举 + 正交位标志（cursor.go）
type cursorState uint8 // Ready -> Exhausted/MissingCursor -> Done -> Closed
type cursorFlags uint8 // SingleBatch | NeedTotal | FetchedFirst | Hooked | Released

// 3) 构建器运行态：互斥查询模式枚举 + 正交临时标记（builder.go）
type queryMode uint8         // List / Cursor / CursorPage / PITCursor
type cursorConfigFlags uint8 // OverlaySet | FieldsAuto | Active
```

`AnalyzeSpec` 静态分析聚合规范后将特征一次性压缩进 `Plan.Flags` 随 JSON/BSON 序列化；`Cursor[R]` 与 `cursorConfig` 则用 1 字节枚举 + 1 字节位掩码替代原先 6~9 个分散 `bool` 字段，且 `cursorFlags` / `cursorConfigFlags` 统一使用指针接收器避免值/指针接收器混用。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `agg/spec.go`：`PlanFlags`、`PlanFlags.Has`、`AnalyzeSpec` | Go 规范中的 [iota](https://go.dev/ref/spec#Iota)；标准库 `log.Logger` flags、`os.FileMode` |
| `cursor.go`：`cursorState`、`cursorFlags`；`builder.go`：`queryMode`、`cursorConfigFlags` | 有限状态机枚举 + 位标志正交拆解；Go CodeReviewComments 关于统一接收器类型的规范 |

### 2.9 类型擦除与 `reflect.TypeFor[R]()` 复合键

**定义**  
Go 泛型函数无法直接作为值存入非泛型容器；通过「函数签名类型擦除（返回 `any`）+ `reflect.TypeFor[R]()` 构造复合键」，可在统一全局注册表中按 `(数据源, 实体类型)` 精确隔离不同实体类型的工厂。

**项目中的形态**

```go
type builderFactoryKey struct {
    dataSource core.DataSource
    resultType reflect.Type
}

type builderFactory func(data *core.DBProxy) any

// key := builderFactoryKey{dataSource: ds, resultType: reflect.TypeFor[R]()}
```

同一自定义数据源同时注册 `User` 和 `Order` 时互不覆盖，注销单个类型也不会误删其他类型。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `builder_factory.go`：`builderFactoryKey`、`RegisterBuilder`、`lookupCustomBuilder` | Go 1.22+ [`reflect.TypeFor`](https://pkg.go.dev/reflect#TypeFor)（免 `(*T)(nil)` 技巧获取泛型类型）；类型擦除（Type Erasure）与类型键注册表 |

### 2.10 带类型标签的异构序列化（Tagged Union JSON）

**定义**  
标准库 `encoding/json` 反序列化 `[]any` 时会把所有数字转为 `float64`，且无法保留 `time.Time` 或数据库驱动特有类型。通过为每个元素包装 `{t: 类型标签, v: json.RawMessage}` 实现无损往返，并保留对无标签旧数据的向后兼容。

**项目中的形态**

- `typedCursorValues` 编码时记录具名类型（`int64`、`uint32`、`time.Time`、`[]byte` 及 MongoDB `bson.ObjectID`、`bson.DateTime`、`bson.Decimal128`、`bson.Timestamp`、`bson.Binary`、`bson.Symbol`）
- 解码时先通过 `looksTaggedCursorArray` 探测格式：新格式按标签精准还原原生类型；旧版无标签数组走 `json.Decoder.UseNumber()`，能整除的数字还原为 `int64`

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `middleware/cache_cursor.go`：`typedCursorValues`、`encodedCursorValue`、`looksTaggedCursorArray` | 代数数据类型中的标签联合（Tagged Union / Discriminated Union）；Go `json.RawMessage` 两阶段延迟解码 |

### 2.11 反射类型转换安全守卫（Safe Reflection Coercion）

**定义**  
泛型与反射结合做动态类型映射时，`reflect.Type.ConvertibleTo` 的语义比直觉更宽泛，需显式拦截会造成静默数据损坏或运行期 panic 的转换组合。

**项目中的形态**

- `validateMapResultType`：扫描 SQL 结果到泛型 `map` 前校验键类型兼容 `string`（`string`、具名字符串类型或 `any`），避免对 `map[int]any` 执行 `Convert` 时 panic
- `canConvertMapColumnValue`：显式拒绝两类 `ConvertibleTo == true` 的危险转换——**整数 → `string`**（Go 会按 Unicode 码点编码，如 `int64(65) -> "A"`）与 **Go 1.20+ 切片 → 定长数组/数组指针**（切片长度不足时 panic）
- `newResultRow[A]()`：对 `map` 结果行使用 `reflect.MakeMap` 预初始化，防止空结果行返回 `nil map` 导致调用方写入 panic

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `agg/gorm.go`：`scanGormRows`、`validateMapResultType`、`canConvertMapColumnValue` | Go 规范 [Conversions](https://go.dev/ref/spec#Conversions)；`go vet` 的 `stringintconv` 检查背景 |
| `agg/spec.go`：`newResultRow`、`isMapResult` | Go `reflect.TypeFor` + `reflect.MakeMap` 安全初始化习惯 |

---

## 3. 设计模式

### 3.1 适配器模式（Adapter）

**意图**  
将 GORM / Mongo / ES 客户端统一为 `DataSourceAdapter`，由 `DBProxy` 统一注册并校验配置。

```go
type DataSourceAdapter interface {
    DataSource() DataSource
    IsConfigured() bool
}
// GormAdapter / MongoAdapter / ElasticSearchAdapter
// 另有 gormDBProvider 等内部提供方（provider）接口，用于强类型取回
```

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `core/data.go`；`builder.go` 中 `New*Adapter` / `NewDBProxyWithAdapters` | GoF **适配器（Adapter）**；六边形 / 端口适配器（Ports & Adapters）中的「出站适配器」 |

### 3.2 工厂方法（Factory Method）与空/错误对象模式

**意图**  
按 `DataSource` 枚举创建对应的 Builder，对外只暴露 `Querier[R]`；未注册的未知数据源不再在构造期 panic，而是返回实现了 `Querier[R]` 的 `unsupportedQuerier[R]`，将错误延迟到执行期以 `ErrDataSourceInvalid` 统一返回。

```go
func NewBuilder[R any](ds core.DataSource, data *core.DBProxy) Querier[R] {
    switch ds {
    case core.Gorm: return NewGormBuilder[R](data)
    case core.MongoDB: return NewMongoBuilder[R](data)
    case core.ElasticSearch: return NewElasticSearchBuilder[R](data, "")
    default:
        if querier, ok := lookupCustomBuilder[R](ds, data); ok {
            return querier
        }
        return unsupportedQuerier[R]{dataSource: ds}
    }
}
```

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `builder.go`：`NewBuilder`；`list.go`：`buildQuerier` 内调用 | GoF **工厂方法（Factory Method）**；简单工厂变体 |
| `builder_factory.go`：`RegisterBuilder`、`unsupportedQuerier` | **空对象 / 错误对象模式（Null Object / Error Object）**，保持链式 API 不断裂并统一错误出口 |

### 3.3 模板方法（Template Method）

**意图**  
基类 `builder` 固定算法骨架：校验 → 中间件 / 钩子 → 调用子类钩子方法 → 组装结果；子类只实现各后端差异。

| 骨架步骤 | 实现位置 |
| --- | --- |
| 活动游标守卫与校验 | `cursorCfgActive`（`ErrCursorAlreadyActive`）、`prepareAndValidate`、`validateInitialCursorValues` |
| 中间件与 Hook | `middleware.go`：`executeWithMiddlewares`、`openCursor`、`wrapCursorFetch`、`executePageWithMiddlewares` |
| 后端查询 | 子类 `doQuery` / `doCursorQuery` |
| 游标收尾 | `io.Closer.Close()` + `cleanupCursorQuery` + `finishCursorQuery`（含 `cursorCfgActive` 复位） |

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `builder.go`：`QueryList` / `OpenCursor` / `QueryCursor` / `QueryPage` | GoF **模板方法（Template Method）** |
| `gorm_builder.go` / `mongo_builder.go` / `elasticsearch_builder.go` 的 `doQuery` 等 | 同上 |

### 3.4 门面模式（Facade）

**意图**  
`List[R]` 对外提供更业务向的 `Query` / `QueryCursor` / `OpenCursor` / `QueryPage` / `QueryPageWithPIT` / `Explain`，内部负责数据源选择、构建器隔离拷贝（`cloneQuerier`）、选项（Option）应用、作用域（Scope）、钩子（Hook）、中间件、元数据快照刷新与分层 panic 恢复。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `list.go`：`List[R]`、`NewList`、`NewListWithData`、`OpenCursor` | GoF **门面（Facade）** |

### 3.5 原型（Prototype）/ 克隆（Clone）模式

**意图**  
`Clone()` 深拷贝查询配置（含字段、游标、中间件等切片副本），用于并发分叉，避免共享可变状态。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `gorm_builder.go` / `mongo_builder.go` / `elasticsearch_builder.go`：`Clone` | GoF **原型（Prototype）** |
| `builder.go`：`cloneBase`、`queryConfig.clone` 等 | 防御性拷贝（defensive copy） |
| `list.go`：`cloneQuerier` | 同上 |
| `agg` 包各 Builder 与 `Spec.Clone` | 同上 |

### 3.6 中间件 / 责任链（Chain of Responsibility）

**意图**  
洋葱模型：逆序包装 `next`，支持在查询前后插入缓存、观测与自定义逻辑；另有轻量级的 `BeforeQueryHook` / `AfterQueryHook` 钩子。

```go
type Middleware[R any] func(
    ctx context.Context,
    builder Querier[R],
    next func(context.Context) (core.Result[R], error),
) (core.Result[R], error)
```

`buildRunner` 使用 `slices.Backward` 逆序封装洋葱链并在无中间件时直接短路；`wrapCursorFetch` 在无中间件时亦走快速路径，跳过每批的 `queryFn` 闭包与中间 `CursorPageResult` 堆分配（性能意识）。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `middleware.go`：`Middleware`、`buildRunner`、`wrapCursorFetch`、`openCursor`、`executeWithMiddlewares` | HTTP 中间件传统（net/http、Chi、Gin）；GoF **责任链（Chain of Responsibility）**；洋葱架构（onion architecture）的管道思想 |
| `middleware/cache.go`、`middleware/observability.go` | 横切关注点（AOP 思想在 Go 中的中间件表达） |

### 3.7 策略模式（Strategy）与作用域（Scope）回调

**意图**  
`ScopeConfigurer` + `NewGormScope` / `NewMongoScope` / `NewElasticSearchScope` 把过滤 / 排序的配置策略注入 List 流程，调用方无需自行编写类型断言中间件。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `scope.go`；`list.go`：`SetScope` / `passQueryOption` | GoF **策略（Strategy）**；回调注入 |

### 3.8 建造者模式（Builder，查询 DSL 构建）

**意图**  
分步配置分页、字段、游标、过滤、排序后执行，与「最终查询对象」分离。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| 各 `*Builder` 与 `agg` 包 | GoF **建造者（Builder）**；与 2.1 的 CRTP 链式调用叠加 |

### 3.9 注册表 / 服务定位轻量版（DBProxy）

**意图**  
`DBProxy` 集中注册多个适配器，查询前统一执行 `IsConfigured` 校验。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `core/data.go` | 简化的注册表（Registry）；依赖倒置：业务依赖适配器抽象 |

---

## 4. 查询能力

### 4.1 偏移（Offset）分页、字段投影、总数上限

| 能力 | 说明 | 项目出处 | 领域出处 |
| --- | --- | --- | --- |
| Offset/Limit | `start` + `limit`，`limit` 为 0 时回落到默认值 | `option.go`：`effectiveLimit`；`queryConfig` | SQL `LIMIT/OFFSET`；常见 REST 列表 API |
| 字段投影 | `SetFields` / `WithFields` 减少 IO 与带宽 | `builder.go`；各后端 Select/Projection | SQL SELECT 列表；Mongo 投影（projection）；ES `_source` |
| Total 上限 | `SetTotalLimit` / `WithTotalLimit` 限制高成本 COUNT | `option.go`；`core.QueryMeta` | 大数据列表工程实践（近似总数 / 上限截断） |
| 关闭分页 | 导出等场景 | `SetNeedPagination` | 业务导出模式 |

### 4.2 游标（Cursor）分页

**要点**

- 支持单字段、多字段；`"+field"` / `"-field"` 表示排序方向
- 提供 Push（`QueryCursor`）、Pull（`OpenCursor` / `*Cursor[R]`，支持 `Next/Item`、`NextBatch/Batch` 与高水位 `CursorValues()`）和单页（`QueryPage`）三种消费入口，底层共享同一套 `Cursor[R]` 批拉取与游标推进状态机
- 单构建器活动游标守卫：通过 `cursorCfgActive` 拦截活动游标未关闭期间的重复 `OpenCursor` / `QueryCursor` 及交错 `QueryList` / `QueryPage` / `QueryPageWithPIT`（返回 `ErrCursorAlreadyActive`）；`Clone()` 与 `List.OpenCursor` 基于隔离副本互不干扰
- `limit+1` 探测 `hasMore`（`QueryPage`），避免额外的 COUNT；满批缺失下一页游标时同时拦截 `nil` 与空切片 `[]any{}` 返回 `ErrFetchBatchCursorMissing`
- GORM：行值表达式（row value）等键集条件；MongoDB：复合 `$gt` / 方向相关比较；默认决胜字段（tie-breaker）：`id` / `_id` / `_shard_doc`

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `cursor.go`：解析方向、`Cursor[R]`、`CursorOpener[R]`、`CursorValueOverlayer` | **键集分页（Keyset pagination）** / 定位查找（Seek Method，参考 [Use the Index, Luke](https://use-the-index-luke.com/no-offset) 等） |
| `builder.go`：`OpenCursor`、`QueryCursor`、`ErrCursorAlreadyActive`；各 builder 的 `doCursorQuery` | SQL / Mongo / ES 各自的 seek（向后查找）语义与单实例生命周期约束 |
| `QueryPage` → `CursorPageResult` | App「加载更多」API 形态 |

### 4.3 Elasticsearch 的 `search_after` + 时间点快照（Point-in-Time，PIT）

**要点**

- 游标遍历在关闭分页（`needPagination=false`）或排序字段包含 `_shard_doc`（含默认自动注入 tie-breaker）时自动启用 PIT 固定索引快照，避免无 PIT 使用 `_shard_doc` 被 ES 拒绝及 refresh 导致的排序漂移
- `QueryPageWithPIT` 返回 `ESPITPageResult`（含 `PitID`，可跨请求续查）
- 内部自动创建 / 关闭 PIT，关闭时使用独立的超时上下文（timeout context），避免请求取消导致资源泄漏；`ElasticSearchBuilder` 实现 `io.Closer`（`Close()`），`Cursor` 在自然 EOF / 出错 / `Close()` 时自动释放 PIT 并从 `Close()` 返回底层关闭错误；`SetESIndex` 切换索引及 `List.QueryPage` 返回时也会自动回收一次性 PIT

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `elasticsearch_builder.go`：`QueryPageWithPIT`、`hasShardDocCursorField`、`Close`、`closePITWithErr`、`SetPITID`、`SetPitKeepAlive` | Elasticsearch 官方 [Point in Time API](https://www.elastic.co/guide/en/elasticsearch/reference/current/point-in-time-api.html)、[search_after](https://www.elastic.co/guide/en/elasticsearch/reference/current/paginate-search-results.html) |
| `core/result.go`：`ESPITPageResult` | 同上 |
| `option.go`：`WithPITID` 等 | 同上 |

### 4.4 Explain / 试运行（Dry Run）

各 Builder 的 `Explain(ctx)`：GORM 输出 SQL，Mongo 输出查询 DSL，ES 输出 JSON DSL，**不执行**真实查询。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `QuerierExplain`；各 `*Builder.Explain` | SQL `EXPLAIN`；调试期的试运行（Dry Run）习惯 |

### 4.5 跨后端聚合 DSL（`agg` 包）与语义对齐

**要点**

- `Spec` 描述分组（GroupBy）、时间桶、计数 / 求和 / 平均 / 最小 / 最大（Count/Sum/Avg/Min/Max）、条件指标、HAVING、排序、分页（Start/Limit）
- 再翻译为 SQL / Mongo 聚合管道（Aggregation Pipeline）/ ES 复合聚合（Composite Aggregation）
- **IR 规范化与确定性分页**：`normalizeSpec` 通过 `canonicalizeAliasReferences` 把 `Orders`/`Havings` 的大小写不敏感别名引用对齐为声明大小写（兼容 PostgreSQL 双引号 / Mongo / ES）；`effectiveOrders` 自动按声明方向追加未出现的分组键作为 tie-breaker，保证同值分页顺序确定
- **跨引擎空值语义对齐**：MongoDB 聚合表达式中 BSON 遵循全序 `missing < null < number`，`agg/mongo.go` 为 `Lt`/`Lte`/`Gt`/`Gte`/`Between` 显式追加字段存在且非空守卫，与 SQL 三值逻辑和 ES 行为一致
- **谓词下推与优雅降级**：ES 常规指标 `HAVING` 下推为服务端 `bucket_selector` 减少传输，而 `SumDistinct`（`scripted_metric`）因 ES `buckets_path` 不支持自动跳过下推并回退客户端过滤；`elasticCompositeHasMore` 在整页桶被过滤空时仍凭推进的 `after_key` 继续翻页，同时防重复 `after_key` 死循环
- 字段名、表达式用正则校验，降低注入与非法 DSL 的风险；同样具备中间件、克隆（Clone）、Explain 能力

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `agg/spec.go`、`agg/builder.go`、`agg/gorm.go`、`agg/mongo.go`、`agg/elasticsearch.go` | 领域 DSL / 中间表示（IR）规范化与代码生成；查询优化中的谓词下推（Predicate Pushdown）与降级执行 |
| `agg/mongo.go`：`mongoConditionExpr`；`agg/elasticsearch.go`：`elasticHavingSupportsBucketSelector`、`elasticCompositeHasMore` | SQL 三值逻辑 vs MongoDB [BSON Comparison Order](https://www.mongodb.com/docs/manual/reference/bson-type-comparison-order/)；ES `composite` + `bucket_selector` 分页语义 |
| `middleware/aggregate_*.go` | 聚合场景下横切能力的复用 |

---

## 5. 工程化能力

### 5.1 上下文（Context）传播与取消

所有查询与并发任务都接受 `context.Context`；游标循环中检查 `ctx.Err()`；`errgroup.WithContext` 在任一任务失败时取消其余任务。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| 各 `Query*` 签名；`cursor.go`；`util/util.go` | Go [context 包](https://pkg.go.dev/context)；官方博客 [Go Concurrency Patterns: Context](https://go.dev/blog/context) |

### 5.2 并发查询（数据 + 总数）

列表查询常并行执行「拉取数据」与「COUNT」，用 `util.WaitAndGoWithContext` 封装 `errgroup`，并在 goroutine 内通过 `PanicToError` 捕获 panic 转为带错误链的 `error`。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `util/util.go`：`WaitAndGoWithContext`、`GoWithNotify` | `golang.org/x/sync/errgroup`；扇出 / 扇入（fan-out / fan-in） |
| `gorm_builder.go` / `mongo_builder.go` / `elasticsearch_builder.go` 的 `doQuery` | 同上 |

### 5.3 可插拔缓存

| 组件 | 作用 | 出处 |
| --- | --- | --- |
| `CacheProvider` | 读取 / 写入（Get/Set），对接 Redis、内存等 | `middleware/cache.go` |
| `CacheBackend` | 可选的带错误与删除能力的后端（Lookup/Store/Delete）；未实现时降级到 `CacheProvider` | `middleware/cache.go` |
| `CacheKeyBuilder` | 自定义缓存键（key） | `middleware/cache_policy.go` |
| `DefaultCacheKeyBuilder` | 规范化 JSON 载荷 + **SHA-256** 摘要 → `qb:cache:<hex>` | 同上 |
| `CacheKeyHints` | 过滤 / 排序 / 附加信息（如多租户标识） | 同上 |

### 5.4 缓存防击穿（Context 隔离并发合并）

**定义**  
`CacheMiddleware` 与 `AggregateCacheMiddleware` 在缓存未命中时，通过自研的 `cacheFlightGroup`（`middleware/cache_flight.go`）合并同一 key 的并发请求：同 key 只有一个请求真正落到后端查询，避免热点 key 失效瞬间的缓存击穿（cache stampede / dogpile effect）。相比直接透传调用方 `ctx` 的标准 `singleflight.Group`，`cacheFlightGroup` 基于 `context.WithoutCancel` 与等待者引用计数实现 context 隔离：单个调用方超时/取消不会级联中断其他等待者，全部等待者取消时主动取消底层查询；同时为并发共享者返回独立反序列化/克隆副本，避免共享可变指针引发并发读写竞争。

**要点**
- 缓存读取或反序列化失败均视为未命中，不阻断查询
- `cache` 为 nil、key 函数为 nil 或返回 `""`、`ttl <= 0` 时直接透传；`result == nil` 不写缓存
- 游标缓存（`middleware/cache_cursor.go`）带类型标签保存标量、时间与 MongoDB 原生 BSON 类型（`ObjectID`/`DateTime`/`Decimal128` 等），避免缓存命中后续查类型漂移

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `middleware/cache_flight.go`、`middleware/cache.go`、`middleware/aggregate_cache.go`：`cacheFlightGroup.do` | Singleflight 并发请求合并模式 + `context.WithoutCancel` 引用计数取消隔离；缓存击穿 / 惊群防护 |

### 5.5 可观测性中间件（厂商无关）

抽象出 `Attribute`、`QuerySpanStart`、`QueryEvent` 与信号类型（追踪 Trace / 指标 Metrics / 日志 Logger），不绑定 OpenTelemetry（OTel）/ Prometheus 等具体 SDK；观测回调中先隔离 panic，再重新抛出。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `middleware/observability.go` | OpenTelemetry 语义启发；三大支柱：日志（Logs）/ 指标（Metrics）/ 追踪（Traces）；依赖倒置 |

### 5.6 Panic 恢复（Recovery）分层策略

| 层级 | 行为 | 出处 |
| --- | --- | --- |
| `List` 同步入口 | `recoverListError` 将构建/查询期 panic 转为 error 返回 | `list.go` |
| `List.QueryCursor` | `wrapCursorSeqWithRecover` 仅恢复查询/中间件/钩子 panic 为产出 error，**不吞掉调用方 `for range` 循环体自身 panic** | `list.go` |
| `List.OpenCursor` | 打开阶段由 `recoverListError` 恢复并回收隔离 `io.Closer`；拉取阶段由 `Cursor.recoverPrefix` 在 `fetchNextBatch` 中恢复写入 `cur.Err()` | `list.go`、`cursor.go` |
| 并发工具 | `PanicToError` 捕获 panic 转为轻量 `panicError`（保留 `Unwrap()` 错误链） | `util/util.go` |
| 观测中间件 | 记录后重新抛出，避免吞掉严重错误 | `middleware/observability.go`（及相关测试） |

### 5.7 查询元信息快照（QueryMeta）

中间件通过 `GetQueryMeta()` 拿到数据源、分页、游标、分页查询标志（`IsPageQuery`）、PIT 标志、开始时间等**只读快照**（通过公共的 `core.CloneQueryMeta` 深拷贝切片字段），无需往 context 中塞入私有键（key）。`List[R]` 内部通过 `sync.RWMutex` 保护最近一次独立查询的 `metaSnapshot`，并在 `QueryCursor` / `OpenCursor` 流结束或关闭时刷新快照，并发调用 `Query*` 与 `GetQueryMeta` 无数据竞争。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `core/meta.go`（`CloneQueryMeta`）；`builder.GetQueryMeta`；`list.go` | 避免滥用 context 传值（Go 社区惯例）；只读快照防止别名修改与并发竞争 |

### 5.8 测试体系

- 标准库 `testing` + 表驱动测试习惯（各 `*_test.go`）
- **gomock** 生成的泛型 `MockQuerier[R]`（`mock_querier.go`）
- **无端口依赖的进程内协议桩**：通过自定义 `http.RoundTripper` + `elastic.NewSimpleClient` 在进程内验证真实 HTTP 请求/响应与 PIT 清理；通过最小 `database/sql/driver`（`fakeRowsDriver`）在无外部数据库条件下验证 GORM 扫描与反射解码
- 覆盖克隆（Clone）、游标、中间件、缓存、可观测性、聚合等场景，并配有可选的 `integration` build tag 真实集成测试

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `mock_querier.go`；`go.uber.org/mock` | 模拟（Mock）对象模式；[uber-go/mock](https://github.com/uber-go/mock)（原 golang/mock） |
| `list_test.go` / `elasticsearch_builder_test.go` / `agg/elasticsearch_test.go`（`http.RoundTripper` 桩）；`agg/gorm_scan_test.go`（`fakeRowsDriver`） | Go 标准库 `net/http.RoundTripper` 传输层注入与 `database/sql/driver` 内存桩测试实践 |

### 5.9 性能与分配意识（小而实用的工程技巧）

| 技巧 | 说明 | 出处 |
| --- | --- | --- |
| 中间件空链短路与无中间件游标快路径 | 无中间件时 `buildRunner` 直接短路，`wrapCursorFetch` 跳过每批闭包与 `CursorPageResult` 堆分配 | `middleware.go` 的 `buildRunner`、`wrapCursorFetch` |
| 零协程 Pull 状态机 | `Cursor[R]` 直接按批缓冲与下标推进，避免 `iter.Pull2` 协程切换或 channel/goroutine 泄漏风险 | `cursor.go` 的 `Cursor[R]` |
| `strings.Builder` + `Grow` | 游标 SQL 片段拼接 | `util.BuildString` |
| `PanicToError` 避免 `fmt.Errorf` 反射装箱 | 降低 recover 路径上的分配 | `util/util.go` 注释 |
| 游标字段解析缓存 | GORM 模式（schema）解析结果缓存 | `gorm_builder.go` 字段 `cursorFieldCache` |
| 驱动缓冲区所有权深拷贝与复用 | `lastRaw = append(lastRaw[:0], cursor.Current...)` 既隔离 Mongo 驱动内部缓冲生命周期，又在单批次内复用同一底层数组，配合 `extractMongoCursorValues` 零反射点分提取 | `mongo_builder.go` |
| 并发缓存按需拷贝 | `cacheFlightGroup` 领跑单调用方直接返回结果，仅对并发 `shared` 等待者反序列化/克隆独立副本，兼顾安全与热路径零额外拷贝 | `middleware/cache.go`、`middleware/aggregate_cache.go` |

### 5.10 资源生命周期（PIT 关闭与游标移交守卫）

ES PIT 的关闭使用 `context.WithTimeout(context.Background(), ...)`，与请求上下文解耦，防止客户端取消后清理逻辑无法运行。`ElasticSearchBuilder` 实现了 `io.Closer`（`Close()`）供提前终止翻页时主动释放，`SetESIndex` 切换索引时也会清理旧 PIT；`Cursor[R]` 在自然 EOF、出错或显式 `Close()` 时幂等释放底层资源并复位构建器活动状态；`List.QueryPage` 在返回前自动关闭一次性构建器，而 `List.OpenCursor` 通过 `handoff` 守卫在打开失败/panic 时防御性关闭隔离的 `io.Closer`，仅在成功返回有效 `Cursor` 后将释放权移交给 `cur.Close()`。

| 项目出处 | 理论/社区出处 |
| --- | --- |
| `elasticsearch_builder.go`：`Close`、`closePITWithErr`；`cursor.go`：`Cursor.Close` / `release`；`list.go`：`QueryPage`、`OpenCursor` | `context.WithoutCancel` / Background 清理模式；Go `io.Closer` 与所有权移交（RAII / handoff guard） |

---

## 6. 附录：技术点速查表

| 类别 | 技术点                               | 主要代码 |
| --- |--------------------------------------| --- |
| 语言 | 自引用泛型 CRTP                      | `builder.go` |
| 语言 | Push (`iter.Seq2`) + 零协程 Pull 状态机 | `cursor.go` `Cursor[R]`、`builder.go` |
| 语言 | 函数选项（Functional Options）       | `option.go` |
| 语言 | 泛型结果抽象                         | `core/result.go` |
| 语言 | 小接口组合与可选能力接口             | `builder.go` `Querier*`、`cursor.go` `CursorOpener` / `CursorValueOverlayer` |
| 语言 | 结构体嵌入                           | `builder` / `*Builder` / `ESPITPageResult` |
| 语言 | 哨兵错误与错误链                     | `builder.go`、`core/data.go`、`agg/spec.go` |
| 语言 | 状态枚举 + 位掩码标志（`1 << iota`） | `agg/spec.go` `PlanFlags`、`cursor.go`、`builder.go` |
| 语言 | 类型擦除 + `reflect.TypeFor` 复合键  | `builder_factory.go` |
| 语言 | 带类型标签的异构 JSON 序列化         | `middleware/cache_cursor.go` |
| 语言 | 反射类型转换安全守卫                 | `agg/gorm.go`、`agg/spec.go` |
| 模式 | 适配器（Adapter）                    | `core/data.go` |
| 模式 | 工厂（Factory）+ 空/错误对象         | `NewBuilder`、`builder_factory.go` |
| 模式 | 模板方法（Template Method）          | `QueryList` + `doQuery` |
| 模式 | 门面（Facade）                       | `list.go` |
| 模式 | 原型 / 克隆（Prototype/Clone）       | 各 `Clone()` |
| 模式 | 中间件 / 责任链（Middleware/CoR）    | `middleware.go` |
| 模式 | 策略 / 作用域（Strategy/Scope）      | `scope.go` |
| 模式 | 建造者（Builder）                    | 各 `*Builder` 与 `agg` 包 |
| 模式 | 注册表（Registry）                   | `core/data.go`、`builder_factory.go` |
| 查询 | 游标（Cursor）分页                   | `cursor.go` + 各 builder |
| 查询 | ES 时间点快照（PIT）+ `search_after` | `elasticsearch_builder.go` |
| 查询 | Explain                              | 各 Builder |
| 查询 | 聚合 DSL、IR 规范化与下推降级        | `agg/*` |
| 工程 | 上下文（Context）/ errgroup          | `util/util.go` |
| 工程 | 可插拔缓存                           | `middleware/cache*.go` |
| 工程 | Context 隔离并发合并缓存防击穿       | `middleware/cache*.go` |
| 工程 | 可观测抽象                           | `middleware/observability.go` |
| 工程 | Panic → error                        | `list.go`、`util` |
| 工程 | 驱动缓冲区所有权拷贝与复用           | `mongo_builder.go` |
| 工程 | gomock + 进程内协议/驱动桩测试       | `mock_querier.go`、`*_test.go` |

---

*本文档根据仓库当前实现整理；若 API 演进，请以源码与 README 为准。*
