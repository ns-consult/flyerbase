package deploytoken

import "testing"

func TestGrants(t *testing.T) {
	c := &Claims{Allow: []string{"hosting:www/staging", "hosting:www/preview-*", "hosting:docs", "hosting:all/*", "hosting:", "storage:media"}}
	for _, tc := range []struct {
		site, channel string
		want          bool
	}{
		{"www", "staging", true}, {"www", "live", false}, {"www", "staging2", false}, {"www", "", false},
		{"www", "preview-1", true}, {"www", "preview-", true}, {"www", "preview", false},
		{"docs", "live", true}, {"docs", "x", true}, {"all", "live", true},
		{"media", "live", false}, {"", "live", false}, {"doc", "live", false}, {"docs2", "live", false},
	} {
		if got := c.Channel(tc.site, tc.channel); got != tc.want {
			t.Errorf("%s/%s: %v", tc.site, tc.channel, got)
		}
	}
	if !c.Site("www") || c.Site("media") || c.Site("") || (&Claims{}).Site("www") {
		t.Error("sites")
	}
	for g, ok := range map[string]bool{
		"hosting:www": true, "hosting:www/live": true, "hosting:www/*": true, "hosting:www/pr-*": true,
		"rollout:function/shop/checkout": true, "rollout:function/shop/*": true, "rollout:agent/*": true, "rollout:ruleset/default": true,
		"rollout:release/x": false, "rollout:*": false, "rollout:function": false, "rollout:function/": false, "rollout:function/*/x": false, "rollout:function/../x": false,
		"hosting:*": false, "hosting:w*": false, "hosting:www/*-x": false, "hosting:www/a/b": false, "hosting:www/": false,
		"hosting:WWW": false, "www": false, "config:web": true, "config:web-*": true, "config:*": true, "config:": false, "config:*x": false, "config:a/b": false, "config:Web": false, "config:web\n": false, "": false, "hosting:www\n": false,
	} {
		if err := CheckGrant(g); (err == nil) != ok {
			t.Errorf("%q: %v", g, err)
		}
	}
}

func TestRolloutGrants(t *testing.T) {
	c := &Claims{Allow: []string{"rollout:function/shop/*", "rollout:ruleset/default", "hosting:agent", "rollout:site/www*", "rollout:config/../*"}}
	for _, tc := range []struct {
		kind, target string
		want         bool
	}{
		{"function", "shop/checkout", true}, {"function", "shop/a/b", true}, {"function", "shop", false}, {"function", "shop/", false},
		{"function", "shop2/checkout", false}, {"function", "shop/../bank/x", false}, {"function", "shop/a?b", false}, {"function", "shop/a%2fb", false}, {"function", "shop//a", false},
		{"function", "httproute/shop/checkout", false}, {"function", "", false},
		{"ruleset", "default", true}, {"ruleset", "default2", false}, {"agent", "default", false}, {"agent", "", false},
		{"site", "www", true}, {"site", "www2", true}, {"site", "docs", false}, {"config", "web", false}, {"release", "x", false}, {"", "default", false},
	} {
		if got := c.Moves(tc.kind, tc.target); got != tc.want {
			t.Errorf("%s %s: %v", tc.kind, tc.target, got)
		}
	}
	if !c.Site("agent") || c.Site("shop") || c.Site("function") || (&Claims{Allow: []string{"hosting:function"}}).Moves("function", "x") {
		t.Error("a grant of one kind counts for the other")
	}
}

func TestParseTakesOnlyDeployTokens(t *testing.T) {
	for raw, ok := range map[string]bool{
		`{"sub":"ci","kind":"deployer","allow":["hosting:www"]}`: true,
		`{"sub":"ci","kind":"workload","allow":["hosting:www"]}`: false,
		`{"sub":"ci","allow":["hosting:www"]}`:                   false,
		`{"kind":"deployer"}`:                                    false,
		`[]`:                                                     false,
	} {
		if _, err := Parse([]byte(raw)); (err == nil) != ok {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func TestConfigGrants(t *testing.T) {
	c := &Claims{Allow: []string{"config:web", "config:app-*", "hosting:docs", "rollout:config/other"}}
	for set, want := range map[string]bool{"web": true, "web2": false, "app-ios": true, "app": false, "docs": false, "other": false, "": false} {
		if got := c.Flags(set); got != want {
			t.Errorf("%q: %v", set, got)
		}
	}
	if !(&Claims{Allow: []string{"config:*"}}).Flags("web") || c.Site("web") || c.Moves("config", "web") {
		t.Error("the grant of every set, or a grant that counts for another kind")
	}
}
