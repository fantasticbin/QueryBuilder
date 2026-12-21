package builder

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"gorm.io/gorm"
	"gorm.io/gorm/callbacks"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

const gormTestDriverName = "querybuilder_gorm_test"

var (
	gormTestDriverOnce sync.Once
	gormTestDSNSeq     atomic.Uint64
	gormTestStates     sync.Map
)

type GormTestEntity struct {
	ID        uint32 `gorm:"column:id"`
	Name      string `gorm:"column:name"`
	CreatedAt int64  `gorm:"column:created_at"`
	Status    string `gorm:"column:status"`
}

func (GormTestEntity) TableName() string {
	return "gorm_test_entities"
}

type gormRecordedQuery struct {
	SQL  string
	Args []any
}

type gormTestState struct {
	mu       sync.Mutex
	rows     []*GormTestEntity
	total    int64
	queryErr error
	countErr error
	onQuery  func(query string, args []any) ([]*GormTestEntity, int64, error)
	queries  []gormRecordedQuery
}

func (s *gormTestState) record(query string, args []driver.NamedValue) []any {
	s.mu.Lock()
	defer s.mu.Unlock()

	recordedArgs := make([]any, len(args))
	for i, arg := range args {
		recordedArgs[i] = arg.Value
	}
	s.queries = append(s.queries, gormRecordedQuery{
		SQL:  normalizeSQL(query),
		Args: recordedArgs,
	})
	return recordedArgs
}

func (s *gormTestState) snapshotQueries() []gormRecordedQuery {
	s.mu.Lock()
	defer s.mu.Unlock()

	queries := make([]gormRecordedQuery, len(s.queries))
	copy(queries, s.queries)
	return queries
}

func (s *gormTestState) rowsFor(query string, args []any) (driver.Rows, error) {
	s.mu.Lock()
	rows := s.rows
	total := s.total
	queryErr := s.queryErr
	countErr := s.countErr
	onQuery := s.onQuery
	s.mu.Unlock()

	isCount := strings.Contains(strings.ToLower(query), "count(")
	if onQuery != nil {
		var err error
		rows, total, err = onQuery(normalizeSQL(query), args)
		if err != nil {
			return nil, err
		}
	} else {
		if isCount && countErr != nil {
			return nil, countErr
		}
		if !isCount && queryErr != nil {
			return nil, queryErr
		}
	}

	if isCount {
		return &gormTestRows{
			columns: []string{"count"},
			values:  [][]driver.Value{{total}},
		}, nil
	}

	values := make([][]driver.Value, 0, len(rows))
	for _, row := range rows {
		values = append(values, []driver.Value{int64(row.ID), row.Name, row.CreatedAt, row.Status})
	}
	return &gormTestRows{
		columns: []string{"id", "name", "created_at", "status"},
		values:  values,
	}, nil
}

type gormTestRows struct {
	columns []string
	values  [][]driver.Value
	index   int
}

func (r *gormTestRows) Columns() []string { return r.columns }
func (r *gormTestRows) Close() error      { return nil }

func (r *gormTestRows) Next(dest []driver.Value) error {
	if r.index >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.index])
	r.index++
	return nil
}

type gormTestDriver struct{}

func (gormTestDriver) Open(name string) (driver.Conn, error) {
	state, ok := gormTestStates.Load(name)
	if !ok {
		return nil, fmt.Errorf("gorm test state %q not found", name)
	}
	return &gormTestConn{state: state.(*gormTestState)}, nil
}

type gormTestConn struct {
	state *gormTestState
}

func (c *gormTestConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepared statements are not supported in gorm tests")
}
func (c *gormTestConn) Close() error { return nil }
func (c *gormTestConn) Begin() (driver.Tx, error) {
	return nil, errors.New("transactions are not supported in gorm tests")
}

func (c *gormTestConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	recorded := c.state.record(query, args)
	return c.state.rowsFor(query, recorded)
}

func (c *gormTestConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.state.record(query, args)
	return driver.RowsAffected(0), nil
}

type gormTestDialector struct {
	conn gorm.ConnPool
}

