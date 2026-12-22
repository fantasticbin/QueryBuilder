package agg

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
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

const aggGormTestDriverName = "querybuilder_agg_gorm_test"

var (
	aggGormDriverOnce sync.Once
	aggGormDSNSeq     atomic.Uint64
	aggGormStates     sync.Map
)

type gormOrder struct {
	ID     uint64
	Region string
	Amount float64
}

func (gormOrder) TableName() string { return "orders" }

type gormSummary struct {
	Region string  `gorm:"column:region"`
	Total  int64   `gorm:"column:total"`
	Amount float64 `gorm:"column:amount_sum"`
}

type aggGormRecordedQuery struct {
	SQL  string
	Args []any
}

type aggGormTestState struct {
	mu       sync.Mutex
	columns  []string
	rows     [][]driver.Value
	total    int64
	queryErr error
	countErr error
	queries  []aggGormRecordedQuery
}

func (s *aggGormTestState) record(query string, args []driver.NamedValue) {
	s.mu.Lock()
	defer s.mu.Unlock()

	recordedArgs := make([]any, len(args))
	for i, arg := range args {
		recordedArgs[i] = arg.Value
	}
	s.queries = append(s.queries, aggGormRecordedQuery{
		SQL:  normalizeAggSQL(query),
		Args: recordedArgs,
	})
}

func (s *aggGormTestState) snapshotQueries() []aggGormRecordedQuery {
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]aggGormRecordedQuery, len(s.queries))
	copy(out, s.queries)
	return out
}

func (s *aggGormTestState) rowsFor(query string) (driver.Rows, error) {
	s.mu.Lock()
	columns := s.columns
	rows := s.rows
	total := s.total
	queryErr := s.queryErr
	countErr := s.countErr
	s.mu.Unlock()

	if strings.Contains(strings.ToLower(query), "querybuilder_aggregate_total") {
		if countErr != nil {
			return nil, countErr
		}
		return &aggGormTestRows{
			columns: []string{"count"},
			values:  [][]driver.Value{{total}},
		}, nil
	}
	if queryErr != nil {
		return nil, queryErr
	}
	return &aggGormTestRows{
		columns: columns,
		values:  rows,
	}, nil
}

type aggGormTestRows struct {
	columns []string
	values  [][]driver.Value
	index   int
}

func (r *aggGormTestRows) Columns() []string { return r.columns }
func (r *aggGormTestRows) Close() error      { return nil }

func (r *aggGormTestRows) Next(dest []driver.Value) error {
	if r.index >= len(r.values) {
		return io.EOF
	}
	copy(dest, r.values[r.index])
	r.index++
	return nil
}

type aggGormTestDriver struct{}

func (aggGormTestDriver) Open(dsn string) (driver.Conn, error) {
	state, ok := aggGormStates.Load(dsn)
	if !ok {
		return nil, fmt.Errorf("agg gorm test state %q not found", dsn)
	}
	return &aggGormTestConn{state: state.(*aggGormTestState)}, nil
}

type aggGormTestConn struct {
	state *aggGormTestState
}

func (c *aggGormTestConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("prepared statements are not supported in agg gorm tests")
}
func (c *aggGormTestConn) Close() error { return nil }
func (c *aggGormTestConn) Begin() (driver.Tx, error) {
	return nil, errors.New("transactions are not supported in agg gorm tests")
}

func (c *aggGormTestConn) QueryContext(_ context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.state.record(query, args)
	return c.state.rowsFor(query)
}

func (c *aggGormTestConn) ExecContext(_ context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.state.record(query, args)
	return driver.RowsAffected(0), nil
}

type aggregateTestDialector struct {
	name string
}

func (d aggregateTestDialector) Name() string {
	if d.name != "" {
		return d.name
	}
	return "aggregate-test"
}

func (aggregateTestDialector) Initialize(db *gorm.DB) error {
	callbacks.RegisterDefaultCallbacks(db, &callbacks.Config{})
	return nil
}

func (aggregateTestDialector) Migrator(*gorm.DB) gorm.Migrator { return nil }
func (aggregateTestDialector) DataTypeOf(*schema.Field) string { return "" }

func (aggregateTestDialector) DefaultValueOf(*schema.Field) clause.Expression {
	return clause.Expr{SQL: "DEFAULT"}
}

func (aggregateTestDialector) BindVarTo(writer clause.Writer, _ *gorm.Statement, _ any) {
	_ = writer.WriteByte('?')
}

func (aggregateTestDialector) QuoteTo(writer clause.Writer, value string) {
	_, _ = writer.WriteString(`"` + strings.ReplaceAll(value, `"`, `""`) + `"`)
}

func (aggregateTestDialector) Explain(sql string, _ ...any) string { return sql }

