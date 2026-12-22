//go:build integration

// GORM 聚合集成测试（MySQL + PostgreSQL，含通用套件 + GORM 后端特有能力）。
// 未设置 GORM_MYSQL_DSN / GORM_PG_DSN 时对应方言跳过；已设置但建连/Ping 失败时直接 Fail。
// 运行:
//
//	cd agg/gormintegration && GORM_MYSQL_DSN='...' GORM_PG_DSN='...' go test -tags integration -race -v ./...
package gormintegration_test

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"
	_ "time/tzdata"

	"github.com/fantasticbin/QueryBuilder/v2/agg"
	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	aggtest "github.com/fantasticbin/QueryBuilder/v2/test/agg"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

const gormIOTimeout = 10 * time.Second

type gaDoc struct {
	ID         int       `gorm:"column:id;primaryKey;autoIncrement:false"`
	Region     *string   `gorm:"column:region;size:16"`
	Channel    string    `gorm:"column:channel;size:16"`
	Status     string    `gorm:"column:status;size:16"`
	CustomerID string    `gorm:"column:customer_id;size:16"`
	Amount     *float64  `gorm:"column:amount"`
	Quantity   int       `gorm:"column:quantity"`
	CreatedAt  time.Time `gorm:"column:created_at"`
	Bio        string    `gorm:"column:bio;size:64"`
	SKU        string    `gorm:"column:sku;size:16"`
}

type gaCustomer struct {
	CustomerID string `gorm:"column:customer_id;primaryKey;size:16"`
	Tier       string `gorm:"column:tier;size:16"`
}

type gaNull struct {
	ID int      `gorm:"column:id;primaryKey;autoIncrement:false"`
	G  string   `gorm:"column:g;size:8"`
	V  *float64 `gorm:"column:v"`
}

type gaMissing struct{ ID int }

func (gaMissing) TableName() string { return "qb_agg_does_not_exist" }

type gormAggEnv struct {
	dialect        string
	dsn            string
	db             *gorm.DB
	data           *core.DBProxy
	docs           []aggtest.AggDoc
	ordersTable    string
	customersTable string
	nullsTable     string
}

func (e *gormAggEnv) withTable(table string, extra ...func(*gorm.DB) *gorm.DB) agg.GormFilter {
	return func(db *gorm.DB) *gorm.DB {
		tx := db.Table(table)
		for _, fn := range extra {
			tx = fn(tx)
		}
		return tx
	}
}

func (e *gormAggEnv) ordersFilter(extra ...func(*gorm.DB) *gorm.DB) agg.GormFilter {
	return e.withTable(e.ordersTable, extra...)
}

func gaTier(customerID string) string {
	if customerID <= "c03" {
		return "gold"
	}
	return "basic"
}

