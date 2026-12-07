package builder

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"regexp"
	"slices"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	"github.com/olivere/elastic/v7"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"gorm.io/gorm"
)

const (
	// Gorm 数据源
	Gorm = core.Gorm
	// MongoDB 数据源
	MongoDB = core.MongoDB
	// ElasticSearch 数据源
	ElasticSearch = core.ElasticSearch
)

var (
	// ErrDataNotConfigured 数据源未正确配置的统一错误
	ErrDataNotConfigured = core.ErrDataNotConfigured
	// ErrDataSourceInvalid 数据源无效
	ErrDataSourceInvalid = core.ErrDataSourceInvalid
	// ErrLimitExceeded limit 超出允许的最大值
	ErrLimitExceeded = errors.New("limit exceeds maximum allowed value (5000)")
	// ErrCursorMismatch cursorValues 与 cursorFields 长度不匹配
	ErrCursorMismatch = errors.New("cursorValues length does not match cursorFields length")
	// ErrPITCursorWithoutPITID ElasticSearch 单批次分页查询模式下未提供 PIT ID 的错误
	ErrPITCursorWithoutPITID = errors.New("PIT ID is required when cursor values are provided")
	// ErrESIndexNotConfigured ElasticSearch 索引未配置
	ErrESIndexNotConfigured = errors.New("elasticsearch index not configured")
	// ErrPITIDNil PIT ID 指针为空（内部编程错误）
	ErrPITIDNil = errors.New("pitID pointer is nil")
	// ErrPITRequiresESBuilder QueryPageWithPIT 仅支持 ElasticSearchBuilder
	ErrPITRequiresESBuilder = errors.New("QueryPageWithPIT requires ElasticSearchBuilder")
	// ErrFetchBatchCursorMissing 游标批次非空时未返回下一页游标值
	ErrFetchBatchCursorMissing = errors.New("fetchBatch must return nextCursorValues when batch is not empty")
	// ErrCursorOpenerNotSupported 自定义 Querier 未实现 CursorOpener 扩展接口
	ErrCursorOpenerNotSupported = errors.New("querier does not implement CursorOpener")
	// ErrCursorAlreadyActive 同一构建器实例已存在未关闭的活动游标，禁止重复打开或交错执行其他查询
	ErrCursorAlreadyActive = errors.New("builder already has an active cursor; close it before opening another or running other queries")
	// ErrInvalidField 字段投影名不是安全的标识符或点分路径
	ErrInvalidField = errors.New("invalid field name")
)

// NewGormAdapter 创建 GORM 数据源适配器
func NewGormAdapter(db *gorm.DB) core.GormAdapter {
	return core.NewGormAdapter(db)
}

// NewMongoAdapter 创建 MongoDB 数据源适配器
func NewMongoAdapter(collection *mongo.Collection) core.MongoAdapter {
	return core.NewMongoAdapter(collection)
}

// NewElasticSearchAdapter 创建 ElasticSearch 数据源适配器
func NewElasticSearchAdapter(client *elastic.Client) core.ElasticSearchAdapter {
	return core.NewElasticSearchAdapter(client)
}

// NewDBProxy 创建数据实例
// 保留旧构造函数签名以兼容现有调用；新数据源请使用 NewDBProxyWithAdapters 或 RegisterAdapter
//
// Deprecated: 请使用 NewDBProxyWithAdapters。该函数将在后续版本中移除
func NewDBProxy(db *gorm.DB, mongodb *mongo.Collection, elasticsearch *elastic.Client) *core.DBProxy {
	return core.NewDBProxy(db, mongodb, elasticsearch)
}

// NewDBProxyWithAdapters 通过适配器创建数据源注册表
func NewDBProxyWithAdapters(adapters ...core.DataSourceAdapter) *core.DBProxy {
	return core.NewDBProxyWithAdapters(adapters...)
}

// selfBuilder 表示能返回自身具体类型的构建器
type selfBuilder[B any] interface {
	self() B
}

