package builder

import (
	"context"
	"iter"
	"slices"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/core"
)

// Middleware 查询中间件类型定义
// 参数:
//
//	ctx: 上下文
//	builder: 查询构建器实例（Querier[R] 接口类型，提供基本的类型安全）
//	next: 下一个中间件或最终查询处理器
//
// 返回:
//
//	Result[R]: 查询结果
//	error: 错误信息
type Middleware[R any] func(
	ctx context.Context,
	builder Querier[R],
	next func(context.Context) (core.Result[R], error),
) (core.Result[R], error)

// BeforeQueryHook 查询前置钩子函数类型
// 参数:
//
//	ctx: 上下文
//
// 返回:
//
//	context.Context: 可修改后的上下文
type BeforeQueryHook func(ctx context.Context) context.Context

// AfterQueryHook 查询后置钩子函数类型
// 泛型参数:
//
//	R: 查询结果的实体类型
//
// 参数:
//
//	ctx: 上下文
//	result: 查询结果
//	err: 错误信息
type AfterQueryHook[R any] func(ctx context.Context, result core.Result[R], err error)

// middlewareRunner 中间件链执行器类型
// 接收 ctx 和查询函数，返回经过中间件链处理后的结果
type middlewareRunner[R any] func(ctx context.Context, queryFn func(context.Context) (core.Result[R], error)) (core.Result[R], error)

// middlewareProvider 中间件执行层数据提供者接口
// 由 builder 实现，供 newMiddlewareContext 通过接口约束获取数据，彻底解耦对 builder 实例的直接依赖
// 泛型参数:
//
//	R: 查询结果的实体类型
type middlewareProvider[R any] interface {
	GetQueryMeta() core.QueryMeta
	getMiddlewares() []Middleware[R]
	getQuerierRef() Querier[R]
	getBeforeHook() BeforeQueryHook
	getAfterHook() AfterQueryHook[R]
	setStartTime(t time.Time)
}

// middlewareContext 中间件执行上下文，封装中间件执行层所需的全部状态
// 由 newMiddlewareContext 通过 middlewareProvider 接口提取，彻底解耦对 builder 实例的直接依赖
// 泛型参数:
//
//	R: 查询结果的实体类型
type middlewareContext[R any] struct {
	middlewares    []Middleware[R]   // 中间件链
	querierRef     Querier[R]        // Querier 接口引用，传递给中间件
	beforeHook     BeforeQueryHook   // 查询前置钩子
	afterHook      AfterQueryHook[R] // 查询后置钩子
	needTotal      bool              // 是否需要查询总数
	needPagination bool              // 是否需要分页（游标查询时控制单批次/多批次）
	limit          uint32            // 每页数据条数
	cursorValues   []any             // 游标初始值
	start          uint32            // 分页起始位置
	onStartTime    func(time.Time)   // 回写查询开始时间
}

// newMiddlewareContext 通过 middlewareProvider 接口提取中间件执行所需的状态快照
func newMiddlewareContext[R any](p middlewareProvider[R]) *middlewareContext[R] {
	meta := p.GetQueryMeta()
	return &middlewareContext[R]{
		middlewares:    p.getMiddlewares(),
		querierRef:     p.getQuerierRef(),
		beforeHook:     p.getBeforeHook(),
		afterHook:      p.getAfterHook(),
		needTotal:      meta.NeedTotal,
		needPagination: meta.NeedPagination,
		limit:          meta.Limit,
		cursorValues:   meta.CursorValues,
		start:          meta.Start,
		onStartTime:    p.setStartTime,
	}
}

// buildRunner 构建中间件链执行器
// 将中间件按逆序包装，返回 middlewareRunner，调用时传入 queryFn 即可执行完整中间件链
func (mc *middlewareContext[R]) buildRunner() middlewareRunner[R] {
	// 无中间件为常见路径：直接透传 queryFn，跳过闭包链构建（避免无谓的闭包分配与对 mc 的捕获逃逸）
	if len(mc.middlewares) == 0 {
		return func(ctx context.Context, queryFn func(context.Context) (core.Result[R], error)) (core.Result[R], error) {
			return queryFn(ctx)
		}
	}
	return func(ctx context.Context, queryFn func(context.Context) (core.Result[R], error)) (core.Result[R], error) {
		next := queryFn
		for _, mw := range slices.Backward(mc.middlewares) {
			prev := next
			next = func(ctx context.Context) (core.Result[R], error) {
				return mw(ctx, mc.querierRef, prev)
			}
		}
		return next(ctx)
	}
}

// executeWithMiddlewares 执行中间件链并调用最终查询逻辑
// 由基础 builder 的 QueryList 等查询入口调用，传入最终的查询函数
// 支持前置/后置钩子
// 参数:
//
//	ctx: 请求上下文
//	queryFn: 最终查询函数
func (mc *middlewareContext[R]) executeWithMiddlewares(
	ctx context.Context,
	queryFn func(context.Context) (core.Result[R], error),
) (core.Result[R], error) {
	// 设置查询开始时间
	if mc.onStartTime != nil {
		mc.onStartTime(time.Now())
	}

	// 执行前置钩子
	if mc.beforeHook != nil {
		ctx = mc.beforeHook(ctx)
	}

	result, err := mc.buildRunner()(ctx, queryFn)
	mc.invokeAfterHook(ctx, result, err)
	return result, err
}

