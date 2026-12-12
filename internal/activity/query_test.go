package activity

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// TestRotatedPages 验证跨片段翻页、首尾不满整页、登录统计和请求取消。
func TestRotatedPages(t *testing.T) {
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 17; i++ {
		if i == 5 || i == 13 {
			if err := store.rotate(); err != nil {
				t.Fatal(err)
			}
		}
		e := Event{ID: fmt.Sprint(i), ActorID: "mine", Action: "login", CreatedAt: time.Unix(int64(i), 0), Status: "succeeded"}
		if i == 16 {
			e.Status = "failed"
		}
		if err := store.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	for number, size := range map[int]int{1: 5, 2: 5, 3: 5, 4: 2, 5: 0, 100000: 0} {
		page, err := store.Query(t.Context(), Query{UserID: "mine", Page: number, PageSize: 5})
		if err != nil || page.Total != 17 || len(page.Events) != size {
			t.Fatalf("page %d: %+v %v", number, page, err)
		}
		for index, event := range page.Events {
			if event.ID != fmt.Sprint(16-(number-1)*5-index) {
				t.Fatalf("page %d offset %d: %s", number, index, event.ID)
			}
		}
	}
	last, err := store.LastLogins(t.Context())
	if err != nil || !last["mine"].Equal(time.Unix(15, 0)) {
		t.Fatalf("latest login: %v %v", last, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := store.LastLogins(ctx); err != context.Canceled {
		t.Fatalf("cancellation: %v", err)
	}
}

// TestQueryBeforePagination 验证历史范围、权限过滤、组合筛选和分页边界。
func TestQueryBeforePagination(t *testing.T) {
	store, err := New(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 145; i++ {
		owner := "mine"
		if i >= 125 {
			owner = "other"
		}
		if err := store.Append(Event{ID: fmt.Sprintf("event-%03d", i), CreatedAt: start.Add(time.Duration(i) * time.Minute), ActorID: owner, Actor: owner + "@example.com", Slug: "all", Action: "pause", Status: "succeeded", Message: "保留的记录"}); err != nil {
			t.Fatal(err)
		}
	}
	query := Query{UserID: "mine", Page: 3, PageSize: 50}
	page, err := store.Query(context.Background(), query)
	if err != nil || page.Total != 125 || len(page.Events) != 25 || page.Events[0].ID != "event-024" {
		t.Fatalf("visibility/page: %+v %v", page, err)
	}
	query.Page, query.Slug, query.Actor, query.Action, query.Status, query.Keyword = 1, "all", "MINE@example.com", "pause", "succeeded", "保留"
	query.From, query.To = start.Add(5*time.Minute), start.Add(8*time.Minute)
	page, err = store.Query(context.Background(), query)
	if err != nil || page.Total != 3 || page.Events[0].ID != "event-007" || page.Events[2].ID != "event-005" {
		t.Fatalf("combined range: %+v %v", page, err)
	}
	query.Actor = "other@example.com"
	page, _ = store.Query(context.Background(), query)
	if page.Total != 0 {
		t.Fatal("foreign logs leaked")
	}
	for _, q := range []Query{{Page: 0, PageSize: 50}, {Page: 1, PageSize: 101}, {Page: 1, PageSize: 50, Action: "invalid"}, {Page: 1, PageSize: 50, From: start, To: start}} {
		if _, err := store.Query(context.Background(), q); err == nil {
			t.Fatal("accepted invalid query")
		}
	}
}