// queryBuilder 构建器接口约束，利用自引用泛型约束保证链式调用返回具体构建器类型
// 泛型参数:
//
//	B: 具体构建器类型（自引用）
//	R: 查询结果的实体类型
type queryBuilder[B selfBuilder[B], R any] interface {
	selfBuilder[B]
	// doQuery 执行后端专属的列表查询逻辑
	doQuery(ctx context.Context) ([]*R, int64, error)
	// doCursorQuery 执行后端专属的单批次游标查询逻辑
	doCursorQuery(ctx context.Context, cursorValues []any, isFirstBatch bool, probeHasMore bool) ([]*R, []any, int64, bool, error)
	// cleanupCursorQuery 清理游标查询结束后的后端资源
	cleanupCursorQuery(result *core.CursorPageResult[R], err error)
}

// QuerierList 列表查询执行能力接口
// 泛型参数:
//
//	R: 查询结果的实体类型
type QuerierList[R any] interface {
	// QueryList 执行查询列表操作
	QueryList(ctx context.Context) (*core.ListResult[R], error)
}

// QuerierCursor 游标查询执行能力接口
// 泛型参数:
//
//	R: 查询结果的实体类型
type QuerierCursor[R any] interface {
	// QueryCursor 执行游标分页查询，返回 iter.Seq2 迭代器
	QueryCursor(ctx context.Context) iter.Seq2[*R, error]
	// QueryPage 执行单批次游标分页查询，返回结构化的分页结果
	// 包含当前页数据、是否有下一页、下一页游标值等信息
	QueryPage(ctx context.Context) (*core.CursorPageResult[R], error)
}

// QuerierExplain 查询预览能力接口
type QuerierExplain interface {
	// Explain 返回构建器最终生成的查询语句（Dry Run 模式）
	// 用于调试场景，不会实际执行查询
	Explain(ctx context.Context) (string, error)
}

// Querier 通用查询接口，作为工厂函数的返回类型
// 包含所有配置方法（Setter）和执行能力接口
// 泛型参数:
//
//	R: 查询结果的实体类型
type Querier[R any] interface {
	// Use 添加中间件
	Use(middleware Middleware[R]) Querier[R]
	// SetStart 设置分页起始位置
	SetStart(start uint32) Querier[R]
	// SetLimit 设置每页数据条数
	SetLimit(limit uint32) Querier[R]
	// SetNeedTotal 设置是否需要查询总数
	SetNeedTotal(needTotal bool) Querier[R]
	// SetTotalLimit 设置总数统计上限，0 表示精确统计
	SetTotalLimit(totalLimit uint32) Querier[R]
	// SetNeedPagination 设置是否需要分页
	SetNeedPagination(needPagination bool) Querier[R]
	// SetFields 设置查询字段投影，指定只返回部分字段
	SetFields(fields ...string) Querier[R]
	// SetBeforeQueryHook 设置查询前置钩子
	SetBeforeQueryHook(hook BeforeQueryHook) Querier[R]
	// SetAfterQueryHook 设置查询后置钩子
	SetAfterQueryHook(hook AfterQueryHook[R]) Querier[R]
	// SetCursorField 设置游标分页排序字段（支持多字段）
	SetCursorField(fields ...string) Querier[R]
	// SetCursorValue 设置游标初始值（支持多字段，与 cursorFields 一一对应）
	// 用于断点续查或 App 分页场景，指定游标查询的起始位置
	SetCursorValue(values ...any) Querier[R]

	// 嵌入纯执行能力接口
	QuerierList[R]
	QuerierCursor[R]
	QuerierExplain
	core.QuerierMeta
}

// queryConfig 分页配置
type queryConfig struct {
	start          uint32   // 分页起始位置
	limit          uint32   // 每页数据条数
	totalLimit     uint32   // 总数统计上限，0 表示精确统计
	needTotal      bool     // 是否需要查询总数
	needPagination bool     // 是否需要分页
	fields         []string // 查询字段投影
}

// clone 返回 queryConfig 的深拷贝
func (c queryConfig) clone() queryConfig {
	c.fields = slices.Clone(c.fields)
	return c
}

// queryMode 表示构建器当前的查询执行模式（互斥，零值为普通列表查询）
type queryMode uint8

