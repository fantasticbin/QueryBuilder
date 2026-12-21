package builder

import (
	"context"
	"testing"

	"github.com/fantasticbin/QueryBuilder/v2/core"
	qbtest "github.com/fantasticbin/QueryBuilder/v2/test"
	"github.com/olivere/elastic/v7"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"gorm.io/gorm"
)

func TestNewBuilder(t *testing.T) {
	t.Parallel()

	t.Run("built_in_data_sources", func(t *testing.T) {
		t.Parallel()
		data := NewDBProxyWithAdapters(
			NewGormAdapter(&gorm.DB{}),
			NewMongoAdapter(&mongo.Collection{}),
			NewElasticSearchAdapter(&elastic.Client{}),
		)

		tests := []struct {
			name   string
			ds     core.DataSource
			verify func(t *testing.T, q Querier[qbtest.TestEntity])
		}{
			{
				name: "gorm",
				ds:   Gorm,
				verify: func(t *testing.T, q Querier[qbtest.TestEntity]) {
					if _, ok := q.(*GormBuilder[qbtest.TestEntity]); !ok {
						t.Fatalf("expected *GormBuilder, got %T", q)
					}
				},
			},
			{
				name: "mongodb",
				ds:   MongoDB,
				verify: func(t *testing.T, q Querier[qbtest.TestEntity]) {
					if _, ok := q.(*MongoBuilder[qbtest.TestEntity]); !ok {
						t.Fatalf("expected *MongoBuilder, got %T", q)
					}
				},
			},
			{
				name: "elasticsearch",
				ds:   ElasticSearch,
				verify: func(t *testing.T, q Querier[qbtest.TestEntity]) {
					if _, ok := q.(*ElasticSearchBuilder[qbtest.TestEntity]); !ok {
						t.Fatalf("expected *ElasticSearchBuilder, got %T", q)
					}
				},
			},
		}

		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				t.Parallel()
				q := NewBuilder[qbtest.TestEntity](tt.ds, data)
				tt.verify(t, q)
				if got := q.GetQueryMeta().DataSource; got != tt.ds {
					t.Fatalf("expected DataSource %v, got %v", tt.ds, got)
				}
			})
		}
	})

	t.Run("unsupported_data_source_chains_safely_and_returns_invalid_error", func(t *testing.T) {
		t.Parallel()
		const unknownDS core.DataSource = 99
		ctx := t.Context()

		q := NewBuilder[qbtest.TestEntity](unknownDS, nil).
			Use(qbtest.PassthroughMiddleware[qbtest.TestEntity, Querier[qbtest.TestEntity]]()).
			SetStart(1).
			SetLimit(10).
			SetNeedTotal(true).
			SetTotalLimit(100).
			SetNeedPagination(true).
			SetFields("id", "name").
			SetBeforeQueryHook(func(ctx context.Context) context.Context { return ctx }).
			SetAfterQueryHook(func(context.Context, core.Result[qbtest.TestEntity], error) {}).
			SetCursorField("id").
			SetCursorValue(uint32(1))

		if got := q.GetQueryMeta().DataSource; got != unknownDS {
			t.Fatalf("expected DataSource %v, got %v", unknownDS, got)
		}

		_, err := q.QueryList(ctx)
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)

		_, err = q.QueryPage(ctx)
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)

		_, err = qbtest.CollectSeqErr(q.QueryCursor(ctx))
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)

		opener, ok := q.(CursorOpener[qbtest.TestEntity])
		if !ok {
			t.Fatalf("expected unsupportedQuerier to implement CursorOpener, got %T", q)
		}
		cur, err := opener.OpenCursor(ctx)
		if cur != nil {
			t.Fatalf("expected nil cursor, got %v", cur)
		}
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)

		_, err = q.Explain(ctx)
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)
	})
}

func TestRegisterBuilder_BuiltInPanics(t *testing.T) {
	t.Parallel()
	type builtInPanicEntity struct{ ID int }

	tests := []struct {
		name    string
		ds      core.DataSource
		factory func(*core.DBProxy) Querier[builtInPanicEntity]
	}{
		{
			name: "gorm",
			ds:   Gorm,
			factory: func(data *core.DBProxy) Querier[builtInPanicEntity] {
				return NewGormBuilder[builtInPanicEntity](data)
			},
		},
		{
			name: "mongodb",
			ds:   MongoDB,
			factory: func(data *core.DBProxy) Querier[builtInPanicEntity] {
				return NewMongoBuilder[builtInPanicEntity](data)
			},
		},
		{
			name: "elasticsearch",
			ds:   ElasticSearch,
			factory: func(data *core.DBProxy) Querier[builtInPanicEntity] {
				return NewElasticSearchBuilder[builtInPanicEntity](data, "idx")
			},
		},
		{
			name:    "built_in_with_nil_factory",
			ds:      Gorm,
			factory: nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			defer func() {
				if recover() == nil {
					t.Fatalf("expected panic when overriding built-in data source %v", tt.ds)
				}
			}()
			RegisterBuilder[builtInPanicEntity](tt.ds, tt.factory)
		})
	}
}

func TestRegisterBuilder_CustomFactories(t *testing.T) {
	t.Parallel()

	t.Run("multiple_entity_types_isolated_and_proxy_forwarded", func(t *testing.T) {
		t.Parallel()
		const ds core.DataSource = 42
		type entityA struct{ ID uint32 }
		type entityB struct{ Code string }

		t.Cleanup(func() {
			RegisterBuilder[entityA](ds, nil)
			RegisterBuilder[entityB](ds, nil)
		})

		proxy := NewDBProxyWithAdapters()
		var gotProxy *core.DBProxy
		RegisterBuilder[entityA](ds, func(data *core.DBProxy) Querier[entityA] {
			gotProxy = data
			return NewGormBuilder[entityA](data)
		})
		RegisterBuilder[entityB](ds, func(data *core.DBProxy) Querier[entityB] {
			return NewMongoBuilder[entityB](data)
		})

		q1 := NewBuilder[entityA](ds, proxy)
		if _, ok := q1.(*GormBuilder[entityA]); !ok {
			t.Fatalf("expected *GormBuilder[entityA], got %T", q1)
		}
		if gotProxy != proxy {
			t.Fatal("expected DBProxy to be forwarded to custom builder factory")
		}

		q2 := NewBuilder[entityB](ds, proxy)
		if _, ok := q2.(*MongoBuilder[entityB]); !ok {
			t.Fatalf("expected *MongoBuilder[entityB], got %T", q2)
		}

		// 注销单个实体类型不影响同一数据源下的其他实体类型
		RegisterBuilder[entityA](ds, nil)
		_, err := NewBuilder[entityA](ds, proxy).QueryList(t.Context())
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)

		q2After := NewBuilder[entityB](ds, proxy)
		if _, ok := q2After.(*MongoBuilder[entityB]); !ok {
			t.Fatalf("expected entityB factory to remain registered, got %T", q2After)
		}
	})

	t.Run("factory_returning_nil_falls_back_to_unsupported", func(t *testing.T) {
		t.Parallel()
		const ds core.DataSource = 43
		type nilFactoryEntity struct{ ID uint32 }

		t.Cleanup(func() {
			RegisterBuilder[nilFactoryEntity](ds, nil)
		})
		RegisterBuilder[nilFactoryEntity](ds, func(*core.DBProxy) Querier[nilFactoryEntity] {
			return nil
		})

		q := NewBuilder[nilFactoryEntity](ds, NewDBProxyWithAdapters())
		_, err := q.QueryList(t.Context())
		qbtest.AssertErrorIs(t, err, ErrDataSourceInvalid)
	})
}