func newDryRunGormData(t testing.TB, dialect string) *core.DBProxy {
	t.Helper()
	db, err := gorm.Open(aggregateTestDialector{name: dialect}, &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               logger.Discard,
	})
	qbtest.AssertNoError(t, err)
	return core.NewDBProxyWithAdapters(core.NewGormAdapter(db))
}

func newFakeGormData(t testing.TB, dialect string, state *aggGormTestState) (*core.DBProxy, *gorm.DB, *aggGormTestState) {
	t.Helper()
	aggGormDriverOnce.Do(func() {
		sql.Register(aggGormTestDriverName, aggGormTestDriver{})
	})
	if state == nil {
		state = &aggGormTestState{}
	}

	dsn := fmt.Sprintf("%s_%d", t.Name(), aggGormDSNSeq.Add(1))
	aggGormStates.Store(dsn, state)
	t.Cleanup(func() {
		aggGormStates.Delete(dsn)
	})

	sqlDB, err := sql.Open(aggGormTestDriverName, dsn)
	qbtest.AssertNoError(t, err)
	t.Cleanup(func() {
		_ = sqlDB.Close()
	})

	db, err := gorm.Open(aggregateTestDialector{name: dialect}, &gorm.Config{
		ConnPool:             sqlDB,
		DisableAutomaticPing: true,
		Logger:               logger.Discard,
	})
	qbtest.AssertNoError(t, err)
	return core.NewDBProxyWithAdapters(core.NewGormAdapter(db)), db, state
}

func normalizeAggSQL(sql string) string {
	return strings.Join(strings.Fields(sql), " ")
}

func parseExplainPlan(t testing.TB, explanation string) Plan {
	t.Helper()
	const marker = " | plan: "
	idx := strings.LastIndex(explanation, marker)
	if idx < 0 {
		t.Fatalf("expected explanation to contain %q, got %q", marker, explanation)
	}
	var plan Plan
	qbtest.AssertNoError(t, json.Unmarshal([]byte(explanation[idx+len(marker):]), &plan))
	return plan
}

func TestGormBuilder_Clone(t *testing.T) {
	t.Parallel()

	data := newDryRunGormData(t, "")
	base := NewGormBuilder[gormOrder, gormSummary](data)
	base.SetFilter(func(db *gorm.DB) *gorm.DB {
		return db.Where("status = ?", "paid")
	})
	base.GroupBy("region", "region").
		Count("total").
		SetLimit(10).
		SetTotalLimit(50)

	var seenQueriers []Querier[gormSummary]
	cloned := base.Clone()
	cloned.SetFilter(func(db *gorm.DB) *gorm.DB {
		return db.Where("status = ?", "refunded")
	})
	cloned.GroupBy("channel", "channel").
		SetLimit(5).
		SetTotalLimit(20).
		SetNeedTotal(false)

	baseExplain, err := base.Explain(t.Context())
	qbtest.AssertNoError(t, err)
	if strings.Contains(baseExplain, `"channel"`) || strings.Contains(baseExplain, "refunded") || !strings.Contains(baseExplain, "paid") {
		t.Fatalf("base builder mutated by clone: %s", baseExplain)
	}
	if base.Meta().Spec.Limit != 10 || base.Meta().TotalLimit != 50 || !base.Meta().NeedTotal {
		t.Fatalf("unexpected base meta after clone mutation: %+v", base.Meta())
	}

	clonedExplain, err := cloned.Explain(t.Context())
	qbtest.AssertNoError(t, err)
	if !strings.Contains(clonedExplain, `"channel"`) || !strings.Contains(clonedExplain, "refunded") || strings.Contains(clonedExplain, "paid") {
		t.Fatalf("cloned builder missing own state: %s", clonedExplain)
	}

	// 验证 Clone 重绑定了 self，中间件收到的 Querier 是克隆体而非原 builder
	cloned.Use(func(_ context.Context, q Querier[gormSummary], _ Handler[gormSummary]) (*Result[gormSummary], error) {
		seenQueriers = append(seenQueriers, q)
		return &Result[gormSummary]{}, nil
	})
	_, err = cloned.Query(t.Context())
	qbtest.AssertNoError(t, err)
	if len(seenQueriers) != 1 || seenQueriers[0] != cloned {
		t.Fatalf("expected middleware querier to be cloned builder, got %#v", seenQueriers)
	}
}

