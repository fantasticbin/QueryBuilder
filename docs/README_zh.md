[English](../README.md) | **中文**

---

# QueryBuilder

一个用于构建类型安全列表查询的 Go 库，支持多种数据源。利用 Go 1.26 自引用泛型约束特性，为 GORM 兼容数据库（如 MySQL/PostgreSQL/SQLite/SQL Server）、MongoDB、ElasticSearch 提供专属查询构建器——零类型断言、灵活中间件、统一查询接口。

---

## 特性

- **多数据源专属构建器**：提供 `GormBuilder`、`MongoBuilder`、`ElasticSearchBuilder`，各自拥有强类型的 `SetFilter` / `SetSort` 方法。
- **聚合统计查询构建器**：`agg` 包提供 GORM、MongoDB、ElasticSearch 专属统计构建器，用来编写按地区、渠道、状态等维度分组的统计查询，支持 `Count` / `CountDistinct` / `Sum` / `SumDistinct` / `Avg` / `Min` / `Max`、条件指标、HAVING 过滤、结果排序、类型安全结果解码、`Explain` 预览，以及位于 `middleware` 的统计专用中间件。
- **自引用泛型约束**：利用 Go 1.26 自引用泛型约束特性，实现类型安全的链式调用。
- **零类型断言**：所有 filter/sort 操作均为强类型，运行时无需任何 `any` 类型转换。
- **Scope 辅助函数**：提供 `SetScope` + `NewGormScope` / `NewMongoScope` / `NewElasticSearchScope`，在 `List` 模式下一行代码设置 filter/sort，无需手写中间件和类型断言。
- **统一 `Querier` 接口**：跨数据源的通用接口，统一分页、中间件和查询执行。
- **中间件管道**：在查询管道中插入自定义逻辑（耗时统计、日志记录、缓存等）。
- **内置缓存中间件**：开箱即用的 `CacheMiddleware`，提供可插拔的 `CacheProvider` 接口——自由对接任意缓存后端（Redis、内存缓存等）。
- **指定字段**：通过 `SetFields` 指定只返回部分字段，减少所有数据源的带宽和内存消耗。
- **查询钩子**：`BeforeQueryHook` 和 `AfterQueryHook`，用于轻量级的查询前后置逻辑（上下文注入、日志记录、指标统计等）。
- **查询元信息**：中间件可通过 `builder.GetQueryMeta()` 直接获取查询元数据——数据源类型、分页/游标信息和查询开始时间无需通过 context 注入即可获取。
- **Dry Run / Explain**：每个构建器提供 `Explain` 方法，预览生成的查询语句（SQL、MongoDB filter、ES DSL），无需实际执行。
- **游标分页**：内置跨 Gorm（行值表达式）、MongoDB（`$gt` 复合条件）和 ElasticSearch（`search_after` API）的完整游标分页体系：
  - `QueryCursor`：延迟初始化、可安全重复迭代的 Go 1.23+ `iter.Seq2` Push 迭代器，适合大数据集的内存高效流式遍历。
  - `OpenCursor`：原生零协程 Pull 游标（`*Cursor[R]`），支持逐条拉取（`Next` / `Item`）与按批拉取（`NextBatch` / `Batch`）、双游标同步归并、`Total()`、`CursorValues()` 高水位断点，以及实现 `io.Closer` 的显式资源释放。
  - `QueryPage` 与 `QueryPageWithPIT`：单批次游标分页 API，返回结构化的 `core.CursorPageResult` / `core.ESPITPageResult`（`items + has_more + next_cursor`）。在 ElasticSearch 游标场景中，关闭分页（`SetNeedPagination(false)`）或游标字段包含 `_shard_doc` 时自动启用 `search_after` + `Point-in-Time (PIT)`，并用 `SetPitKeepAlive(...)` 配置保活时长。
- **Clone 并发分叉**：每个构建器提供 `Clone()` 方法，创建当前查询配置的独立副本——支持安全的并发分叉查询，无共享可变状态。
- **分页控制**：支持开关分页，适用于数据导出等场景。
- **上限总数统计**：通过 `WithTotalLimit` / `SetTotalLimit` 限制昂贵的总数统计，默认仍保持精确统计。
- **选项模式**：通过函数式选项灵活配置查询参数。
- **易于测试**：内置 `MockQuerier`，便于单元测试。

---

## 安装

```shell
go get github.com/fantasticbin/QueryBuilder/v2
```

> **需要 Go 1.26+**（自引用泛型约束特性）。

---

## 架构

```
┌──────────────────────────────────────────────────────────┐
│                       Querier[R]                         │  ← 统一接口
│  Use / SetStart / SetLimit / SetNeedTotal /              │
│  SetNeedPagination / SetFields / SetBeforeQueryHook /    │
│  SetAfterQueryHook / SetCursorField / QueryList /        │
│  QueryCursor / QueryPage                                 │
└──────────┬──────────────┬──────────────┬─────────────────┘
           │              │              │
    ┌──────▼──┐     ┌─────▼────┐ ┌───────▼─────────┐
    │  Gorm   │     │  Mongo   │ │  ElasticSearch  │   ← 专属构建器
    │ Builder │     │ Builder  │ │     Builder     │
    └──────┬──┘     └─────┬────┘ └───────┬─────────┘
           │              │              │
    ┌──────▼──────────────▼──────────────▼──────────────────┐
    │                   builder[B, R]                       │   ← 公共基类（泛型）
    │  data / start / limit / fields / hooks / middlewares  │
    └───────────────────────────────────────────────────────┘
```

每个专属构建器通过 Go 1.26 自引用泛型嵌入私有的 `builder` 基类，继承通用的分页、指定字段、钩子和中间件逻辑，同时暴露各自强类型的 `SetFilter` / `SetSort` 和 `Explain`。

---

## 快速开始

### 1. 直接使用专属构建器（推荐）

直接使用专属构建器，获得完整的类型安全：

```go
package main

import (
    "context"
    "gorm.io/gorm"
    builder "github.com/fantasticbin/QueryBuilder/v2"
)

func main() {
    ctx := context.Background()
    db := &gorm.DB{} // 你的 GORM 实例

    // 创建 GORM 构建器（默认 limit=10、开启分页、统计总数）
    b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))

    // 设置强类型的 filter 和 sort（GormScope = func(*gorm.DB) *gorm.DB）
    b.SetFilter(func(db *gorm.DB) *gorm.DB {
        return db.Where("status = ?", 1)
    }).SetSort(func(db *gorm.DB) *gorm.DB {
        return db.Order("created_at DESC")
    })

    // 通过 Querier 接口配置分页参数
    b.SetStart(0)
    b.SetLimit(10)
    b.SetNeedTotal(true)
    b.SetNeedPagination(true)

    // 执行查询
    result, err := b.QueryList(ctx)
    if err != nil {
        panic(err)
    }

    _ = result.Items
    _ = result.Total
}

type User struct {
    ID   uint32
    Name string
}
```

### 数据源 Adapter 注册

通过顶层 `builder.NewDBProxyWithAdapters(...)` 和对应的 `builder.New*Adapter(...)` 注册数据源；仅创建数据源适配器时，通常无需额外引入 `core` 包：

```go
gormData := builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))
mongoData := builder.NewDBProxyWithAdapters(builder.NewMongoAdapter(collection))
esData := builder.NewDBProxyWithAdapters(builder.NewElasticSearchAdapter(esClient))
```

`builder.NewDBProxy(db, mongo, es)` 仅用于兼容旧版本。新代码应使用 `builder.NewDBProxyWithAdapters(...)` 注册 adapter；该兼容构造函数会在后续版本移除。

### 自定义数据源 Builder 注册

对非内置数据源，通过 `RegisterBuilder` 注册**构建器工厂**，`NewBuilder` 即可构造对应的 `Querier`；客户端适配器仍照常注册到 `DBProxy`。

```go
const MyDataSource core.DataSource = 42

func init() {
    // 为自定义数据源注册 Querier 工厂
    builder.RegisterBuilder[MyEntity](MyDataSource, func(data *core.DBProxy) builder.Querier[MyEntity] {
        return NewMyBuilder[MyEntity](data)
    })
}

// data 携带客户端适配器；NewBuilder 分发到已注册工厂
data := builder.NewDBProxyWithAdapters(NewMyAdapter(client))
b := builder.NewBuilder[MyEntity](MyDataSource, data)
```

- 已注册的数据源，`NewBuilder` 返回自定义构建器；**未注册**的源返回的 `Querier` 在 `Query*` / `Explain` 时返回 `ErrDataSourceInvalid`（不再 panic）。
- 注册表按 `(DataSource, 实体类型 R)` 组合键索引，同一自定义数据源可为多个实体类型独立注册工厂而不互相覆盖。
- 内置数据源（`Gorm` / `MongoDB` / `ElasticSearch`）不可覆盖——`RegisterBuilder` 会 panic 保护。
- `factory` 传 `nil` 仅删除 `(DataSource, R)` 对应的已注册工厂，便于测试复位。
- 搭配 `QueryCursor` / `OpenCursor` + `CacheMiddleware` 使用的自定义 `Querier` 应实现 `CursorValueOverlayer`，让每批游标注入 `GetQueryMeta`（见缓存章节）。
- 需要支持 `List.OpenCursor` 的自定义 `Querier` 可按需实现可选能力接口 `CursorOpener[R]`（`OpenCursor(ctx) (*Cursor[R], error)`）；未实现时 `List.OpenCursor` 返回 `ErrCursorOpenerNotSupported`，不破坏既有 `Querier[R]` 实现。

### 2. 使用 List 与选项模式

适用于 protobuf 定义 filter/sort 结构的场景：

```go
package service

import (
    "context"
    pb "demo/api/user/v1"
    "demo/internal/model"
    builder "github.com/fantasticbin/QueryBuilder/v2"
    "github.com/fantasticbin/QueryBuilder/v2/core"
)

func ListUser(ctx context.Context, req *pb.ListUserRequest) (*core.ListResult[model.User], error) {
    list := builder.NewList[model.User]()
    list.SetDataSource(builder.Gorm)

    // 使用 SetScope 设置 filter 和 sort
    list.SetScope(builder.NewGormScope[model.User](
        func(db *gorm.DB) *gorm.DB {
            return db.Where("name = ?", req.Filter.Name)
        },
        func(db *gorm.DB) *gorm.DB {
            return db.Order("created_at DESC")
        },
    ))

    result, err := list.Query(
        ctx,
        builder.WithData(builder.NewDBProxyWithAdapters(builder.NewGormAdapter(model.DB))),
        builder.WithStart(req.Start),
        builder.WithLimit(req.Limit),
    )
    if err != nil {
        return nil, err
    }

    return result, nil
}
```

---

## 进阶用法

### 中间件

在查询管道中插入自定义中间件：

```go
list := builder.NewList[model.User]()
list.SetDataSource(builder.Gorm)

// 添加耗时统计中间件
list.Use(func(
    ctx context.Context,
    b builder.Querier[model.User], // 底层构建器实例
    next func(context.Context) (core.Result[model.User], error),
) (core.Result[model.User], error) {
    start := time.Now()
    result, err := next(ctx)
    fmt.Printf("查询耗时 %v\n", time.Since(start))
    return result, err
})

result, err := list.Query(ctx, opts...)
```

### 指定字段

通过 `SetFields` 指定只返回部分字段，减少带宽和内存消耗：

