package routers

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	bifrost "github.com/maximhq/bifrost/core"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/maximhq/bifrost/framework/configstore"
	"github.com/maximhq/bifrost/framework/configstore/tables"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// openConfigStore opens the SQLite config store at path as the gateway does, running every
// migration it has not run.
func openConfigStore(t *testing.T, path string) configstore.ConfigStore {
	t.Helper()
	store, err := configstore.NewConfigStore(context.Background(), &configstore.Config{
		Enabled: true,
		Type:    configstore.ConfigStoreTypeSQLite,
		Config:  &configstore.SQLiteConfig{Path: path},
	}, bifrost.NewDefaultLogger(schemas.LogLevelError))
	require.NoError(t, err)
	return store
}

// openForWriting opens the SQLite file at path to seed it.
func openForWriting(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.New(sqlite.Config{DriverName: "sqlite", DSN: path}), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	})
	return db
}

// seedRule stores rule as an earlier release stored a rule it loaded: with its targets, and with
// the config hash of the file entry it came from.
func seedRule(t *testing.T, db *gorm.DB, rule tables.TableRoutingRule, fileEntry *tables.TableRoutingRule) {
	t.Helper()
	if fileEntry != nil {
		hash, err := configstore.GenerateRoutingRuleHash(*fileEntry)
		require.NoError(t, err)
		rule.ConfigHash = hash
	}
	targets := rule.Targets
	rule.Targets = nil
	require.NoError(t, db.Create(&rule).Error)
	for _, target := range targets {
		target.RuleID = rule.ID
		require.NoError(t, db.Create(&target).Error)
	}
}

func target(provider, model string, weight float64) tables.TableRoutingTarget {
	return tables.TableRoutingTarget{Provider: &provider, Model: &model, Weight: weight}
}

// configSchema compiles transports/config.schema.json, which the written config.json must meet.
func configSchema(t *testing.T) *jsonschema.Schema {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	path := filepath.Join(filepath.Dir(file), "..", "..", "..", "transports", "config.schema.json")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(data))
	require.NoError(t, err)
	compiler := jsonschema.NewCompiler()
	require.NoError(t, compiler.AddResource("config.schema.json", doc))
	schema, err := compiler.Compile("config.schema.json")
	require.NoError(t, err)
	return schema
}

// The rules a config.json declared and an earlier release stored. "simple" was declared without an
// id and stored under a random one; "dashboard" was made in the dashboard and is not in the file.
const storedSimpleID = "5f0c9a1e-77b2-4c3e-9d0a-1f2e3d4c5b6a"

const testConfigJSON = `{
  "$schema": "https://www.getbifrost.ai/schema",
  "client": {
    "enable_logging": true,
    "allowed_origins": ["*"]
  },
  "governance": {
    "budgets": [
      { "id": "budget-1", "max_limit": 10, "reset_duration": "1M" }
    ],
    "routing_rules": [
      {
        "id": "rr-support",
        "name": "support",
        "cel_expression": "headers[\"x-app\"] == \"support\"",
        "targets": [ { "provider": "openai", "model": "gpt-4o", "weight": 1 } ],
        "fallbacks": ["anthropic/claude-sonnet-4-5"],
        "priority": 0
      },
      {
        "name": "simple",
        "cel_expression": "complexity_tier == \"SIMPLE\"",
        "targets": [ { "provider": "openai", "model": "gpt-4o-mini", "weight": 1 } ],
        "priority": 1
      },
      {
        "id": "rr-complex",
        "name": "complex",
        "cel_expression": "complexity_tier == \"COMPLEX\"",
        "targets": [ { "provider": "anthropic", "model": "claude-opus-4-1", "weight": 1 } ],
        "priority": 2
      }
    ],
    "complexity_analyzer_config": {
      "keywords": { "simple_keywords": ["hi"], "medium_keywords": ["build"], "complex_keywords": ["design a system"] }
    }
  },
  "model_routers": [
    {
      "id": "existing",
      "name": "Existing",
      "mode": "conditional",
      "targets": [ { "provider": "openai", "model": "gpt-4o-mini", "weight": 1 } ],
      "routing": { "enabled": true, "scope": "global", "priority": 0 }
    }
  ]
}
`

