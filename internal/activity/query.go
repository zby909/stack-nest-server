package activity

import (
	"context"
	"errors"
	"strings"
	"time"

	"stacknest/server/internal/generated"
)

var ErrInvalidQuery = errors.New("invalid activity query")

// Query 将身份限制和用户筛选分开，分页与总数均只包含可见记录。
type Query struct {
	UserID                               string
	IsAdmin                              bool
	IsSuperAdmin                         bool
	ActorID, Category                    string
	Page, PageSize                       int
	Slug, Action, Status, Actor, Keyword string
	From, To                             time.Time
}

// Page 是当前保留日志的查询结果，轮转后被清理的记录不再计入。
type Page struct {
	Events   []Event `json:"events"`
	Total    int     `json:"total"`
	Page     int     `json:"page"`
	PageSize int     `json:"pageSize"`
}

// Validate 拒绝越界分页、无效枚举和反向时间区间。
func (q Query) Validate() error {
	if q.Page < 1 || q.Page > 100000 || q.PageSize < 1 || q.PageSize > 100 || len([]rune(q.Slug)) > 52 || len(q.Actor) > 254 || len([]rune(q.Keyword)) > 256 {
		return ErrInvalidQuery
	}
	if q.Action != "" && !generated.ActivityEventAction(q.Action).Valid() {
		return ErrInvalidQuery
	}
	if q.Status != "" && !generated.ActivityEventStatus(q.Status).Valid() {
		return ErrInvalidQuery
	}
	if q.Category != "" && !generated.GetActivityParamsCategory(q.Category).Valid() {
		return ErrInvalidQuery
	}
	if !q.From.IsZero() && !q.To.IsZero() && !q.From.Before(q.To) {
		return ErrInvalidQuery
	}
	return nil
}

// LastLogins 一次读取保留的登录记录，不把登录失败或退出算作最近登录。
func (s *Store) LastLogins(ctx context.Context) (map[string]time.Time, error) {
	last := make(map[string]time.Time)
	err := s.scanEvents(ctx, func(event Event) {
		if event.Action == "login" && event.Status == "succeeded" && event.ActorID != "" && event.CreatedAt.After(last[event.ActorID]) {
			last[event.ActorID] = event.CreatedAt
		}
	})
	if err != nil {
		return nil, err
	}
	return last, nil
}

// visible 登录尝试只对本人及超管可见，其他操作沿用项目和操作者可见范围。
func (q Query) visible(event Event) bool {
	login := event.Action == "login" || event.Action == "logout"
	if q.ActorID != "" && event.ActorID != q.ActorID || q.Category == "auth" && !login || q.Category == "operation" && login {
		return false
	}
	self := q.UserID != "" && q.UserID == event.ActorID
	if login {
		return self || q.IsSuperAdmin
	}
	return q.IsAdmin || self || q.UserID != "" && q.UserID == event.ProjectOwnerID
}

// Query 先按身份和条件过滤全部保留日志，再计算总数及当前页。
func (s *Store) Query(ctx context.Context, query Query) (Page, error) {
	result := Page{Events: []Event{}, Page: query.Page, PageSize: query.PageSize}
	if err := query.Validate(); err != nil {
		return result, err
	}
	keyword := strings.ToLower(strings.TrimSpace(query.Keyword))
	actor := strings.TrimSpace(query.Actor)
	start := (query.Page - 1) * query.PageSize
	// 只保留到目标页为止的最近匹配项，不按请求中的大页码预分配。
	limit := start + query.PageSize
	var recent []Event
	err := s.scanEvents(ctx, func(event Event) {
		if !query.visible(event) {
			return
		}
		if query.Slug != "" && event.Slug != query.Slug || query.Action != "" && event.Action != query.Action || query.Status != "" && event.Status != query.Status {
			return
		}
		if !query.From.IsZero() && event.CreatedAt.Before(query.From) || !query.To.IsZero() && !event.CreatedAt.Before(query.To) {
			return
		}
		if actor != "" && !strings.EqualFold(event.Actor, actor) {
			return
		}
		if keyword != "" && !strings.Contains(strings.ToLower(strings.Join([]string{event.Slug, event.FileName, event.Actor, event.ID, event.Message}, "\n")), keyword) {
			return
		}
		if len(recent) < limit {
			recent = append(recent, event)
		} else {
			recent[result.Total%limit] = event
		}
		result.Total++
	})
	if err != nil {
		return Page{}, err
	}
	// 写入顺序为旧到新，界面从最新记录开始翻页。
	for i := result.Total - 1 - start; i >= 0 && len(result.Events) < query.PageSize; i-- {
		result.Events = append(result.Events, recent[i%limit])
	}
	return result, nil
}