```go
// 直接使用构建器
b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.SetFields("id", "name", "email") // 仅允许标识符或点分路径
result, err := b.QueryList(ctx)

// 通过 List 选项
result, err := list.Query(ctx,
    builder.WithData(builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))),
    builder.WithFields("id", "name", "email"),
)
```

指定字段在所有数据源中均可使用：

| 数据源           | 实现方式 |
|---------------|---------|
| Gorm          | `db.Select(fields...)` |
| MongoDB       | `options.Find().SetProjection(bson.D{...})` |
| Elasticsearch | `FetchSourceContext(true).Include(fields...)` |

### 查询钩子

通过 `BeforeQueryHook` 和 `AfterQueryHook` 实现轻量级的查询前后置逻辑：

```go
b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))

// 前置钩子：向 context 注入 trace ID
b.SetBeforeQueryHook(func(ctx context.Context) context.Context {
    return context.WithValue(ctx, "trace_id", generateTraceID())
})

// 后置钩子：记录查询结果日志
b.SetAfterQueryHook(func(ctx context.Context, result core.Result[User], err error) {
    if err != nil {
        log.Printf("查询失败: %v", err)
    } else {
        log.Printf("查询返回 %d 条记录, 总数: %d", len(result.GetItems()), result.GetTotal())
    }
})

result, err := b.QueryList(ctx)
```

`QueryCursor` 与 `OpenCursor` 的 `AfterQueryHook` 均**按批次回调**，每次携带该批次完整的 `core.CursorPageResult` 元数据（`Items`、`Total`、`HasMore`、防御性拷贝的 `NextCursorValues`），全量导出不会把整段流装进内存。`QueryList` / `QueryPage` 仍是每次调用触发一次。

### 超时控制

QueryBuilder 遵循 Go 标准的 `context` 模式进行超时控制——无需额外 API。只需使用 `context.WithTimeout` 或 `context.WithDeadline` 包装你的 context 即可：

```go
// 设置 3 秒查询超时
ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
defer cancel()

b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.SetFilter(func(db *gorm.DB) *gorm.DB {
    return db.Where("status = ?", 1)
})

result, err := b.QueryList(ctx)
if err != nil {
    // 超时时 err 可能为 context.DeadlineExceeded
    log.Printf("查询错误: %v", err)
}
```

该方式在所有数据源中表现一致——GORM、MongoDB 和 ElasticSearch 均原生支持 context 的取消和超时机制。你还可以结合中间件来记录慢查询：

```go
b.Use(func(ctx context.Context, q builder.Querier[User], next func(context.Context) (core.Result[User], error)) (core.Result[User], error) {
    start := time.Now()
    result, err := next(ctx)
    if duration := time.Since(start); duration > 2*time.Second {
        log.Printf("检测到慢查询: %v", duration)
    }
    return result, err
})
```

### Clone（并发分叉）

每个专属构建器提供 `Clone()` 方法，创建当前查询配置的完全独立副本。克隆实例与原实例不共享任何可变状态——对其中一个的修改不会影响另一个。

**核心要点：**
- 所有标量字段、切片（fields、cursorFields、cursorValues、middlewares）以及数据源专属的 filter/sort 均为深拷贝。
- 原始构建器**不是**并发安全的——不要在多个 goroutine 中对同一实例调用 `Set*` 方法。
- `Clone()` 之后，每个副本可以安全地在各自的 goroutine 中使用。

#### 基本用法

```go
// 构建一个"模板"，配置公共参数
base := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
base.SetFilter(func(db *gorm.DB) *gorm.DB {
    return db.Where("status = ?", "active")
}).SetSort(func(db *gorm.DB) *gorm.DB {
    return db.Order("id DESC")
}).SetFields("id", "name", "email").SetNeedTotal(true)

// Clone 后独立定制
page1 := base.Clone().SetStart(0).SetLimit(50)
page2 := base.Clone().SetStart(50).SetLimit(50)
```

#### 并发分叉查询（最佳实践）

```go
base := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
base.SetFilter(func(db *gorm.DB) *gorm.DB {
    return db.Where("status = ?", "active")
}).SetFields("id", "name", "email").SetNeedTotal(true)

var wg sync.WaitGroup
pages := []struct{ start, limit uint32 }{
    {0, 100}, {100, 100}, {200, 100},
}
results := make([][]*User, len(pages))

for i, page := range pages {
    wg.Add(1)
    go func(idx int, p struct{ start, limit uint32 }) {
        defer wg.Done()
        q := base.Clone().SetStart(p.start).SetLimit(p.limit)
        result, err := q.QueryList(ctx)
        if err != nil {
            log.Printf("page %d error: %v", idx, err)
            return
        }
        results[idx] = result.Items
    }(i, page)
}
wg.Wait()
```

#### Clone 后使用不同过滤条件

```go
base := builder.NewMongoBuilder[Order](builder.NewDBProxyWithAdapters(builder.NewMongoAdapter(collection)))
base.SetFields("id", "user_id", "amount").SetLimit(20)

// 分叉为不同的过滤条件
pending := base.Clone().SetFilter(bson.D{{Key: "status", Value: "pending"}})
completed := base.Clone().SetFilter(bson.D{{Key: "status", Value: "completed"}})

go func() { pendingOrders, _ := pending.QueryList(ctx) }()
go func() { completedOrders, _ := completed.QueryList(ctx) }()
```

#### Clone 后追加不同中间件

```go
base := builder.NewGormBuilder[Product](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
base.SetFilter(filterScope).SetLimit(100)

// 每个 Clone 可以拥有独立的中间件栈
go func() {
    q := base.Clone()
    q.Use(cacheMiddleware)  // 此副本走缓存
    result, _ := q.QueryList(ctx)
}()

go func() {
    q := base.Clone()
    q.Use(metricsMiddleware) // 此副本收集指标
    result, _ := q.QueryList(ctx)
}()
```

#### 规则与反模式

| 规则 | 说明 |
|------|------|
| ✅ 先配置，再 Clone | 构建"模板" builder，然后通过 Clone 分叉 |
| ✅ 每个 goroutine 一个 Clone | 每个 goroutine 应独占自己的 Clone 副本 |
| ✅ Clone 是对 base 的只读操作 | 可以对同一个 base 多次调用 Clone（顺序调用） |
| ❌ 不要跨 goroutine 共享 builder | 不要在多个 goroutine 中对同一实例调用 Set 方法 |
| ❌ 不要在 base 被修改时并发 Clone | 确保 base 完全配置好后再进行并发 Clone 调用 |

### 缓存中间件

使用内置的 `CacheMiddleware` 缓存查询结果。实现 `CacheProvider` 接口以对接你的缓存后端：

```go
// CacheProvider 接口——可用 Redis、内存缓存等实现
type CacheProvider interface {
    Get(ctx context.Context, key string) ([]byte, bool)
    Set(ctx context.Context, key string, value []byte, ttl time.Duration)
}
```