func (d gormTestDialector) Name() string { return "querybuilder-gorm-test" }
func (d gormTestDialector) Initialize(db *gorm.DB) error {
	db.ConnPool = d.conn
	callbacks.RegisterDefaultCallbacks(db, &callbacks.Config{})
	return nil
}
func (d gormTestDialector) Migrator(*gorm.DB) gorm.Migrator { return nil }
func (d gormTestDialector) DataTypeOf(*schema.Field) string { return "" }
func (d gormTestDialector) DefaultValueOf(*schema.Field) clause.Expression {
	return clause.Expr{SQL: "DEFAULT"}
}
func (d gormTestDialector) BindVarTo(writer clause.Writer, _ *gorm.Statement, _ any) {
	writer.WriteByte('?')
}
func (d gormTestDialector) QuoteTo(writer clause.Writer, value string) { writer.WriteString(value) }
func (d gormTestDialector) Explain(sql string, _ ...any) string        { return sql }

func newGormTestDB(t *testing.T, rows []*GormTestEntity, total int64) (*gorm.DB, *gormTestState) {
	t.Helper()

	gormTestDriverOnce.Do(func() {
		sql.Register(gormTestDriverName, gormTestDriver{})
	})

	dsn := fmt.Sprintf("%s_%d", t.Name(), gormTestDSNSeq.Add(1))
	state := &gormTestState{rows: rows, total: total}
	gormTestStates.Store(dsn, state)
	t.Cleanup(func() {
		gormTestStates.Delete(dsn)
	})

	sqlDB, err := sql.Open(gormTestDriverName, dsn)
	qbtest.AssertNoError(t, err)
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})

	db, err := gorm.Open(gormTestDialector{conn: sqlDB}, &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Discard,
	})
	qbtest.AssertNoError(t, err)
	return db, state
}

func normalizeSQL(sql string) string {
	return strings.Join(strings.Fields(sql), " ")
}

func assertAnyRecordedSQL(t *testing.T, state *gormTestState, match func(gormRecordedQuery) bool) gormRecordedQuery {
	t.Helper()

	for _, query := range state.snapshotQueries() {
		if match(query) {
			return query
		}
	}
	t.Fatalf("no recorded SQL matched; queries: %+v", state.snapshotQueries())
	return gormRecordedQuery{}
}

func assertSQLContains(t *testing.T, query gormRecordedQuery, fragments ...string) {
	t.Helper()
	for _, fragment := range fragments {
		if !strings.Contains(query.SQL, fragment) {
			t.Fatalf("expected SQL %q to contain %q", query.SQL, fragment)
		}
	}
}

func assertArgsEqual(t *testing.T, got []any, want ...any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("expected args %v, got %v", want, got)
	}
}

func TestGormBuilder_DefaultsAndMetaDefensiveCopy(t *testing.T) {
	t.Parallel()

	b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
	defaultMeta := b.GetQueryMeta()
	if defaultMeta.DataSource != Gorm || defaultMeta.Limit != defaultLimit || !defaultMeta.NeedPagination || !defaultMeta.NeedTotal {
		t.Fatalf("unexpected default meta: %+v", defaultMeta)
	}

	b.SetStart(5).
		SetLimit(20).
		SetNeedTotal(true).
		SetTotalLimit(100).
		SetNeedPagination(false).
		SetFields("id", "name").
		SetCursorField("-created_at", "id").
		SetCursorValue(int64(100), uint32(10))

	meta := b.GetQueryMeta()
	if meta.DataSource != Gorm || meta.Start != 5 || meta.Limit != 20 || !meta.NeedTotal || meta.TotalLimit != 100 || meta.NeedPagination {
		t.Fatalf("unexpected configured meta: %+v", meta)
	}

	// 验证 GetQueryMeta 返回防御性拷贝，原地修改不影响内部配置
	meta.Fields[0] = "mutated"
	meta.CursorFields[0] = "mutated"
	meta.CursorValues[0] = int64(999)
	freshMeta := b.GetQueryMeta()
	if freshMeta.Fields[0] != "id" || freshMeta.CursorFields[0] != "-created_at" || freshMeta.CursorValues[0] != int64(100) {
		t.Fatalf("GetQueryMeta should return defensive copies, got %+v", freshMeta)
	}
}

