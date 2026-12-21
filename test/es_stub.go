package test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/olivere/elastic/v7"
)

// RoundTripFunc 将函数适配为 http.RoundTripper，用于零端口开销的 HTTP 测试桩
type RoundTripFunc func(*http.Request) (*http.Response, error)

func (f RoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// ESStubConfig 配置并发安全、基于 RoundTripper 的轻量 Elasticsearch 测试桩
type ESStubConfig struct {
	Total             int
	PitID             string
	OpenPITStatus     int
	ClosePITStatus    int
	SearchStatus      int
	CountStatus       int
	NilTotalHits      bool
	InvalidSourceJSON bool
	StrictShardDocPIT bool
	OnSearch          func(reqPath string, body map[string]any, call int) (status int, respBody string, handled bool)
}

// ESTestStub 记录 ES HTTP 请求并返回可控响应，全程并发安全且不监听本地端口
type ESTestStub struct {
	cfg ESStubConfig

	openCount   atomic.Int32
	closeCount  atomic.Int32
	searchCount atomic.Int32
	countCalls  atomic.Int32

	mu           sync.Mutex
	searches     []map[string]any
	searchPaths  []string
	closedBodies []string
}

// NewESTestStub 创建基于 http.RoundTripper 的轻量 Elasticsearch 测试客户端与记录桩
func NewESTestStub(t testing.TB, cfg ESStubConfig) (*ESTestStub, *elastic.Client) {
	t.Helper()
	if cfg.PitID == "" {
		cfg.PitID = "pit-1"
	}
	if cfg.OpenPITStatus == 0 {
		cfg.OpenPITStatus = http.StatusOK
	}
	if cfg.ClosePITStatus == 0 {
		cfg.ClosePITStatus = http.StatusOK
	}
	if cfg.SearchStatus == 0 {
		cfg.SearchStatus = http.StatusOK
	}
	if cfg.CountStatus == 0 {
		cfg.CountStatus = http.StatusOK
	}

	stub := &ESTestStub{cfg: cfg}
	httpClient := &http.Client{
		Transport: RoundTripFunc(stub.roundTrip),
	}
	client, err := elastic.NewSimpleClient(
		elastic.SetURL("http://es.local"),
		elastic.SetHttpClient(httpClient),
	)
	AssertNoError(t, err)
	return stub, client
}

func jsonHTTPResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func (s *ESTestStub) roundTrip(r *http.Request) (*http.Response, error) {
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/_pit"):
		s.openCount.Add(1)
		if s.cfg.OpenPITStatus != http.StatusOK {
			return jsonHTTPResponse(s.cfg.OpenPITStatus, fmt.Sprintf(`{"error":{"type":"es_error","reason":"open pit failed"},"status":%d}`, s.cfg.OpenPITStatus)), nil
		}
		return jsonHTTPResponse(http.StatusOK, fmt.Sprintf(`{"id":%q}`, s.cfg.PitID)), nil

	case r.Method == http.MethodDelete && r.URL.Path == "/_pit":
		s.closeCount.Add(1)
		bodyBytes, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.closedBodies = append(s.closedBodies, string(bodyBytes))
		s.mu.Unlock()
		if s.cfg.ClosePITStatus != http.StatusOK {
			return jsonHTTPResponse(s.cfg.ClosePITStatus, fmt.Sprintf(`{"error":{"type":"resource_not_found_exception","reason":"pit close failed"},"status":%d}`, s.cfg.ClosePITStatus)), nil
		}
		return jsonHTTPResponse(http.StatusOK, `{"succeeded":true,"num_freed":1}`), nil

	case strings.HasSuffix(r.URL.Path, "/_count"):
		s.countCalls.Add(1)
		if s.cfg.CountStatus != http.StatusOK {
			return jsonHTTPResponse(s.cfg.CountStatus, fmt.Sprintf(`{"error":{"type":"es_error","reason":"count failed"},"status":%d}`, s.cfg.CountStatus)), nil
		}
		return jsonHTTPResponse(http.StatusOK, fmt.Sprintf(`{"count":%d}`, s.cfg.Total)), nil

	case strings.HasSuffix(r.URL.Path, "/_search"):
		call := int(s.searchCount.Add(1))
		bodyBytes, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, fmt.Errorf("read search body: %w", err)
		}
		var body map[string]any
		if len(bodyBytes) > 0 {
			_ = json.Unmarshal(bodyBytes, &body)
		}
		s.mu.Lock()
		s.searches = append(s.searches, body)
		s.searchPaths = append(s.searchPaths, r.URL.Path)
		s.mu.Unlock()

		if s.cfg.OnSearch != nil {
			if status, respBody, handled := s.cfg.OnSearch(r.URL.Path, body, call); handled {
				return jsonHTTPResponse(status, respBody), nil
			}
		}
		if s.cfg.SearchStatus != http.StatusOK {
			return jsonHTTPResponse(s.cfg.SearchStatus, fmt.Sprintf(`{"error":{"type":"es_error","reason":"search failed"},"status":%d}`, s.cfg.SearchStatus)), nil
		}
		if s.cfg.StrictShardDocPIT && strings.Contains(string(bodyBytes), `"_shard_doc"`) {
			if _, withPIT := body["pit"]; !withPIT || r.URL.Path != "/_search" {
				return jsonHTTPResponse(http.StatusBadRequest, `{"error":{"type":"parsing_exception","reason":"[_shard_doc] sort is only supported when searching with a point in time"},"status":400}`), nil
			}
		}
		return jsonHTTPResponse(http.StatusOK, s.buildSearchResponse(body)), nil

	default:
		return jsonHTTPResponse(http.StatusNotFound, `{}`), nil
	}
}