const (
	queryModeList       queryMode = iota // 普通列表查询（QueryList）
	queryModeCursor                      // 游标迭代查询（OpenCursor / QueryCursor）
	queryModeCursorPage                  // 单批次游标分页查询（QueryPage）
	queryModePITCursor                   // Elasticsearch PIT + search_after 分页（QueryPageWithPIT）
)

func (m queryMode) isCursor() bool { return m != queryModeList }
func (m queryMode) isPage() bool   { return m == queryModeCursorPage || m == queryModePITCursor }
func (m queryMode) isPIT() bool    { return m == queryModePITCursor }

// cursorConfigFlags 表示游标执行期的独立临时标记
type cursorConfigFlags uint8

const (
	cursorCfgOverlaySet cursorConfigFlags = 1 << iota // 已设置当前批次游标覆盖（区分覆盖为 nil 与未覆盖）
	cursorCfgFieldsAuto                               // cursorFields 由 ensureDefaultCursorField 自动注入
	cursorCfgActive                                   // 存在尚未结束/关闭的活动 Pull 游标
)

func (f *cursorConfigFlags) has(flag cursorConfigFlags) bool { return *f&flag != 0 }
func (f *cursorConfigFlags) set(flag cursorConfigFlags)      { *f |= flag }
func (f *cursorConfigFlags) clear(flag cursorConfigFlags)    { *f &^= flag }

// cursorConfig 游标配置与运行期状态
type cursorConfig struct {
	cursorFields       []string          // 游标分页排序字段列表
	parsedCursorFields []cursorSortField // 解析后的游标字段与方向缓存
	cursorValues       []any             // 游标初始值（外部传入，用于断点续查/App分页场景）
	cursorValueOverlay []any             // QueryCursor 当前批次游标，仅影响 GetQueryMeta
	mode               queryMode         // 当前查询执行模式
	flags              cursorConfigFlags // 运行期临时标记位
}

// clone 返回 cursorConfig 的深拷贝，并清理所有运行期临时状态
func (c cursorConfig) clone() cursorConfig {
	if c.flags.has(cursorCfgFieldsAuto) {
		c.cursorFields = nil
		c.parsedCursorFields = nil
	} else {
		c.cursorFields = slices.Clone(c.cursorFields)
		c.parsedCursorFields = slices.Clone(c.parsedCursorFields)
	}
	c.cursorValues = slices.Clone(c.cursorValues)
	c.cursorValueOverlay = nil
	c.mode = queryModeList
	c.flags = 0
	return c
}

// hookChain 钩子与中间件链
type hookChain[R any] struct {
	beforeHook  BeforeQueryHook   // 查询前置钩子
	afterHook   AfterQueryHook[R] // 查询后置钩子
	middlewares []Middleware[R]   // 中间件链
}

// clone 返回 hookChain 的深拷贝
func (c hookChain[R]) clone() hookChain[R] {
	c.middlewares = slices.Clone(c.middlewares)
	return c
}

// builder 查询构建器公共模板基类，使用自引用泛型约束
// 泛型参数:
//
//	B: 具体构建器类型（自引用，满足 queryBuilder 约束）
//	R: 查询结果的实体类型
type builder[B queryBuilder[B, R], R any] struct {
	data       *core.DBProxy
	dataSource core.DataSource // 数据源类型，用于查询元信息
	startTime  time.Time       // 查询开始时间

	queryConfig  // 嵌入分页配置
	cursorConfig // 嵌入游标配置
	hookChain[R] // 嵌入钩子与中间件链

	selfRef    B          // 存储具体子类型引用，用于链式调用返回具体子类型
	querierRef Querier[R] // 存储 Querier 接口引用，避免中间件执行时的类型断言
}

// setSelf 设置具体子类型引用，供子类型构造时调用
// querier 参数同时保存 Querier[R] 接口引用，避免中间件执行时需要类型断言
func (b *builder[B, R]) setSelf(self B, querier Querier[R]) {
	b.selfRef = self
	b.querierRef = querier
}