func TestGormBuilder_Clone_Isolation(t *testing.T) {
	t.Parallel()

	db, _ := newGormTestDB(t, nil, 0)
	orig := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db))).
		SetFilter(func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "active") }).
		SetSort(func(db *gorm.DB) *gorm.DB { return db.Order("id ASC") })
	// 故意先在 orig 触发一次非法 cursor 字段解析错误，验证 Clone 不会继承 cacheErr
	orig.SetCursorField("nonexistent_col")
	if _, err := orig.Explain(t.Context()); err == nil {
		t.Fatal("expected schema lookup error for nonexistent_col")
	}

	cloned := orig.Clone().
		SetFilter(func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "archived") }).
		SetSort(func(db *gorm.DB) *gorm.DB { return db.Order("created_at DESC") })
	cloned.SetCursorField("id")

	clonedSQL, err := cloned.Explain(t.Context())
	qbtest.AssertNoError(t, err)
	normalizedCloned := normalizeSQL(clonedSQL)
	if !strings.Contains(normalizedCloned, "WHERE status = ?") || !strings.Contains(normalizedCloned, "args: [archived") || !strings.Contains(normalizedCloned, "ORDER BY id ASC,created_at DESC") {
		t.Fatalf("unexpected cloned Explain SQL: %s", normalizedCloned)
	}

	// 原 builder 的 filter/sort 和错误游标字段配置未被破坏
	orig.SetCursorField()
	origSQL, err := orig.Explain(t.Context())
	qbtest.AssertNoError(t, err)
	normalizedOrig := normalizeSQL(origSQL)
	if !strings.Contains(normalizedOrig, "args: [active") || !strings.Contains(normalizedOrig, "ORDER BY id ASC") {
		t.Fatalf("original builder filter/sort mutated: %s", normalizedOrig)
	}
}

