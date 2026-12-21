package builder

import (
	"context"
	"testing"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"github.com/olivere/elastic/v7"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"gorm.io/gorm"
)

func TestNewGormScope(t *testing.T) {
	t.Parallel()

	initialFilter := func(db *gorm.DB) *gorm.DB { return db.Where("existing = ?", 1) }
	initialSort := func(db *gorm.DB) *gorm.DB { return db.Order("existing ASC") }
	newFilter := func(db *gorm.DB) *gorm.DB { return db.Where("age > ?", 18) }
	newSort := func(db *gorm.DB) *gorm.DB { return db.Order("id DESC") }

	tests := []struct {
		name           string
		seedExisting   bool
		filter         GormScope
		sort           GormScope
		wantFilterSet  bool
		wantSortSet    bool
		wantFilterOrig bool
		wantSortOrig   bool
	}{
		{name: "both_set", filter: newFilter, sort: newSort, wantFilterSet: true, wantSortSet: true},
		{name: "filter_nil_only_sets_sort", filter: nil, sort: newSort, wantFilterSet: false, wantSortSet: true},
		{name: "sort_nil_only_sets_filter", filter: newFilter, sort: nil, wantFilterSet: true, wantSortSet: false},
		{name: "both_nil_preserves_existing", seedExisting: true, filter: nil, sort: nil, wantFilterSet: true, wantSortSet: true, wantFilterOrig: true, wantSortOrig: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gb := NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
			if tt.seedExisting {
				gb.SetFilter(initialFilter).SetSort(initialSort)
			}

			NewGormScope[qbtest.TestEntity](tt.filter, tt.sort)(gb)

			if (gb.filter != nil) != tt.wantFilterSet {
				t.Fatalf("filter set=%v, want %v", gb.filter != nil, tt.wantFilterSet)
			}
			if (gb.sort != nil) != tt.wantSortSet {
				t.Fatalf("sort set=%v, want %v", gb.sort != nil, tt.wantSortSet)
			}
			if tt.wantFilterOrig && gb.filter == nil {
				t.Fatal("expected existing filter to be preserved")
			}
			if tt.wantSortOrig && gb.sort == nil {
				t.Fatal("expected existing sort to be preserved")
			}
		})
	}

	t.Run("mismatched_builder_is_noop", func(t *testing.T) {
		t.Parallel()
		mb := NewMongoBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{})))
		NewGormScope[qbtest.TestEntity](newFilter, newSort)(mb)
		if mb.filter != nil || mb.sort != nil {
			t.Fatalf("expected non-GormBuilder to remain untouched, got filter=%v sort=%v", mb.filter, mb.sort)
		}
	})
}

func TestNewMongoScope(t *testing.T) {
	t.Parallel()

	initialFilter := bson.D{{Key: "existing", Value: 1}}
	initialSort := bson.D{{Key: "existing", Value: 1}}
	newFilter := bson.D{{Key: "age", Value: bson.D{{Key: "$gt", Value: 18}}}}
	newSort := bson.D{{Key: "id", Value: -1}}

	tests := []struct {
		name         string
		seedExisting bool
		filter       bson.D
		sort         bson.D
		wantFilter   string
		wantSort     string
	}{
		{name: "both_set", filter: newFilter, sort: newSort, wantFilter: "age", wantSort: "id"},
		{name: "filter_nil_only_sets_sort", filter: nil, sort: newSort, wantFilter: "", wantSort: "id"},
		{name: "sort_nil_only_sets_filter", filter: newFilter, sort: nil, wantFilter: "age", wantSort: ""},
		{name: "both_nil_preserves_existing", seedExisting: true, filter: nil, sort: nil, wantFilter: "existing", wantSort: "existing"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			mb := NewMongoBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewMongoAdapter(&mongo.Collection{})))
			if tt.seedExisting {
				mb.SetFilter(initialFilter).SetSort(initialSort)
			}

			NewMongoScope[qbtest.TestEntity](tt.filter, tt.sort)(mb)

			if tt.wantFilter == "" {
				if mb.filter != nil {
					t.Fatalf("expected nil filter, got %v", mb.filter)
				}
			} else if len(mb.filter) == 0 || mb.filter[0].Key != tt.wantFilter {
				t.Fatalf("expected filter key %q, got %v", tt.wantFilter, mb.filter)
			}

			if tt.wantSort == "" {
				if mb.sort != nil {
					t.Fatalf("expected nil sort, got %v", mb.sort)
				}
			} else if len(mb.sort) == 0 || mb.sort[0].Key != tt.wantSort {
				t.Fatalf("expected sort key %q, got %v", tt.wantSort, mb.sort)
			}
		})
	}

	t.Run("mismatched_builder_is_noop", func(t *testing.T) {
		t.Parallel()
		gb := NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
		NewMongoScope[qbtest.TestEntity](newFilter, newSort)(gb)
		if gb.filter != nil || gb.sort != nil {
			t.Fatal("expected non-MongoBuilder to remain untouched")
		}
	})
}

