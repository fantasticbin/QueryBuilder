package builder

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	"github.com/fantasticbin/QueryBuilder/v2/util"
)

// CursorValueOverlayer 由内置构建器实现，用于 QueryCursor 每批向 GetQueryMeta 注入当前游标
// 自定义 Querier 实现该接口后，CacheMiddleware 等中间件才能按批次隔离缓存键、并在缓存命中后
// 用正确游标续查；未实现时 QueryCursor 仍可工作，但批次级缓存隔离与续查游标恢复不可用（静默降级）
type CursorValueOverlayer interface {
	OverlayCursorValues(values []any)
}

// overlayQueryCursorValues 在 Querier 上设置当前批次游标，未实现 CursorValueOverlayer 时忽略
func overlayQueryCursorValues[R any](querier Querier[R], values []any) {
	if overlayer, ok := querier.(CursorValueOverlayer); ok {
		overlayer.OverlayCursorValues(values)
	}
}

// cursorFetchBatch 游标分批获取函数类型
// 参数:
//
//	ctx: 上下文
//	cursorValues: 当前游标值（首次为 nil，后续为上一批最后一条记录的游标字段值）
//	isFirstBatch: 是否为首批次查询（用于在首批次时并行执行 Count 等操作）
//
// 返回:
//
//	[]*R: 当前批次的记录列表
//	[]any: 下一批次的游标值（由各构建器自行从数据库层面提取）
//	int64: 总数（仅首批次且 needTotal 时有效，其他情况返回 0）
//	bool: 是否还有更多数据（通过 limit+1 探测精确判断）
//	error: 错误信息
type cursorFetchBatch[R any] func(ctx context.Context, cursorValues []any, isFirstBatch bool) ([]*R, []any, int64, bool, error)

// cursorSortField 表示单个游标排序字段及其方向
// Asc=true 表示升序，Asc=false 表示降序
type cursorSortField struct {
	Field string
	Asc   bool
}

// parseCursorSortFields 解析游标排序字段，支持前缀方向标记：
// - "-field" 表示降序
// - "+field" 或 "field" 表示升序
func parseCursorSortFields(rawFields []string) []cursorSortField {
	parsed := make([]cursorSortField, 0, len(rawFields))
	for _, raw := range rawFields {
		field := raw
		asc := true
		if after, ok := strings.CutPrefix(raw, "-"); ok {
			field = after
			asc = false
		} else if after, ok := strings.CutPrefix(raw, "+"); ok {
			field = after
		}
		parsed = append(parsed, cursorSortField{Field: field, Asc: asc})
	}
	return parsed
}

// isUniformCursorDirection 判断游标排序方向是否一致（全升序或全降序）
// 返回:
//
//	asc: 统一方向时的方向值（true=ASC, false=DESC）
//	ok:  是否方向一致；当字段为空时返回 false
func isUniformCursorDirection(fields []cursorSortField) (asc bool, ok bool) {
	if len(fields) == 0 {
		return true, false
	}
	first := fields[0].Asc
	for i := 1; i < len(fields); i++ {
		if fields[i].Asc != first {
			return true, false
		}
	}
	return first, true
}

// resolveInitialCursorValues 解析初始游标值
// 优先级：cursorValues（方案B：显式设置）> start（方案A：复用 start 作为单字段数值游标）
// 返回 nil 表示从数据集起始位置开始查询
// 参数:
//
//	cursorValues: 外部显式设置的游标初始值
//	start: 分页起始位置（当 cursorValues 为空且 start > 0 时，作为单字段数值游标的初始值）
func resolveInitialCursorValues(cursorValues []any, start uint32) []any {
	// 方案B：如果显式设置了 cursorValues，直接使用
	if len(cursorValues) > 0 {
		return cursorValues
	}

	// 方案A：如果 start > 0，将其作为单字段数值游标的初始值
	if start > 0 {
		return []any{start}
	}

	return nil
}