以下示例使用 [gcache](https://github.com/bluele/gcache)（支持 LRU、LFU、ARC 的内存缓存库）作为缓存后端：

```go
import (
    "context"
    "time"

    "github.com/bluele/gcache"
    "github.com/fantasticbin/QueryBuilder/v2/middleware"
)

// GCacheProvider 使用 gcache 实现 middleware.CacheProvider 接口
type GCacheProvider struct {
    cache gcache.Cache
}

func NewGCacheProvider(size int) *GCacheProvider {
    return &GCacheProvider{
        cache: gcache.New(size).LRU().Build(),
    }
}

func (g *GCacheProvider) Get(ctx context.Context, key string) ([]byte, bool) {
    val, err := g.cache.Get(key)
    if err != nil {
        return nil, false
    }
    data, ok := val.([]byte)
    return data, ok
}

func (g *GCacheProvider) Set(ctx context.Context, key string, value []byte, ttl time.Duration) {
    _ = g.cache.SetWithExpire(key, value, ttl)
}
```

配合缓存中间件使用：

```go
cache := NewGCacheProvider(1000) // 1000 条目的 LRU 缓存

b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.Use(middleware.CacheMiddleware[User](cache, 5*time.Minute, func(ctx context.Context, q builder.Querier[User]) string {
    meta := q.GetQueryMeta()
    return fmt.Sprintf("users:list:%d:%d", meta.Start, meta.Limit)
}))

result, err := b.QueryList(ctx)
```

`CacheMiddleware` 与 `AggregateCacheMiddleware` 在 `cache` 为 nil、key 函数为 nil 或返回 `""`，以及 `ttl <= 0` 时直接透传，不执行缓存逻辑；`result == nil` 不会写入缓存。相同 key 的并发未命中由支持 context 隔离的 `cacheFlightGroup` 合并为一次查询：单个调用方取消/超时不会级联中断同 key 的其他等待者，全部等待者取消时自动取消底层查询避免泄漏，且并发共享者会拿到独立结果副本避免可变指针竞争。如需删除缓存条目，可调用 `middleware.DeleteCache`：后端可实现带错误返回的 `CacheBackend`（`Lookup` / `Store` / `Delete`），或单独实现 `Delete(ctx, key) error` 方法；两者均未实现时返回 `ErrCacheDeleteUnsupported`。

### 缓存键生成策略

为解决缓存键设计不统一、命中率不稳定的问题，QueryBuilder 提供了 `CacheKeyBuilder` 接口及开箱即用的 `DefaultCacheKeyBuilder` 默认实现。

#### CacheKeyBuilder 接口

```go
// CacheKeyBuilder 定义缓存键构建接口，业务方可覆写默认实现。
type CacheKeyBuilder interface {
    Build(ctx context.Context, meta QueryMeta) string
}
```

#### DefaultCacheKeyBuilder（默认实现）

默认实现从 `QueryMeta`（通过 `builder.GetQueryMeta()` 获取）和 `CacheKeyHints`（由 `DefaultCacheKeyBuilder` 自身持有）中提取以下维度构建缓存键：

| 维度 | 来源 | 说明 |
|------|------|------|
| `prefix` | `DefaultCacheKeyBuilder.Prefix` | 业务资源名（如 "users"、"orders"），隔离不同查询场景 |
| `datasource` | `QueryMeta.DataSource` | 数据源类型（Gorm/MongoDB/ElasticSearch） |
| `fields` | `QueryMeta.Fields` | 查询字段投影 |
| `pagination` | `QueryMeta` | 包含 start、limit、needTotal、totalLimit、needPagination、isCursorQuery、isPageQuery、isPITQuery、cursorFields、cursorValues |
| `filter` | `DefaultCacheKeyBuilder.Hints` | 业务过滤条件（map/struct/切片/标量） |
| `sort` | `DefaultCacheKeyBuilder.Hints` | 业务排序条件 |
| `extra` | `DefaultCacheKeyBuilder.Hints` | 扩展维度（如 tenant_id 等多租户隔离字段） |

最终将所有维度序列化为规范化 JSON 后取 SHA-256 哈希，生成 `qb:cache:<sha256hex>` 格式的固定长度缓存键。列表缓存与聚合缓存的默认键均基于 SHA-256 生成。

`CacheKeyHints` 完全由 `DefaultCacheKeyBuilder` 自身管理——**不存储在构建器基类中，也不注入到 context 中**。这种设计保持了查询构建器的职责纯净，并避免了 `Clone` 并发场景下的数据混乱。

> ⚠️ **重要提示：** 使用 `DefaultCacheKeyBuilder` 时，**必须**提供 `Hints` 或 `HintsProvider`。如果两者都为 nil/空，生成的缓存键将不包含 filter/sort/extra 维度，这意味着**不同查询条件会共享相同的缓存键**，导致缓存串读。

#### 使用 CacheKeyHints

由于 filter/sort 等业务条件是数据源专属类型（GORM scope、bson.D、elastic.Query），无法从构建器中自动提取。在创建缓存中间件时，直接在 `DefaultCacheKeyBuilder` 中提供 `CacheKeyHints`：

```go
// Hints 直接在 DefaultCacheKeyBuilder 中提供
keyBuilder := middleware.DefaultCacheKeyBuilder{
    Prefix: "users",
    Hints: middleware.CacheKeyHints{
        Filter: map[string]any{"status": "active", "role": "admin"},
        Sort:   map[string]any{"created_at": "desc"},
        Extra:  map[string]any{"tenant_id": "tenant-123"},
    },
}
```

#### 使用 CacheMiddlewareWithKeyBuilder

```go
cache := NewGCacheProvider(1000)

b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.SetFilter(func(db *gorm.DB) *gorm.DB {
    return db.Where("status = ?", "active")
})

// 使用 DefaultCacheKeyBuilder 并提供 Hints——缓存键由 QueryMeta + Hints 共同决定
b.Use(middleware.CacheMiddlewareWithKeyBuilder[User](
    cache,
    5*time.Minute,
    middleware.DefaultCacheKeyBuilder{
        Prefix: "users",
        Hints: middleware.CacheKeyHints{
            Filter: map[string]any{"status": "active"},
            Sort:   map[string]any{"created_at": "desc"},
        },
    },
))

result, err := b.QueryList(ctx)
```

#### HintsProvider（动态 Hints 提供者）

当 hints 需要从 ctx 中动态获取时（如多租户隔离），使用 `HintsProvider`：

```go
b.Use(middleware.CacheMiddlewareWithKeyBuilder[User](
    cache,
    5*time.Minute,
    middleware.DefaultCacheKeyBuilder{
        Prefix: "users",
        HintsProvider: func(ctx context.Context) middleware.CacheKeyHints {
            // 从 context 中动态提取租户信息
            return middleware.CacheKeyHints{
                Filter: map[string]any{"status": "active"},
                Extra:  map[string]any{"tenant_id": extractTenantID(ctx)},
            }
        },
    },
))
```

> **优先级**：当 `Hints` 非空时，`HintsProvider` 不会被调用。`HintsProvider` 仅在 `Hints` 为空时作为兜底。

#### Clone 并发场景下的缓存隔离

由于 `CacheKeyHints` 由 `DefaultCacheKeyBuilder` 自身管理（而非构建器基类），每个 `Clone` 实例可以安全地使用各自的缓存中间件携带不同的 hints——无共享状态，无数据混乱：

```go
base := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
base.SetFields("id", "name", "email").SetNeedTotal(true)

// 每个 Clone 使用各自的缓存中间件，携带不同的 hints
go func() {
    q := base.Clone()
    q.SetFilter(func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "active") })
    q.Use(middleware.CacheMiddlewareWithKeyBuilder[User](cache, 5*time.Minute,
        middleware.DefaultCacheKeyBuilder{Prefix: "users", Hints: middleware.CacheKeyHints{
            Filter: map[string]any{"status": "active"},
        }},
    ))
    result, _ := q.QueryList(ctx)
}()

go func() {
    q := base.Clone()
    q.SetFilter(func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "inactive") })
    q.Use(middleware.CacheMiddlewareWithKeyBuilder[User](cache, 5*time.Minute,
        middleware.DefaultCacheKeyBuilder{Prefix: "users", Hints: middleware.CacheKeyHints{
            Filter: map[string]any{"status": "inactive"},
        }},
    ))
    result, _ := q.QueryList(ctx)
}()
```

#### 自定义 CacheKeyBuilder

业务方可实现 `CacheKeyBuilder` 接口完全覆写默认的 key 生成逻辑：

```go
type MyCacheKeyBuilder struct{}

func (b MyCacheKeyBuilder) Build(ctx context.Context, meta core.QueryMeta) string {
    tenantID := extractTenantID(ctx)
    return fmt.Sprintf("my-app:%s:%v:%d:%d", tenantID, meta.DataSource, meta.Start, meta.Limit)
}

b.Use(middleware.CacheMiddlewareWithKeyBuilder[User](cache, 5*time.Minute, MyCacheKeyBuilder{}))
```

#### 设计说明

- **稳定性**：相同查询条件始终生成相同的缓存键（`encoding/json` 对 map key 按字典序排序）。
- **隔离性**：不同的 prefix / filter / sort / pagination / extra 值会生成不同的缓存键。pagination 包含 `isPageQuery` 和 `cursorValues`，因此 `QueryPage` 的不同页与 `QueryCursor` / `OpenCursor` 的不同批次均互不冲突，不会串读 `HasMore`。
- **防御性**：对不可 JSON 序列化的值（如函数、channel）自动降级为字符串表示，避免 key 空串碰撞。
- **兜底机制**：JSON 序列化失败时使用 `fmt.Sprintf` 格式化，确保 key 不为空。
- **空结果缓存**：查询结果为空时仍会写入缓存，防止缓存穿透。
- **Clone 安全**：每个 Clone 实例使用各自的 `DefaultCacheKeyBuilder`（携带独立的 `Hints`），确保无共享可变状态。
- **类型化游标**：缓存中的 `NextCursorValues` 会保留原始 Go 类型及 MongoDB BSON 类型（`int64`、`uint32`、`time.Time`、`bson.ObjectID`、`bson.DateTime`、`bson.Decimal128`、`bson.Timestamp`、`bson.Binary`、`bson.Symbol` 等）。旧版无类型 JSON 数字在值为整数时还原为 `int64`。
- **自定义 Querier**：`QueryCursor` / `OpenCursor` 的每个批次按游标值独立缓存。自定义 `Querier` 需实现 `CursorValueOverlayer` 接口（`OverlayCursorValues`），让每批游标注入 `GetQueryMeta`；否则所有批次共用初始游标、缓存键无法按页隔离（静默降级）。

> **注意：** `CacheMiddleware` / `CacheMiddlewareWithKeyBuilder` 会自动旁路 `ElasticSearchBuilder.QueryPageWithPIT`。PIT 页依赖持续演进的 `pit_id` 和 `cursor_values`，因此内置缓存中间件会跳过缓存读写，直接调用下一层查询处理器。其他中间件（包括 `ObservabilityMiddleware`）仍会在 PIT 查询中执行。`QueryCursor` 与 `OpenCursor` 的每一批都会按 `CursorPageResult` 缓存，命中后可以恢复 `NextCursorValues` 并继续迭代。

### 可观测中间件

使用内置的 `ObservabilityMiddleware` 将查询执行过程接入日志、指标和链路追踪系统。该中间件不依赖任何厂商 SDK：QueryBuilder 只产出稳定的事件和属性，应用侧自行适配 `log`、zap、Prometheus、OpenTelemetry 或其他后端。

```go
import (
    "context"
    "log"
    "time"

    builder "github.com/fantasticbin/QueryBuilder/v2"
    "github.com/fantasticbin/QueryBuilder/v2/core"
    "github.com/fantasticbin/QueryBuilder/v2/middleware"
)

obs := middleware.ObservabilityMiddleware[User](middleware.ObservabilityOptions{
    Logger: middleware.QueryLoggerFunc(func(ctx context.Context, event middleware.QueryEvent) {
        log.Printf(
            "operation=%s success=%t duration=%s items=%d total=%d error_type=%s",
            event.Operation,
            event.Success,
            event.Duration,
            event.ItemCount,
            event.Total,
            event.ErrorType,
        )
    }),
    Metrics: middleware.QueryMetricsFunc(func(ctx context.Context, event middleware.QueryEvent) {
        queryDuration.WithLabelValues(event.Operation, event.ErrorType).Observe(event.Duration.Seconds())
        queryItems.WithLabelValues(event.Operation).Observe(float64(event.ItemCount))
    }),
    LoggerFilter: func(ctx context.Context, event middleware.QueryEvent) bool {
        return !event.Success || event.Duration > 2*time.Second
    },
    TraceFilter: func(ctx context.Context, meta core.QueryMeta) bool {
        return meta.DataSource == builder.Gorm
    },
    AttributeProvider: func(ctx context.Context, meta core.QueryMeta) []middleware.Attribute {
        return []middleware.Attribute{
            {Key: "tenant_id", Value: tenantIDFromContext(ctx)},
            {Key: "resource", Value: "users"},
        }
    },
})

b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.Use(obs)
result, err := b.QueryList(ctx)
```

链路追踪同样通过适配器接入。例如应用侧可以把 `QueryTracer` 桥接到 OpenTelemetry，而 QueryBuilder 本身不需要引入 OpenTelemetry 依赖：

```go
type otelQueryTracer struct {
    tracer trace.Tracer
}

func (t otelQueryTracer) StartQuery(ctx context.Context, start middleware.QuerySpanStart) (context.Context, middleware.QuerySpan) {
    ctx, span := t.tracer.Start(ctx, start.Operation)
    for _, attr := range start.Attributes {
        span.SetAttributes(attribute.String(attr.Key, fmt.Sprint(attr.Value)))
    }
    return ctx, otelQuerySpan{span: span}
}

type otelQuerySpan struct {
    span trace.Span
}

func (s otelQuerySpan) EndQuery(ctx context.Context, event middleware.QueryEvent) {
    if event.Error != nil {
        s.span.RecordError(event.Error)
    }
    s.span.SetAttributes(
        attribute.Bool("querybuilder.success", event.Success),
        attribute.Int("querybuilder.item_count", event.ItemCount),
    )
    s.span.End()
}
```

默认属性只包含低敏查询维度，例如数据源、查询模式、分页标记、start/limit、结果类型、成功状态和错误分类。QueryBuilder 不会自动暴露 filter/sort 或 cursor values；分发前也会清空 `QueryEvent.Meta.CursorValues`。如需记录业务维度，请在确认安全后通过 `AttributeProvider` 显式补充。

行为说明：

- 配置 `LoggerFilter`、`MetricsFilter` 和 `TraceFilter` 可避免每次查询都触发全部信号。例如指标保持全量，日志只记录错误/慢查询，链路按 context 或数据源采样。
- 配置 `SignalOrder` 可调整查询完成后的信号分发顺序。默认仍为 `trace -> metrics -> logger`；漏配的已知信号会按默认顺序追加，重复或未知值会被忽略。
- 当 `Logger`、`Metrics` 和 `Tracer` 都为 nil 时，中间件会跳过可观测处理，直接调用下一层处理器。
- 观测适配器是 best-effort 的：`Logger`、`Metrics`、`Tracer`、`AttributeProvider`、`OperationNameBuilder` 或 `ErrorClassifier` 自身 panic 时会被隔离，不会中断查询。
- 默认 operation 名称为 `querybuilder.<DataSource>.list`、`querybuilder.<DataSource>.cursor`、`querybuilder.<DataSource>.cursor_page`（`QueryPage`）；ES PIT + `search_after` 场景为 `querybuilder.ElasticSearch.pit_cursor`。
- `QueryCursor` 与 `OpenCursor` 每次批量拉取会产生一个 `ResultKindCursorPage` 事件（批次携带 `NextCursorValues`，供缓存命中后续查）；`QueryPage` 和 `QueryPageWithPIT` 每次返回一页产生一个事件。
- 在中间件管道启动前发生的校验/配置错误不会由该中间件发出事件。如需覆盖完整 API 入口，请在业务服务边界额外记录这些调用点错误。
- `DefaultErrorClassifier` 会为 context 取消和超时返回稳定分类：`context_canceled`、`context_deadline_exceeded`。

### 查询元信息

中间件可通过 `builder` 参数的 `GetQueryMeta()` 方法直接获取查询元数据——无需通过 context 传递：

```go
// 在中间件中——直接从 builder 获取 meta
func MyMiddleware[R any]() builder.Middleware[R] {
    return func(ctx context.Context, q builder.Querier[R], next func(context.Context) (core.Result[R], error)) (core.Result[R], error) {
        meta := q.GetQueryMeta()
        log.Printf("数据源: %v, 起始: %d, 每页: %d, 字段: %v",
            meta.DataSource, meta.Start, meta.Limit, meta.Fields)
        return next(ctx)
    }
}
```

#### 为什么不再将 QueryMeta 注入到 Context 中？

在早期版本中，`QueryMeta` 会在执行前自动注入到 context 中，中间件通过 `QueryMetaFromContext(ctx)` 获取。这种方式在 `Clone` 功能完善后存在关键局限性：

- 当使用 `Clone` 进行并发分叉查询时，多个构建器实例可能共享同一个父 context。如果 `QueryMeta` 存储在 context 中，不同 Clone 实例的并发写入会导致共享 context 数据混乱。
- 新方式（`builder.GetQueryMeta()`）确保每个构建器实例返回各自独立的元数据快照——无共享状态，无数据竞争。

#### 在中间件中将 Meta 存入 Context（如有需要）

如果你需要将 `QueryMeta` 传递到更深层的调用中（例如传递给无法访问 builder 的 repository 函数），可以通过一个简单的中间件实现：

```go
// 定义 context key
type queryMetaKeyType struct{}
var queryMetaKey = queryMetaKeyType{}

// 将 QueryMeta 注入到 context 的中间件
func MetaToCtxMiddleware[R any]() builder.Middleware[R] {
    return func(ctx context.Context, q builder.Querier[R], next func(context.Context) (core.Result[R], error)) (core.Result[R], error) {
        ctx = context.WithValue(ctx, queryMetaKey, q.GetQueryMeta())
        return next(ctx)
    }
}

// 使用
b.Use(MetaToCtxMiddleware[User]())

// 在下游代码中获取
func getMetaFromCtx(ctx context.Context) (core.QueryMeta, bool) {
    meta, ok := ctx.Value(queryMetaKey).(core.QueryMeta)
    return meta, ok
}
```

这种方式对 `Clone` 场景是安全的，因为每个 Clone 的中间件管道独立运行，拥有各自的 context。

`QueryMeta` 包含以下字段：

| 字段 | 类型 | 说明 |
|------|------|------|
| `DataSource` | `DataSource` | 数据源类型（Gorm/MongoDB/ElasticSearch） |
| `Start` | `uint32` | 分页起始位置 |
| `Limit` | `uint32` | 每页数据条数 |
| `NeedTotal` | `bool` | 是否需要查询总数 |
| `TotalLimit` | `uint32` | 总数统计上限，`0` 表示精确统计 |
| `NeedPagination` | `bool` | 是否需要分页 |
| `Fields` | `[]string` | 指定字段列表 |
| `IsCursorQuery` | `bool` | 是否为游标查询模式（`QueryCursor` / `OpenCursor` / `QueryPage` / `QueryPageWithPIT`） |
| `IsPageQuery` | `bool` | 是否为单批次游标分页模式（`QueryPage` / `QueryPageWithPIT`） |
| `IsPITQuery` | `bool` | 是否为 Elasticsearch PIT + `search_after` 查询模式 |
| `CursorFields` | `[]string` | 游标分页排序字段列表 |
| `CursorValues` | `[]any` | 调用方传入的游标初始值，用于断点续查/App 分页场景 |
| `StartTime` | `time.Time` | 查询开始时间 |

### Dry Run / Explain

每个专属构建器提供 `Explain` 方法，预览生成的查询语句，不会实际执行：

```go
// GORM — 返回 SQL 语句
gormBuilder := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
gormBuilder.SetFilter(func(db *gorm.DB) *gorm.DB {
    return db.Where("status = ?", 1)
})
sql, err := gormBuilder.Explain(ctx)
// 输出: SELECT * FROM `users` WHERE status = ? | args: [1]

// MongoDB — 返回 JSON 格式的 filter/sort/projection
mongoBuilder := builder.NewMongoBuilder[Doc](builder.NewDBProxyWithAdapters(builder.NewMongoAdapter(collection)))
mongoBuilder.SetFilter(bson.D{{Key: "status", Value: "active"}})
jsonStr, err := mongoBuilder.Explain(ctx)

// ElasticSearch — 返回 Query DSL JSON
esBuilder := builder.NewElasticSearchBuilder[Doc](builder.NewDBProxyWithAdapters(builder.NewElasticSearchAdapter(esClient)), "my_index")
esBuilder.SetFilter(elastic.NewTermQuery("status", "active"))
dsl, err := esBuilder.Explain(ctx)
```

### Mock 测试

使用内置的 `MockQuerier` 进行单元测试：

```go
func TestListUser(t *testing.T) {
    ctrl := gomock.NewController(t)
    defer ctrl.Finish()

    // 创建 Mock
    mockQuerier := builder.NewMockQuerier[model.User](ctrl)

    // 设置期望
    mockQuerier.EXPECT().SetStart(gomock.Any()).Return(mockQuerier)
    mockQuerier.EXPECT().SetLimit(gomock.Any()).Return(mockQuerier)
    mockQuerier.EXPECT().SetNeedTotal(gomock.Any()).Return(mockQuerier)
    mockQuerier.EXPECT().SetNeedPagination(gomock.Any()).Return(mockQuerier)
    mockQuerier.EXPECT().
        QueryList(gomock.Any()).
        Return(&core.ListResult[model.User]{Items: []*model.User{{ID: 1, Name: "Alice"}}, Total: 1}, nil)

    // 注入 Mock
    list := builder.NewList[model.User]()
    list.SetQuerier(mockQuerier)

    result, err := list.Query(ctx, opts...)
    // 断言结果...
}
```

### 游标分页

使用 `QueryCursor`（Push 迭代器）或 `OpenCursor`（Pull 游标）对大数据集进行内存高效的流式遍历，或使用 `QueryPage` 进行单批次 API 分页。

**工作原理：**
- 每批数据通过游标条件（而非 OFFSET）获取，无论数据深度如何都能保持稳定性能。
- Gorm 使用行值表达式（`WHERE (col1, col2) > (v1, v2)`），MongoDB 使用 `$gt` 复合条件，ElasticSearch 使用 `search_after` API。
- 游标值从每批最后一条记录中自动提取——无需手动管理游标。
- 支持单字段和多字段游标。
- `QueryCursor` 返回**延迟初始化、可安全重复迭代**的 Go 1.23+ `iter.Seq2[*R, error]`，底层直接委托 `OpenCursor`：仅构造而不迭代时不会修改构建器状态、也不触发钩子或申请 PIT；重复迭代同一个 `Seq2` 会各自打开新的游标流。在 `List.QueryCursor` 下，迭代期间的后端/中间件/钩子 panic 会被恢复为错误产出，而调用方循环体自身的 panic 原样穿透不吞没。

#### 游标排序方向（Asc/Desc 混排）

`SetCursorField(...)` 支持为每个字段指定方向前缀：

- `field` 或 `+field`：升序（ASC）
- `-field`：降序（DESC）

示例：

```go
// 单字段降序游标
b.SetCursorField("-id")

// 多字段混排游标
b.SetCursorField("-created_at", "id") // created_at DESC, id ASC
```

> 说明：多字段游标下，若方向一致（全 ASC 或全 DESC），Gorm 会优先使用行值比较；若是混排，则回退到词典序 OR 条件。

#### 自动追加唯一 tie-breaker

当进入游标模式但未显式调用 `SetCursorField(...)` 时，QueryBuilder 会按数据源自动追加默认唯一字段（tie-breaker）：

- Gorm/SQL：`id`
- MongoDB：`_id`
- ElasticSearch：`_shard_doc`

这样可以保证游标分页顺序稳定，并避免因未配置游标字段导致的运行时错误。

> ⚠️ **重要提示：** 自动追加只会注入默认字段名。  
> 你仍需确保该字段在模型/索引中真实可用且可排序：
> - 对 Gorm/SQL，如果模型或表中不存在可排序的 `id` 列，执行查询时会返回 SQL 错误。
> - 对 ElasticSearch，`_shard_doc` 仅在 Point-in-Time（PIT）上下文有效——只要游标字段包含 `_shard_doc`（无论是自动注入还是显式声明），即便 `needPagination=true`，QueryBuilder 也会自动启用 PIT 并在游标结束或关闭时释放。若需要严格业务排序，仍建议显式设置业务排序字段 + 唯一 tie-breaker。

#### 直接使用构建器

```go
ctx := context.Background()
db := &gorm.DB{} // 你的 GORM 实例

b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.SetFilter(func(db *gorm.DB) *gorm.DB {
    return db.Where("status = ?", 1)
})

// 设置游标字段——建议使用有索引的列以获得最佳性能
b.SetCursorField("id")
// SetLimit 控制每批获取的数据条数（默认：10）
b.SetLimit(100)

// QueryCursor 返回 iter.Seq2 迭代器
for user, err := range b.QueryCursor(ctx) {
    if err != nil {
        log.Printf("游标查询错误: %v", err)
        break
    }
    process(user)
}
```

#### 多字段游标

适用于复合排序场景（如 `created_at` + `id`）：

```go
b := builder.NewGormBuilder[Order](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.SetCursorField("created_at", "id") // 多字段游标
b.SetLimit(50)

for order, err := range b.QueryCursor(ctx) {
    if err != nil {
        break
    }
    exportOrder(order)
}
```

#### 使用 List 与选项模式

```go
list := builder.NewList[User]()
list.SetDataSource(builder.Gorm)
list.SetScope(builder.NewGormScope[User](
    func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", 1) },
    nil, // 无需自定义排序——游标字段自动处理排序
))

for user, err := range list.QueryCursor(ctx,
    builder.WithData(builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))),
    builder.WithCursorField("id"),
    builder.WithLimit(100),
) {
    if err != nil {
        break
    }
    process(user)
}
```

#### MongoDB 游标分页

```go
b := builder.NewMongoBuilder[Doc](builder.NewDBProxyWithAdapters(builder.NewMongoAdapter(collection)))
b.SetFilter(bson.D{{Key: "status", Value: "active"}})
b.SetCursorField("created_at", "_id")
b.SetLimit(100)

for doc, err := range b.QueryCursor(ctx) {
    if err != nil {
        break
    }
    process(doc)
}
```

#### ElasticSearch 游标分页

ES 游标分页内部使用 `search_after` API。最后一条文档的 sort values 会自动作为下一批的 `search_after` 参数：

```go
b := builder.NewElasticSearchBuilder[Doc](
    builder.NewDBProxyWithAdapters(builder.NewElasticSearchAdapter(esClient)), "my_index",
)
b.SetFilter(elastic.NewTermQuery("status", "active"))
b.SetCursorField("created_at")
b.SetSort(elastic.NewFieldSort("_id").Asc()) // 辅助排序
b.SetLimit(100)
b.SetNeedPagination(false)         // ES 游标模式下关闭分页将自动启用 PIT
b.SetPitKeepAlive(2 * time.Minute) // 可选：配置 PIT keep_alive 时长（默认1分钟）

for doc, err := range b.QueryCursor(ctx) {
    if err != nil {
        break
    }
    process(doc)
}
```

#### 设置游标初始位置

默认情况下，游标分页从数据集的起始位置开始。你可以指定一个初始游标位置，从特定位置恢复遍历。

**方案A：复用 `start` 作为初始游标值** —— 适用于单字段数值型游标：

```go
// 直接使用构建器
b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.SetCursorField("id")
b.SetStart(100) // 从 id > 100 开始
b.SetLimit(10)

for user, err := range b.QueryCursor(ctx) {
    if err != nil {
        break
    }
    process(user) // 返回 id > 100 的用户
}

// 通过 List 选项
for user, err := range list.QueryCursor(ctx,
    builder.WithData(builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))),
    builder.WithCursorField("id"),
    builder.WithStart(100), // 从 id > 100 开始
    builder.WithLimit(10),
) {
    if err != nil {
        break
    }
    process(user)
}
```

**方案B：`SetCursorValue` / `WithCursorValue`** —— 适用于多字段游标或非数值型游标值：

```go
// 直接使用构建器——多字段游标
b := builder.NewGormBuilder[Order](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.SetCursorField("created_at", "id")
b.SetCursorValue(int64(1700000000), uint32(500)) // 从 (created_at > 1700000000, id > 500) 恢复
b.SetLimit(10)

for order, err := range b.QueryCursor(ctx) {
    if err != nil {
        break
    }
    process(order)
}

// 通过 List 选项
for order, err := range list.QueryCursor(ctx,
    builder.WithData(builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))),
    builder.WithCursorField("created_at", "id"),
    builder.WithCursorValue(int64(1700000000), uint32(500)),
    builder.WithLimit(10),
) {
    if err != nil {
        break
    }
    process(order)
}
```

> **优先级**：当同时设置了 `SetCursorValue` 和 `SetStart` 时，`SetCursorValue` 优先。

#### 游标模式下的分页控制

`needPagination` 和 `needTotal` 在游标查询模式下同样生效：

| 选项 | 默认值 | 游标模式下的行为 |
|------|--------|-----------------|
| `needPagination` | `true` | 为 `true` 时，只获取**单批次**数据（相当于一页）。为 `false` 时，自动分批遍历整个数据集直到耗尽。 |
| `needTotal` | `true` | 为 `true` 时，在**首批次**查询时并行执行 Count 查询获取总数。总数通过 `AfterQueryHook` 传递。为 `false` 时，完全跳过 Count 查询。 |
| `totalLimit` | `0` | 大于 `0` 时限制总数统计最多统计到该值。若返回的 `Total` 等于上限，应按 `上限+` 理解，而不是精确总数。 |

**单页游标查询**（仅获取单批次）：

```go
// 获取一页数据并返回总数
for user, err := range list.QueryCursor(ctx,
    builder.WithData(builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))),
    builder.WithCursorField("id"),
    builder.WithCursorValue(uint32(lastSeenID)),
    builder.WithLimit(20),
    builder.WithNeedPagination(true),  // 只取单批次
    builder.WithNeedTotal(true),       // 并行获取总数
) {
    if err != nil {
        break
    }
    process(user)
}
```

> **提示：** 对于单页游标分页场景（如 API 驱动的"加载更多"），建议使用 [`QueryPage`](#querypage单批次游标分页) —— 它返回结构化的 `core.CursorPageResult`，包含 `HasMore` 和 `NextCursorValues`，更适合构建分页 API 响应。

**全量遍历不查总数**（数据导出场景）：

```go
// 流式遍历全部记录，不查总数——适用于批处理/数据导出
for user, err := range list.QueryCursor(ctx,
    builder.WithData(builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))),
    builder.WithCursorField("id"),
    builder.WithLimit(500),
    builder.WithNeedPagination(false), // 遍历所有批次
    builder.WithNeedTotal(false),      // 跳过 Count 查询
) {
    if err != nil {
        break
    }
    export(user)
}
```

> **性能提示：** 对于不需要总数的大数据集遍历场景，设置 `needTotal(false)` 可以避免一次昂贵的 `COUNT(*)` / `CountDocuments` / `Count` 查询。

#### 上限总数统计

对于大数据量查询，精确总数统计可能成为主要耗时。如果界面仍需要一个“总数感知”的值，可以保留 `needTotal=true`，同时通过 `WithTotalLimit(n)` 设置统计上限：

```go
result, err := list.Query(ctx,
    builder.WithData(builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))),
    builder.WithLimit(20),
    builder.WithNeedTotal(true),
    builder.WithTotalLimit(10000),
)
// 如果 result.Total == 10000，建议展示为 "10000+" 或按上限总数处理。
```

默认 `totalLimit=0`，保持原有精确统计行为。启用上限统计后：

- Gorm 使用带 `LIMIT n` 的子查询统计：`SELECT COUNT(*) FROM (SELECT 1 ... LIMIT n)`。
- MongoDB 使用 `CountDocuments` 的 `CountOptions.Limit`。
- ElasticSearch 使用 `size=0` 配合 `track_total_hits=n`。

该选项适用于 `QueryList`、`QueryCursor` / `OpenCursor` 首批次总数、`QueryPage` 和 `QueryPageWithPIT`。

#### QueryPage（单批次游标分页）

`QueryPage` 是专为单批次游标分页设计的 API，返回结构化的 `core.CursorPageResult` —— 适用于 App "加载更多" 或 API 驱动的分页场景，一次调用即可获得 `items + next_cursor + has_more`。

**`QueryCursor`、`OpenCursor` 与 `QueryPage` 的核心区别：**

| 维度 | `QueryCursor`（Push） | `OpenCursor`（Pull） | `QueryPage`（单页） |
|------|----------------------|----------------------|---------------------|
| 返回类型 | `iter.Seq2[*R, error]` | `(*Cursor[R], error)` | `(*core.CursorPageResult[R], error)` |
| 消费方式 | `for item, err := range ...` | `Next/Item` 或 `NextBatch/Batch` | 每次调用拉取一页 |
| 适用场景 | 简单全量遍历 / 流式处理 | 批量写入、断点续查、双游标归并、显式处理 `Close()` 错误 | App「加载更多」/ 无状态 API 分页 |
| 元信息访问 | 通过 `AfterQueryHook` / 中间件 | 直接读取 `Total()` 与 `CursorValues()` 高水位 | 直接读取 `CursorPageResult` 字段 |
| HasMore 检测 | 隐式（尾批 / 空批次 = 结束） | 隐式（尾批 / 空批次 = 结束） | 显式（`limit+1` 探测） |
| 游标管理 | 自动（内部维护） | 自动推进 + 通过 `CursorValues()` 读取断点 | 手动（调用方持久化 `NextCursorValues`） |

**`core.CursorPageResult` 结构：**

| 字段 | 类型 | 说明 |
|------|------|------|
| `Items` | `[]*R` | 当前页数据 |
| `Total` | `int64` | 总数（仅 `needTotal=true` 时有效） |
| `HasMore` | `bool` | 是否还有下一页数据 |
| `NextCursorValues` | `[]any` | 下一页游标值（`HasMore=false` 时为 nil） |

##### 直接使用构建器

```go
b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.SetFilter(func(db *gorm.DB) *gorm.DB {
    return db.Where("status = ?", 1)
})
b.SetCursorField("id")
b.SetLimit(20)

// 第一页
page, err := b.QueryPage(ctx)
if err != nil {
    return err
}
// page.Items: 当前页数据
// page.HasMore: 是否有下一页
// page.NextCursorValues: 传入 SetCursorValue 用于下一页查询

// 下一页：设置上一页返回的游标值
if page.HasMore {
    b.SetCursorValue(page.NextCursorValues...)
    nextPage, err := b.QueryPage(ctx)
    // ...
}
```

##### 使用 List 与选项模式

```go
list := builder.NewList[User]()
list.SetDataSource(builder.Gorm)
list.SetScope(builder.NewGormScope[User](
    func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", 1) },
    nil,
))

// 第一页
page, err := list.QueryPage(ctx,
    builder.WithData(builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))),
    builder.WithCursorField("id"),
    builder.WithLimit(20),
)

// 下一页：传入游标值
nextPage, err := list.QueryPage(ctx,
    builder.WithData(builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))),
    builder.WithCursorField("id"),
    builder.WithCursorValue(page.NextCursorValues...),
    builder.WithLimit(20),
)
```

##### MongoDB QueryPage

```go
b := builder.NewMongoBuilder[Doc](builder.NewDBProxyWithAdapters(builder.NewMongoAdapter(collection)))
b.SetFilter(bson.D{{Key: "status", Value: "active"}})
b.SetCursorField("created_at", "_id")
b.SetLimit(20)

page, err := b.QueryPage(ctx)
if err != nil {
    return err
}

// 下一页
if page.HasMore {
    b.SetCursorValue(page.NextCursorValues...)
    nextPage, _ := b.QueryPage(ctx)
}
```

##### ElasticSearch QueryPage

对于 ElasticSearch，`QueryPage` 内部自动管理 PIT（Point-in-Time）生命周期，无需手动处理：

```go
b := builder.NewElasticSearchBuilder[Doc](
    builder.NewDBProxyWithAdapters(builder.NewElasticSearchAdapter(esClient)), "my_index",
)
b.SetFilter(elastic.NewTermQuery("status", "active"))
b.SetCursorField("created_at", "_id")
b.SetLimit(20)

page, err := b.QueryPage(ctx)
// 首页打开 PIT，同一 Builder 在 HasMore=true 时复用；
// HasMore=false、查询出错、SetESIndex 切换索引，或提前终止时通过 defer b.Close() 关闭
```

`ElasticSearchBuilder` 实现了 `io.Closer`：在同一构建器上连续调用 `QueryPage` 时建议配合 `defer b.Close()`，防止提前停止翻页导致 PIT 悬空到 `keep_alive` 超时。通过 `List.QueryPage` 调用时，一次性构建器的内部 PIT 会在方法返回前自动关闭，不会产生句柄泄漏。

未设置 `SetCursorValue` 时，`QueryPage` 与 GORM / MongoDB 一样，可以把 `SetStart` 当作单字段数值游标。

> **注意：** 如果需要显式控制 PIT（例如跨请求分页、客户端管理 PIT ID 的场景），请使用 `QueryPageWithPIT` —— 参见下方 [ElasticSearch 跨请求分页](#elasticsearch-跨请求分页pit--search_after) 章节。

#### OpenCursor（Pull 模式游标迭代器）

`OpenCursor` 返回原生零协程 Pull 游标（`*Cursor[R]`），内部采用纯状态机实现（无后台 goroutine，也无 `iter.Pull2` 协程切换开销）。内置的 `GormBuilder`、`MongoBuilder`、`ElasticSearchBuilder` 均实现了可选能力接口 `CursorOpener[R]`，`List.OpenCursor` 则提供一致的选项模式门面。

**核心能力与契约：**
- **双消费模式**：支持逐条拉取（`Next()` + `Item()`）与按批拉取（`NextBatch()` + `Batch()`）。若通过 `Next()` 仅消费了当前批的部分记录后切到 `NextBatch()`，会先交出当前批剩余未消费记录，不丢不重。
- **直接访问元信息与断点**：`Total()` 在 `needTotal=true` 时返回首批次统计总数（结束后保持不变），在 `needTotal=false` 时返回最近一批记录数；`CursorValues()` 返回当前批游标值的防御性拷贝，并在自然结束或尾批缺少 sort 值时保留高水位断点。
- **显式资源生命周期（`io.Closer`）**：`OpenCursor` 成功后应立即 `defer cur.Close()`。自然到达 EOF 或发生迭代错误时也会立即自动释放后端资源（如 ElasticSearch PIT）并恢复构建器状态。`Close()` 幂等且首次调用返回底层关闭错误；`Err()` 返回迭代期首个错误（`Close()` 不会清除已记录的 `Err()`）。
- **nil 与零值安全**：对 `nil` `*Cursor[R]` 或零值 `Cursor[R]{}` 调用任意方法均为安全无操作。
- **单构建器单活动游标约束**：同一构建器实例同一时刻仅允许存在一个活动游标；在活动游标结束或 `Close()` 之前，重复调用 `OpenCursor` / `QueryCursor` 或交错执行 `QueryList` / `QueryPage` / `QueryPageWithPIT` 均会返回 `ErrCursorAlreadyActive`。需要并发或双游标交错拉取时，请使用 `Clone()` 或 `List.OpenCursor`（每次基于隔离副本）。

##### 逐条与按批拉取

```go
b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.SetFilter(func(db *gorm.DB) *gorm.DB {
    return db.Where("status = ?", 1)
}).SetCursorField("id").
    SetLimit(100).
    SetNeedPagination(false).
    SetNeedTotal(true)

cur, err := b.OpenCursor(ctx)
if err != nil {
    return err
}
defer func() { _ = cur.Close() }()

// 按批拉取（也可使用 cur.Next() / cur.Item() 逐条拉取）
for cur.NextBatch() {
    batch := cur.Batch()
    if err := bulkWrite(ctx, batch); err != nil {
        return err // defer cur.Close() 会立即释放后端资源
    }
    saveCheckpoint(cur.CursorValues()) // 记录当前批高水位游标
}
if err := cur.Err(); err != nil {
    return err
}
// 到达 EOF 后仍可读取 cur.Total() 与 cur.CursorValues()
```

##### 通过 `List.OpenCursor` 进行双游标同步归并

当需要在单个 goroutine 内协调推进多个流时（Push `iter.Seq2` 无法直接表达），Pull 游标非常自然：

```go
userCur, err := userList.OpenCursor(ctx,
    builder.WithCursorField("id"),
    builder.WithLimit(100),
    builder.WithNeedPagination(false),
    builder.WithNeedTotal(false),
)
if err != nil {
    return err
}
defer func() { _ = userCur.Close() }()

orderCur, err := orderList.OpenCursor(ctx,
    builder.WithCursorField("customer_id", "id"),
    builder.WithLimit(100),
    builder.WithNeedPagination(false),
    builder.WithNeedTotal(false),
)
if err != nil {
    return err
}
defer func() { _ = orderCur.Close() }()

hasUser, hasOrder := userCur.Next(), orderCur.Next()
for hasUser && hasOrder {
    u, o := userCur.Item(), orderCur.Item()
    switch {
    case uint64(u.ID) == o.CustomerID:
        handleMatch(u, o)
        hasOrder = orderCur.Next()
    case uint64(u.ID) < o.CustomerID:
        hasUser = userCur.Next()
    default:
        hasOrder = orderCur.Next()
    }
}
if err := errors.Join(userCur.Err(), orderCur.Err()); err != nil {
    return err
}
```

完整可运行示例参见 [examples/cursor-pull/main.go](../examples/cursor-pull/main.go)。

#### 提前终止

由于 `QueryCursor` 返回标准的 Go 迭代器，你可以随时使用 `break` 终止遍历：

```go
count := 0
for user, err := range b.QueryCursor(ctx) {
    if err != nil {
        break
    }
    count++
    if count >= 1000 {
        break // 取到 1000 条后停止
    }
}
```

#### 游标查询与 Explain

配置了游标字段后，`Explain` 会输出游标查询模式的首批查询语句：

```go
b := builder.NewGormBuilder[User](builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db)))
b.SetFilter(func(db *gorm.DB) *gorm.DB {
    return db.Where("status = ?", 1)
})
b.SetCursorField("id")
b.SetLimit(100)

sql, err := b.Explain(ctx)
// 输出: [CursorQuery] SELECT * FROM `users` WHERE status = ? ORDER BY id ASC LIMIT 100 | args: [1] | cursor_fields: [id]
```

#### ElasticSearch 跨请求分页（PIT + `search_after`）

在 ElasticSearch 中，传统 `from + size` 分页在跨请求场景下，若期间发生 refresh/数据更新，可能出现页间不稳定（重复或漏数）。

`ElasticSearchBuilder` 现提供 PIT 单页查询能力：

- `SetPITID(pitID)`：续用上一次 PIT 会话。
- `SetCursorValue(...)`：设置上一页返回的游标值。
- `QueryPageWithPIT(ctx)`：查询一页并返回 `core.ESPITPageResult`。

同样可以通过 `List` 选项模式使用：

```go
list := builder.NewList[Doc]()
list.SetDataSource(builder.ElasticSearch)
list.SetScope(builder.NewElasticSearchScope[Doc](elastic.NewMatchAllQuery()))

page, err := list.QueryPageWithPIT(ctx,
    builder.WithData(builder.NewDBProxyWithAdapters(builder.NewElasticSearchAdapter(esClient))),
    builder.WithESIndex("my_index"),
    builder.WithCursorField("created_at", "id"),
    builder.WithPITID(prevPitID),
    builder.WithCursorValue(prevCursorValues...),
    builder.WithPitKeepAlive(time.Minute),
    builder.WithLimit(20),
)
```

**`core.ESPITPageResult` 结构**（内嵌 `core.CursorPageResult`，继承其所有字段：`Items`、`Total`、`HasMore`、`NextCursorValues`）：

| 字段 | 类型 | 说明 |
|------|------|------|
| *（继承）* | | `core.CursorPageResult` 的所有字段（参见[上方](#querypage单批次游标分页)） |
| `PitID` | `string` | Point-in-Time ID，用于下一次请求（`HasMore=false` 时为空） |

```go
es := builder.NewElasticSearchBuilder[Doc](builder.NewDBProxyWithAdapters(builder.NewElasticSearchAdapter(esClient)), "my_index")
es.SetFilter(elastic.NewMatchAllQuery()).
   SetCursorField("created_at", "id").
   SetLimit(20)

// 下一次请求：恢复上一页返回的值
es.SetPITID(prevPitID).SetCursorValue(prevCursorValues...)

page, err := es.QueryPageWithPIT(ctx)
if err != nil {
    return err
}
// 持久化 page.PitID + page.NextCursorValues，供下一页继续使用
```

业务对接建议：

- PIT 存在保活窗口；若 PIT 过期/无效，建议从第一页重启并重新申请 PIT。
- 建议使用稳定排序键（如业务时间 + 唯一 ID），确保 `search_after` 顺序可预期。
- Elasticsearch 会在 PIT 查询的 sort values 末尾追加隐式 `_shard_doc` tiebreaker。`QueryPage` / `QueryPageWithPIT` 会将其裁剪，使 `NextCursorValues` 与声明的排序键一一对应，可直接通过 `SetCursorValue(...)` 传回续查。这要求游标字段组合唯一；否则请显式加入 `_shard_doc`（如 `SetCursorField("created_at", "_shard_doc")`，仅限同一 PIT 内续查），此时不会被裁剪。`QueryCursor` 内部续查保留完整 sort values。
- ElasticSearch 游标模式下设置了辅助 `SetSort(...)` 时，`NextCursorValues` 按显式排序键（游标字段在前、辅助排序在后）逐一返回，可原样通过 `SetCursorValue(...)` 传回，并作为 `search_after` 发送。也可以只传游标字段值（如 `SetCursorValue(lastID)` 或 `SetStart(n)`）：由于 `search_after` 必须与完整 sort 对齐，此时 QueryBuilder 改用"严格位于游标元组之后"的范围过滤续查（语义与 Gorm/Mongo 一致），要求游标字段唯一、会排除缺少游标字段的文档，且不支持 `_shard_doc` / `_doc` / `_score` 作为游标字段。其他数量的游标值返回 `ErrCursorMismatch`。Gorm 与 Mongo 的游标值只包含游标字段，保持严格数量校验。
- `HasMore` 基于 `limit+1` 探测，可作为翻页提示；业务上仍应以返回的 cursor/token 为准。
- `QueryPageWithPIT` 会经过中间件管道，并由 `ObservabilityMiddleware` 记录为 `querybuilder.ElasticSearch.pit_cursor`；内置缓存中间件会自动旁路 PIT 页。

后端 API 协议参考（业务层）：

- 请求参数：
  - `page_size`: 整数
  - `page_token`: 透传字符串（可选，首批为空）
- 响应参数：
  - `items`: 数据数组
  - `next_page_token`: 透传字符串（可选，无下一页时为空）
  - `has_more`: 布尔值

推荐 `page_token` 方案：

1. 组装载荷：`{"pit_id":"...","cursor_values":[...],"exp":...,"v":1}`。
2. JSON 序列化后进行 Base64URL 编码。
3. 按安全要求增加完整性保护（HMAC 签名）或机密性保护（AES-GCM 加密）。
4. 每次请求先校验版本/过期时间/签名，再调用 `SetPITID` + `SetCursorValue`。

### Scope 辅助函数

在 `List` 模式下，通过 `List.SetScope` 配合 Scope 辅助函数设置 filter/sort，无需手写中间件签名和类型断言：

```go
// MySQL (GORM)
list.SetScope(builder.NewGormScope[model.User](
    func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", 1) },
    func(db *gorm.DB) *gorm.DB { return db.Order("created_at DESC") },
))

// MongoDB
list.SetScope(builder.NewMongoScope[model.Doc](
    bson.D{{Key: "status", Value: "active"}},
    bson.D{{Key: "created_at", Value: -1}},
))

// ElasticSearch
list.SetScope(builder.NewElasticSearchScope[model.Doc](
    elastic.NewTermQuery("status", "active"),
    elastic.NewFieldSort("created_at").Order(false),
))
```

| 辅助函数 | 适用构建器 | filter 参数类型 | sort 参数类型 |
|---------|-----------|----------------|---------------|
| `NewGormScope` | `GormBuilder` | `func(*gorm.DB) *gorm.DB` | `func(*gorm.DB) *gorm.DB` |
| `NewMongoScope` | `MongoBuilder` | `bson.D` | `bson.D` |
| `NewElasticSearchScope` | `ElasticSearchBuilder` | `elastic.Query` | `...elastic.Sorter` |

filter 或 sort 参数传 `nil` 时将被忽略，不会影响查询流程。

### 聚合统计

当普通列表查询不够用，需要做一张小汇总表时，可以使用 `agg` 包。例如按地区统计订单数、销售额、平均金额、独立买家数等。你可以通过 `SetSpec` 复用完整的 `agg.Spec`，也可以从空配置开始，通过链式方法逐步补充分组和指标。

#### 基本用法

下面的例子按地区统计已支付订单：包含订单总数、去重买家数、支付总金额和去重金额求和。

```go
import (
    "context"
    "fmt"

    builder "github.com/fantasticbin/QueryBuilder/v2"
    "github.com/fantasticbin/QueryBuilder/v2/agg"
    "gorm.io/gorm"
)

type Order struct {
    ID         uint64
    Region     string
    CustomerID uint64
    Amount     float64
    Status     string
}

type SalesSummary struct {
    Region          string  `gorm:"column:region" bson:"region" json:"region"`
    Count           int64   `gorm:"column:order_count" bson:"order_count" json:"order_count"`
    BuyerCount      int64   `gorm:"column:buyer_count" bson:"buyer_count" json:"buyer_count"`
    UniqueAmountSum float64 `gorm:"column:unique_amount_sum" bson:"unique_amount_sum" json:"unique_amount_sum"`
    Amount          float64 `gorm:"column:amount_sum" bson:"amount_sum" json:"amount_sum"`
}

func summarize(ctx context.Context, db *gorm.DB) error {
    data := builder.NewDBProxyWithAdapters(builder.NewGormAdapter(db))
    query := agg.NewGormBuilder[Order, SalesSummary](data)
    query.GroupBy("region", "region").
        Count("order_count").
        CountDistinct("customer_id", "buyer_count").
        Sum("amount", "amount_sum").
        SumDistinct("amount", "unique_amount_sum").
        SetStart(0).
        SetLimit(100)
    query.SetFilter(func(db *gorm.DB) *gorm.DB {
        return db.Where("status = ?", "paid")
    })

    result, err := query.Query(ctx)
    if err != nil {
        return err
    }
    fmt.Println("groups:", result.Total)
    for _, row := range result.Rows {
        fmt.Println(row.Region, row.Count, row.BuyerCount, row.UniqueAmountSum, row.Amount)
    }
    return nil
}
```

`GroupBy` 用来添加分组字段。`Count`、`CountDistinct`、`Sum`、`SumDistinct`、`Avg`、`Min`、`Max` 用来添加需要输出的统计值。每个 `Alias` 都要和结果结构体的字段标签对应，例如上面的 `buyer_count` 会写入 `SalesSummary.BuyerCount`。同一个结果结构体需要兼容多个数据源时，可以同时声明 `gorm`、`bson` 和 `json` 标签。

分组默认按升序排列。需要倒序时，可以使用 `GroupByDesc`，或通过 `AddGroup(agg.Group{...})` 设置 `Descending: true`。

分组聚合结果支持偏移分页：`SetStart(start)` 会在过滤、HAVING 和排序之后跳过指定数量的分组，`SetLimit(limit)` 控制页大小。分组查询默认页大小仍为 100，`Limit` 最大为 5000。`Result.Total` 表示 HAVING 后的聚合结果行数，也就是分组数，不是原始记录数；如果不需要总数，可调用 `SetNeedTotal(false)` 跳过 total 查询，或用 `SetTotalLimit(n)` 限制昂贵的总数统计。没有配置 `Groups` 的汇总查询仍返回一行，分页不生效，并返回 `Total=1`。

> **与列表/游标查询的 API 对称性：** 聚合构建器刻意暴露与列表、游标构建器**完全一致**的分页 API —— `SetStart` / `SetLimit` / `SetNeedTotal` / `SetTotalLimit`，且 `Result.Total` 与 `core.ListResult.Total` 对齐。这样同一套带偏移与总数页脚的翻页 UI 组件可以无缝驱动列表视图和聚合视图，无需分支判断。`needTotal` 默认 `true`，与列表查询默认值一致；聚合的缓存/可观测中间件也按相同的分页维度（`start`、`limit`、`needTotal`、`totalLimit`）生成缓存键与指标，从而保证两类查询在缓存与监控上表现一致。

> ⚠️ **Elasticsearch 全量扫描风险：** 分组查询在 `needTotal=true` 且未设 `totalLimit` 时，或排序无法由 composite 源顺序表达（按指标 / 非前缀分组排序）时，必须扫描全部 composite 页。常规数值指标的 HAVING 在每页通过服务端 `bucket_selector` 提前过滤（`SumDistinct` / `scripted_metric` 因 ES `buckets_path` 不支持而自动回退为客户端过滤），且整页桶被过滤空时仍会按 `after_key` 继续翻页；按指标排序时仍需在客户端物化剩余 bucket。高基数分组建议优先 `SetNeedTotal(false)` 跳过总数，或用 `SetTotalLimit(n)` 封顶总数统计。`Explain` 的 `client_post_processing` 会标注 `full_scan`，并列出 `total` / `orders` 等触发原因。

需要按时间字段截断后再分组时，可以使用 `GroupByDate` 或 `GroupByDateWithTimeZone`：

```go
query.GroupByDateWithTimeZone("created_at", "created_day", agg.TimeIntervalDay, "Asia/Shanghai")
```

所有后端上的时间桶均解码为 `time.Time`。MySQL 时区转换使用 `CONVERT_TZ(field, '+00:00', tz)`，默认按 UTC 存储解释；使用 `Asia/Shanghai` 等命名时区需确保 MySQL 已加载时区表（`mysql_tzinfo_to_sql`），否则请使用 `+08:00` 这类固定偏移。周桶遵循 ISO 8601（周一为一周起始，年初/年末周所属年份可能与日历年不同）。

#### 切换数据源

构建器默认从空 `Spec` 开始，常用写法是直接链式配置。如果 `Spec` 来自公共配置或业务模板，也可以通过 `SetSpec` 复用：

```go
spec := agg.Spec{
    Groups: []agg.Group{{Field: "region", Alias: "region"}},
    Metrics: []agg.Metric{
        {Func: agg.Count, Alias: "order_count"},
        {Func: agg.Count, Field: "customer_id", Alias: "buyer_count", Distinct: true},
        {Func: agg.Sum, Field: "amount", Alias: "unique_amount_sum", Distinct: true},
    },
}

gormQuery := agg.NewGormBuilder[Order, SalesSummary](data)
gormQuery.SetSpec(spec)

mongoQuery := agg.NewMongoBuilder[SalesSummary](data)
mongoQuery.SetSpec(spec)

esQuery := agg.NewElasticSearchBuilder[SalesSummary](data, "orders")
esQuery.SetSpec(spec)
```

在 GORM、MongoDB、Elasticsearch 上，`EXISTS` / `IS NOT NULL` 统一表示「字段存在且非空」，`NOT EXISTS` / `IS NULL` 统一表示「字段缺失或为 null」。跨数据源复用同一份 `Spec` 前，建议调用 `agg.AnalyzeSpec(ds, spec)` 检查 `Plan.Notes`，其中会列出仍需知晓的差异，例如 Elasticsearch 的近似 `CountDistinct` 与周 / 季度桶的方言差异。

三个构建器都提供 `SetFilter`、`Clone`、`Use`、`Query` 和 `Explain`。`SetFilter` 保留各数据源自己的写法：GORM 使用 `func(*gorm.DB) *gorm.DB`，MongoDB 使用 `bson.D`，Elasticsearch 使用 `elastic.Query`。

#### 支持的统计函数

| 函数 | 构建器方法 | 用途 | `Field` |
|------|------------|------|---------|
| `agg.Count` | `.Count(alias)` | 统计匹配记录数 | 不填写 |
| `agg.Count` 且 `Distinct: true` | `.CountDistinct(field, alias)` | 统计字段的非空去重数量 | 必填 |
| `agg.Sum` | `.Sum(field, alias)` | 求和 | 必填 |
| `agg.Sum` 且 `Distinct: true` | `.SumDistinct(field, alias)` | 对字段的非空去重值求和 | 必填 |
| `agg.Avg` | `.Avg(field, alias)` | 求平均值 | 必填 |
| `agg.Min` | `.Min(field, alias)` | 求最小值 | 必填 |
| `agg.Max` | `.Max(field, alias)` | 求最大值 | 必填 |

至少要配置一个指标，指标和分组的别名不能重复。字段名只支持普通字段或点分字段，例如 `amount`、`customer.region`，不支持直接传入表达式。

#### 条件指标、HAVING 与排序

通过类似 GORM 的比较表达式配合 `*If` 方法，可以只统计满足简单字段比较条件的记录：

```go
query.GroupBy("region", "region").
    Count("total").
    CountIf("paid_total", "status = ?", "paid").
    SumIf("amount", "paid_amount", "status = ?", "paid").
    Having("paid_amount >= ?", 10000).
    OrderByDesc("paid_amount").
    SetLimit(20)
```

`CountIf`、`CountDistinctIf`、`SumIf`、`SumDistinctIf`、`AvgIf`、`MinIf`、`MaxIf` 支持经过校验的字段谓词，例如 `status = ?`、`status IN ?`、`amount BETWEEN ? AND ?`、`name LIKE ?`、`deleted_at IS NULL`、`archived_at EXISTS`。支持的字段谓词操作符包括 `=`、`==`、`!=`、`<>`、`>`、`>=`、`<`、`<=`、`IN`、`NOT IN`、`BETWEEN`、`LIKE`、`NOT LIKE`、`EXISTS`、`NOT EXISTS`、`IS NULL`、`IS NOT NULL`。`BETWEEN` 使用 `agg.Range{Start: ..., End: ...}`，`IN` / `NOT IN` 需要传入非空切片；如果类型化写法更清晰，可以使用 `MetricWhere(fn, field, alias, agg.Condition{...})`。

`OrderBy` 和 `OrderByDesc` 可以引用分组别名或指标别名。`Having` 用于按指标别名过滤分组后的结果，支持同样的比较表达式写法，比较值要求为数值。对 Elasticsearch 的分组 `Having`，构建器会分页读取 composite buckets，并在客户端过滤后再应用 offset 和 limit。排序如果是分组别名的前缀顺序，会继续交给 composite source；按指标排序或按非前缀分组别名排序时，需要读取完整 bucket 集合后再排序和分页。`Explain` 会通过 `client_post_processing` 标记客户端处理，并用 `full_scan` 标明是否必须收集全部 buckets。

#### 查看生成的查询

想确认底层会发出什么查询时，可以调用 `Explain`。它只返回 SQL、MongoDB aggregation pipeline 或 Elasticsearch DSL，不会执行查询：

```go
statement, err := query.Explain(ctx)
```

对于去重计数和去重求和，GORM 会生成 `COUNT(DISTINCT field)` 或 `SUM(DISTINCT field)`，MongoDB 使用单阶段 `$addToSet` 配合 `$project` 去空（不再使用 `$facet`）。Elasticsearch 的去重计数使用近似的 `cardinality`，去重求和使用 `scripted_metric`（同时兼容单值与多值数值字段）；高基数字段会把去重值保存在聚合状态里，因此建议只用于取值范围受控的数值字段。

`Explain` 输出还会包含一份紧凑的 `PlanFlags` 位掩码，用于标记是否使用时间桶、条件/去重指标、MongoDB `$addToSet` 去重、Elasticsearch scripted metric，以及 Elasticsearch 是否需要客户端后处理。同一份摘要可以通过 `Meta().Plan` 读取，单项判断使用 `Plan.Has(flag)`；`AggregateObservabilityMiddleware` 仍会记录展开后的聚合查询属性，其中分组、指标、HAVING、排序数量会从 spec 推导。

#### 使用限制

- 分组查询支持 `Start + Limit` 偏移分页；分组页大小默认 100，`Limit` 最大为 5000
- 没有配置 `Groups` 时返回一行汇总结果，分页不生效，并返回 `Total=1`
- 分组字段为空或不存在的记录不会进入统计，指标字段为空时会被忽略
- 空求和在不同数据源上的结果不一致；结果字段需用 `*float64` 等指针类型才能观察到差异。如需区分"无数据"和真实的 0，请同时添加 `Count`（或 `CountIf`）指标并判断它是否为 `0`：
  - Elasticsearch：没有匹配文档或指标值全部为空或缺失时，`Sum`、`SumIf`、`SumDistinct`、`SumDistinctIf` 返回 `0`
  - GORM：没有匹配行或值全部为 `NULL` 时 `SUM` 返回 `nil`（SQL `NULL`）；分组内有行但都不满足条件时 `SumIf` 返回 `0`；去重求和没有值时返回 `nil`
  - MongoDB：没有 `Groups` 且没有匹配文档时，指标为 `nil`；其他情况下，若分组内的值全部为空或缺失，`$sum` 返回 `0`，去重求和也返回 `0`
  - 没有值时，`Avg`、`Min`、`Max` 在所有数据源上都返回 `nil`
- 在 MySQL 上，对整型列求 `AVG` 会返回有限精度的 `DECIMAL`（默认保留 4 位小数），末位小数可能与其他后端略有差异
- 设置显式排序后，尚未出现在排序列表中的分组键会按声明方向自动追加为 tie-breaker，保证分组分页顺序确定
- 所有后端均支持 `map` 结果类型（如 `map[string]any`）；无分组且无匹配数据时返回已初始化的空 map。在 GORM 上，map 键须兼容字符串（`string`、具名字符串类型或 `any`），并会拒绝整数转 `string`、切片转定长数组等不安全反射转换
- 目前只有 `Count` 和 `Sum` 支持 distinct
- HAVING 当前只支持按指标别名过滤，且比较值需为数值；分组游标分页暂不支持
- 字段谓词会经过结构化校验，不支持直接传入任意 SQL、MongoDB 或 Elasticsearch 原始表达式
- 聚合查询的缓存和可观测中间件位于 `middleware`，入口为 `AggregateCacheMiddleware` 和 `AggregateObservabilityMiddleware`

---

## API 参考

### Querier 接口

| 方法 | 说明 |
|------|------|
| `Use(middleware)` | 添加中间件到查询管道 |
| `SetStart(start)` | 设置分页起始位置 |
| `SetLimit(limit)` | 设置每页数据条数（最大值：5000） |
| `SetNeedTotal(bool)` | 设置是否需要查询总数 |
| `SetTotalLimit(limit)` | 设置总数统计上限，`0` 表示精确统计 |
| `SetNeedPagination(bool)` | 设置是否需要分页（ElasticSearch `QueryList` 关闭分页时最多返回 10000 条，即默认 `index.max_result_window`；更大数据量的全量遍历请使用 `QueryCursor`） |
| `SetFields(fields...)` | 设置指定字段 |
| `SetBeforeQueryHook(hook)` | 设置查询前置钩子 |
| `SetAfterQueryHook(hook)` | 设置查询后置钩子 |
| `SetCursorField(fields...)` | 设置游标分页排序字段 |
| `SetCursorValue(values...)` | 设置游标初始值（用于从指定位置恢复遍历） |
| `QueryList(ctx)` | 执行查询，返回 `*core.ListResult` |
| `QueryCursor(ctx)` | 执行游标分页查询，返回延迟初始化、可重复迭代的 `iter.Seq2` 迭代器 |
| `QueryPage(ctx)` | 执行单批次游标分页查询，返回 `*core.CursorPageResult`（items + has_more + next_cursor） |

### 构建器专属方法

| 方法 | 适用构建器 | 说明 |
|------|-----------|------|
| `SetFilter(...)` | 所有构建器 | 设置数据源专属过滤条件 |
| `SetSort(...)` | 所有构建器 | 设置数据源专属排序条件 |
| `Clone()` | 所有构建器 | 创建独立副本，用于并发分叉查询 |
| `OpenCursor(ctx)` | 所有构建器（`CursorOpener[R]`） | 打开 Pull 模式游标 `*Cursor[R]`（亦可通过 `List.OpenCursor` 调用） |
| `SetESIndex(index)` | `ElasticSearchBuilder` | 设置/修改 ES 索引名（切换索引时自动关闭旧内部 PIT） |
| `SetPitKeepAlive(keepAlive)` | `ElasticSearchBuilder` | 设置 PIT（Point-in-Time）保活时长 |
| `SetPITID(pitID)` | `ElasticSearchBuilder` | 设置 PIT ID，用于跨请求分页续查 |
| `QueryPageWithPIT(ctx)` | `ElasticSearchBuilder` | 执行基于 PIT 的单批次分页查询，返回 `*core.ESPITPageResult` |
| `Close()` | `ElasticSearchBuilder` | 幂等关闭 `QueryPage` 保留的内部 PIT（实现 `io.Closer`） |
| `Explain(ctx)` | 所有构建器 | 预览生成的查询语句（Dry Run） |

### Cursor[R] 方法（Pull 游标）

| 方法 | 说明 |
|------|------|
| `Next() bool` | 推进到下一条记录，当前批缓冲耗尽时自动按游标拉取下一批 |
| `Item() *R` | 返回最近一次 `Next()` 定位的记录（未调用 `Next()`、调用 `NextBatch()`、EOF 或 `Close()` 后返回 `nil`） |
| `NextBatch() bool` | 推进到下一批记录（若此前 `Next()` 仅消费了本批部分记录，会先返回剩余未消费尾部） |
| `Batch() []*R` | 返回最近一次 `NextBatch()` 定位的批次切片（未调用 `NextBatch()`、调用 `Next()`、EOF 或 `Close()` 后返回 `nil`） |
| `Total() int64` | `needTotal=true` 时返回首批次统计总数（EOF 后保持）；`needTotal=false` 时返回最近一批记录数 |
| `CursorValues() []any` | 返回最近一次非空批次末条游标值的防御性拷贝（EOF 后保留高水位断点） |
| `Err() error` | 返回迭代期间遇到的首个错误（`Close()` 不清除已记录错误；关闭期错误由 `Close()` 返回） |
| `Close() error` | 幂等释放后端资源与构建器临时游标状态（实现 `io.Closer`）；首次调用返回关闭期错误 |

### List 查询选项

| 选项 | 说明 |
|------|------|
| `WithData(data)` | 设置本次查询的数据代理 |
| `WithStart(start)` | 设置分页起始位置 |
| `WithLimit(limit)` | 设置每页数据条数 |
| `WithNeedTotal(bool)` | 设置是否需要查询总数 |
| `WithTotalLimit(limit)` | 设置总数统计上限，`0` 表示精确统计 |
| `WithNeedPagination(bool)` | 设置是否需要分页 |
| `WithFields(fields...)` | 设置指定字段 |
| `WithCursorField(fields...)` | 设置游标分页排序字段 |
| `WithCursorValue(values...)` | 设置游标初始值 |
| `WithESIndex(index)` | 在 `List` 模式下设置 Elasticsearch 索引名 |
| `WithPITID(pitID)` | 续用 Elasticsearch PIT 分页会话 |
| `WithPitKeepAlive(duration)` | 设置 Elasticsearch PIT 保活时长 |

### 聚合构建器方法

`agg.Builder` 接口上的方法（同样可在 `agg.SpecBuilder` 上使用以独立构建 `Spec`）。所有配置方法均支持链式调用。

#### 执行与元信息

| 方法 | 说明 |
|------|------|
| `Query(ctx)` | 执行聚合查询，返回 `*agg.Result[A]` |
| `Explain(ctx)` | 预览生成的聚合查询语句（Dry Run） |
| `Meta()` | 返回聚合查询元信息（数据源、规范、执行计划标志等） |

#### 管道与规范

| 方法 | 说明 |
|------|------|
| `Use(middleware)` | 添加聚合中间件到查询管道 |
| `SetBeforeHook(hook)` | 设置执行前置钩子 |
| `SetAfterHook(hook)` | 设置执行后置钩子 |
| `ConfigureSpec(options...)` | 通过 `SpecOption` 函数批量配置聚合规范 |
| `SetSpec(spec)` | 替换整个聚合规范 |

#### 分组

| 方法 | 说明 |
|------|------|
| `SetGroups(groups...)` | 替换全部分组字段 |
| `AddGroup(group)` | 追加一个完整分组配置 |
| `GroupBy(field, alias)` | 追加一个升序分组字段 |
| `GroupByDesc(field, alias)` | 追加一个降序分组字段 |
| `GroupByDate(field, alias, interval)` | 追加一个升序时间桶分组字段 |
| `GroupByDateWithTimeZone(field, alias, interval, timeZone)` | 追加一个带时区的时间桶分组字段 |

#### 指标

| 方法 | 说明 |
|------|------|
| `SetMetrics(metrics...)` | 替换全部聚合指标 |
| `AddMetric(metric)` | 追加一个完整指标配置 |
| `Metric(fn, field, alias)` | 追加一个指定聚合函数的指标 |
| `MetricIf(fn, field, alias, expression, value)` | 追加条件指标，条件使用 `"field = ?"` 表达式 |
| `MetricWhere(fn, field, alias, condition)` | 追加条件指标，使用类型化 `Condition` |
| `Count(alias)` | 统计匹配记录数 |
| `CountIf(alias, expression, value)` | 统计满足条件的记录数 |
| `CountDistinct(field, alias)` | 统计字段去重（非空）计数 |
| `CountDistinctIf(field, alias, expression, value)` | 统计满足条件的字段去重计数 |
| `Sum(field, alias)` | 求和 |
| `SumIf(field, alias, expression, value)` | 对满足条件的值求和 |
| `SumDistinct(field, alias)` | 对字段去重（非空）值求和 |
| `SumDistinctIf(field, alias, expression, value)` | 对满足条件的去重值求和 |
| `Avg(field, alias)` | 求平均值 |
| `AvgIf(field, alias, expression, value)` | 对满足条件的值求平均值 |
| `Min(field, alias)` | 求最小值 |
| `MinIf(field, alias, expression, value)` | 对满足条件的值求最小值 |
| `Max(field, alias)` | 求最大值 |
| `MaxIf(field, alias, expression, value)` | 对满足条件的值求最大值 |

#### 排序、HAVING、上限与分页

| 方法 | 说明 |
|------|------|
| `SetOrders(orders...)` | 替换全部结果排序规则 |
| `AddOrder(order)` | 追加一个结果排序规则 |
| `OrderBy(alias)` | 追加一个升序排序规则（按指标/分组别名） |
| `OrderByDesc(alias)` | 追加一个降序排序规则 |
| `SetHavings(havings...)` | 替换全部聚合后过滤条件 |
| `AddHaving(having)` | 追加一个聚合后过滤条件 |
| `Having(expression, value)` | 追加 HAVING 过滤，条件使用 `"alias >= ?"` 表达式 |
| `SetLimit(limit)` | 设置返回分组的数量上限 |
| `SetStart(start)` | 设置分组结果的分页起始偏移 |
| `SetNeedTotal(bool)` | 设置是否返回总分组数 |
| `SetTotalLimit(limit)` | 设置总数统计上限，`0` 表示精确统计 |

---

## 支持的数据源

| 数据源           | 构建器 | Filter 类型 | Sort 类型 |
|---------------|--------|-------------|-----------|
| Gorm          | `GormBuilder` | `GormScope` (`func(*gorm.DB) *gorm.DB`) | `GormScope` |
| MongoDB       | `MongoBuilder` | `MongoFilter` (`bson.D`) | `MongoSort` (`bson.D`) |
| ElasticSearch | `ElasticSearchBuilder` | `elastic.Query` | `...elastic.Sorter` |

---

## 贡献

欢迎提交 Issue 和 PR！

---

## License

MIT License

---

## 联系

如有问题或建议，请提交 Issue 或联系作者。
