package appdomain

import (
	"slices"
	"strings"
	"testing"
)

// TestDomains 检查语法、保留域名及匹配与冲突判定的一致性。
func TestDomains(t *testing.T) {
	for _, bad := range []string{"", "*", "*.ai", "ai.*", "a*", "-ai", "ai-", "xn--id", "*.foo", "a_1", "https://a", "a--*", strings.Repeat("x", 62) + "-*"} {
		if Valid(bad) {
			t.Errorf("accepted %q", bad)
		}
	}
	for _, rule := range []string{"stack-*", "stack-nest", "stack-nest-*", "stack-nest--app-x", "demo", "admin-*", "admin-panel", "localhost"} {
		if !Reserved(rule, "admin-panel") {
			t.Errorf("not reserved %q", rule)
		}
	}
	for _, rule := range []string{"ai", "ai-*", "a-*", "a-b-*", "shop", "a-b-c", "abc--x-*", strings.Repeat("x", 61) + "-*"} {
		if !Valid(rule) || Reserved(rule, "admin-panel") {
			t.Fatalf("invalid %q", rule)
		}
		for _, label := range []string{"ai", "ai-1", "a-b-c", "a-b", "a--c", "abc--x-z", "shop", "shop-1"} {
			if Overlap(rule, label) != slices.Contains(Candidates(label), rule) {
				t.Errorf("mismatch %s %s", rule, label)
			}
		}
	}
	if !Overlap("ai-*", "ai-user-*") || Overlap("ai-*", "ai") || Overlap("ai-*", "air-*") || Overlap("ai-*", "ai--x") {
		t.Fatal("prefix conflict")
	}
}