func openGormAggDB(t *testing.T, dialect, dsn string) *gorm.DB {
	t.Helper()
	var dialector gorm.Dialector
	if dialect == "mysql" {
		dialector = mysql.Open(dsn)
	} else {
		dialector = postgres.Open(dsn)
	}
	db, err := gorm.Open(dialector, &gorm.Config{Logger: logger.Discard})
	if err != nil {
		t.Fatalf("%s open failed: %v", dialect, err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("%s db handle failed: %v", dialect, err)
	}
	sqlDB.SetMaxOpenConns(10)
	t.Cleanup(func() { _ = sqlDB.Close() })

	pingCtx, cancel := context.WithTimeout(context.Background(), gormIOTimeout)
	defer cancel()
	if err := sqlDB.PingContext(pingCtx); err != nil {
		t.Fatalf("%s ping failed: %v", dialect, err)
	}
	return db
}

func setupGormAgg(t *testing.T, dialect, dsn string) *gormAggEnv {
	t.Helper()
	db := openGormAggDB(t, dialect, dsn)

	ordersTable := qbtest.UniqueIntegrationName("qb_ord")
	customersTable := qbtest.UniqueIntegrationName("qb_cus")
	nullsTable := qbtest.UniqueIntegrationName("qb_nul")

	// LIFO 清理顺序：先 Drop 隔离表，再由 openGormAggDB 的 Cleanup 关闭连接
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), gormIOTimeout)
		defer cancel()
		cdb := db.WithContext(cleanupCtx)
		_ = cdb.Migrator().DropTable(ordersTable, customersTable, nullsTable)
	})

	qbtest.AssertNoError(t, db.Table(ordersTable).AutoMigrate(&gaDoc{}))
	qbtest.AssertNoError(t, db.Table(customersTable).AutoMigrate(&gaCustomer{}))
	qbtest.AssertNoError(t, db.Table(nullsTable).AutoMigrate(&gaNull{}))

	docs := aggtest.MakeAggDocs()
	rows := make([]gaDoc, 0, len(docs))
	custs := make(map[string]struct{}, 8)
	for _, d := range docs {
		ts, err := time.Parse(time.RFC3339, d.CreatedAt)
		qbtest.AssertNoError(t, err)
		rows = append(rows, gaDoc{
			ID:         d.ID,
			Region:     d.Region,
			Channel:    d.Channel,
			Status:     d.Status,
			CustomerID: d.CustomerID,
			Amount:     d.Amount,
			Quantity:   d.Quantity,
			CreatedAt:  ts.UTC(),
			Bio:        d.Bio,
			SKU:        d.SKU,
		})
		custs[d.CustomerID] = struct{}{}
	}
	qbtest.AssertNoError(t, db.Table(ordersTable).Create(&rows).Error)
	for c := range custs {
		qbtest.AssertNoError(t, db.Table(customersTable).Create(&gaCustomer{CustomerID: c, Tier: gaTier(c)}).Error)
	}
	nullRows := []gaNull{
		{1, "a", aggtest.PtrF64(1)},
		{2, "a", aggtest.PtrF64(1.0)},
		{3, "a", nil},
		{4, "a", nil},
		{5, "b", nil},
		{6, "b", nil},
	}
	qbtest.AssertNoError(t, db.Table(nullsTable).Create(&nullRows).Error)

	return &gormAggEnv{
		dialect:        dialect,
		dsn:            dsn,
		db:             db,
		data:           core.NewDBProxyWithAdapters(core.NewGormAdapter(db)),
		docs:           docs,
		ordersTable:    ordersTable,
		customersTable: customersTable,
		nullsTable:     nullsTable,
	}
}

func withSessionTimeZoneDSN(dialect, dsn, tz string) string {
	if dialect == "mysql" {
		sep := "?"
		if strings.Contains(dsn, "?") {
			sep = "&"
		}
		return dsn + sep + "time_zone=" + url.QueryEscape("'"+tz+"'")
	}
	if strings.HasPrefix(dsn, "postgres://") || strings.HasPrefix(dsn, "postgresql://") {
		if parsed, err := url.Parse(dsn); err == nil {
			q := parsed.Query()
			q.Set("TimeZone", tz)
			parsed.RawQuery = q.Encode()
			return parsed.String()
		}
	}
	parts := strings.Fields(dsn)
	replaced := false
	for i, part := range parts {
		if strings.HasPrefix(strings.ToLower(part), "timezone=") {
			parts[i] = "TimeZone=" + tz
			replaced = true
		}
	}
	if !replaced {
		parts = append(parts, "TimeZone="+tz)
	}
	return strings.Join(parts, " ")
}

type gRegionRow struct {
	Region    string   `gorm:"column:region"`
	Tier      string   `gorm:"column:tier"`
	Total     int64    `gorm:"column:total"`
	Cust      int64    `gorm:"column:cust"`
	QtyD      *float64 `gorm:"column:qty_d"`
	Paid      *float64 `gorm:"column:paid_sum"`
	PaidD     *float64 `gorm:"column:paid_sd"`
	PaidCnt   int64    `gorm:"column:paid_cnt"`
	PaidCustD int64    `gorm:"column:paid_cd"`
	AvgIf     *float64 `gorm:"column:avg_if"`
	None      *float64 `gorm:"column:none_sum"`
	NoneD     *float64 `gorm:"column:none_sd"`
	NoneAvg   *float64 `gorm:"column:none_avg"`
	NoneCnt   int64    `gorm:"column:none_cnt"`
}

type gDayRow struct {
	Day   string `gorm:"column:day"`
	Total int64  `gorm:"column:total"`
}

type gDayTimeRow struct {
	Day   time.Time `gorm:"column:day"`
	Total int64     `gorm:"column:total"`
}

func gNormDay(v any) string {
	switch x := v.(type) {
	case time.Time:
		return x.Format("2006-01-02 15:04:05")
	case []byte:
		return gNormDay(string(x))
	case string:
		if tt, err := time.Parse(time.RFC3339Nano, x); err == nil {
			return tt.Format("2006-01-02 15:04:05")
		}
		if len(x) == 10 {
			return x + " 00:00:00"
		}
		return x
	}
	return fmt.Sprintf("%T:%v", v, v)
}