const testValuesYAML = `# Values for the production release.
image:
  tag: v1.0.0

bifrost:
  appDir: /app/data

  # Who may spend what.
  governance:
    budgets:
      - id: budget-1
        max_limit: 10
        reset_duration: 1M
    # Routing, before model routers.
    routingRules:
      - id: rr-support
        name: support
        cel_expression: headers["x-app"] == "support"
        targets:
          - provider: openai
            model: gpt-4o
            weight: 1
        fallbacks:
          - anthropic/claude-sonnet-4-5
        priority: 0
      - name: simple
        cel_expression: complexity_tier == "SIMPLE"
        targets:
          - provider: openai
            model: gpt-4o-mini
            weight: 1
        priority: 1
      - id: rr-complex
        name: complex
        cel_expression: complexity_tier == "COMPLEX"
        targets:
          - provider: anthropic
            model: claude-opus-4-1
            weight: 1
        priority: 2
    complexityAnalyzerConfig:
      keywords:
        simple_keywords: [hi]
        medium_keywords: [build]
        complex_keywords: [design a system]

  modelRouters:
    - id: existing
      name: Existing
      mode: conditional
      targets:
        - provider: openai
          model: gpt-4o-mini
          weight: 1
      routing:
        enabled: true
        scope: global
        priority: 0

  # Kept as it is.
  client:
    enableLogging: true
`