// appendMissingFields 将必需字段追加到字段投影中，保留原字段顺序并去重
// 游标分页依赖排序字段可见，避免投影裁剪导致下一页游标无法提取
func appendMissingFields(fields []string, required []string) []string {
	if len(fields) == 0 || len(required) == 0 {
		return fields
	}

	merged := make([]string, 0, len(fields)+len(required))
	merged = append(merged, fields...)
	merged = append(merged, required...)
	return sanitizeFields(merged)
}

// cursorSortFieldNames 提取游标排序字段名，用于补齐字段投影
func cursorSortFieldNames(fields []cursorSortField) []string {
	names := make([]string, 0, len(fields))
	for _, field := range fields {
		names = append(names, field.Field)
	}

	return names
}

// CursorOpener 支持打开 Pull 模式游标的可选扩展接口
// 内置构建器（GormBuilder / MongoBuilder / ElasticSearchBuilder）均已实现该接口；
// 自定义 Querier 可按需实现，以便通过 List.OpenCursor 使用 Pull 游标。
// 泛型参数:
//
//	R: 查询结果的实体类型
type CursorOpener[R any] interface {
	// OpenCursor 打开 Pull 模式游标，调用方需通过 defer cur.Close() 释放资源
	OpenCursor(ctx context.Context) (*Cursor[R], error)
}

type cursorState uint8

const (
	cursorStateReady         cursorState = iota // 初始/正常可继续拉取
	cursorStateExhausted                        // 当前批为单批或尾批（len < batchSize），下一次拉取直接正常结束
	cursorStateMissingCursor                    // 当前满批缺失下一页游标值，下一次拉取返回 ErrFetchBatchCursorMissing
	cursorStateDone                             // 迭代已结束并释放资源，尚未显式 Close
	cursorStateClosed                           // 已显式 Close（幂等终态）
)

type cursorFlags uint8

const (
	cursorFlagSingleBatch  cursorFlags = 1 << iota // 单批分页模式
	cursorFlagNeedTotal                            // 需要统计总数
	cursorFlagFetchedFirst                         // 已拉取过首批次
	cursorFlagHooked                               // 已触发过至少一次 AfterQueryHook
	cursorFlagReleased                             // 已释放缓冲与底层资源
)

func (f *cursorFlags) has(flag cursorFlags) bool { return *f&flag != 0 }
func (f *cursorFlags) set(flag cursorFlags)      { *f |= flag }

// Cursor Pull 模式游标迭代器（纯状态机实现，无后台 goroutine/协程开销）。
// 支持逐条拉取（Next + Item）与按批拉取（NextBatch + Batch），同时暴露 Total、CursorValues、Err 与 Close。
// 调用方应在 OpenCursor 成功后立即使用 defer cur.Close() 确保提前退出时及时释放后端资源（如 ES PIT）。
// 注意：Cursor 非并发安全，仅限单个 goroutine 顺序消费；同一构建器实例同一时刻仅允许存在一个活动游标，
// 且活动游标结束/关闭前禁止复用该实例执行其他查询（通过 List.OpenCursor 打开时每次基于隔离副本，无此限制）。
// 泛型参数:
//
//	R: 查询结果的实体类型
type Cursor[R any] struct {
	ctx       context.Context
	batchSize int
	state     cursorState
	flags     cursorFlags

	nextCursor       []any // 下一批查询传入的游标值
	lastCursorValues []any // 最近一次非空批次末条游标值（首次拉取前为初始游标值）
	cursorTotal      int64 // 首批次返回的原始总数
	lastTotal        int64 // 对外暴露的解析后总数

	batch        []*R // 当前已拉取并缓冲的批次
	currentBatch []*R // 最近一次 NextBatch() 定位的批次切片
	idx          int  // 当前 Next() 定位的下标（-1 表示未定位；len(batch) 表示整批已消费）

	fetchBatch    cursorFetchBatch[R]
	afterHook     AfterQueryHook[R]
	onClose       func() error
	recoverPrefix string

	err      error
	closeErr error
}

// 编译期接口一致性校验
var (
	_ io.Closer         = (*Cursor[any])(nil)
	_ CursorOpener[any] = (*GormBuilder[any])(nil)
	_ CursorOpener[any] = (*MongoBuilder[any])(nil)
	_ CursorOpener[any] = (*ElasticSearchBuilder[any])(nil)
	_ CursorOpener[any] = unsupportedQuerier[any]{}
)

