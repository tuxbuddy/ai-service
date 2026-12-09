package netguard

import "testing"

// TestAllowHostsFromURLs 基址 URL → 主机名（去端口、去空项）。
func TestAllowHostsFromURLs(t *testing.T) {
	hosts := AllowHostsFromURLs(
		"http://manage-service.manage.svc.cluster.local:18080",
		"https://tokens.kylinos.cn/v1",
		"",
		"://bad",
	)
	got := map[string]bool{}
	for _, h := range hosts {
		got[h] = true
	}
	if !got["manage-service.manage.svc.cluster.local"] {
		t.Fatalf("manager host missing: %v", hosts)
	}
	if !got["tokens.kylinos.cn"] {
		t.Fatalf("llm host missing: %v", hosts)
	}
	if len(hosts) != 2 {
		t.Fatalf("unexpected host count %d: %v", len(hosts), hosts)
	}
}

// TestHostAllowed 精确匹配 + 父域放行 + 不误放。
func TestHostAllowed(t *testing.T) {
	hosts := normalizeHosts([]string{"manage-service.manage.svc.cluster.local"})
	cases := []struct {
		host string
		want bool
	}{
		{"manage-service.manage.svc.cluster.local", true},
		{"MANAGE-SERVICE.MANAGE.SVC.CLUSTER.LOCAL", true},
		{"foo.manage-service.manage.svc.cluster.local", true},
		{"other.manage.svc.cluster.local", false},
		{"manage-service.manage.svc.cluster.local.evil.com", false},
		{"evil.com", false},
		{"", false},
	}
	for _, c := range cases {
		if got := hostAllowed(c.host, hosts); got != c.want {
			t.Fatalf("hostAllowed(%q)=%v want %v", c.host, got, c.want)
		}
	}
}

// TestCheckOutboundURLAllowHosts 回归：K8s 服务 DNS 名（*.svc.cluster.local，
// 命中 guardx 默认拦截后缀 .local）不登记放行名单会被写面拒掉，
// 登记后放行——集群内管控面调用依赖这条。
func TestCheckOutboundURLAllowHosts(t *testing.T) {
	mu.RLock()
	saved := append([]string(nil), allowHosts...)
	mu.RUnlock()
	t.Cleanup(func() {
		mu.Lock()
		allowHosts = saved
		mu.Unlock()
	})

	const u = "http://manage-service.manage.svc.cluster.local:18080/api/v1/projects"
	SetAllowHosts(nil)
	if err := CheckOutboundURL(u); err == nil {
		t.Fatal("expected blocked before allowlist")
	}
	SetAllowHosts([]string{"manage-service.manage.svc.cluster.local"})
	if err := CheckOutboundURL(u); err != nil {
		t.Fatalf("expected allowed after allowlist: %v", err)
	}
	// 名单外的名字仍应被拒（名单只含登记项，不含其父域的其它服务）。
	SetAllowHosts([]string{"manage-service.manage.svc.cluster.local"})
	if err := CheckOutboundURL("http://evil.internal.svc.cluster.local:18080/x"); err == nil {
		t.Fatal("unexpected allow for unrelated host")
	}
}