func TestGormBuilder_Query(t *testing.T) {
	t.Parallel()

	t.Run("grouped_struct_without_total", func(t *testing.T) {
		t.Parallel()
		data, _, state := newFakeGormData(t, "", &aggGormTestState{
			columns: []string{"region", "total", "amount_sum"},
			rows:    [][]driver.Value{{"east", int64(2), 9.5}},
			total:   99,
		})
		builder := NewGormBuilder[gormOrder, gormSummary](data)
		builder.GroupBy("region", "region").Count("total").Sum("amount", "amount_sum").SetNeedTotal(false)

		result, err := builder.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if result.Total != 0 || len(result.Rows) != 1 {
			t.Fatalf("unexpected result: %+v", result)
		}
		if got := *result.Rows[0]; got != (gormSummary{Region: "east", Total: 2, Amount: 9.5}) {
			t.Fatalf("unexpected row: %#v", got)
		}
		queries := state.snapshotQueries()
		if len(queries) != 1 {
			t.Fatalf("expected only 1 SQL query when needTotal=false, got %d: %+v", len(queries), queries)
		}
	})

	t.Run("grouped_total_uncapped_and_capped_via_real_countTotal", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name           string
			totalLimit     uint32
			wantLimitInSub bool
			wantSubArgs    []any
		}{
			{
				name:           "uncapped",
				totalLimit:     0,
				wantLimitInSub: false,
				wantSubArgs:    []any{int64(1)},
			},
			{
				name:           "capped_by_total_limit",
				totalLimit:     10,
				wantLimitInSub: true,
				wantSubArgs:    []any{int64(1), int64(10)},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				data, _, state := newFakeGormData(t, "", &aggGormTestState{
					columns: []string{"region", "total"},
					rows:    [][]driver.Value{{"east", int64(3)}},
					total:   7,
				})
				builder := NewGormBuilder[gormOrder, gormSummary](data)
				builder.GroupBy("region", "region").
					Count("total").
					Having("total >= ?", 1).
					OrderByDesc("total").
					SetStart(2).
					SetLimit(5).
					SetTotalLimit(tc.totalLimit)

				result, err := builder.Query(t.Context())
				qbtest.AssertNoError(t, err)
				if result.Total != 7 || len(result.Rows) != 1 {
					t.Fatalf("unexpected result: %+v", result)
				}

				queries := state.snapshotQueries()
				if len(queries) != 2 {
					t.Fatalf("expected 2 SQL queries (rows + total), got %d: %+v", len(queries), queries)
				}

				var rowsQuery, countQuery aggGormRecordedQuery
				for _, q := range queries {
					if strings.Contains(q.SQL, "querybuilder_aggregate_total") {
						countQuery = q
					} else {
						rowsQuery = q
					}
				}
				if rowsQuery.SQL == "" || countQuery.SQL == "" {
					t.Fatalf("expected both rows and count queries, got %+v", queries)
				}

				for _, frag := range []string{`HAVING COUNT(*) >= ?`, `ORDER BY "total" DESC`, `LIMIT ?`, `OFFSET ?`} {
					if !strings.Contains(rowsQuery.SQL, frag) {
						t.Fatalf("expected rows SQL %q to contain %q", rowsQuery.SQL, frag)
					}
				}
				if !strings.Contains(countQuery.SQL, `HAVING COUNT(*) >= ?`) {
					t.Fatalf("expected count subquery to keep HAVING: %q", countQuery.SQL)
				}
				for _, forbidden := range []string{"ORDER BY", "OFFSET"} {
					if strings.Contains(countQuery.SQL, forbidden) {
						t.Fatalf("expected count subquery %q not to contain %q", countQuery.SQL, forbidden)
					}
				}
				if gotHasLimit := strings.Contains(countQuery.SQL, "LIMIT ?"); gotHasLimit != tc.wantLimitInSub {
					t.Fatalf("count subquery LIMIT presence=%v, want %v; sql=%q", gotHasLimit, tc.wantLimitInSub, countQuery.SQL)
				}
				if !reflect.DeepEqual(countQuery.Args, tc.wantSubArgs) {
					t.Fatalf("count subquery args=%#v, want %#v", countQuery.Args, tc.wantSubArgs)
				}
			})
		}
	})

	t.Run("scalar_countTotal_returns_one", func(t *testing.T) {
		t.Parallel()
		data, db, _ := newFakeGormData(t, "", nil)
		builder := NewGormBuilder[gormOrder, gormSummary](data)
		builder.Count("total")
		qbtest.AssertNoError(t, builder.prepare())

		total, err := builder.countTotal(t.Context(), db)
		qbtest.AssertNoError(t, err)
		if total != 1 {
			t.Fatalf("expected scalar countTotal=1, got %d", total)
		}
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()
		sentinel := errors.New("db boom")

		t.Run("data_not_configured", func(t *testing.T) {
			t.Parallel()
			builder := NewGormBuilder[gormOrder, gormSummary](nil)
			builder.Count("total")
			_, err := builder.Query(t.Context())
			qbtest.AssertErrorIs(t, err, core.ErrDataNotConfigured)
		})

		t.Run("invalid_spec", func(t *testing.T) {
			t.Parallel()
			data, _, _ := newFakeGormData(t, "", nil)
			builder := NewGormBuilder[gormOrder, gormSummary](data)
			_, err := builder.Query(t.Context())
			qbtest.AssertErrorIs(t, err, ErrInvalidSpec)
		})

		t.Run("unsupported_sqlite_timezone", func(t *testing.T) {
			t.Parallel()
			data, _, _ := newFakeGormData(t, "sqlite", nil)
			builder := NewGormBuilder[gormOrder, gormSummary](data)
			builder.GroupByDateWithTimeZone("created_at", "day", TimeIntervalDay, "UTC").Count("total")
			_, err := builder.Query(t.Context())
			qbtest.AssertErrorIs(t, err, ErrInvalidSpec)
		})

		t.Run("scalar_query_error", func(t *testing.T) {
			t.Parallel()
			data, _, _ := newFakeGormData(t, "", &aggGormTestState{queryErr: sentinel})
			builder := NewGormBuilder[gormOrder, gormSummary](data)
			builder.Count("total")
			_, err := builder.Query(t.Context())
			qbtest.AssertErrorIs(t, err, sentinel)
		})

		t.Run("grouped_rows_query_error", func(t *testing.T) {
			t.Parallel()
			data, _, _ := newFakeGormData(t, "", &aggGormTestState{queryErr: sentinel})
			builder := NewGormBuilder[gormOrder, gormSummary](data)
			builder.GroupBy("region", "region").Count("total").SetNeedTotal(false)
			_, err := builder.Query(t.Context())
			qbtest.AssertErrorIs(t, err, sentinel)
		})

		t.Run("grouped_count_total_error", func(t *testing.T) {
			t.Parallel()
			data, _, _ := newFakeGormData(t, "", &aggGormTestState{
				columns:  []string{"region", "total"},
				rows:     [][]driver.Value{{"east", int64(1)}},
				countErr: sentinel,
			})
			builder := NewGormBuilder[gormOrder, gormSummary](data)
			builder.GroupBy("region", "region").Count("total")
			_, err := builder.Query(t.Context())
			qbtest.AssertErrorIs(t, err, sentinel)
		})
	})
}

