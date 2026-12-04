package core

import (
	"slices"
	"time"
)

// QuerierMeta 查询元信息能力接口
// 实现此接口的类型可提供查询元信息快照
type QuerierMeta interface {
	// GetQueryMeta 返回当前查询元信息的只读快照
	GetQueryMeta() QueryMeta
}

// QueryMeta 查询元信息结构体
// 中间件可通过 builder.GetQueryMeta() 获取当前查询的元数据快照
type QueryMeta struct {
	Start          uint32     // 分页起始位置
	Limit          uint32     // 每页数据条数
	TotalLimit     uint32     // 总数统计上限，0 表示精确统计
	Fields         []string   // 查询字段投影
	CursorFields   []string   // 游标分页排序字段列表
	CursorValues   []any      // 当前游标位置：调用方 SetCursorValue，或 QueryCursor 当前批次覆盖值
	StartTime      time.Time  // 查询开始时间
	DataSource     DataSource // 数据源类型
	NeedTotal      bool       // 是否需要查询总数
	NeedPagination bool       // 是否需要分页
	IsCursorQuery  bool       // 是否为游标查询模式（QueryCursor / QueryPage / QueryPageWithPIT）
	IsPageQuery    bool       // 是否为单批次分页查询模式（QueryPage / QueryPageWithPIT，探测 HasMore）
	IsPITQuery     bool       // 是否为 Elasticsearch PIT + search_after 查询模式
}

// QueryMode 返回查询模式名称，用于日志、指标、链路和调试输出
func (m QueryMeta) QueryMode() string {
	if m.IsPITQuery {
		return "pit_cursor"
	}
	if m.IsPageQuery {
		return "cursor_page"
	}
	if m.IsCursorQuery {
		return "cursor"
	}
	return "list"
}

// CloneQueryMeta 返回 QueryMeta 中切片字段的防御性副本
func CloneQueryMeta(meta QueryMeta) QueryMeta {
	meta.Fields = slices.Clone(meta.Fields)
	meta.CursorFields = slices.Clone(meta.CursorFields)
	meta.CursorValues = slices.Clone(meta.CursorValues)
	return meta
}