// applyQueryConfigDefaults 将列表查询的默认分页与总数策略写到构建器上
func (b *builder[B, R]) applyQueryConfigDefaults() {
	b.limit = defaultLimit
	b.needPagination = defaultNeedPagination
	b.needTotal = defaultNeedTotal
}

// 以下方法实现 middlewareProvider[R] 接口，供 newMiddlewareContext 通过接口约束获取数据
func (b *builder[B, R]) getMiddlewares() []Middleware[R] { return b.middlewares }
func (b *builder[B, R]) getQuerierRef() Querier[R]       { return b.querierRef }
func (b *builder[B, R]) getBeforeHook() BeforeQueryHook  { return b.beforeHook }
func (b *builder[B, R]) getAfterHook() AfterQueryHook[R] { return b.afterHook }
func (b *builder[B, R]) setStartTime(t time.Time)        { b.startTime = t }

// GetQueryMeta 返回当前查询元信息的只读快照
// 中间件可通过 builder 参数直接调用此方法获取元数据
// 切片字段返回副本，防止外部意外修改内部状态
func (b *builder[B, R]) GetQueryMeta() core.QueryMeta {
	return core.CloneQueryMeta(core.QueryMeta{
		DataSource:     b.dataSource,
		Start:          b.start,
		Limit:          b.limit,
		NeedTotal:      b.needTotal,
		TotalLimit:     b.totalLimit,
		NeedPagination: b.needPagination,
		IsCursorQuery:  b.mode.isCursor(),
		IsPageQuery:    b.mode.isPage(),
		IsPITQuery:     b.mode.isPIT(),
		StartTime:      b.startTime,
		Fields:         b.fields,
		CursorFields:   b.cursorFields,
		CursorValues:   b.metaCursorValues(),
	})
}

// metaCursorValues 返回写入 QueryMeta 的游标值。
// QueryCursor 分批执行时优先使用当前批次覆盖值，以便缓存键按页隔离。
func (b *builder[B, R]) metaCursorValues() []any {
	if b.flags.has(cursorCfgOverlaySet) {
		return b.cursorValueOverlay
	}
	return b.cursorValues
}

// OverlayCursorValues 设置当前批次游标覆盖，不改动调用方配置的 SetCursorValue。
// 该方法实现 CursorValueOverlayer 接口，通常由 QueryCursor 中间件链在每批执行前调用；
// 自定义 Querier 可实现同接口以接入批次级缓存隔离。
func (b *builder[B, R]) OverlayCursorValues(values []any) {
	b.flags.set(cursorCfgOverlaySet)
	b.cursorValueOverlay = slices.Clone(values)
}

// clearCursorValueOverlay 清除当前批次游标覆盖。
func (b *builder[B, R]) clearCursorValueOverlay() {
	b.cursorValueOverlay = nil
	b.flags.clear(cursorCfgOverlaySet)
}

// QueryList 执行查询列表操作，封装列表查询的通用生命周期
func (b *builder[B, R]) QueryList(ctx context.Context) (*core.ListResult[R], error) {
	if b.flags.has(cursorCfgActive) {
		return nil, ErrCursorAlreadyActive
	}
	b.beginQueryMode(queryModeList)
	if err := b.prepareAndValidate(); err != nil {
		return nil, err
	}

	result, err := newMiddlewareContext[R](b).executeWithMiddlewares(
		ctx,
		func(ctx context.Context) (core.Result[R], error) {
			list, total, err := b.selfRef.doQuery(ctx)
			return &core.ListResult[R]{Items: list, Total: total}, err
		},
	)
	if err != nil {
		return nil, err
	}
	return listResultFromResult(result), nil
}