func TestGormBuilder_QueryList(t *testing.T) {
	t.Parallel()

	t.Run("full_options_with_total_and_middleware", func(t *testing.T) {
		t.Parallel()
		rows := []*GormTestEntity{
			{ID: 1, Name: "Alice", CreatedAt: 100, Status: "active"},
			{ID: 2, Name: "Bob", CreatedAt: 200, Status: "active"},
		}
		db, state := newGormTestDB(t, rows, 7)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))

		var middlewareCalled bool
		b.SetFilter(func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "active") }).
			SetSort(func(db *gorm.DB) *gorm.DB { return db.Order("created_at DESC") })
		b.SetStart(5).
			SetLimit(2).
			SetNeedTotal(true).
			SetNeedPagination(true).
			SetFields("id", "name").
			Use(func(ctx context.Context, querier Querier[GormTestEntity], next func(context.Context) (core.Result[GormTestEntity], error)) (core.Result[GormTestEntity], error) {
				middlewareCalled = true
				meta := querier.GetQueryMeta()
				if meta.DataSource != Gorm || meta.Start != 5 || meta.Limit != 2 || !meta.NeedTotal {
					t.Fatalf("unexpected middleware meta: %+v", meta)
				}
				return next(ctx)
			})

		result, err := b.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertListResult(t, result, rows, 7)
		if !middlewareCalled {
			t.Fatal("expected middleware to be called")
		}

		listQuery := assertAnyRecordedSQL(t, state, func(q gormRecordedQuery) bool {
			return strings.Contains(q.SQL, "FROM gorm_test_entities") && !strings.Contains(strings.ToLower(q.SQL), "count(")
		})
		assertSQLContains(t, listQuery, "SELECT id,name", "WHERE status = ?", "ORDER BY created_at DESC", "LIMIT ? OFFSET ?")
		assertArgsEqual(t, listQuery.Args, "active", int64(2), int64(5))

		countQuery := assertAnyRecordedSQL(t, state, func(q gormRecordedQuery) bool {
			return strings.Contains(strings.ToLower(q.SQL), "count(")
		})
		assertSQLContains(t, countQuery, "SELECT count(*) FROM gorm_test_entities", "WHERE status = ?")
		assertArgsEqual(t, countQuery.Args, "active")
	})

	t.Run("skips_total_when_disabled", func(t *testing.T) {
		t.Parallel()
		rows := []*GormTestEntity{{ID: 1, Name: "Alice", CreatedAt: 100, Status: "active"}}
		db, state := newGormTestDB(t, rows, 99)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
		b.SetNeedTotal(false)

		result, err := b.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertListResult(t, result, rows, 0)

		for _, q := range state.snapshotQueries() {
			if strings.Contains(strings.ToLower(q.SQL), "count(") {
				t.Fatalf("did not expect count query when NeedTotal=false, got %+v", q)
			}
		}
	})

	t.Run("without_pagination_omits_limit_and_offset", func(t *testing.T) {
		t.Parallel()
		rows := []*GormTestEntity{{ID: 1, Name: "Alice"}}
		db, state := newGormTestDB(t, rows, 1)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
		b.SetStart(10).SetLimit(5).SetNeedPagination(false).SetNeedTotal(false)

		result, err := b.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertListResult(t, result, rows, 0)

		listQuery := assertAnyRecordedSQL(t, state, func(q gormRecordedQuery) bool {
			return strings.Contains(q.SQL, "FROM gorm_test_entities")
		})
		if strings.Contains(listQuery.SQL, "LIMIT") || strings.Contains(listQuery.SQL, "OFFSET") {
			t.Fatalf("expected no LIMIT/OFFSET when pagination disabled, got %q", listQuery.SQL)
		}
	})

	t.Run("total_limit_uses_subquery_count", func(t *testing.T) {
		t.Parallel()
		rows := []*GormTestEntity{{ID: 1, Name: "Alice", Status: "active"}}
		db, state := newGormTestDB(t, rows, 100)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db))).
			SetFilter(func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "active") })
		b.SetLimit(10).SetNeedTotal(true).SetTotalLimit(100)

		result, err := b.QueryList(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertListResult(t, result, rows, 100)

		countQuery := assertAnyRecordedSQL(t, state, func(q gormRecordedQuery) bool {
			return strings.Contains(strings.ToLower(q.SQL), "count(")
		})
		assertSQLContains(t, countQuery, "querybuilder_total_limit", "SELECT 1 FROM gorm_test_entities", "WHERE status = ?", "LIMIT ?")
		assertArgsEqual(t, countQuery.Args, "active", int64(100))
	})

	t.Run("propagates_find_and_count_errors", func(t *testing.T) {
		t.Parallel()
		findErr := errors.New("find db error")
		countErr := errors.New("count db error")

		t.Run("find_error", func(t *testing.T) {
			t.Parallel()
			db, state := newGormTestDB(t, nil, 0)
			state.queryErr = findErr
			b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
			_, err := b.QueryList(t.Context())
			qbtest.AssertErrorIs(t, err, findErr)
		})

		t.Run("count_error", func(t *testing.T) {
			t.Parallel()
			db, state := newGormTestDB(t, []*GormTestEntity{{ID: 1}}, 0)
			state.countErr = countErr
			b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
			_, err := b.QueryList(t.Context())
			qbtest.AssertErrorIs(t, err, countErr)
		})
	})
}