func TestGormBuilder_Explain(t *testing.T) {
	t.Parallel()

	t.Run("grouped_metrics_filter_and_plan", func(t *testing.T) {
		t.Parallel()
		builder := NewGormBuilder[gormOrder, gormSummary](newDryRunGormData(t, ""))
		builder.SetFilter(func(db *gorm.DB) *gorm.DB {
			return db.Where("status = ?", "paid")
		})
		builder.GroupByDesc("customer.region", "region").
			Count("total").
			CountDistinct("customer.id", "buyer_count").
			Sum("amount", "amount_sum").
			SumDistinct("amount", "unique_amount_sum").
			Avg("amount", "avg_amount").
			Min("amount", "min_amount").
			Max("amount", "max_amount").
			SetLimit(20)

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		normalized := normalizeAggSQL(explanation)
		for _, fragment := range []string{
			`SELECT "customer"."region" AS "region", COUNT(*) AS "total", COUNT(DISTINCT "customer"."id") AS "buyer_count", SUM("amount") AS "amount_sum", SUM(DISTINCT "amount") AS "unique_amount_sum", AVG("amount") AS "avg_amount", MIN("amount") AS "min_amount", MAX("amount") AS "max_amount"`,
			`FROM "orders"`,
			`WHERE "customer"."region" IS NOT NULL AND status = ?`,
			`GROUP BY "customer"."region"`,
			`ORDER BY "region" DESC`,
			`LIMIT ?`,
			`args: [paid, 20]`,
		} {
			if !strings.Contains(normalized, fragment) {
				t.Fatalf("expected explanation %q to contain %q", normalized, fragment)
			}
		}
	})

	t.Run("scalar_query_omits_group_order_limit", func(t *testing.T) {
		t.Parallel()
		builder := NewGormBuilder[gormOrder, gormSummary](newDryRunGormData(t, ""))
		builder.Count("total").Sum("amount", "amount_sum")

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		normalized := normalizeAggSQL(explanation)
		if !strings.Contains(normalized, `SELECT COUNT(*) AS "total", SUM("amount") AS "amount_sum" FROM "orders"`) {
			t.Fatalf("unexpected scalar SQL: %s", normalized)
		}
		for _, forbidden := range []string{"GROUP BY", "ORDER BY", "LIMIT", "OFFSET", "args:"} {
			if strings.Contains(normalized, forbidden) {
				t.Fatalf("expected scalar explanation %q not to contain %q", normalized, forbidden)
			}
		}
	})

	t.Run("conditional_metrics_having_order_tie_breaker_and_offset", func(t *testing.T) {
		t.Parallel()
		builder := NewGormBuilder[gormOrder, gormSummary](newDryRunGormData(t, ""))
		builder.GroupBy("region", "region").
			GroupBy("channel", "channel").
			Count("total").
			CountIf("paid_total", "status = ?", "paid").
			CountDistinctIf("customer_id", "paid_buyers", "status = ?", "paid").
			SumIf("amount", "paid_amount", "status = ?", "paid").
			SumDistinctIf("amount", "unique_paid_amount", "status = ?", "paid").
			AvgIf("amount", "paid_avg", "status = ?", "paid").
			Having("paid_amount >= ?", 100).
			OrderByDesc("paid_amount").
			SetStart(10).
			SetLimit(5)

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		normalized := normalizeAggSQL(explanation)
		for _, fragment := range []string{
			`COUNT(CASE WHEN "status" = ? THEN 1 END) AS "paid_total"`,
			`COUNT(DISTINCT CASE WHEN "status" = ? THEN "customer_id" END) AS "paid_buyers"`,
			`SUM(CASE WHEN "status" = ? THEN "amount" ELSE 0 END) AS "paid_amount"`,
			`SUM(DISTINCT CASE WHEN "status" = ? THEN "amount" END) AS "unique_paid_amount"`,
			`AVG(CASE WHEN "status" = ? THEN "amount" END) AS "paid_avg"`,
			`HAVING SUM(CASE WHEN "status" = ? THEN "amount" ELSE 0 END) >= ?`,
			`ORDER BY "paid_amount" DESC,"region","channel"`,
			`LIMIT ? OFFSET ?`,
			`args: [paid, paid, paid, paid, paid, paid, 100, 5, 10]`,
		} {
			if !strings.Contains(normalized, fragment) {
				t.Fatalf("expected explanation %q to contain %q", normalized, fragment)
			}
		}
	})

	t.Run("rich_conditions_and_plan_flags", func(t *testing.T) {
		t.Parallel()
		builder := NewGormBuilder[gormOrder, gormSummary](newDryRunGormData(t, ""))
		builder.GroupByDateWithTimeZone("created_at", "created_day", TimeIntervalDay, "UTC").
			CountIf("in_cnt", "status IN ?", []string{"paid", "settled"}).
			CountIf("not_in_cnt", "status NOT IN ?", []string{"cancelled"}).
			SumIf("amount", "mid_amount", "amount BETWEEN ? AND ?", Range{Start: 10, End: 20}).
			CountIf("like_cnt", "customer.name LIKE ?", "A%").
			CountIf("not_like_cnt", "customer.name NOT LIKE ?", "B%").
			CountIf("ne_cnt", "status <> ?", "draft").
			CountIf("gt_cnt", "amount > ?", 10).
			CountIf("gte_cnt", "amount >= ?", 10).
			CountIf("lt_cnt", "amount < ?", 100).
			CountIf("lte_cnt", "amount <= ?", 100).
			CountIf("exists_cnt", "note EXISTS", nil).
			CountIf("not_exists_cnt", "note NOT EXISTS", nil).
			CountIf("null_cnt", "deleted_at IS NULL", nil).
			CountIf("not_null_cnt", "paid_at IS NOT NULL", nil).
			SetLimit(5)

		explanation, err := builder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		normalized := normalizeAggSQL(explanation)
		for _, fragment := range []string{
			`DATE_TRUNC('day', "created_at" AT TIME ZONE 'UTC') AS "created_day"`,
			`"status" IN (?,?)`,
			`"status" NOT IN (?)`,
			`"amount" BETWEEN ? AND ?`,
			`"customer"."name" LIKE ?`,
			`"customer"."name" NOT LIKE ?`,
			`"status" <> ?`,
			`"amount" > ?`,
			`"amount" >= ?`,
			`"amount" < ?`,
			`"amount" <= ?`,
			`"note" IS NOT NULL`,
			`"note" IS NULL`,
			`"deleted_at" IS NULL`,
			`"paid_at" IS NOT NULL`,
			`GROUP BY DATE_TRUNC('day', "created_at" AT TIME ZONE 'UTC')`,
		} {
			if !strings.Contains(normalized, fragment) {
				t.Fatalf("expected explanation %q to contain %q", normalized, fragment)
			}
		}

		plan := parseExplainPlan(t, explanation)
		wantFlags := PlanHasConditionalMetrics | PlanHasDateGroups
		if plan.Flags != wantFlags {
			t.Fatalf("plan flags=%d, want %d", plan.Flags, wantFlags)
		}
		if len(plan.Notes) == 0 || !strings.Contains(plan.Notes[0], "IS NOT NULL") {
			t.Fatalf("expected unary null compat note, got %+v", plan.Notes)
		}
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()
		t.Run("data_not_configured", func(t *testing.T) {
			t.Parallel()
			builder := NewGormBuilder[gormOrder, gormSummary](nil)
			builder.Count("total")
			_, err := builder.Explain(t.Context())
			qbtest.AssertErrorIs(t, err, core.ErrDataNotConfigured)
		})

		t.Run("unsupported_sqlite_timezone", func(t *testing.T) {
			t.Parallel()
			builder := NewGormBuilder[gormOrder, gormSummary](newDryRunGormData(t, "sqlite"))
			builder.GroupByDateWithTimeZone("created_at", "created_day", TimeIntervalDay, "UTC").Count("total")
			_, err := builder.Explain(t.Context())
			qbtest.AssertErrorIs(t, err, ErrInvalidSpec)
		})

		t.Run("statement_error_propagated", func(t *testing.T) {
			t.Parallel()
			sentinel := errors.New("filter build error")
			builder := NewGormBuilder[gormOrder, gormSummary](newDryRunGormData(t, ""))
			builder.SetFilter(func(db *gorm.DB) *gorm.DB {
				_ = db.AddError(sentinel)
				return db
			})
			builder.Count("total")
			_, err := builder.Explain(t.Context())
			qbtest.AssertErrorIs(t, err, sentinel)
		})
	})
}