// OpenCursor 打开 Pull 模式游标迭代器（实现 CursorOpener 接口）
// 在打开阶段完成游标模式标记、参数校验与 BeforeQueryHook 执行，首批次数据延迟到首次 Next/NextBatch 时拉取；
// 每个构建器实例同一时刻仅允许一个活动游标，且迭代结束或 Close() 前禁止在同一实例上重复打开游标或交错执行
// QueryList / QueryPage / QueryPageWithPIT（均会返回 ErrCursorAlreadyActive）；
// 调用方应使用 defer cur.Close() 确保提前退出时及时释放后端资源（如 ES PIT）并恢复构建器状态；
// 如需交错消费多个游标或并发查询，请为每个查询使用独立构建器实例、Clone() 副本或通过 List 调用。
func (b *builder[B, R]) OpenCursor(ctx context.Context) (cur *Cursor[R], err error) {
	if b.flags.has(cursorCfgActive) {
		return nil, ErrCursorAlreadyActive
	}
	b.flags.set(cursorCfgActive)
	b.beginQueryMode(queryModeCursor)
	committed := false
	defer func() {
		if !committed {
			b.finishCursorQuery()
			b.flags.clear(cursorCfgActive)
		}
	}()

	if err = b.prepareAndValidate(); err != nil {
		return nil, err
	}

	cur = newMiddlewareContext[R](b).openCursor(
		ctx,
		func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*R, []any, int64, bool, error) {
			return b.selfRef.doCursorQuery(ctx, cursorValues, isFirstBatch, false)
		},
		func() error {
			defer func() {
				b.finishCursorQuery()
				b.flags.clear(cursorCfgActive)
			}()
			var closeErr error
			if closer, ok := any(b.selfRef).(io.Closer); ok {
				closeErr = closer.Close()
			}
			b.selfRef.cleanupCursorQuery(nil, nil)
			return closeErr
		},
	)
	committed = true
	return cur, nil
}

// QueryCursor 执行游标分页查询，返回逐条产出的迭代器（实现 Querier 接口）
// 延迟初始化：仅在实际开始迭代时才调用 OpenCursor 进入游标查询模式、校验参数并触发钩子与查询，
// 未迭代的返回值不会污染构建器状态；同一返回值也可安全地重复迭代。
func (b *builder[B, R]) QueryCursor(ctx context.Context) iter.Seq2[*R, error] {
	return func(yield func(*R, error) bool) {
		cur, err := b.OpenCursor(ctx)
		if err != nil {
			yield(nil, err)
			return
		}
		defer func() { _ = cur.Close() }()

		for cur.Next() {
			if !yield(cur.Item(), nil) {
				return
			}
		}
		if err := cur.Err(); err != nil {
			yield(nil, err)
		}
	}
}

// QueryPage 执行单批次游标分页查询，返回结构化的分页结果（实现 Querier 接口）
func (b *builder[B, R]) QueryPage(ctx context.Context) (*core.CursorPageResult[R], error) {
	if b.flags.has(cursorCfgActive) {
		return nil, ErrCursorAlreadyActive
	}
	b.beginQueryMode(queryModeCursorPage)
	defer b.finishCursorQuery()
	if err := b.prepareAndValidate(); err != nil {
		return nil, err
	}

	result, err := newMiddlewareContext[R](b).executePageWithMiddlewares(
		ctx,
		func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*R, []any, int64, bool, error) {
			return b.selfRef.doCursorQuery(ctx, cursorValues, isFirstBatch, true)
		},
	)
	b.selfRef.cleanupCursorQuery(result, err)
	if err != nil {
		return nil, err
	}
	return result, nil
}

// prepareAndValidate 执行查询前的参数校验与数据准备
// 包括：数据源配置校验、limit 上下限校验、cursorValues/cursorFields 长度一致性校验、fields 自动清洗
func (b *builder[B, R]) prepareAndValidate() error {
	if b.data == nil {
		return ErrDataNotConfigured
	}

	// 数据源校验
	if err := b.data.CheckConfigured(b.dataSource); err != nil {
		return err
	}

	// limit 校验
	if b.limit > maxLimit {
		return ErrLimitExceeded
	}

	// fields 自动清洗
	b.fields = sanitizeFields(b.fields)
	if err := validateFieldNames(b.fields); err != nil {
		return err
	}
	if b.mode.isCursor() {
		if err := b.ensureDefaultCursorField(); err != nil {
			return err
		}
		// 校验初始游标值（显式 cursorValues 或 start 自动转换）与 cursorFields 数量一致
		if err := b.validateInitialCursorValues(); err != nil {
			return err
		}
	}

	return nil
}