func TestNewElasticSearchScope(t *testing.T) {
	t.Parallel()

	initialFilter := elastic.NewTermQuery("existing", 1)
	initialSort := elastic.NewFieldSort("existing").Asc()
	newFilter := elastic.NewRangeQuery("age").Gt(18)
	sortID := elastic.NewFieldSort("id").Desc()
	sortAge := elastic.NewFieldSort("age").Asc()

	tests := []struct {
		name          string
		seedExisting  bool
		filter        elastic.Query
		sorts         []elastic.Sorter
		wantFilterSet bool
		wantSortLen   int
	}{
		{name: "both_set", filter: newFilter, sorts: []elastic.Sorter{sortID}, wantFilterSet: true, wantSortLen: 1},
		{name: "multiple_sorts", filter: newFilter, sorts: []elastic.Sorter{sortAge, sortID}, wantFilterSet: true, wantSortLen: 2},
		{name: "filter_nil_only_sets_sort", filter: nil, sorts: []elastic.Sorter{sortID}, wantFilterSet: false, wantSortLen: 1},
		{name: "sort_empty_only_sets_filter", filter: newFilter, sorts: nil, wantFilterSet: true, wantSortLen: 0},
		{name: "both_nil_preserves_existing", seedExisting: true, filter: nil, sorts: nil, wantFilterSet: true, wantSortLen: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			eb := NewElasticSearchBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewElasticSearchAdapter(&elastic.Client{})), "idx")
			if tt.seedExisting {
				eb.SetFilter(initialFilter).SetSort(initialSort)
			}

			NewElasticSearchScope[qbtest.TestEntity](tt.filter, tt.sorts...)(eb)

			if (eb.filter != nil) != tt.wantFilterSet {
				t.Fatalf("filter set=%v, want %v", eb.filter != nil, tt.wantFilterSet)
			}
			if len(eb.sort) != tt.wantSortLen {
				t.Fatalf("expected %d sorts, got %d", tt.wantSortLen, len(eb.sort))
			}
		})
	}

	t.Run("mismatched_builder_is_noop", func(t *testing.T) {
		t.Parallel()
		gb := NewGormBuilder[qbtest.TestEntity](NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{})))
		NewElasticSearchScope[qbtest.TestEntity](newFilter, sortID)(gb)
		if gb.filter != nil || gb.sort != nil {
			t.Fatal("expected non-ElasticSearchBuilder to remain untouched")
		}
	})
}

func TestList_SetScope(t *testing.T) {
	t.Parallel()

	t.Run("executes_before_hooks_and_middleware", func(t *testing.T) {
		t.Parallel()
		data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))
		list := NewListWithData[qbtest.TestEntity](Gorm, data)

		var order []string
		list.SetScope(func(q Querier[qbtest.TestEntity]) {
			order = append(order, "scope")
			gb, ok := q.(*GormBuilder[qbtest.TestEntity])
			if !ok {
				t.Fatalf("expected *GormBuilder[qbtest.TestEntity], got %T", q)
			}
			gb.SetFilter(func(db *gorm.DB) *gorm.DB { return db.Where("age > ?", 18) })
		})
		list.SetBeforeQueryHook(func(ctx context.Context) context.Context {
			order = append(order, "before_hook")
			return ctx
		})
		list.Use(func(
			ctx context.Context,
			q Querier[qbtest.TestEntity],
			next func(context.Context) (core.Result[qbtest.TestEntity], error),
		) (core.Result[qbtest.TestEntity], error) {
			order = append(order, "middleware")
			gb, ok := q.(*GormBuilder[qbtest.TestEntity])
			if !ok {
				t.Fatalf("expected *GormBuilder[qbtest.TestEntity], got %T", q)
			}
			if gb.filter == nil {
				t.Fatal("expected scope to configure filter before middleware runs")
			}
			return &core.ListResult[qbtest.TestEntity]{}, nil
		})

		_, err := list.Query(t.Context())
		qbtest.AssertNoError(t, err)
		qbtest.AssertStringSliceEqual(t, order, []string{"scope", "before_hook", "middleware"})
	})

	t.Run("set_scope_nil_clears_previous_scope", func(t *testing.T) {
		t.Parallel()
		data := NewDBProxyWithAdapters(NewGormAdapter(&gorm.DB{}))
		list := NewListWithData[qbtest.TestEntity](Gorm, data)

		list.SetScope(NewGormScope[qbtest.TestEntity](
			func(db *gorm.DB) *gorm.DB { return db.Where("age > ?", 18) },
			nil,
		))
		list.SetScope(nil)

		var observedFilterSet bool
		list.Use(func(
			ctx context.Context,
			q Querier[qbtest.TestEntity],
			next func(context.Context) (core.Result[qbtest.TestEntity], error),
		) (core.Result[qbtest.TestEntity], error) {
			gb, ok := q.(*GormBuilder[qbtest.TestEntity])
			if !ok {
				t.Fatalf("expected *GormBuilder[qbtest.TestEntity], got %T", q)
			}
			observedFilterSet = gb.filter != nil
			return &core.ListResult[qbtest.TestEntity]{}, nil
		})

		_, err := list.Query(t.Context())
		qbtest.AssertNoError(t, err)
		if observedFilterSet {
			t.Fatal("expected SetScope(nil) to clear previously configured scope")
		}
	})
}
