package postgres

import (
	"context"
	"errors"
	"net/url"
	"os"
	"testing"

	"github.com/google/uuid"
	"stacknest/server/internal/appdomain"
	"stacknest/server/internal/containerapp"
)

// TestDomainIntegration 使用独立测试库验证并发抢占、查找、流量归属和删除级联。
func TestDomainIntegration(t *testing.T) {
	raw := os.Getenv("STACKNEST_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("dedicated database required")
	}
	if u, err := url.Parse(raw); err != nil || u.Path != "/stacknest_test" {
		t.Fatal("dedicated database required")
	}
	ctx := context.Background()
	s, err := Open(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.BootstrapUsers(ctx, "admin@example.com", ""); err != nil {
		t.Fatal(err)
	}
	user, err := s.FindUserByEmail(ctx, "admin@example.com")
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{uuid.NewString(), uuid.NewString()}
	for _, id := range ids {
		app := containerapp.App{ID: id, Name: "domains", Slug: "domains-" + id[:8], Sealed: "fixture", MemoryMiB: 64, Image: "example/app:v0"}
		if err = s.SaveApp(ctx, app, containerapp.Actor{ID: user.ID, Email: user.Email}, true); err != nil {
			t.Fatal(err)
		}
		defer s.db.Exec("DELETE FROM container_apps WHERE id=$1", id)
	}
	base := "shop-" + ids[0][:8]
	rules := []containerapp.Domain{{ID: uuid.NewString(), Pattern: base + "-*"}, {ID: uuid.NewString(), Pattern: base + "-one"}}
	results := make(chan error, 2)
	for i, id := range ids {
		go func() { results <- s.BindAppDomain(ctx, id, rules[i]) }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil || !errors.Is(second, containerapp.ErrDomainTaken) {
		t.Fatalf("race: %v / %v", first, second)
	}
	keys := appdomain.Candidates(base + "-one")
	route, err := s.DomainRoute(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}
	i := 0
	if route.ID == ids[1] {
		i = 1
	}
	items, err := s.AppDomains(ctx, route.ID)
	if err != nil || len(items) != 1 || items[0] != rules[i] {
		t.Fatal(items, err)
	}
	routes, err := s.TrafficTargets(ctx)
	if err != nil || routes[rules[i].Pattern].ID != "app:"+ids[i] {
		t.Fatal("traffic", err)
	}
	if _, err = s.UnbindAppDomain(ctx, ids[1-i], rules[i].ID); !errors.Is(err, containerapp.ErrNotFound) {
		t.Fatal("cross app", err)
	}
	if _, err = s.UnbindAppDomain(ctx, ids[i], rules[i].ID); err != nil {
		t.Fatal(err)
	}
	if err = s.BindAppDomain(ctx, ids[0], rules[0]); err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.Exec("DELETE FROM container_apps WHERE id=$1", ids[0]); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DomainRoute(ctx, keys); !errors.Is(err, containerapp.ErrNotFound) {
		t.Fatal("cascade", err)
	}
}