// cursorSortKeyCounter 由游标续查值可包含辅助排序值的构建器实现（目前仅 ElasticSearch）
// ES 的 search_after 要求游标值与完整 sort（游标字段 + 辅助排序）一一对应，NextCursorValues 也按此返回；
// Gorm 辅助排序为不透明的 Scope、Mongo 仅从游标字段提取 NextCursorValues，因此不实现该接口，保持严格校验
type cursorSortKeyCounter interface {
	cursorSortKeyCount() int
}

// validateInitialCursorValues 校验解析后的初始游标值数量
// 默认要求与游标字段数量一致；实现 cursorSortKeyCounter 的构建器额外接受与显式排序键数量一致的值
// start 自动转为单字段游标时也会参与校验
func (b *builder[B, R]) validateInitialCursorValues() error {
	initialCursorValues := resolveInitialCursorValues(b.cursorValues, b.start)
	if len(initialCursorValues) == 0 {
		return nil
	}
	if len(initialCursorValues) == len(b.cursorFields) {
		return nil
	}
	if counter, ok := any(b.selfRef).(cursorSortKeyCounter); ok {
		if keyCount := counter.cursorSortKeyCount(); keyCount > len(b.cursorFields) && len(initialCursorValues) == keyCount {
			return nil
		}
	}
	return ErrCursorMismatch
}

// getParsedCursorFields 返回解析后的游标字段缓存
// 若缓存为空且 cursorFields 已设置，则延迟解析一次并写回缓存
func (b *builder[B, R]) getParsedCursorFields() []cursorSortField {
	if len(b.parsedCursorFields) == 0 && len(b.cursorFields) > 0 {
		b.parsedCursorFields = parseCursorSortFields(b.cursorFields)
	}
	return b.parsedCursorFields
}

var fieldNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)*$`)

// validateFieldNames 拒绝不能安全用于投影的字段名（原始表达式、SQL 片段等）
func validateFieldNames(fields []string) error {
	var errs []error
	for _, field := range fields {
		if !fieldNamePattern.MatchString(field) {
			errs = append(errs, fmt.Errorf("%w: %q", ErrInvalidField, field))
		}
	}
	return errors.Join(errs...)
}

// sanitizeFields 对字符串切片去重并过滤空串，保留首次出现顺序
// 清洗后为空时返回 nil，表示"未设置"
func sanitizeFields(fields []string) []string {
	if len(fields) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(fields))
	cleaned := make([]string, 0, len(fields))

	for _, field := range fields {
		// 过滤空字符串
		if field == "" {
			continue
		}
		// 去重
		if _, exists := seen[field]; exists {
			continue
		}
		seen[field] = struct{}{}
		cleaned = append(cleaned, field)
	}

	// 清洗后为空则视为未设置
	if len(cleaned) == 0 {
		return nil
	}

	return cleaned
}

// cloneBase 复制 builder 基类的查询配置到目标 builder
// 用于各专属构建器的 Clone() 方法，实现状态隔离的并发分叉
// 注意：selfRef 和 querierRef 不复制，由子类通过 setSelf 重新设置
func (b *builder[B, R]) cloneBase(dst *builder[B, R]) {
	dst.data = b.data
	dst.dataSource = b.dataSource

	// 通过子结构体的 clone() 方法进行深拷贝，确保切片引用独立
	dst.queryConfig = b.queryConfig.clone()
	dst.cursorConfig = b.cursorConfig.clone()
	dst.hookChain = b.hookChain.clone()
}

// Use 添加中间件
// 返回具体子类型，支持类型安全的链式调用
func (b *builder[B, R]) Use(middleware Middleware[R]) B {
	b.middlewares = append(b.middlewares, middleware)
	return b.selfRef
}

// SetStart 设置分页起始位置
func (b *builder[B, R]) SetStart(start uint32) B {
	b.start = start
	return b.selfRef
}

// SetLimit 设置每页数据条数
func (b *builder[B, R]) SetLimit(limit uint32) B {
	b.limit = limit
	return b.selfRef
}

// SetNeedTotal 设置是否需要查询总数
func (b *builder[B, R]) SetNeedTotal(needTotal bool) B {
	b.needTotal = needTotal
	return b.selfRef
}

// SetTotalLimit 设置总数统计上限，0 表示精确统计
func (b *builder[B, R]) SetTotalLimit(totalLimit uint32) B {
	b.totalLimit = totalLimit
	return b.selfRef
}

// SetNeedPagination 设置是否需要分页
func (b *builder[B, R]) SetNeedPagination(needPagination bool) B {
	b.needPagination = needPagination
	return b.selfRef
}

// SetFields 设置查询字段投影，指定只返回部分字段
func (b *builder[B, R]) SetFields(fields ...string) B {
	b.fields = fields
	return b.selfRef
}

// SetBeforeQueryHook 设置查询前置钩子
func (b *builder[B, R]) SetBeforeQueryHook(hook BeforeQueryHook) B {
	b.beforeHook = hook
	return b.selfRef
}

// SetAfterQueryHook 设置查询后置钩子
func (b *builder[B, R]) SetAfterQueryHook(hook AfterQueryHook[R]) B {
	b.afterHook = hook
	return b.selfRef
}

// SetCursorField 设置游标分页排序字段（支持多字段）
func (b *builder[B, R]) SetCursorField(fields ...string) B {
	b.flags.clear(cursorCfgFieldsAuto)
	b.cursorFields = fields
	b.parsedCursorFields = parseCursorSortFields(fields)
	return b.selfRef
}

// SetCursorValue 设置游标初始值（支持多字段，与 cursorFields 一一对应）
// 用于断点续查或 App 分页场景，指定游标查询的起始位置
// 如果同时设置了 start > 0 且未设置 cursorValues，start 将作为单字段数值游标的初始值
func (b *builder[B, R]) SetCursorValue(values ...any) B {
	b.clearCursorValueOverlay()
	b.cursorValues = values
	return b.selfRef
}

// beginQueryMode 设置当前执行入口的查询模式
func (b *builder[B, R]) beginQueryMode(mode queryMode) {
	b.mode = mode
}

// finishCursorQuery 结束游标查询模式，避免复用 builder 时污染后续普通查询
func (b *builder[B, R]) finishCursorQuery() {
	b.mode = queryModeList
	b.clearCursorValueOverlay()
	if b.flags.has(cursorCfgFieldsAuto) {
		b.cursorFields = nil
		b.parsedCursorFields = nil
		b.flags.clear(cursorCfgFieldsAuto)
	}
}

// ensureDefaultCursorField 在游标查询模式下为未显式设置 cursorFields 的场景自动追加唯一 tie-breaker
func (b *builder[B, R]) ensureDefaultCursorField() error {
	if len(b.cursorFields) > 0 {
		return nil
	}
	switch b.dataSource {
	case core.Gorm:
		b.cursorFields = []string{"id"}
	case core.MongoDB:
		b.cursorFields = []string{"_id"}
	case core.ElasticSearch:
		b.cursorFields = []string{"_shard_doc"}
	}
	b.parsedCursorFields = parseCursorSortFields(b.cursorFields)
	b.flags.set(cursorCfgFieldsAuto)
	return nil
}

// NewBuilder 通用工厂函数，根据 DataSource 枚举值创建对应的专属查询构建器
// 内置源返回 Gorm / Mongo / ElasticSearch 构建器；已 RegisterBuilder 的自定义源走注册工厂。
// 未知数据源不再 panic，返回的 Querier 在 Query/Explain 时给出 ErrDataSourceInvalid。
func NewBuilder[R any](ds core.DataSource, data *core.DBProxy) Querier[R] {
	switch ds {
	case core.Gorm:
		return NewGormBuilder[R](data)
	case core.MongoDB:
		return NewMongoBuilder[R](data)
	case core.ElasticSearch:
		return NewElasticSearchBuilder[R](data, "")
	default:
		if querier, ok := lookupCustomBuilder[R](ds, data); ok {
			return querier
		}
		return unsupportedQuerier[R]{dataSource: ds}
	}
}