func gBucket(ts time.Time, loc *time.Location, iv agg.TimeInterval) string {
	w := ts.In(loc)
	y, m, d := w.Date()
	var b time.Time
	switch iv {
	case agg.TimeIntervalMinute:
		b = time.Date(y, m, d, w.Hour(), w.Minute(), 0, 0, time.UTC)
	case agg.TimeIntervalHour:
		b = time.Date(y, m, d, w.Hour(), 0, 0, 0, time.UTC)
	case agg.TimeIntervalDay:
		b = time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	case agg.TimeIntervalWeek:
		b = time.Date(y, m, d, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -((int(w.Weekday()) + 6) % 7))
	case agg.TimeIntervalMonth:
		b = time.Date(y, m, 1, 0, 0, 0, 0, time.UTC)
	case agg.TimeIntervalQuarter:
		b = time.Date(y, time.Month((int(m)-1)/3*3+1), 1, 0, 0, 0, 0, time.UTC)
	case agg.TimeIntervalYear:
		b = time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	return b.Format("2006-01-02 15:04:05")
}

func TestGormAggIntegration(t *testing.T) {
	my, pg := os.Getenv("GORM_MYSQL_DSN"), os.Getenv("GORM_PG_DSN")
	if my == "" && pg == "" {
		t.Skip("GORM_MYSQL_DSN / GORM_PG_DSN not set, skipping gorm agg integration tests")
	}

	for _, dc := range []struct{ dialect, dsn string }{{"mysql", my}, {"postgres", pg}} {
		t.Run(dc.dialect, func(t *testing.T) {
			if dc.dsn == "" {
				t.Skipf("%s DSN not set", dc.dialect)
			}
			env := setupGormAgg(t, dc.dialect, dc.dsn)
			runGormDialectSuite(t, env)
		})
	}
}

func runGormDialectSuite(t *testing.T, env *gormAggEnv) {
	all := env.docs
	byRegion := aggtest.GroupDocs(all, "region")
	nb := func(extra ...func(*gorm.DB) *gorm.DB) agg.Builder[gRegionRow] {
		return agg.NewGormBuilder[gaDoc, gRegionRow](env.data).SetFilter(env.ordersFilter(extra...))
	}

	t.Run("Generic", func(t *testing.T) {
		qtyAvgTol := 1e-9
		if env.dialect == "mysql" {
			qtyAvgTol = 1e-4 // MySQL AVG(INT) 返回 DECIMAL，小数位受 div_precision_increment=4 限制
		}
		aggtest.RunGenericSuite(t, aggtest.SuiteConfig{
			Docs: all,
			NewRowBuilder: func() agg.Builder[aggtest.GenericRow] {
				return agg.NewGormBuilder[gaDoc, aggtest.GenericRow](env.data).SetFilter(env.ordersFilter())
			},
			NewNoMatchRowBuilder: func() agg.Builder[aggtest.GenericRow] {
				return agg.NewGormBuilder[gaDoc, aggtest.GenericRow](env.data).
					SetFilter(env.ordersFilter(func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "nope") }))
			},
			NewAllNullRowBuilder: func() agg.Builder[aggtest.GenericRow] {
				return agg.NewGormBuilder[gaDoc, aggtest.GenericRow](env.data).
					SetFilter(env.ordersFilter(func(db *gorm.DB) *gorm.DB { return db.Where("id IN ?", []int{9, 18, 27, 36}) }))
			},
			NewScalarBuilder: func() agg.Builder[aggtest.GenericScalar] {
				return agg.NewGormBuilder[gaDoc, aggtest.GenericScalar](env.data).SetFilter(env.ordersFilter())
			},
			NewNoMatchScalar: func() agg.Builder[aggtest.GenericScalar] {
				return agg.NewGormBuilder[gaDoc, aggtest.GenericScalar](env.data).
					SetFilter(env.ordersFilter(func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "nope") }))
			},
			NewMapBuilder: func() agg.Builder[map[string]any] {
				return agg.NewGormBuilder[gaDoc, map[string]any](env.data).SetFilter(env.ordersFilter())
			},
			NewIntRowBuilder: func() agg.Builder[aggtest.IntDecodeRow] {
				return agg.NewGormBuilder[gaDoc, aggtest.IntDecodeRow](env.data).SetFilter(env.ordersFilter())
			},
			CloneRowBuilder: func(b agg.Builder[aggtest.GenericRow]) agg.Builder[aggtest.GenericRow] {
				return b.(*agg.GormBuilder[gaDoc, aggtest.GenericRow]).Clone()
			},
			GtDateValue:          time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC),
			QtyAvgTol:            qtyAvgTol,
			ExpectNonexistentErr: true,
			CheckMapRow: func(t *testing.T, rows []*map[string]any, docs []aggtest.AggDoc) {
				t.Helper()
				if _, ok := (*rows[0])["day"].(time.Time); !ok {
					t.Fatalf("expected time.Time date bucket in map row, got %T", (*rows[0])["day"])
				}
				var sumTotal int64
				for _, r := range rows {
					n, err := strconv.ParseInt(fmt.Sprint((*r)["total"]), 10, 64)
					qbtest.AssertNoError(t, err)
					sumTotal += n
				}
				if want := int64(len(aggtest.DocsWithRegion(docs))); sumTotal != want {
					t.Fatalf("map rows total=%d want=%d", sumTotal, want)
				}
			},
		})
	})

	t.Run("GormSpecific/SetFilter_where_scopes", func(t *testing.T) {
		t.Parallel()
		paidScope := func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "paid") }
		res, err := nb(func(db *gorm.DB) *gorm.DB {
			return db.Scopes(paidScope).Where("quantity >= ?", 3)
		}).GroupBy("region", "region").Count("total").SetNeedTotal(true).Query(t.Context())
		qbtest.AssertNoError(t, err)

		exp := map[string]int64{}
		for _, d := range all {
			if d.Status == "paid" && d.Quantity >= 3 && d.Region != nil {
				exp[*d.Region]++
			}
		}
		if len(res.Rows) != len(exp) || res.Total != int64(len(exp)) {
			t.Fatalf("rows=%d total=%d want=%d", len(res.Rows), res.Total, len(exp))
		}
		for _, r := range res.Rows {
			if r.Total != exp[r.Region] {
				t.Fatalf("%s total=%d want=%d", r.Region, r.Total, exp[r.Region])
			}
		}
	})

	t.Run("GormSpecific/SetFilter_join_group_by_joined_column", func(t *testing.T) {
		t.Parallel()
		ot, ct := env.ordersTable, env.customersTable
		res, err := nb(func(db *gorm.DB) *gorm.DB {
			return db.Joins(fmt.Sprintf("JOIN %s c ON c.customer_id = %s.customer_id", ct, ot)).
				Where(ot+".status = ?", "paid")
		}).GroupBy("c.tier", "tier").
			Count("total").
			SumIf(ot+".amount", "paid_sum", "c.tier = ?", "gold").
			CountDistinct(ot+".customer_id", "cust").
			SetNeedTotal(true).Query(t.Context())
		qbtest.AssertNoError(t, err)

		type tierExp struct {
			n int64
			s float64
		}
		exp := map[string]*tierExp{}
		cs := map[string]map[string]struct{}{}
		for _, d := range all {
			if d.Status != "paid" {
				continue
			}
			tr := gaTier(d.CustomerID)
			if exp[tr] == nil {
				exp[tr], cs[tr] = &tierExp{}, map[string]struct{}{}
			}
			exp[tr].n++
			cs[tr][d.CustomerID] = struct{}{}
			if tr == "gold" && d.Amount != nil {
				exp[tr].s += *d.Amount
			}
		}
		if len(res.Rows) != len(exp) || res.Total != int64(len(exp)) {
			t.Fatalf("rows=%+v want=%d", res.Rows, len(exp))
		}
		for _, r := range res.Rows {
			x := exp[r.Tier]
			if x == nil || r.Total != x.n || r.Cust != int64(len(cs[r.Tier])) {
				t.Fatalf("tier %s got %+v", r.Tier, r)
			}
			aggtest.PtrAlmostEqual(t, r.Paid, x.s, 1e-6, r.Tier+".sumIf")
		}
	})

	t.Run("GormSpecific/Distinct_and_conditional_CASE_WHEN_semantics", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		res, err := nb().GroupBy("region", "region").
			CountDistinct("customer_id", "cust").
			SumDistinct("quantity", "qty_d").
			CountDistinctIf("customer_id", "paid_cd", "status = ?", "paid").
			SumIf("amount", "paid_sum", "status = ?", "paid").
			SumDistinctIf("amount", "paid_sd", "status = ?", "paid").
			CountIf("paid_cnt", "status = ?", "paid").
			AvgIf("amount", "avg_if", "quantity >= ?", 3).
			SumIf("amount", "none_sum", "status = ?", "nope").
			SumDistinctIf("amount", "none_sd", "status = ?", "nope").
			AvgIf("amount", "none_avg", "status = ?", "nope").
			CountIf("none_cnt", "status = ?", "nope").Query(ctx)
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 3 {
			t.Fatalf("rows=%d want 3", len(res.Rows))
		}
		for _, r := range res.Rows {
			docs := byRegion[r.Region]
			paid := aggtest.FilterDocs(docs, func(d aggtest.AggDoc) bool { return d.Status == "paid" })
			q3 := aggtest.FilterDocs(docs, func(d aggtest.AggDoc) bool { return d.Quantity >= 3 })
			qs := map[int]struct{}{}
			for _, d := range docs {
				qs[d.Quantity] = struct{}{}
			}
			var qd float64
			for v := range qs {
				qd += float64(v)
			}
			if r.Cust != int64(aggtest.UniqueCustomers(docs)) || r.PaidCustD != int64(aggtest.UniqueCustomers(paid)) || r.PaidCnt != int64(len(paid)) {
				t.Fatalf("%s distinct/count mismatch: %+v", r.Region, r)
			}
			aggtest.PtrAlmostEqual(t, r.QtyD, qd, 0, r.Region+".qty_d")
			aggtest.PtrAlmostEqual(t, r.Paid, aggtest.SumFloat64(aggtest.Amounts(paid)), 1e-6, r.Region+".paid_sum")
			aggtest.PtrAlmostEqual(t, r.PaidD, aggtest.UniqueAmounts(paid), 1e-6, r.Region+".paid_sd")
			aggtest.PtrAlmostEqual(t, r.AvgIf, aggtest.SumFloat64(aggtest.Amounts(q3))/float64(len(aggtest.Amounts(q3))), 1e-6, r.Region+".avg_if")
			if r.None == nil || *r.None != 0 || r.NoneD != nil || r.NoneAvg != nil || r.NoneCnt != 0 {
				t.Fatalf("%s none-match semantics violated: %+v", r.Region, r)
			}
		}

		// 标量日期边界
		type dateBounds struct {
			DMin *time.Time `gorm:"column:date_min"`
			DMax *time.Time `gorm:"column:date_max"`
		}
		dres, err := agg.NewGormBuilder[gaDoc, dateBounds](env.data).SetFilter(env.ordersFilter()).
			Min("created_at", "date_min").Max("created_at", "date_max").Query(ctx)
		qbtest.AssertNoError(t, err)
		base := aggtest.SeedBaseTime()
		if dres.Rows[0].DMin == nil || !dres.Rows[0].DMin.Equal(base) || dres.Rows[0].DMax == nil || !dres.Rows[0].DMax.Equal(base.AddDate(0, 0, 9)) {
			t.Fatalf("scalar date bounds = %v / %v", dres.Rows[0].DMin, dres.Rows[0].DMax)
		}
	})

	t.Run("GormSpecific/DateGroup", func(t *testing.T) {
		t.Parallel()
		dateCases := []struct {
			name string
			iv   agg.TimeInterval
			tz   string
		}{
			{"day_UTC", agg.TimeIntervalDay, ""},
			{"day_Kiritimati", agg.TimeIntervalDay, "Pacific/Kiritimati"},
			{"day_LA", agg.TimeIntervalDay, "America/Los_Angeles"},
			{"hour_Kolkata", agg.TimeIntervalHour, "Asia/Kolkata"},
			{"week_UTC", agg.TimeIntervalWeek, ""},
			{"week_Shanghai", agg.TimeIntervalWeek, "Asia/Shanghai"},
			{"month_UTC", agg.TimeIntervalMonth, ""},
			{"quarter_UTC", agg.TimeIntervalQuarter, ""},
			{"quarter_LA", agg.TimeIntervalQuarter, "America/Los_Angeles"},
			{"year_Tokyo", agg.TimeIntervalYear, "Asia/Tokyo"},
		}
		for _, dc := range dateCases {
			t.Run(dc.name, func(t *testing.T) {
				t.Parallel()
				b := agg.NewGormBuilder[gaDoc, gDayRow](env.data).SetFilter(env.ordersFilter())
				var bb agg.Builder[gDayRow]
				if dc.tz == "" {
					bb = b.GroupByDate("created_at", "day", dc.iv)
				} else {
					bb = b.GroupByDateWithTimeZone("created_at", "day", dc.iv, dc.tz)
				}
				res, err := bb.Count("total").SetNeedTotal(true).Query(t.Context())
				qbtest.AssertNoError(t, err)

				loc := time.UTC
				if dc.tz != "" {
					loc, err = time.LoadLocation(dc.tz)
					qbtest.AssertNoError(t, err)
				}
				exp := map[string]int64{}
				for _, d := range all {
					ts, err := time.Parse(time.RFC3339, d.CreatedAt)
					qbtest.AssertNoError(t, err)
					exp[gBucket(ts, loc, dc.iv)]++
				}
				got := map[string]int64{}
				for _, r := range res.Rows {
					got[gNormDay(r.Day)] += r.Total
				}
				formatMap := func(m map[string]int64) string {
					out := make([]string, 0, len(m))
					for k, v := range m {
						out = append(out, fmt.Sprintf("%s=%d", k, v))
					}
					sort.Strings(out)
					return strings.Join(out, ",")
				}
				if formatMap(got) != formatMap(exp) || res.Total != int64(len(exp)) {
					t.Fatalf("%s buckets\n got=%s (total=%d)\nwant=%s (total=%d)", env.dialect, formatMap(got), res.Total, formatMap(exp), len(exp))
				}
				for i := 1; i < len(res.Rows); i++ {
					if gNormDay(res.Rows[i-1].Day) > gNormDay(res.Rows[i].Day) {
						t.Fatal("date buckets not ascending")
					}
				}
			})
		}

		t.Run("decode_into_time_Time_all_intervals", func(t *testing.T) {
			t.Parallel()
			loc, err := time.LoadLocation("Asia/Shanghai")
			qbtest.AssertNoError(t, err)
			for _, iv := range []agg.TimeInterval{
				agg.TimeIntervalMinute, agg.TimeIntervalHour, agg.TimeIntervalDay,
				agg.TimeIntervalWeek, agg.TimeIntervalMonth, agg.TimeIntervalQuarter, agg.TimeIntervalYear,
			} {
				res, err := agg.NewGormBuilder[gaDoc, gDayTimeRow](env.data).SetFilter(env.ordersFilter()).
					GroupByDateWithTimeZone("created_at", "day", iv, "Asia/Shanghai").Count("total").SetLimit(1000).Query(t.Context())
				qbtest.AssertNoError(t, err)
				want := map[string]int64{}
				for _, d := range all {
					ts, err := time.Parse(time.RFC3339, d.CreatedAt)
					qbtest.AssertNoError(t, err)
					want[gBucket(ts, loc, iv)]++
				}
				got := map[string]int64{}
				for _, r := range res.Rows {
					got[r.Day.Format("2006-01-02 15:04:05")] = r.Total
				}
				if fmt.Sprint(got) != fmt.Sprint(want) {
					t.Errorf("%s interval %s buckets\n got=%v\nwant=%v", env.dialect, iv, got, want)
				}
			}
		})

		t.Run("iso_week_year_boundary", func(t *testing.T) {
			t.Parallel()
			type gaWeek struct {
				ID        int       `gorm:"column:id;primaryKey;autoIncrement:false"`
				CreatedAt time.Time `gorm:"column:created_at"`
			}
			weeksTable := qbtest.UniqueIntegrationName("qb_wk")
			t.Cleanup(func() {
				cleanupCtx, cancel := context.WithTimeout(context.Background(), gormIOTimeout)
				defer cancel()
				_ = env.db.WithContext(cleanupCtx).Migrator().DropTable(weeksTable)
			})
			qbtest.AssertNoError(t, env.db.Table(weeksTable).AutoMigrate(&gaWeek{}))

			cases := map[string]string{
				"2025-12-28 12:00:00": "2025-12-22 00:00:00",
				"2025-12-29 00:00:00": "2025-12-29 00:00:00",
				"2026-01-01 08:00:00": "2025-12-29 00:00:00",
				"2026-01-04 23:59:59": "2025-12-29 00:00:00",
				"2026-01-05 00:00:00": "2026-01-05 00:00:00",
				"2020-12-31 10:00:00": "2020-12-28 00:00:00",
				"2021-01-03 10:00:00": "2020-12-28 00:00:00",
			}
			want := map[string]int64{}
			id := 0
			for in, bucket := range cases {
				id++
				ts, err := time.Parse("2006-01-02 15:04:05", in)
				qbtest.AssertNoError(t, err)
				qbtest.AssertNoError(t, env.db.Table(weeksTable).Create(&gaWeek{ID: id, CreatedAt: ts}).Error)
				want[bucket]++
			}
			res, err := agg.NewGormBuilder[gaDoc, gDayTimeRow](env.data).
				SetFilter(env.withTable(weeksTable)).
				GroupByDate("created_at", "day", agg.TimeIntervalWeek).Count("total").Query(t.Context())
			qbtest.AssertNoError(t, err)
			got := map[string]int64{}
			for _, r := range res.Rows {
				got[r.Day.Format("2006-01-02 15:04:05")] = r.Total
			}
			if fmt.Sprint(got) != fmt.Sprint(want) {
				t.Fatalf("%s ISO week buckets\n got=%v\nwant=%v", env.dialect, got, want)
			}
		})

		t.Run("session_time_zone_independence", func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			dsnNY := withSessionTimeZoneDSN(env.dialect, env.dsn, "America/New_York")
			dbNY := openGormAggDB(t, env.dialect, dsnNY)
			proxyNY := core.NewDBProxyWithAdapters(core.NewGormAdapter(dbNY))

			run := func(p *core.DBProxy) []string {
				res, err := agg.NewGormBuilder[gaDoc, gDayRow](p).SetFilter(env.ordersFilter()).
					GroupByDateWithTimeZone("created_at", "day", agg.TimeIntervalHour, "Asia/Shanghai").
					Count("total").Query(ctx)
				qbtest.AssertNoError(t, err)
				if len(res.Rows) == 0 {
					t.Fatal("expected non-empty hour buckets")
				}
				out := make([]string, len(res.Rows))
				for i, r := range res.Rows {
					out[i] = gNormDay(r.Day)
				}
				return out
			}
			qbtest.AssertStringSliceEqual(t, run(proxyNY), run(env.data))
		})
	})

	t.Run("GormSpecific/Null_vs_empty_sums_and_scalar_map", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		type nr struct {
			G      string   `gorm:"column:g"`
			N      int64    `gorm:"column:n"`
			S      *float64 `gorm:"column:s"`
			A      *float64 `gorm:"column:a"`
			Mx     *float64 `gorm:"column:mx"`
			SD     *float64 `gorm:"column:sd"`
			CD     int64    `gorm:"column:cd"`
			Nulls  int64    `gorm:"column:nulls"`
			Exists int64    `gorm:"column:exists"`
			SI     *float64 `gorm:"column:si"`
		}
		nullBuilder := func(extra ...func(*gorm.DB) *gorm.DB) agg.Builder[nr] {
			return agg.NewGormBuilder[gaNull, nr](env.data).SetFilter(env.withTable(env.nullsTable, extra...))
		}
		res, err := nullBuilder().GroupBy("g", "g").Count("n").Sum("v", "s").Avg("v", "a").Max("v", "mx").
			SumDistinct("v", "sd").CountDistinct("v", "cd").
			CountIf("nulls", "v IS NULL", nil).CountIf("exists", "v EXISTS", nil).
			SumIf("v", "si", "g = ?", "zzz").Query(ctx)
		qbtest.AssertNoError(t, err)
		if len(res.Rows) != 2 {
			t.Fatalf("rows=%d want 2", len(res.Rows))
		}
		a, b := res.Rows[0], res.Rows[1]
		if a.N != 4 || a.CD != 1 || a.Nulls != 2 || a.Exists != 2 || *a.S != 2 || *a.A != 1 || *a.SD != 1 || *a.SI != 0 {
			t.Fatalf("group a wrong: %+v", *a)
		}
		if b.N != 2 || b.S != nil || b.A != nil || b.Mx != nil || b.SD != nil || b.CD != 0 || b.Nulls != 2 || b.Exists != 0 || *b.SI != 0 {
			t.Fatalf("group b (all NULL) wrong: %+v", *b)
		}

		// 标量无匹配行：SUM nil、SumIf nil
		res2, err := nullBuilder(func(db *gorm.DB) *gorm.DB { return db.Where("g = ?", "none") }).
			Count("n").Sum("v", "s").SumDistinct("v", "sd").SumIf("v", "si", "g = ?", "a").Query(ctx)
		qbtest.AssertNoError(t, err)
		if r := res2.Rows[0]; r.N != 0 || r.S != nil || r.SD != nil || r.SI != nil || res2.Total != 1 {
			t.Fatalf("no-match scalar wrong: %+v", *r)
		}

		// 标量无匹配 map 补行：非 nil 可写 map
		mres, err := agg.NewGormBuilder[gaDoc, map[string]any](env.data).
			SetFilter(env.ordersFilter(func(db *gorm.DB) *gorm.DB { return db.Where("status = ?", "nope") })).
			Count("total").Sum("amount", "s").Query(ctx)
		qbtest.AssertNoError(t, err)
		m := *mres.Rows[0]
		if m == nil || fmt.Sprint(m["total"]) != "0" || m["s"] != nil {
			t.Fatalf("unexpected no-match scalar map: %#v", m)
		}
		m["writable"] = true
	})

	t.Run("GormSpecific/Alias_reserved_words_and_TotalLimit", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		type rr struct {
			Group  string   `gorm:"column:group"`
			Order  int64    `gorm:"column:order"`
			Select *float64 `gorm:"column:select"`
			Mixed  int64    `gorm:"column:MixedCase"`
		}
		res, err := agg.NewGormBuilder[gaDoc, rr](env.data).SetFilter(env.ordersFilter()).
			GroupBy("region", "group").Count("order").Sum("amount", "select").
			CountIf("MixedCase", "status = ?", "paid").
			Having("order > ?", 10).OrderByDesc("select").SetNeedTotal(true).Query(ctx)
		qbtest.AssertNoError(t, err)
		for i, r := range res.Rows {
			e := aggtest.ComputeAgg(byRegion[r.Group])
			if r.Order != e.Total || r.Mixed != e.PaidCnt {
				t.Fatalf("reserved alias row wrong: %+v", r)
			}
			aggtest.PtrAlmostEqual(t, r.Select, e.Sum, 1e-6, "select")
			if i > 0 && *res.Rows[i-1].Select < *r.Select {
				t.Fatal("order desc by reserved alias violated")
			}
		}

		tlRes, err := nb().GroupBy("region", "region").GroupBy("channel", "channel").Count("total").
			SetLimit(2).SetTotalLimit(4).SetNeedTotal(true).Query(ctx)
		qbtest.AssertNoError(t, err)
		if len(tlRes.Rows) != 2 || tlRes.Total != 4 {
			t.Fatalf("TotalLimit=4 got rows=%d total=%d", len(tlRes.Rows), tlRes.Total)
		}
	})

	t.Run("GormSpecific/Runtime_and_context_errors", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()

		type badRow struct {
			Total time.Time `gorm:"column:total"`
		}
		if _, err := agg.NewGormBuilder[gaDoc, badRow](env.data).SetFilter(env.ordersFilter()).Count("total").Query(ctx); err == nil {
			t.Fatal("expected scan error decoding integer into time.Time")
		}

		_, err := agg.NewGormBuilder[gaMissing, gRegionRow](env.data).Count("total").Query(ctx)
		if err == nil || !strings.Contains(err.Error(), "executing gorm aggregate query") {
			t.Fatalf("expected missing table error, got %v", err)
		}

		_, err = nb(func(db *gorm.DB) *gorm.DB { return db.Where("nonsense (((") }).
			GroupBy("region", "region").Count("total").SetNeedTotal(true).Query(ctx)
		if err == nil || !(strings.Contains(err.Error(), "executing gorm aggregate query") || strings.Contains(err.Error(), "counting gorm aggregate groups")) {
			t.Fatalf("expected syntax error, got %v", err)
		}

		cctx, cancel := context.WithCancel(ctx)
		cancel()
		_, err = nb().GroupBy("region", "region").Count("total").Query(cctx)
		qbtest.AssertErrorIs(t, err, context.Canceled)

		sleep := "id = 1 AND SLEEP(2) = 0"
		if env.dialect == "postgres" {
			sleep = "id = 1 AND pg_sleep(2) IS NOT NULL"
		}
		dctx, cancel2 := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel2()
		start := time.Now()
		_, err = nb(func(db *gorm.DB) *gorm.DB { return db.Where(sleep) }).Count("total").Query(dctx)
		if err == nil || time.Since(start) > 1500*time.Millisecond {
			t.Fatalf("deadline not honored (elapsed=%v): %v", time.Since(start), err)
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Logf("%s driver returned non-wrapped deadline error: %v", env.dialect, err)
		}
	})
}