func TestGormBuilder_Explain(t *testing.T) {
	t.Parallel()

	t.Run("list_mode", func(t *testing.T) {
		t.Parallel()
		db, _ := newGormTestDB(t, nil, 0)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db))).
			SetFilter(func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "active") }).
			SetSort(func(db *gorm.DB) *gorm.DB { return db.Order("created_at DESC") })
		b.SetFields("id", "name").SetStart(10).SetLimit(5).SetNeedPagination(true)

		sql, err := b.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		normalized := normalizeSQL(sql)
		for _, fragment := range []string{
			"SELECT id,name",
			"FROM gorm_test_entities",
			"WHERE status = ?",
			"ORDER BY created_at DESC",
			"LIMIT ? OFFSET ?",
			"args: [active, 5, 10]",
		} {
			if !strings.Contains(normalized, fragment) {
				t.Fatalf("expected Explain SQL %q to contain %q", normalized, fragment)
			}
		}
	})

	t.Run("cursor_mode", func(t *testing.T) {
		t.Parallel()
		db, _ := newGormTestDB(t, nil, 0)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db))).
			SetFilter(func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "active") }).
			SetSort(func(db *gorm.DB) *gorm.DB { return db.Order("name ASC") })
		b.SetFields("id", "name").SetCursorField("-created_at", "id").SetLimit(25)

		cursorSQL, err := b.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		normalized := normalizeSQL(cursorSQL)
		for _, fragment := range []string{
			"[CursorQuery] SELECT id,name,created_at",
			"WHERE status = ?",
			"ORDER BY created_at DESC,id ASC,name ASC",
			"LIMIT ?",
			"cursor_fields: [-created_at, id]",
		} {
			if !strings.Contains(normalized, fragment) {
				t.Fatalf("expected cursor Explain SQL %q to contain %q", normalized, fragment)
			}
		}
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()
		stmtErr := errors.New("scope stmt boom")

		t.Run("validation_error", func(t *testing.T) {
			t.Parallel()
			db, _ := newGormTestDB(t, nil, 0)
			b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
			b.SetLimit(maxLimit + 1)
			_, err := b.Explain(t.Context())
			qbtest.AssertErrorIs(t, err, ErrLimitExceeded)
		})

		t.Run("list_stmt_error", func(t *testing.T) {
			t.Parallel()
			db, _ := newGormTestDB(t, nil, 0)
			b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db))).
				SetFilter(func(db *gorm.DB) *gorm.DB {
					_ = db.AddError(stmtErr)
					return db
				})
			_, err := b.Explain(t.Context())
			qbtest.AssertErrorIs(t, err, stmtErr)
		})

		t.Run("cursor_invalid_field", func(t *testing.T) {
			t.Parallel()
			db, _ := newGormTestDB(t, nil, 0)
			b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
			b.SetCursorField("not_a_column")
			_, err := b.Explain(t.Context())
			if err == nil || !strings.Contains(err.Error(), "cursor field") {
				t.Fatalf("expected cursor field error, got %v", err)
			}
		})

		t.Run("cursor_stmt_error", func(t *testing.T) {
			t.Parallel()
			db, _ := newGormTestDB(t, nil, 0)
			b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db))).
				SetFilter(func(db *gorm.DB) *gorm.DB {
					_ = db.AddError(stmtErr)
					return db
				})
			b.SetCursorField("id")
			_, err := b.Explain(t.Context())
			qbtest.AssertErrorIs(t, err, stmtErr)
		})
	})
}