func TestGormBuilder_DateGroupExpressions(t *testing.T) {
	t.Parallel()

	allIntervals := []TimeInterval{
		TimeIntervalMinute, TimeIntervalHour, TimeIntervalDay,
		TimeIntervalWeek, TimeIntervalMonth, TimeIntervalQuarter, TimeIntervalYear,
	}

	t.Run("mysql_all_intervals_with_tz", func(t *testing.T) {
		t.Parallel()
		data := newDryRunGormData(t, "mysql")
		for _, interval := range allIntervals {
			builder := NewGormBuilder[gormOrder, gormSummary](data)
			builder.GroupByDateWithTimeZone("created_at", "bucket", interval, "Asia/Shanghai").Count("total")
			explanation, err := builder.Explain(t.Context())
			qbtest.AssertNoError(t, err)

			if !strings.Contains(explanation, `SELECT CAST(`) || !strings.Contains(explanation, ` AS DATETIME) AS "bucket"`) {
				t.Fatalf("%s: expected DATETIME bucket, got %s", interval, explanation)
			}
			if strings.Contains(explanation, "@@session.time_zone") || !strings.Contains(explanation, `CONVERT_TZ("created_at", '+00:00', 'Asia/Shanghai')`) {
				t.Fatalf("%s: expected fixed UTC source zone, got %s", interval, explanation)
			}
			if interval == TimeIntervalWeek && !strings.Contains(explanation, `YEARWEEK(CONVERT_TZ("created_at", '+00:00', 'Asia/Shanghai'), 3), ' Monday'), '%x%v %W')`) {
				t.Fatalf("expected ISO week expression, got %s", explanation)
			}
		}
	})

	t.Run("sqlite_all_intervals", func(t *testing.T) {
		t.Parallel()
		wantSnippets := map[TimeInterval]string{
			TimeIntervalMinute:  `strftime('%Y-%m-%d %H:%M:00', "created_at")`,
			TimeIntervalHour:    `strftime('%Y-%m-%d %H:00:00', "created_at")`,
			TimeIntervalDay:     `strftime('%Y-%m-%d 00:00:00', "created_at")`,
			TimeIntervalWeek:    `date("created_at", '-' || ((CAST(strftime('%w', "created_at") AS INTEGER) + 6) % 7) || ' days')`,
			TimeIntervalMonth:   `strftime('%Y-%m-01 00:00:00', "created_at")`,
			TimeIntervalQuarter: `strftime('%Y', "created_at") || '-Q' || ((cast(strftime('%m', "created_at") as integer) + 2) / 3)`,
			TimeIntervalYear:    `strftime('%Y-01-01 00:00:00', "created_at")`,
		}
		data := newDryRunGormData(t, "sqlite")
		for _, interval := range allIntervals {
			builder := NewGormBuilder[gormOrder, gormSummary](data)
			builder.GroupByDate("created_at", "bucket", interval).Count("total")
			explanation, err := builder.Explain(t.Context())
			qbtest.AssertNoError(t, err)
			if !strings.Contains(explanation, wantSnippets[interval]) {
				t.Fatalf("sqlite %s: expected %q in %s", interval, wantSnippets[interval], explanation)
			}
		}
	})

	t.Run("sqlserver_all_intervals_and_tz", func(t *testing.T) {
		t.Parallel()
		data := newDryRunGormData(t, "sqlserver")
		for _, interval := range allIntervals {
			builder := NewGormBuilder[gormOrder, gormSummary](data)
			builder.GroupByDate("created_at", "bucket", interval).Count("total")
			explanation, err := builder.Explain(t.Context())
			qbtest.AssertNoError(t, err)
			want := fmt.Sprintf(`DATEADD(%s, DATEDIFF(%s, 0, "created_at"), 0)`, interval, interval)
			if !strings.Contains(explanation, want) {
				t.Fatalf("sqlserver %s: expected %q in %s", interval, want, explanation)
			}
		}

		tzBuilder := NewGormBuilder[gormOrder, gormSummary](data)
		tzBuilder.GroupByDateWithTimeZone("created_at", "bucket", TimeIntervalDay, "UTC").Count("total")
		explanation, err := tzBuilder.Explain(t.Context())
		qbtest.AssertNoError(t, err)
		wantTZ := `DATEADD(day, DATEDIFF(day, 0, CAST(CAST("created_at" AS datetimeoffset) AT TIME ZONE 'UTC' AS datetime2)), 0)`
		if !strings.Contains(explanation, wantTZ) {
			t.Fatalf("sqlserver tz: expected %q in %s", wantTZ, explanation)
		}
	})

	t.Run("helpers_fallback_and_escaping", func(t *testing.T) {
		t.Parallel()
		if got := gormOperator(Like); got != "LIKE" {
			t.Fatalf("gormOperator(Like)=%q, want LIKE", got)
		}
		if got := gormOperator(NotLike); got != "NOT LIKE" {
			t.Fatalf("gormOperator(NotLike)=%q, want NOT LIKE", got)
		}
		if got := gormOperator(Operator(255)); got != "=" {
			t.Fatalf("gormOperator(unknown)=%q, want =", got)
		}
		if got := gormMySQLDateGroupExpression(`"ts"`, TimeInterval("custom")); got != `"ts"` {
			t.Fatalf("mysql fallback=%q, want %q", got, `"ts"`)
		}
		if got := gormSQLiteDateGroupExpression(`"ts"`, TimeInterval("custom")); got != `"ts"` {
			t.Fatalf("sqlite fallback=%q, want %q", got, `"ts"`)
		}
		if got := quoteSQLString("a'b"); got != "'a''b'" {
			t.Fatalf("quoteSQLString=%q, want 'a''b'", got)
		}
		if err := validateGormDateGroups(nil, Spec{}); err != nil {
			t.Fatalf("expected nil db validation to pass, got %v", err)
		}
		_, db, _ := newFakeGormData(t, "", nil)
		expr, args := gormHavingExpression(db, Spec{}, Having{Alias: "custom_alias", Op: Ne, Value: 5})
		if expr != `"custom_alias" <> ?` || !reflect.DeepEqual(args, []any{5}) {
			t.Fatalf("gormHavingExpression fallback = (%q, %#v)", expr, args)
		}
	})
}