// prepareCursorPipeline 抽离游标查询的公共准备逻辑
// 包含：确定批次大小、解析初始游标值、设置查询开始时间、执行前置钩子、构建中间件链执行器
// 参数:
//
//	ctx: 请求上下文
//
// 返回:
//
//	ctx: 经过前置钩子处理后的上下文
//	batchSize: 每批次获取的数据条数
//	initialCursorValues: 初始游标值
//	runChain: 中间件链执行器，将查询函数包装进中间件链并执行
func (mc *middlewareContext[R]) prepareCursorPipeline(
	ctx context.Context,
) (context.Context, int, []any, middlewareRunner[R]) {
	// 确定批次大小
	batchSize := int(mc.limit)
	if batchSize == 0 {
		batchSize = defaultLimit
	}

	// 解析初始游标值：优先使用 cursorValues（方案B），其次使用 start（方案A）
	initialCursorValues := resolveInitialCursorValues(mc.cursorValues, mc.start)
	// 设置查询开始时间
	if mc.onStartTime != nil {
		mc.onStartTime(time.Now())
	}
	// 执行前置钩子
	if mc.beforeHook != nil {
		ctx = mc.beforeHook(ctx)
	}

	// 构建中间件链执行器
	runChain := mc.buildRunner()
	return ctx, batchSize, initialCursorValues, runChain
}

// streamCursorBatches 以延迟执行方式驱动游标分批流水线：
// 直到实际开始迭代时才运行 BeforeQueryHook、记录 StartTime 并拉取批次；
// 每次重新迭代都拥有独立的 cursorTotal / cursorValues / hooked 状态，可安全重复迭代。
// AfterQueryHook 直接接收每批完整结果（零逐条重拼拷贝），并在出错或空结果时保证至少回调一次。
func (mc *middlewareContext[R]) streamCursorBatches(
	ctx context.Context,
	cursorQueryFn cursorFetchBatch[R],
) iter.Seq2[cursorBatch[R], error] {
	return func(yield func(cursorBatch[R], error) bool) {
		batchCtx, batchSize, initialCursorValues, runChain := mc.prepareCursorPipeline(ctx)

		var wrappedFetch cursorFetchBatch[R]
		if len(mc.middlewares) == 0 {
			// 无中间件快速路径：跳过 queryFn 闭包与中间 CursorPageResult 的每批堆分配，
			// 仍保持批次游标覆盖注入，供自定义 cursorQueryFn / AfterQueryHook 读取 GetQueryMeta
			wrappedFetch = func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*R, []any, int64, bool, error) {
				overlayQueryCursorValues(mc.querierRef, cursorValues)
				batch, nextCV, total, more, err := cursorQueryFn(ctx, cursorValues, isFirstBatch)
				return batch, nextCV, mc.resolveResultTotal(batch, total), more, err
			}
		} else {
			// 包装 fetchBatch，使每批次查询经过中间件链
			// 批次结果用 CursorPageResult 承载 NextCursorValues，缓存命中后仍能续查
			wrappedFetch = func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*R, []any, int64, bool, error) {
				overlayQueryCursorValues(mc.querierRef, cursorValues)

				var nextCursorValues []any
				var batchTotal int64
				var batchHasMore bool
				queryFn := func(ctx context.Context) (core.Result[R], error) {
					batch, nextCV, total, more, err := cursorQueryFn(ctx, cursorValues, isFirstBatch)
					nextCursorValues = nextCV
					batchTotal = total
					batchHasMore = more
					return &core.CursorPageResult[R]{
						Items:            batch,
						Total:            mc.resolveResultTotal(batch, total),
						HasMore:          more,
						NextCursorValues: nextCV,
					}, err
				}

				result, err := runChain(ctx, queryFn)
				if result == nil {
					return nil, nextCursorValues, batchTotal, batchHasMore, err
				}
				if restored := result.GetNextCursorValues(); restored != nil || result.GetResultKind() == core.ResultKindCursorPage {
					nextCursorValues = restored
				}
				// 以中间件链返回的 total 与 hasMore 为权威：缓存命中时携带缓存的完整元信息（含 total=0），
				// 缓存未命中时与 queryFn 计算结果一致
				batchTotal = result.GetTotal()
				batchHasMore = result.GetHasMore()
				return result.GetItems(), nextCursorValues, batchTotal, batchHasMore, err
			}
		}

		// 用于接收首批次查询返回的总数（needTotal 时有效）
		var cursorTotal int64
		batchSeq := buildCursorBatchIterator[R](
			batchCtx,
			batchSize,
			initialCursorValues,
			mc.needPagination,
			wrappedFetch,
			&cursorTotal,
		)

		hooked := false
		invokeBatchHook := func(batch cursorBatch[R], total int64, err error) {
			if mc.afterHook == nil {
				return
			}
			mc.invokeAfterHook(batchCtx, &core.CursorPageResult[R]{
				Items:            batch.Items,
				Total:            total,
				HasMore:          batch.HasMore,
				NextCursorValues: slices.Clone(batch.NextCursorValues),
			}, err)
			hooked = true
		}

		for batch, err := range batchSeq {
			if err != nil {
				invokeBatchHook(cursorBatch[R]{}, mc.resolveResultTotal(nil, cursorTotal), err)
				yield(cursorBatch[R]{}, err)
				return
			}

			total := mc.resolveResultTotal(batch.Items, cursorTotal)
			invokeBatchHook(batch, total, nil)
			batch.Total = total

			if !yield(batch, nil) {
				return
			}
		}

		// 空结果场景：与 QueryList/QueryPage 一样至少回调一次 AfterQueryHook
		if mc.afterHook != nil && !hooked {
			invokeBatchHook(cursorBatch[R]{}, mc.resolveResultTotal(nil, cursorTotal), nil)
		}
	}
}

