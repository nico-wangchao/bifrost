package routers

import (
	"strings"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storedRouter is a router the upgrade made from ruleIDs.
func storedRouter(id string, priority int, targets []tables.TableModelRouterTarget, ruleIDs ...string) configstore.ModelRouter {
	return configstore.ModelRouter{
		ID: id, Name: id, Mode: tables.ModelRouterModeConditional,
		Meta:    &tables.ModelRouterMeta{RoutingRuleIDs: ruleIDs},
		Targets: targets,
		Routing: &configstore.ModelRouterRouting{Enabled: true, Scope: "global", Priority: priority},
	}
}

func hasLine(lines []string, prefix string) bool {
	for _, line := range lines {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

// TestPlanFromStoreNamesKeysAsTheFileDoes pins that a key a file rule names by provider_key_name
// is named that way in its router, on targets and fallbacks alike, while a key the rule gives by id
// keeps its id.
func TestPlanFromStoreNamesKeysAsTheFileDoes(t *testing.T) {
	named := tables.TableRoutingTarget{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), ProviderKeyName: bifrost.Ptr("prod"), Weight: 0.5}
	byID := tables.TableRoutingTarget{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4o"), KeyID: bifrost.Ptr("azure-key"), Weight: 0.5}
	fileRule := tables.TableRoutingRule{ID: "rr-1", Name: "pinned", CelExpression: "true", Targets: []tables.TableRoutingTarget{named, byID},
		ParsedFallbacks: []tables.RoutingFallback{{Fallback: schemas.Fallback{Provider: "anthropic", Model: "claude-sonnet"}, ProviderKeyName: bifrost.Ptr("backup")}}}
	stored := &stored{
		rules: []tables.TableRoutingRule{{ID: "rr-1", Name: "pinned", Scope: "global", CelExpression: "true"}},
		routers: []configstore.ModelRouter{func() configstore.ModelRouter {
			router := storedRouter("rr-1", 0, []tables.TableModelRouterTarget{
				{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), KeyID: bifrost.Ptr("key-prod"), Weight: 0.5},
				{Provider: bifrost.Ptr("azure"), Model: bifrost.Ptr("gpt-4o"), KeyID: bifrost.Ptr("azure-key"), Weight: 0.5},
			}, "rr-1")
			router.Fallbacks = []tables.RoutingFallback{{Fallback: schemas.Fallback{Provider: "anthropic", Model: "claude-sonnet", KeyID: "key-backup"}}}
			return router
		}()},
		keys: []storedKey{{Provider: "openai", Name: "prod", KeyID: "key-prod"}, {Provider: "anthropic", Name: "backup", KeyID: "key-backup"}},
	}
	p, err := planFromStore(&declared{rules: []tables.TableRoutingRule{fileRule}, hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath}, stored)
	require.NoError(t, err)
	require.Len(t, p.routers, 1)
	router := p.routers[0]
	require.Len(t, router.Targets, 2)
	for _, target := range router.Targets {
		switch *target.Provider {
		case "openai":
			assert.Nil(t, target.KeyID)
			assert.Equal(t, "prod", *target.ProviderKeyName)
		case "azure":
			assert.Equal(t, "azure-key", *target.KeyID, "a key given by id keeps its id")
			assert.Nil(t, target.ProviderKeyName)
		}
	}
	require.Len(t, router.Fallbacks, 1)
	assert.Empty(t, router.Fallbacks[0].KeyID)
	assert.Equal(t, "backup", *router.Fallbacks[0].ProviderKeyName)
	assert.Nil(t, router.Meta, "what the store keeps for itself is not written")
}

// TestPlanFromStoreMatchesRulesAsTheGatewayDid pins how a file rule is found among the stored
// ones: by id, or for a rule without one by scope and name, never by a name two stored rules share,
// and that a rule the store does not have, or a rule edited in the file since the gateway last read
// it, is reported.
func TestPlanFromStoreMatchesRulesAsTheGatewayDid(t *testing.T) {
	teamID := "team-1"
	fileEdited := tables.TableRoutingRule{ID: "rr-edited", Name: "edited", CelExpression: `model == "new"`}
	storedEdited := tables.TableRoutingRule{ID: "rr-edited", Name: "edited", Scope: "global", CelExpression: `model == "old"`}
	asLoaded := normalizeRule(tables.TableRoutingRule{ID: "rr-edited", Name: "edited", CelExpression: `model == "old"`})
	hash, err := configstore.GenerateRoutingRuleHash(asLoaded)
	require.NoError(t, err)
	storedEdited.ConfigHash = hash

	st := &stored{
		rules: []tables.TableRoutingRule{
			{ID: "uuid-team", Name: "by-name", Scope: "team", ScopeID: &teamID},
			{ID: "uuid-a", Name: "twice", Scope: "global"},
			{ID: "uuid-b", Name: "twice", Scope: "global"},
			storedEdited,
		},
		routers: []configstore.ModelRouter{
			storedRouter("uuid-team", 0, nil, "uuid-team"),
			storedRouter("uuid-a", 1, nil, "uuid-a"),
			storedRouter("rr-edited", 2, nil, "rr-edited"),
		},
	}
	decl := &declared{hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath, rules: []tables.TableRoutingRule{
		{Name: "by-name", Scope: "team", ScopeID: &teamID},
		{Name: "twice"},
		{ID: "rr-missing", Name: "missing"},
		fileEdited,
	}}
	p, err := planFromStore(decl, st)
	require.NoError(t, err)
	ids := []string{}
	for _, router := range p.routers {
		ids = append(ids, router.ID)
	}
	assert.Equal(t, []string{"uuid-team", "rr-edited"}, ids)
	assert.True(t, hasLine(p.lines, `SKIP rule "twice" (no id): 2 stored rules have its name`), p.lines)
	assert.True(t, hasLine(p.lines, `SKIP rule "missing" (rr-missing) is not in the config store`), p.lines)
	assert.True(t, hasLine(p.lines, `WARN rule "edited" (rr-edited) in the file differs from the one in the config store`), p.lines)
	assert.True(t, hasLine(p.lines, "NOTE 2 rule(s) saved in the config store are not in this file"), p.lines)
}

// TestPlanFromStoreMovesADeclaredRouterOnlyWhenItsPriorityIsTaken pins that a router the file
// declares takes the priority it has after the upgrade only when a router made from rules now holds
// the priority the file gives it.
func TestPlanFromStoreMovesADeclaredRouterOnlyWhenItsPriorityIsTaken(t *testing.T) {
	st := &stored{
		rules:   []tables.TableRoutingRule{{ID: "rr-1", Name: "rule", Scope: "global"}},
		routers: []configstore.ModelRouter{storedRouter("rr-1", 0, nil, "rr-1")},
		all: []configstore.ModelRouter{
			storedRouter("rr-1", 0, nil, "rr-1"),
			{ID: "moved", Routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 1}},
			{ID: "edited", Routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 7}},
		},
	}
	decl := &declared{hasRoutingRules: true, rulesKey: jsonRulesPath, routersKey: jsonRoutersPath,
		rules: []tables.TableRoutingRule{{ID: "rr-1", Name: "rule"}},
		routers: []declaredRouter{
			{id: "moved", routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 0}},
			{id: "edited", routing: &configstore.ModelRouterRouting{Scope: "global", Priority: 5}},
			{id: "unrouted"},
		}}
	p, err := planFromStore(decl, st)
	require.NoError(t, err)
	assert.Equal(t, map[int]int{0: 1}, p.moved, "only the router whose priority a rule router took moves")
}

