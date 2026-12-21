//go:build integration

package test

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/olivere/elastic/v7"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

const integrationIOTimeout = 10 * time.Second

var integrationNameSeq atomic.Uint64

// UniqueIntegrationName 生成跨进程和并发安全的临时索引/库名，避免 Windows 较粗时间戳分辨率下的撞名。
func UniqueIntegrationName(prefix string) string {
	return fmt.Sprintf("%s_%d_%d_%d", prefix, os.Getpid(), time.Now().UnixNano(), integrationNameSeq.Add(1))
}

// ConnectES 连接 ES 集成测试实例。
// 约定：未设置 ES_URL 时跳过测试；已设置但建连或 Ping 超时失败时直接 Fail，避免 CI 静默假绿。
func ConnectES(t testing.TB) (*elastic.Client, string) {
	t.Helper()
	url := os.Getenv("ES_URL")
	if url == "" {
		t.Skip("ES_URL not set, skipping elasticsearch integration tests")
	}

	client := NewESClient(t, url)
	pingCtx, cancel := context.WithTimeout(context.Background(), integrationIOTimeout)
	defer cancel()
	if _, _, err := client.Ping(url).Do(pingCtx); err != nil {
		t.Fatalf("elasticsearch ping failed at %s: %v", url, err)
	}
	return client, url
}

// NewESClient 创建独立的 ES 客户端并在测试结束时自动 Stop，供需要独立连接状态的用例使用。
func NewESClient(t testing.TB, url string) *elastic.Client {
	t.Helper()
	client, err := elastic.NewClient(elastic.SetURL(url), elastic.SetSniff(false), elastic.SetHealthcheck(false))
	if err != nil {
		t.Fatalf("create elasticsearch client for %s: %v", url, err)
	}
	t.Cleanup(func() { client.Stop() })
	return client
}

// RegisterDeleteESIndexCleanup 注册带超时的 ES 临时索引删除清理钩子。
func RegisterDeleteESIndexCleanup(t testing.TB, client *elastic.Client, index string) {
	t.Helper()
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), integrationIOTimeout)
		defer cancel()
		_, _ = client.DeleteIndex(index).Do(cleanupCtx)
	})
}

// ConnectMongoDatabase 连接 MongoDB 集成测试实例并返回隔离的临时数据库。
// 约定：未设置 MONGO_URI 时跳过测试；已设置但建连或 Ping 失败时直接 Fail，并在单个有序 Cleanup 中带超时删库与断连。
func ConnectMongoDatabase(t testing.TB, dbPrefix string) (*mongo.Client, *mongo.Database, string) {
	t.Helper()
	uri := os.Getenv("MONGO_URI")
	if uri == "" {
		t.Skip("MONGO_URI not set, skipping mongodb integration tests")
	}

	connectCtx, cancel := context.WithTimeout(context.Background(), integrationIOTimeout)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("mongodb connect failed at %s: %v", uri, err)
	}
	if err := client.Ping(connectCtx, nil); err != nil {
		disconnectCtx, disconnectCancel := context.WithTimeout(context.Background(), integrationIOTimeout)
		_ = client.Disconnect(disconnectCtx)
		disconnectCancel()
		t.Fatalf("mongodb ping failed at %s: %v", uri, err)
	}

	dbName := UniqueIntegrationName(dbPrefix)
	db := client.Database(dbName)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), integrationIOTimeout)
		defer cleanupCancel()
		_ = db.Drop(cleanupCtx)
		_ = client.Disconnect(cleanupCtx)
	})

	return client, db, dbName
}