// executeCursorWithMiddlewares 执行游标查询模式下的中间件链和钩子，逐条产出结果
// 复用批次流水线 streamCursorBatches，避免逐条迭代时的二次切片重拼
// 参数:
//
//	ctx: 请求上下文
//	cursorQueryFn: 游标分批查询函数，接收 cursorValues 和 isFirstBatch 返回一批数据
//
// 返回:
//
//	iter.Seq2[*R, error]: 游标迭代器
func (mc *middlewareContext[R]) executeCursorWithMiddlewares(
	ctx context.Context,
	cursorQueryFn cursorFetchBatch[R],
) iter.Seq2[*R, error] {
	batchSeq := mc.streamCursorBatches(ctx, cursorQueryFn)
	return func(yield func(*R, error) bool) {
		for batch, err := range batchSeq {
			if err != nil {
				yield(nil, err)
				return
			}
			for _, item := range batch.Items {
				if !yield(item, nil) {
					return
				}
			}
		}
	}
}

// executePageWithMiddlewares 执行单批次游标分页查询，返回结构化的分页结果
// 封装"单批次游标查询 + 中间件链 + 前置/后置钩子 + HasMore 判断"的完整生命周期
// 参数:
//
//	ctx: 请求上下文
//	pageFetchFn: 游标分批查询函数，接收 cursorValues 和 isFirstBatch 返回一批数据
//
// 返回:
//
//	*CursorPageResult[R]: 游标分页结果
//	error: 错误信息
func (mc *middlewareContext[R]) executePageWithMiddlewares(
	ctx context.Context,
	pageFetchFn cursorFetchBatch[R],
) (*core.CursorPageResult[R], error) {
	ctx, _, initialCursorValues, runChain := mc.prepareCursorPipeline(ctx)

	// 单批次查询：先组装完整 CursorPageResult，再交给中间件链
	queryFn := func(ctx context.Context) (core.Result[R], error) {
		batch, nextCV, total, more, err := pageFetchFn(ctx, initialCursorValues, true)
		if !more {
			nextCV = nil
		}
		result := &core.CursorPageResult[R]{
			Items:            batch,
			Total:            mc.resolveResultTotal(batch, total),
			HasMore:          more,
			NextCursorValues: nextCV,
		}
		return result, err
	}

	result, err := runChain(ctx, queryFn)
	pageResult := cursorPageResultFromResult(result)
	// 执行后置钩子
	mc.invokeAfterHook(ctx, pageResult, err)
	if err != nil {
		return nil, err
	}

	return pageResult, nil
}

// invokeAfterHook 执行后置钩子的统一逻辑
func (mc *middlewareContext[R]) invokeAfterHook(ctx context.Context, result core.Result[R], err error) {
	if mc.afterHook == nil {
		return
	}

	mc.afterHook(ctx, result, err)
}

// resolveResultTotal 根据中间件上下文的 needTotal 和实际查询结果决定最终的 Total 值
func (mc *middlewareContext[R]) resolveResultTotal(list []*R, queryTotal int64) int64 {
	return resolveQueryTotal(mc.needTotal, len(list), queryTotal)
}

// resolveQueryTotal 在 needTotal 时采用 COUNT 结果（含 0）；未请求总数时回落到本批条数
func resolveQueryTotal(needTotal bool, itemCount int, queryTotal int64) int64 {
	if needTotal {
		return queryTotal
	}
	return int64(itemCount)
}

// cursorPageResultFromResult 根据通用 Result[R] 组装 *CursorPageResult[R]
func cursorPageResultFromResult[R any](result core.Result[R]) *core.CursorPageResult[R] {
	if result == nil {
		return nil
	}
	return &core.CursorPageResult[R]{
		Items:            result.GetItems(),
		Total:            result.GetTotal(),
		HasMore:          result.GetHasMore(),
		NextCursorValues: result.GetNextCursorValues(),
	}
}

// listResultFromResult 根据通用 Result[R] 组装 *ListResult[R]
func listResultFromResult[R any](result core.Result[R]) *core.ListResult[R] {
	if result == nil {
		return nil
	}
	return &core.ListResult[R]{
		Items: result.GetItems(),
		Total: result.GetTotal(),
	}
}
