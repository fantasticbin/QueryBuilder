//go:build integration

package test

import (
	"fmt"
	"iter"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/fantasticbin/QueryBuilder/v2/core"
)

// IntegrationDoc 为 ES 和 MongoDB 集成测试共用的数据集实体
type IntegrationDoc struct {
	ID        int      `json:"id" bson:"id"`
	Name      string   `json:"name" bson:"name"`
	City      string   `json:"city" bson:"city"`
	Age       int      `json:"age" bson:"age"`
	Status    string   `json:"status" bson:"status"`
	Tags      []string `json:"tags,omitempty" bson:"tags,omitempty"`
	Bio       string   `json:"bio" bson:"bio"`
	Email     string   `json:"email,omitempty" bson:"email,omitempty"`
	Score     float64  `json:"score" bson:"score"`
	CreatedAt string   `json:"created_at" bson:"created_at"`
}

const IntegrationTotalDocs = 25

var IntegrationCities = []string{"beijing", "shanghai", "shenzhen"}

// MakeIntegrationDocs 构造确定性的 25 条集成测试数据集
func MakeIntegrationDocs() []IntegrationDoc {
	docs := make([]IntegrationDoc, 0, IntegrationTotalDocs)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := 1; i <= IntegrationTotalDocs; i++ {
		status := "inactive"
		if i%2 == 1 {
			status = "active"
		}
		d := IntegrationDoc{
			ID:        i,
			Name:      fmt.Sprintf("user%02d", i),
			City:      IntegrationCities[i%3],
			Age:       18 + i,
			Status:    status,
			Bio:       "plain user profile",
			Score:     float64(i) * 1.5,
			CreatedAt: base.AddDate(0, 0, i).Format(time.RFC3339),
		}
		switch i % 4 {
		case 0:
			d.Tags = []string{"vip", "go"}
		case 1:
			d.Tags = []string{"go"}
		}
		if i%5 == 0 {
			d.Bio = "loves elasticsearch mongodb and golang"
		}
		if i%3 == 0 {
			d.Email = fmt.Sprintf("user%02d@example.com", i)
		}
		docs = append(docs, d)
	}
	return docs
}

// ExpectDocIDs 返回满足谓词的文档 ID（按 id 升序）
func ExpectDocIDs(docs []IntegrationDoc, pred func(IntegrationDoc) bool) []int {
	var out []int
	for _, d := range docs {
		if pred(d) {
			out = append(out, d.ID)
		}
	}
	return out
}

// OrderDocIDs 按指定比较器排序数据集并返回 ID 列表
func OrderDocIDs(docs []IntegrationDoc, less func(a, b IntegrationDoc) bool) []int {
	exp := slices.Clone(docs)
	sort.SliceStable(exp, func(i, j int) bool { return less(exp[i], exp[j]) })
	out := make([]int, 0, len(exp))
	for _, d := range exp {
		out = append(out, d.ID)
	}
	return out
}

// DocIDs 提取文档切片中的 ID 列表
func DocIDs(items []*IntegrationDoc) []int {
	out := make([]int, 0, len(items))
	for _, it := range items {
		out = append(out, it.ID)
	}
	return out
}

// AssertDocIDs 断言文档列表的 ID 顺序与期望一致
func AssertDocIDs(t testing.TB, got []*IntegrationDoc, want []int) {
	t.Helper()
	g := DocIDs(got)
	if !slices.Equal(g, want) {
		t.Fatalf("ids mismatch\n want=%v\n  got=%v", want, g)
	}
}

// AssertDocTotal 断言总数与期望一致
func AssertDocTotal(t testing.TB, got, want int64) {
	t.Helper()
	if got != want {
		t.Fatalf("total mismatch want=%d got=%d", want, got)
	}
}

// IDRange 返回 [from, to] 连续整数切片
func IDRange(from, to int) []int {
	out := make([]int, 0, max(0, to-from+1))
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

// EqualIntegrationDoc 比较两份 IntegrationDoc 的全部字段是否相等
func EqualIntegrationDoc(a, b IntegrationDoc) bool {
	return a.ID == b.ID && a.Name == b.Name && a.City == b.City && a.Age == b.Age && a.Status == b.Status &&
		slices.Equal(a.Tags, b.Tags) && a.Bio == b.Bio && a.Email == b.Email && a.Score == b.Score && a.CreatedAt == b.CreatedAt
}

// CollectIntegrationCursor 收集游标迭代器全部文档并在遇错时立即终止测试
func CollectIntegrationCursor(t testing.TB, seq iter.Seq2[*IntegrationDoc, error]) []*IntegrationDoc {
	t.Helper()
	var got []*IntegrationDoc
	for d, err := range seq {
		AssertNoError(t, err)
		got = append(got, d)
	}
	return got
}

// DrainIntegrationPages 按游标翻页直至 HasMore=false，并带最大页数保护防止死循环
func DrainIntegrationPages(
	t testing.TB,
	maxPages int,
	fetch func(page int, cursor []any) (*core.CursorPageResult[IntegrationDoc], error),
) []*IntegrationDoc {
	t.Helper()
	var all []*IntegrationDoc
	var cursor []any
	for page := range maxPages {
		res, err := fetch(page, cursor)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		all = append(all, res.Items...)
		if !res.HasMore {
			if res.NextCursorValues != nil {
				t.Fatalf("page %d: NextCursorValues should be nil when !HasMore, got %v", page, res.NextCursorValues)
			}
			return all
		}
		cursor = res.NextCursorValues
	}
	t.Fatalf("exceeded maxPages=%d without reaching end of pagination", maxPages)
	return nil
}