func TestGormBuilder_QueryPage(t *testing.T) {
	t.Parallel()

	t.Run("default_cursor_field_and_state_restore", func(t *testing.T) {
		t.Parallel()
		rows := []*GormTestEntity{
			{ID: 1, Name: "Alice", CreatedAt: 100, Status: "active"},
			{ID: 2, Name: "Bob", CreatedAt: 200, Status: "active"},
		}
		db, state := newGormTestDB(t, rows, 0)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
		b.SetLimit(1).SetNeedTotal(false)

		result, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertCursorPageResult(t, result, rows[:1], 1, true, []any{uint32(1)})

		meta := b.GetQueryMeta()
		if meta.IsCursorQuery || len(meta.CursorFields) != 0 {
			t.Fatalf("expected QueryPage to restore cursor flags and clear auto fields, got %+v", meta)
		}

		query := assertAnyRecordedSQL(t, state, func(q gormRecordedQuery) bool {
			return strings.Contains(q.SQL, "ORDER BY id ASC")
		})
		assertSQLContains(t, query, "LIMIT ?")
		assertArgsEqual(t, query.Args, int64(2))
	})

	t.Run("cursor_conditions", func(t *testing.T) {
		t.Parallel()
		tests := []struct {
			name       string
			fields     []string
			values     []any
			wantSQL    string
			wantArgs   []any
			resultRows []*GormTestEntity
		}{
			{
				name:       "single_desc_cursor",
				fields:     []string{"-created_at"},
				values:     []any{int64(200)},
				wantSQL:    "WHERE created_at < ?",
				wantArgs:   []any{int64(200), int64(2)},
				resultRows: []*GormTestEntity{{ID: 1, Name: "Alice", CreatedAt: 100}},
			},
			{
				name:       "uniform_asc_multi_field_uses_row_value_gt",
				fields:     []string{"created_at", "id"},
				values:     []any{int64(100), uint32(1)},
				wantSQL:    "WHERE (created_at, id) > (?,?)",
				wantArgs:   []any{int64(100), int64(1), int64(2)},
				resultRows: []*GormTestEntity{{ID: 2, Name: "Bob", CreatedAt: 200}},
			},
			{
				name:       "uniform_desc_multi_field_uses_row_value_lt",
				fields:     []string{"-created_at", "-id"},
				values:     []any{int64(200), uint32(5)},
				wantSQL:    "WHERE (created_at, id) < (?,?)",
				wantArgs:   []any{int64(200), int64(5), int64(2)},
				resultRows: []*GormTestEntity{{ID: 4, Name: "Dave", CreatedAt: 150}},
			},
			{
				name:       "mixed_direction_uses_lexicographic_or",
				fields:     []string{"-created_at", "id"},
				values:     []any{int64(200), uint32(1)},
				wantSQL:    "WHERE (created_at < ?) OR (created_at = ? AND id > ?)",
				wantArgs:   []any{int64(200), int64(200), int64(1), int64(2)},
				resultRows: []*GormTestEntity{{ID: 2, Name: "Bob", CreatedAt: 100}},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				db, state := newGormTestDB(t, tt.resultRows, 0)
				b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
				b.SetCursorField(tt.fields...).SetCursorValue(tt.values...).SetLimit(1).SetNeedTotal(false)

				result, err := b.QueryPage(t.Context())
				qbtest.AssertNoError(t, err)
				qbtest.AssertCursorPageResult(t, result, tt.resultRows, int64(len(tt.resultRows)), false, nil)

				query := assertAnyRecordedSQL(t, state, func(q gormRecordedQuery) bool {
					return strings.Contains(q.SQL, tt.wantSQL)
				})
				assertArgsEqual(t, query.Args, tt.wantArgs...)
			})
		}
	})

	t.Run("with_need_total_runs_count_query", func(t *testing.T) {
		t.Parallel()
		rows := []*GormTestEntity{{ID: 1, Name: "Alice"}, {ID: 2, Name: "Bob"}}
		db, state := newGormTestDB(t, rows, 42)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
		b.SetCursorField("id").SetLimit(1).SetNeedTotal(true)

		result, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertCursorPageResult(t, result, rows[:1], 42, true, []any{uint32(1)})
		assertAnyRecordedSQL(t, state, func(q gormRecordedQuery) bool {
			return strings.Contains(strings.ToLower(q.SQL), "count(")
		})
	})

	t.Run("empty_result", func(t *testing.T) {
		t.Parallel()
		db, _ := newGormTestDB(t, nil, 0)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
		b.SetCursorField("id").SetLimit(5).SetNeedTotal(true)

		result, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertCursorPageResult(t, result, nil, 0, false, nil)
	})

	t.Run("invalid_cursor_field_and_cache_invalidation", func(t *testing.T) {
		t.Parallel()
		rows := []*GormTestEntity{{ID: 1, Name: "Alice"}}
		db, _ := newGormTestDB(t, rows, 0)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
		b.SetCursorField("id; DROP TABLE users").SetLimit(1).SetNeedTotal(false)

		_, err := b.QueryPage(t.Context())
		if err == nil || !strings.Contains(err.Error(), "cursor field") {
			t.Fatalf("expected cursor field error, got %v", err)
		}

		// 重新设置合法游标字段应使之前的 cacheErr 失效并正常查询
		b.SetCursorField("id")
		result, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertCursorPageResult(t, result, rows, 1, false, nil)
	})

	t.Run("projection_includes_cursor_fields", func(t *testing.T) {
		t.Parallel()
		rows := []*GormTestEntity{{ID: 1, Name: "Alice", CreatedAt: 100, Status: "active"}}
		db, state := newGormTestDB(t, rows, 0)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
		b.SetFields("name").SetCursorField("id").SetLimit(1).SetNeedTotal(false)

		result, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertCursorPageResult(t, result, rows, 1, false, nil)

		query := assertAnyRecordedSQL(t, state, func(q gormRecordedQuery) bool {
			return strings.Contains(q.SQL, "FROM gorm_test_entities") && !strings.Contains(strings.ToLower(q.SQL), "count(")
		})
		assertSQLContains(t, query, "SELECT name,id")
	})

	t.Run("aux_sort_round_trip", func(t *testing.T) {
		t.Parallel()
		rows := []*GormTestEntity{
			{ID: 1, Name: "Alice", CreatedAt: 100, Status: "active"},
			{ID: 2, Name: "Bob", CreatedAt: 200, Status: "active"},
		}
		db, state := newGormTestDB(t, rows, 0)
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db))).
			SetSort(func(db *gorm.DB) *gorm.DB { return db.Order("name ASC") })
		b.SetCursorField("id").SetLimit(1).SetNeedTotal(false)

		page, err := b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertCursorPageResult(t, page, rows[:1], 1, true, []any{uint32(1)})

		b.SetCursorValue(page.NextCursorValues...)
		_, err = b.QueryPage(t.Context())
		qbtest.AssertNoError(t, err)
		query := assertAnyRecordedSQL(t, state, func(q gormRecordedQuery) bool {
			return strings.Contains(q.SQL, "WHERE id > ?")
		})
		assertSQLContains(t, query, "ORDER BY id ASC,name ASC")
	})

	t.Run("db_error_propagated", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("cursor query db error")
		db, state := newGormTestDB(t, nil, 0)
		state.queryErr = wantErr
		b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
		b.SetCursorField("id").SetLimit(2).SetNeedTotal(false)

		_, err := b.QueryPage(t.Context())
		qbtest.AssertErrorIs(t, err, wantErr)
	})
}