// TestPlanFromFile pins the conversion from the file alone: a rule without an id gives its router
// its name, a key named by provider_key_name stays named, the Complexity Router settings go to the
// classifier routers, and a declared router whose priority the rules take moves after them.
func TestPlanFromFile(t *testing.T) {
	settings := &configstore.ComplexityAnalyzerConfig{Keywords: configstore.ComplexityEditableKeywordConfig{
		SimpleKeywords: []string{"hi"}, MediumKeywords: []string{"build"}, ComplexKeywords: []string{"design a system"},
	}}
	decl := &declared{hasRoutingRules: true, hasComplexity: true, rulesKey: jsonRulesPath, complexityKey: jsonComplexityPath, routersKey: jsonRoutersPath,
		complexity: settings,
		rules: []tables.TableRoutingRule{
			{Name: "support", CelExpression: `headers["x-app"] == "support"`, Targets: []tables.TableRoutingTarget{
				{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), ProviderKeyName: bifrost.Ptr("prod"), Weight: 0.5},
				{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o"), ProviderKeyName: bifrost.Ptr("eu"), Weight: 0.5},
			}},
			{ID: "rr-simple", Name: "simple", CelExpression: `complexity_tier == "SIMPLE"`, Priority: 1, Targets: []tables.TableRoutingTarget{target("openai", "gpt-4o-mini", 1)}},
		},
		routers: []declaredRouter{{id: "existing", routing: &configstore.ModelRouterRouting{Enabled: true, Scope: "global", Priority: 0}}},
	}
	p, err := planFromFile(decl)
	require.NoError(t, err)
	byID := map[string]configstore.ModelRouter{}
	for _, router := range p.routers {
		byID[router.ID] = router
	}
	support, ok := byID["support"]
	require.True(t, ok, "a rule without an id gives its router its name: %v", p.lines)
	names := []string{}
	for _, target := range support.Targets {
		assert.Nil(t, target.KeyID)
		require.NotNil(t, target.ProviderKeyName)
		names = append(names, *target.ProviderKeyName)
	}
	assert.ElementsMatch(t, []string{"prod", "eu"}, names, "two keys of one model stay two targets")
	simple, ok := byID["rr-simple"]
	require.True(t, ok)
	assert.Equal(t, tables.ModelRouterModeClassifier, tables.NormalizeModelRouterMode(simple.Mode))
	assert.Equal(t, []string{"hi"}, simple.Keywords.SimpleKeywords, "the classifier router gets the file's settings")
	assert.Equal(t, map[int]int{0: 2}, p.moved)
	assert.True(t, hasLine(p.lines, `NOTE rule "support" has no id: its router takes the id "support"`), p.lines)
}

// TestUniqueRuleID pins the ids a rule without one can take.
func TestUniqueRuleID(t *testing.T) {
	teamID := "team-1"
	taken := map[string]bool{"defaults": true}
	assert.Equal(t, "support", uniqueRuleID(tables.TableRoutingRule{Name: " support "}, taken))
	taken["support"] = true
	assert.Equal(t, "support-team-team-1", uniqueRuleID(tables.TableRoutingRule{Name: "support", Scope: "team", ScopeID: &teamID}, taken))
	taken["support-team-team-1"] = true
	assert.Equal(t, "support-team-team-1-2", uniqueRuleID(tables.TableRoutingRule{Name: "support", Scope: "team", ScopeID: &teamID}, taken))
	assert.Equal(t, "defaults-global", uniqueRuleID(tables.TableRoutingRule{Name: "defaults", Scope: "global"}, taken), "the reserved id is never taken")
}