func TestGormBuilder_ScanMapRows(t *testing.T) {
	t.Parallel()

	t.Run("grouped_map_string_any", func(t *testing.T) {
		t.Parallel()
		data, _, _ := newFakeGormData(t, "", &aggGormTestState{
			columns: []string{"region", "total"},
			rows: [][]driver.Value{
				{"east", int64(3)},
				{"west", int64(1)},
			},
		})
		builder := NewGormBuilder[gormOrder, map[string]any](data)
		builder.GroupBy("region", "region").Count("total").SetNeedTotal(false)

		result, err := builder.Query(t.Context())
		qbtest.AssertNoError(t, err)
		want := []map[string]any{{"region": "east", "total": int64(3)}, {"region": "west", "total": int64(1)}}
		if len(result.Rows) != len(want) {
			t.Fatalf("expected %d rows, got %d", len(want), len(result.Rows))
		}
		for i, row := range result.Rows {
			if !reflect.DeepEqual(*row, want[i]) {
				t.Fatalf("row %d = %#v, want %#v", i, *row, want[i])
			}
		}
	})

	t.Run("scalar_named_map_with_nil_column", func(t *testing.T) {
		t.Parallel()
		type namedMap map[string]any
		data, _, _ := newFakeGormData(t, "", &aggGormTestState{
			columns: []string{"total", "amount_sum"},
			rows:    [][]driver.Value{{int64(4), nil}},
		})
		builder := NewGormBuilder[gormOrder, namedMap](data)
		builder.Count("total").Sum("amount", "amount_sum")

		result, err := builder.Query(t.Context())
		qbtest.AssertNoError(t, err)
		row := *result.Rows[0]
		if row["total"] != int64(4) {
			t.Fatalf("unexpected total: %#v", row)
		}
		if value, ok := row["amount_sum"]; !ok || value != nil {
			t.Fatalf("expected nil amount_sum key, got %#v", row)
		}
	})

	t.Run("scalar_empty_returns_initialized_map", func(t *testing.T) {
		t.Parallel()
		data, _, _ := newFakeGormData(t, "", &aggGormTestState{
			columns: []string{"total"},
		})
		builder := NewGormBuilder[gormOrder, map[string]any](data)
		builder.Count("total")

		result, err := builder.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if result.Total != 1 || len(result.Rows) != 1 || *result.Rows[0] == nil {
			t.Fatalf("expected one initialized map row with total=1, got %#v", result)
		}
		(*result.Rows[0])["extra"] = true
	})

	t.Run("named_and_any_map_keys", func(t *testing.T) {
		t.Parallel()
		type customKey string
		state := &aggGormTestState{
			columns: []string{"region", "total"},
			rows:    [][]driver.Value{{"east", int64(3)}},
		}

		namedData, _, _ := newFakeGormData(t, "", state)
		namedRes, err := NewGormBuilder[gormOrder, map[customKey]any](namedData).
			GroupBy("region", "region").Count("total").SetNeedTotal(false).Query(t.Context())
		qbtest.AssertNoError(t, err)
		if got := *namedRes.Rows[0]; got["region"] != "east" || got["total"] != int64(3) {
			t.Fatalf("unexpected named key map row: %#v", got)
		}

		anyData, _, _ := newFakeGormData(t, "", state)
		anyRes, err := NewGormBuilder[gormOrder, map[any]any](anyData).
			GroupBy("region", "region").Count("total").SetNeedTotal(false).Query(t.Context())
		qbtest.AssertNoError(t, err)
		if got := *anyRes.Rows[0]; got["region"] != "east" || got["total"] != int64(3) {
			t.Fatalf("unexpected any key map row: %#v", got)
		}
	})

	t.Run("rejects_unsupported_map_key_and_scan_error", func(t *testing.T) {
		t.Parallel()
		data, _, _ := newFakeGormData(t, "", &aggGormTestState{
			columns: []string{"region", "total"},
			rows:    [][]driver.Value{{"east", int64(3)}},
		})
		_, err := NewGormBuilder[gormOrder, map[int]any](data).
			GroupBy("region", "region").Count("total").SetNeedTotal(false).Query(t.Context())
		if err == nil || !strings.Contains(err.Error(), "unsupported map key type") {
			t.Fatalf("expected unsupported map key type error, got %v", err)
		}

		sentinel := errors.New("map scan boom")
		errData, _, _ := newFakeGormData(t, "", &aggGormTestState{queryErr: sentinel})
		_, err = NewGormBuilder[gormOrder, map[string]any](errData).Count("total").Query(t.Context())
		qbtest.AssertErrorIs(t, err, sentinel)
	})

	t.Run("value_conversion_safety", func(t *testing.T) {
		t.Parallel()

		t.Run("rejects_int_to_string", func(t *testing.T) {
			t.Parallel()
			data, _, _ := newFakeGormData(t, "", &aggGormTestState{
				columns: []string{"total"},
				rows:    [][]driver.Value{{int64(65)}},
			})
			_, err := NewGormBuilder[gormOrder, map[string]string](data).Count("total").Query(t.Context())
			if err == nil || !strings.Contains(err.Error(), "cannot assign column") {
				t.Fatalf("expected error rejecting int64->string, got %v", err)
			}
		})

		t.Run("rejects_slice_to_fixed_array", func(t *testing.T) {
			t.Parallel()
			data, _, _ := newFakeGormData(t, "", &aggGormTestState{
				columns: []string{"region"},
				rows:    [][]driver.Value{{[]byte("ab")}},
			})
			_, err := NewGormBuilder[gormOrder, map[string][4]byte](data).
				GroupBy("region", "region").Count("total").SetNeedTotal(false).Query(t.Context())
			if err == nil || !strings.Contains(err.Error(), "cannot assign column") {
				t.Fatalf("expected error rejecting []byte->[4]byte, got %v", err)
			}
		})

		t.Run("rejects_non_convertible_and_slice_to_array_ptr", func(t *testing.T) {
			t.Parallel()
			if canConvertMapColumnValue(reflect.TypeFor[string](), reflect.TypeFor[int64]()) {
				t.Fatal("expected string->int64 to be non-convertible")
			}
			if canConvertMapColumnValue(reflect.TypeFor[[]byte](), reflect.TypeFor[*[4]byte]()) {
				t.Fatal("expected []byte->*[4]byte to be rejected")
			}
		})

		t.Run("allows_safe_numeric_and_bytes_to_string", func(t *testing.T) {
			t.Parallel()
			numData, _, _ := newFakeGormData(t, "", &aggGormTestState{
				columns: []string{"total"},
				rows:    [][]driver.Value{{int64(3)}},
			})
			numRes, err := NewGormBuilder[gormOrder, map[string]float64](numData).Count("total").Query(t.Context())
			qbtest.AssertNoError(t, err)
			if got := (*numRes.Rows[0])["total"]; got != 3.0 {
				t.Fatalf("expected 3.0, got %v", got)
			}

			bytesData, _, _ := newFakeGormData(t, "", &aggGormTestState{
				columns: []string{"region"},
				rows:    [][]driver.Value{{[]byte("east")}},
			})
			bytesRes, err := NewGormBuilder[gormOrder, map[string]string](bytesData).
				GroupBy("region", "region").Count("total").SetNeedTotal(false).Query(t.Context())
			qbtest.AssertNoError(t, err)
			if got := (*bytesRes.Rows[0])["region"]; got != "east" {
				t.Fatalf("expected east, got %q", got)
			}
		})
	})
}