// newUpgradeFixture returns a config store an earlier release wrote: the rules the test file
// declares, one rule made in the dashboard, and a router already there, with the migration from
// rules to routers not run yet.
func newUpgradeFixture(t *testing.T) (dir, dbPath string) {
	t.Helper()
	ctx := context.Background()
	dir = t.TempDir()
	dbPath = filepath.Join(dir, "config.db")
	store := openConfigStore(t, dbPath)
	existing := &configstore.ModelRouter{ID: "existing", Name: "Existing", Mode: tables.ModelRouterModeConditional,
		Routing: &configstore.ModelRouterRouting{Enabled: true, Scope: "global", Priority: 0}}
	require.NoError(t, store.CreateModelRouter(ctx, existing))
	require.NoError(t, store.SetModelRouterTargets(ctx, "existing", []tables.TableModelRouterTarget{{Provider: bifrost.Ptr("openai"), Model: bifrost.Ptr("gpt-4o-mini"), Weight: 1}}))
	require.NoError(t, store.Close(ctx))

	var file struct {
		Governance struct {
			RoutingRules []tables.TableRoutingRule `json:"routing_rules"`
		} `json:"governance"`
	}
	require.NoError(t, json.Unmarshal([]byte(testConfigJSON), &file))
	db := openForWriting(t, dbPath)
	for _, entry := range file.Governance.RoutingRules {
		entry := normalizeRule(entry)
		rule := entry
		if rule.ID == "" {
			rule.ID = storedSimpleID
		}
		seedRule(t, db, rule, &entry)
	}
	dashboard := tables.TableRoutingRule{ID: "rr-dashboard", Name: "dashboard", Scope: "global", CelExpression: `model == "o3"`, Priority: 3,
		Targets: []tables.TableRoutingTarget{target("openai", "o3-mini", 1)}}
	seedRule(t, db, dashboard, nil)
	require.NoError(t, db.Exec("DELETE FROM migrations WHERE id = ?", configstore.RoutingRulesMigrationName).Error)
	return dir, dbPath
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func runRouters(t *testing.T, opts Options) string {
	t.Helper()
	var out bytes.Buffer
	require.NoError(t, Run(context.Background(), opts, &out), out.String())
	return out.String()
}

// fileRouters reads the model routers a written config.json declares.
func fileRouters(t *testing.T, data []byte) []map[string]any {
	t.Helper()
	var file struct {
		ModelRouters []map[string]any `json:"model_routers"`
	}
	require.NoError(t, json.Unmarshal(data, &file))
	return file.ModelRouters
}

// TestRunWritesTheRoutersTheUpgradeMakes runs the command on a config.json and its config store
// before the upgrade, then upgrades the store: every router in the written file is one the upgrade
// stored, with the same id, name, mode, routing, targets and fallbacks, the router already there
// moves where the upgrade moves it, and the file meets config.json's schema. Run again after the
// upgrade, it writes the same routers.
func TestRunWritesTheRoutersTheUpgradeMakes(t *testing.T) {
	ctx := context.Background()
	dir, dbPath := newUpgradeFixture(t)
	input := filepath.Join(dir, "config.json")
	writeFile(t, input, testConfigJSON)

	report := runRouters(t, Options{ConfigPath: input})
	t.Log(report)
	output := filepath.Join(dir, "config.migrated.json")
	written, err := os.ReadFile(output)
	require.NoError(t, err)
	t.Log(string(written))
	original, err := os.ReadFile(input)
	require.NoError(t, err)
	assert.Equal(t, testConfigJSON, string(original), "the input file is not changed")

	var doc any
	require.NoError(t, json.Unmarshal(written, &doc))
	require.NoError(t, configSchema(t).Validate(doc), "the written config.json meets the schema:\n%s", written)
	assert.NotContains(t, string(written), "routing_rules")
	assert.NotContains(t, string(written), "complexity_analyzer_config")
	assert.Contains(t, string(written), "\"client\": {\n    \"enable_logging\": true,\n    \"allowed_origins\": [\"*\"]\n  },", "untouched sections keep their bytes")
	assert.Contains(t, string(written), `"budgets": [`, "the rest of governance is kept")
	assert.Contains(t, report, "REMOVE governance.routing_rules (3 rule(s))")
	assert.Contains(t, report, "1 rule(s) saved in the config store are not in this file")

	routers := fileRouters(t, written)
	ids := make([]string, 0, len(routers))
	for _, router := range routers {
		ids = append(ids, router["id"].(string))
	}
	assert.ElementsMatch(t, []string{"existing", "rr-support", storedSimpleID}, ids, "the dashboard rule's router stays in the store only")

	store := openConfigStore(t, dbPath)
	defer store.Close(ctx)
	upgraded, err := store.GetModelRouters(ctx)
	require.NoError(t, err)
	byID := make(map[string]configstore.ModelRouter, len(upgraded))
	for _, router := range upgraded {
		byID[router.ID] = router
	}
	for _, router := range routers {
		id := router["id"].(string)
		stored, ok := byID[id]
		require.True(t, ok, "router %q is not one the upgrade stored", id)
		var declared configstore.ModelRouter
		data, err := json.Marshal(router)
		require.NoError(t, err)
		require.NoError(t, json.Unmarshal(data, &declared))
		assert.Equal(t, stored.Name, declared.Name, id)
		assert.Equal(t, tables.NormalizeModelRouterMode(stored.Mode), tables.NormalizeModelRouterMode(declared.Mode), id)
		assert.Equal(t, stored.Routing, declared.Routing, id)
		assert.ElementsMatch(t, describeTargets(stored.Targets), describeTargets(declared.Targets), id)
		assert.Equal(t, tables.RoutingFallbackStrings(stored.Fallbacks), tables.RoutingFallbackStrings(declared.Fallbacks), id)
		if tables.NormalizeModelRouterMode(stored.Mode) == tables.ModelRouterModeClassifier {
			assert.Equal(t, stored.Keywords, declared.Keywords, id)
		}
	}
	assert.Equal(t, []string{storedSimpleID, "rr-complex"}, byID[storedSimpleID].Meta.RoutingRuleIDs, "the two tier rules share one router")

	again := filepath.Join(dir, "again.json")
	report = runRouters(t, Options{ConfigPath: input, OutPath: again})
	assert.Contains(t, report, "has been upgraded already")
	rewritten, err := os.ReadFile(again)
	require.NoError(t, err)
	assert.JSONEq(t, string(written), string(rewritten), "after the upgrade the same routers are written")
}

func describeTargets(targets []tables.TableModelRouterTarget) []string {
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		provider, model, key := "", "", ""
		if t.Provider != nil {
			provider = *t.Provider
		}
		if t.Model != nil {
			model = *t.Model
		}
		if t.KeyID != nil {
			key = *t.KeyID
		}
		weight, _ := json.Marshal(t.Weight)
		fallbacks := strings.Join(tables.RoutingFallbackStrings(t.ParsedFallbacks), ",")
		out = append(out, strings.Join([]string{t.Tier, provider, model, key, string(weight), fallbacks}, "|"))
	}
	return out
}