func TestGormBuilder_QueryCursor_MultiBatchSQL(t *testing.T) {
	t.Parallel()

	db, state := newGormTestDB(t, nil, 0)
	var batch int
	state.onQuery = func(query string, args []any) ([]*GormTestEntity, int64, error) {
		if strings.Contains(strings.ToLower(query), "count(") {
			return nil, 3, nil
		}
		batch++
		if batch == 1 {
			return []*GormTestEntity{
				{ID: 1, Name: "Alice", CreatedAt: 100},
				{ID: 2, Name: "Bob", CreatedAt: 200},
			}, 0, nil
		}
		return []*GormTestEntity{
			{ID: 3, Name: "Charlie", CreatedAt: 300},
		}, 0, nil
	}

	b := NewGormBuilder[GormTestEntity](NewDBProxyWithAdapters(NewGormAdapter(db)))
	b.SetCursorField("id").SetLimit(2).SetNeedPagination(false).SetNeedTotal(true)

	items, err := qbtest.CollectSeqErr(b.QueryCursor(t.Context()))
	qbtest.AssertNoError(t, err)
	ids := make([]uint32, 0, len(items))
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	if !slices.Equal(ids, []uint32{1, 2, 3}) {
		t.Fatalf("expected IDs [1 2 3], got %v", ids)
	}

	// 验证第二批 SQL 正确带上了 WHERE id > ? 与参数 2
	secondBatch := assertAnyRecordedSQL(t, state, func(q gormRecordedQuery) bool {
		return strings.Contains(q.SQL, "WHERE id > ?")
	})
	assertSQLContains(t, secondBatch, "ORDER BY id ASC", "LIMIT ?")
	assertArgsEqual(t, secondBatch.Args, int64(2), int64(2))
}