// Next 推进到下一条记录；当前批缓冲耗尽时自动按游标拉取下一批。
// 返回 true 表示可通过 Item() 读取当前记录；返回 false 表示迭代结束、已关闭或发生错误（需检查 Err()）。
func (c *Cursor[R]) Next() bool {
	if c == nil || c.state >= cursorStateDone {
		return false
	}
	c.currentBatch = nil

	if c.idx+1 < len(c.batch) {
		c.idx++
		return true
	}

	if !c.fetchNextBatch() {
		return false
	}
	c.idx = 0
	return true
}

// Item 返回最近一次 Next() 定位到的记录。
// 在首次调用 Next() 之前、迭代结束、调用 NextBatch() 或 Close() 之后返回 nil。
func (c *Cursor[R]) Item() *R {
	if c == nil || c.state >= cursorStateDone || c.idx < 0 || c.idx >= len(c.batch) {
		return nil
	}
	return c.batch[c.idx]
}

// NextBatch 推进到下一批记录，适合批量写入、进度统计与断点续查场景。
// 若此前通过 Next() 仅消费了当前批次的部分记录，会先返回当前批次剩余未消费记录，避免静默丢数据。
// 返回 true 表示可通过 Batch() 读取当前批次；返回 false 表示迭代结束、已关闭或发生错误（需检查 Err()）。
func (c *Cursor[R]) NextBatch() bool {
	if c == nil || c.state >= cursorStateDone {
		return false
	}
	c.currentBatch = nil

	if c.idx+1 < len(c.batch) {
		c.currentBatch = c.batch[c.idx+1:]
		c.idx = len(c.batch)
		return true
	}

	if !c.fetchNextBatch() {
		return false
	}
	c.currentBatch = c.batch
	c.idx = len(c.batch)
	return true
}

// Batch 返回最近一次 NextBatch() 定位到的批次切片。
// 在首次调用 NextBatch() 之前、迭代结束、调用 Next() 或 Close() 之后返回 nil。
func (c *Cursor[R]) Batch() []*R {
	if c == nil || c.state >= cursorStateDone {
		return nil
	}
	return c.currentBatch
}

// Total 返回当前游标统计总数：
//   - needTotal=true 时，在首批次拉取完成后返回首批次 COUNT 结果（后续批次与结束后保持不变）；
//   - needTotal=false 时，返回最近一次拉取批次的记录数；
//   - 尚未拉取任何批次前返回 0。
func (c *Cursor[R]) Total() int64 {
	if c == nil {
		return 0
	}
	return c.lastTotal
}

// CursorValues 返回当前已拉取批次末条记录对应的游标值副本（防御性拷贝，原地修改不影响内部游标推进）。
// 尚未拉取任何批次前返回初始游标值；迭代结束后保留最后一批非空数据的游标值，便于断点记录或增量续查。
func (c *Cursor[R]) CursorValues() []any {
	if c == nil {
		return nil
	}
	return slices.Clone(c.lastCursorValues)
}

// Err 返回迭代期间遇到的首个错误；正常结束或未出错时提前 Close() 返回 nil。
// 注意：Close() 不会清除已记录的迭代错误；关闭底层资源产生的错误通过 Close() 返回值暴露，不写入 Err()。
func (c *Cursor[R]) Err() error {
	if c == nil {
		return nil
	}
	return c.err
}

// Close 关闭游标并释放后端资源（如 Elasticsearch PIT）与构建器临时游标状态。
// 幂等，多次调用安全；实现 io.Closer 接口。
func (c *Cursor[R]) Close() error {
	if c == nil || c.state == cursorStateClosed {
		return nil
	}
	c.state = cursorStateClosed
	c.release()
	return c.closeErr
}