func (s *ESTestStub) buildSearchResponse(body map[string]any) string {
	size := 10
	if v, ok := body["size"].(float64); ok {
		size = int(v)
	}
	sortKeys := 0
	if sortSlice, ok := body["sort"].([]any); ok {
		sortKeys = len(sortSlice)
	}
	searchAfter, _ := body["search_after"].([]any)
	_, withPIT := body["pit"]
	addTiebreaker := withPIT && (len(searchAfter) == 0 || len(searchAfter) == sortKeys+1)

	totalVal := s.cfg.Total
	if th, ok := body["track_total_hits"].(float64); ok && int(th) < totalVal {
		totalVal = int(th)
	}

	hits := make([]map[string]any, 0, size)
	if size > 0 {
		startID := 1
		if len(searchAfter) > 0 {
			if v, ok := searchAfter[0].(float64); ok {
				startID = int(v) + 1
			}
		}
		for id := startID; id <= s.cfg.Total && len(hits) < size; id++ {
			sortValues := []any{id}
			for k := 1; k < sortKeys; k++ {
				sortValues = append(sortValues, id)
			}
			if addTiebreaker {
				sortValues = append(sortValues, 1000+id)
			}
			var source any = map[string]any{"id": id, "name": fmt.Sprintf("user%d", id), "age": 20 + id}
			if s.cfg.InvalidSourceJSON {
				source = map[string]any{"id": "not-a-uint32"}
			}
			hits = append(hits, map[string]any{
				"_id":     fmt.Sprint(id),
				"_source": source,
				"sort":    sortValues,
			})
		}
	}

	hitsObj := map[string]any{"hits": hits}
	if !s.cfg.NilTotalHits {
		hitsObj["total"] = map[string]any{"value": totalVal, "relation": "eq"}
	}
	resp := map[string]any{"hits": hitsObj}
	if withPIT {
		resp["pit_id"] = s.cfg.PitID
	}

	var buf bytes.Buffer
	_ = json.NewEncoder(&buf).Encode(resp)
	return buf.String()
}

// LastSearch 返回最近一次捕获的 /_search 请求体
func (s *ESTestStub) LastSearch(t testing.TB) map[string]any {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.searches) == 0 {
		t.Fatal("no search request captured")
	}
	return s.searches[len(s.searches)-1]
}

// SearchBodies 返回全部捕获的 /_search 请求体快照
func (s *ESTestStub) SearchBodies() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]map[string]any, len(s.searches))
	copy(out, s.searches)
	return out
}

// ClosedPITBodies 返回全部捕获的 DELETE /_pit 请求体快照
func (s *ESTestStub) ClosedPITBodies() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.closedBodies))
	copy(out, s.closedBodies)
	return out
}

func (s *ESTestStub) OpenPITCount() int    { return int(s.openCount.Load()) }
func (s *ESTestStub) ClosePITCount() int   { return int(s.closeCount.Load()) }
func (s *ESTestStub) SearchCallCount() int { return int(s.searchCount.Load()) }
func (s *ESTestStub) CountCallCount() int  { return int(s.countCalls.Load()) }