// TestRunOnHelmValuesWritesWhatConfigJSONGets runs the command on a values file declaring what the
// config.json above declares, against the same store: it writes the same routers under
// bifrost.modelRouters, removes the two keys, and keeps every comment and blank line it does not
// remove.
func TestRunOnHelmValuesWritesWhatConfigJSONGets(t *testing.T) {
	dir, dbPath := newUpgradeFixture(t)
	configPath := filepath.Join(dir, "config.json")
	writeFile(t, configPath, testConfigJSON)
	valuesPath := filepath.Join(dir, "values.yaml")
	writeFile(t, valuesPath, testValuesYAML)

	runRouters(t, Options{ConfigPath: configPath, ConfigDB: dbPath})
	report := runRouters(t, Options{ValuesPath: valuesPath, ConfigDB: dbPath})
	t.Log(report)
	written, err := os.ReadFile(filepath.Join(dir, "values.migrated.yaml"))
	require.NoError(t, err)
	t.Log(string(written))
	fromConfig, err := os.ReadFile(filepath.Join(dir, "config.migrated.json"))
	require.NoError(t, err)

	var values struct {
		Bifrost struct {
			Governance   map[string]any   `yaml:"governance"`
			ModelRouters []map[string]any `yaml:"modelRouters"`
		} `yaml:"bifrost"`
	}
	require.NoError(t, yaml.Unmarshal(written, &values))
	assert.NotContains(t, values.Bifrost.Governance, "routingRules")
	assert.NotContains(t, values.Bifrost.Governance, "complexityAnalyzerConfig")
	assert.Contains(t, values.Bifrost.Governance, "budgets")

	valuesJSON, err := json.Marshal(values.Bifrost.ModelRouters)
	require.NoError(t, err)
	configJSON, err := json.Marshal(fileRouters(t, fromConfig))
	require.NoError(t, err)
	assert.JSONEq(t, string(configJSON), string(valuesJSON), "the values file gets the routers config.json gets")

	for _, kept := range []string{"# Values for the production release.", "# Who may spend what.", "# Kept as it is.", "image:\n  tag: v1.0.0\n\nbifrost:"} {
		assert.Contains(t, string(written), kept)
	}
	assert.NotContains(t, string(written), "# Routing, before model routers.", "the comment written on a removed key goes with it")
}

// TestRunReportsAndWritesNothingWhenItShouldNot covers the runs that write no file: a file with
// nothing to migrate, a dry run, --print, and --out naming the input.
func TestRunReportsAndWritesNothingWhenItShouldNot(t *testing.T) {
	dir, dbPath := newUpgradeFixture(t)
	input := filepath.Join(dir, "config.json")
	output := filepath.Join(dir, "config.migrated.json")

	writeFile(t, input, `{"client": {"enable_logging": true}}`)
	report := runRouters(t, Options{ConfigPath: input})
	assert.Contains(t, report, "nothing to migrate")
	assert.NoFileExists(t, output)

	writeFile(t, input, testConfigJSON)
	report = runRouters(t, Options{ConfigPath: input, DryRun: true})
	assert.Contains(t, report, "dry run: nothing written")
	assert.Contains(t, report, "PLAN rule")
	assert.NoFileExists(t, output)

	report = runRouters(t, Options{ConfigPath: input, Print: true})
	assert.NoFileExists(t, output)
	start := strings.Index(report, "[\n")
	require.GreaterOrEqual(t, start, 0, report)
	var printed []map[string]any
	require.NoError(t, json.Unmarshal([]byte(report[start:]), &printed))
	assert.Len(t, printed, 2, "--print gives only the routers made from the file's rules")

	var out bytes.Buffer
	err := Run(context.Background(), Options{ConfigPath: input, ConfigDB: dbPath, OutPath: input}, &out)
	require.ErrorContains(t, err, "is the input file")
	written, readErr := os.ReadFile(input)
	require.NoError(t, readErr)
	assert.Equal(t, testConfigJSON, string(written))
}

// TestParseOptions pins the flag combinations the command refuses.
func TestParseOptions(t *testing.T) {
	var sink bytes.Buffer
	_, err := ParseOptions(nil, &sink)
	require.ErrorContains(t, err, "pass --config")
	_, err = ParseOptions([]string{"--config", "a.json", "--values", "b.yaml"}, &sink)
	require.ErrorContains(t, err, "not both")
	_, err = ParseOptions([]string{"--config", "a.json", "--file-only", "--config-db", "x.db"}, &sink)
	require.ErrorContains(t, err, "--file-only")
	opts, err := ParseOptions([]string{"--values", "v.yaml", "--config-db", "postgres://u@h/db", "--dry-run"}, &sink)
	require.NoError(t, err)
	assert.Equal(t, Options{ValuesPath: "v.yaml", ConfigDB: "postgres://u@h/db", DryRun: true}, opts)
	assert.Equal(t, "dir/values.migrated.yaml", migratedPath("dir/values.yaml"))
}