// fetchNextBatch 拉取下一批非空数据并更新内部状态机。
func (c *Cursor[R]) fetchNextBatch() (ok bool) {
	if c.state >= cursorStateDone {
		return false
	}
	if c.recoverPrefix != "" {
		defer func() {
			if r := recover(); r != nil {
				c.err = util.PanicToError(c.recoverPrefix, r)
				if c.state < cursorStateDone {
					c.state = cursorStateDone
				}
				c.release()
				ok = false
			}
		}()
	}

	switch c.state {
	case cursorStateExhausted:
		c.state = cursorStateDone
		c.release()
		return false
	case cursorStateMissingCursor:
		c.fail(ErrFetchBatchCursorMissing)
		return false
	}
	if c.fetchBatch == nil {
		c.state = cursorStateDone
		c.release()
		return false
	}

	if c.ctx != nil {
		if err := c.ctx.Err(); err != nil {
			c.fail(err)
			return false
		}
	}

	isFirstBatch := !c.flags.has(cursorFlagFetchedFirst)
	batch, nextCV, total, hasMore, err := c.fetchBatch(c.ctx, c.nextCursor, isFirstBatch)
	if err != nil {
		c.fail(err)
		return false
	}

	if isFirstBatch {
		c.cursorTotal = total
		c.flags.set(cursorFlagFetchedFirst)
	}

	needTotal := c.flags.has(cursorFlagNeedTotal)
	if len(batch) == 0 {
		if !c.flags.has(cursorFlagHooked) {
			c.lastTotal = resolveQueryTotal(needTotal, 0, c.cursorTotal)
			c.invokeBatchAfterHook(nil, c.lastTotal, false, nil, nil)
		}
		if c.state < cursorStateDone {
			c.state = cursorStateDone
		}
		c.release()
		return false
	}

	resolvedTotal := resolveQueryTotal(needTotal, len(batch), c.cursorTotal)
	c.lastTotal = resolvedTotal
	c.invokeBatchAfterHook(batch, resolvedTotal, hasMore, nextCV, nil)
	if c.state >= cursorStateDone {
		return false
	}
	if len(nextCV) > 0 {
		c.lastCursorValues = nextCV
	}

	switch {
	case c.flags.has(cursorFlagSingleBatch) || len(batch) < c.batchSize:
		c.state = cursorStateExhausted
	case len(nextCV) == 0:
		c.state = cursorStateMissingCursor
	default:
		c.nextCursor = nextCV
	}

	c.batch = batch
	return true
}

// fail 记录错误、通知后置钩子并立即释放底层资源。
func (c *Cursor[R]) fail(err error) {
	c.err = err
	if c.state < cursorStateDone {
		c.state = cursorStateDone
	}
	total := resolveQueryTotal(c.flags.has(cursorFlagNeedTotal), 0, c.cursorTotal)
	c.invokeBatchAfterHook(nil, total, false, nil, err)
	c.release()
}

// invokeBatchAfterHook 以完整批次元数据触发 AfterQueryHook（防御性拷贝游标值）。
func (c *Cursor[R]) invokeBatchAfterHook(items []*R, total int64, hasMore bool, nextCV []any, err error) {
	if c.afterHook == nil {
		return
	}
	c.afterHook(c.ctx, &core.CursorPageResult[R]{
		Items:            items,
		Total:            total,
		HasMore:          hasMore,
		NextCursorValues: slices.Clone(nextCV),
	}, err)
	c.flags.set(cursorFlagHooked)
}

// release 幂等释放当前缓冲引用与底层资源回调，同时保留 Err / Total / CursorValues 供收尾读取。
func (c *Cursor[R]) release() {
	if c.flags.has(cursorFlagReleased) {
		return
	}
	c.flags.set(cursorFlagReleased)
	c.batch = nil
	c.currentBatch = nil
	c.idx = -1
	if c.onClose != nil {
		fn := c.onClose
		c.onClose = nil
		c.closeErr = fn()
	}
}

// appendOnClose 在现有清理回调之后追加收尾逻辑（例如 List 刷新元信息快照）。
func (c *Cursor[R]) appendOnClose(fn func() error) {
	if c == nil || fn == nil {
		return
	}
	prev := c.onClose
	if prev == nil {
		c.onClose = fn
		return
	}
	c.onClose = func() error {
		err1 := prev()
		err2 := fn()
		return errors.Join(err1, err2)
	}
}
