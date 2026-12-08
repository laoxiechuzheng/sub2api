package migrations

import (
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// expectedChannelMonitorProviders is the storage allowlist for both CHECKs.
// Keep it aligned with the enum values in the two Ent schemas.
var expectedChannelMonitorProviders = []string{
	"anthropic", "antigravity", "deepseek", "gemini", "grok", "kimi", "kiro", "minimax", "ollama_cloud", "openai", "opencode_go", "zhipu",
}

var channelMonitorProviderConstraints = []string{
	"channel_monitors_provider_check",
	"channel_monitor_request_templates_provider_check",
}

func normalizedMigration(t *testing.T, name string) string {
	t.Helper()
	content, err := FS.ReadFile(name)
	require.NoError(t, err)
	return strings.Join(strings.Fields(string(content)), " ")
}

func TestChannelMonitorKiroProviderMigration(t *testing.T) {
	sql := normalizedMigration(t, "255_channel_monitor_kiro_provider.sql")

	for _, constraint := range channelMonitorProviderConstraints {
		require.Contains(t, sql, constraint)
	}
	require.Contains(t, sql,
		"CHECK (provider IN ('openai', 'anthropic', 'gemini', 'grok', 'antigravity', 'kiro', 'kimi', 'zhipu', 'deepseek', 'minimax', 'opencode_go'))")

	// 幂等守卫按 kiro 探测，不能复用 kimi 等已写入旧约束的值，否则在存量库上 no-op。
	require.Contains(t, sql, "position('kiro' IN monitor_constraint_def) = 0")
	require.Contains(t, sql, "position('kiro' IN template_constraint_def) = 0")
	require.NotContains(t, sql, "position('kimi' IN")
}

func channelMonitorProviderCheck(t *testing.T, sql, constraint string) []string {
	t.Helper()
	checkRE := regexp.MustCompile(`ADD CONSTRAINT ` + regexp.QuoteMeta(constraint) + ` CHECK \(provider IN \(([^)]*)\)\);`)
	matches := checkRE.FindAllStringSubmatch(sql, -1)
	require.Len(t, matches, 1, "expected one replacement CHECK for %s", constraint)

	var providers []string
	for _, value := range strings.Split(matches[0][1], ",") {
		providers = append(providers, strings.Trim(strings.TrimSpace(value), "'"))
	}
	return providers
}

// Replay the provider CHECK transitions using the provider lists from the SQL.
// The separate structural tests pin the predicates that decide whether the
// replacement is applied. PostgreSQL execution is a separate release check.
func TestChannelMonitorProviderMigrationPaths(t *testing.T) {
	upstream238 := normalizedMigration(t, "238_opencode_go_platform.sql")
	candidate243 := normalizedMigration(t, ollamaCloudMonitorProviderMigrationFile)
	custom255 := normalizedMigration(t, "255_channel_monitor_kiro_provider.sql")

	for _, constraint := range channelMonitorProviderConstraints {
		t.Run(constraint, func(t *testing.T) {
			old := channelMonitorProviderCheck(t, upstream238, constraint)
			candidate := channelMonitorProviderCheck(t, candidate243, constraint)
			kiroOnly := channelMonitorProviderCheck(t, custom255, constraint)
			require.NotContains(t, old, "kiro")
			require.NotContains(t, old, "ollama_cloud")
			require.Contains(t, kiroOnly, "kiro")
			require.NotContains(t, kiroOnly, "ollama_cloud")

			apply243 := func(current []string, validated bool) []string {
				if validated && slices.Contains(current, "kiro") && slices.Contains(current, "ollama_cloud") {
					return current
				}
				return candidate
			}
			apply255 := func(current []string) []string {
				if slices.Contains(current, "kiro") {
					return current
				}
				return kiroOnly
			}

			t.Run("upgrade_with_255_already_applied", func(t *testing.T) {
				upgraded := apply243(kiroOnly, true)
				require.ElementsMatch(t, expectedChannelMonitorProviders, upgraded)
				for _, provider := range kiroOnly {
					require.Contains(t, upgraded, provider)
				}
			})
			t.Run("fresh_243_then_255", func(t *testing.T) {
				fresh := apply255(apply243(old, true))
				require.ElementsMatch(t, expectedChannelMonitorProviders, fresh)
			})
			t.Run("243_guard", func(t *testing.T) {
				ollamaOnly := append(slices.Clone(old), "ollama_cloud")
				require.ElementsMatch(t, expectedChannelMonitorProviders, apply243(ollamaOnly, true))
				require.ElementsMatch(t, expectedChannelMonitorProviders, apply243(nil, false))

				// Distinguish retaining the existing check from rebuilding it.
				reordered := slices.Clone(expectedChannelMonitorProviders)
				slices.Reverse(reordered)
				require.Equal(t, reordered, apply243(reordered, true))
				require.Equal(t, candidate, apply243(reordered, false))
			})
		})
	}
}

func TestKiroGroupSettingsMigrationIsIdempotent(t *testing.T) {
	sql := normalizedMigration(t, "253_add_group_kiro_settings.sql")

	for _, column := range []string{
		"kiro_cache_emulation_enabled", "kiro_cache_emulation_ratio", "kiro_auto_sticky_enabled",
		"kiro_sticky_session_ttl_seconds", "kiro_endpoint_mode", "kiro_cache_emulation_mode",
		"kiro_cache_creation_emulation_ratio", "kiro_cache_read_emulation_ratio",
	} {
		require.Contains(t, sql, "ADD COLUMN IF NOT EXISTS "+column)
	}
	// 约束重建必须先 DROP IF EXISTS，重复执行不报错。
	for _, constraint := range []string{
		"groups_kiro_cache_emulation_ratio_range",
		"groups_kiro_cache_emulation_mode_valid",
		"groups_kiro_cache_creation_emulation_ratio_range",
		"groups_kiro_cache_read_emulation_ratio_range",
	} {
		require.Contains(t, sql, "DROP CONSTRAINT IF EXISTS "+constraint)
		require.Contains(t, sql, "ADD CONSTRAINT "+constraint)
	}
	// 独立比例回填为原统一比例，存量分组行为不变。
	require.Contains(t, sql, "kiro_cache_creation_emulation_ratio = kiro_cache_emulation_ratio")
	require.Contains(t, sql, "kiro_cache_read_emulation_ratio = kiro_cache_emulation_ratio")
	require.Contains(t, sql, "kiro_endpoint_mode VARCHAR(8) NOT NULL DEFAULT 'q'")
}

func TestKiroUsageLogCreditsMigration(t *testing.T) {
	sql := normalizedMigration(t, "254_add_usage_log_kiro_credits.sql")
	require.Contains(t, sql, "ALTER TABLE usage_logs ADD COLUMN IF NOT EXISTS kiro_credits NUMERIC(20,10)")
}

func TestKiroGatewaySettingsMigration(t *testing.T) {
	sql := normalizedMigration(t, "256_add_gateway_kiro_settings.sql")
	require.Contains(t, sql, "'gateway_kiro_tokenizer', 'official'")
	require.Contains(t, sql, "'gateway_kiro_cache_scope_client', 'false'")
	require.Equal(t, 2, strings.Count(sql, "ON CONFLICT (key) DO NOTHING"))
}

func TestKiroChannelMonitorSeedGrok47Migration(t *testing.T) {
	sql := normalizedMigration(t, "257_channel_monitor_v2_seed_kiro_grok47.sql")
	require.Contains(t, sql, `|| '["grok-4.7"]'::jsonb`)
	require.Contains(t, sql, "WHERE t.id = 1 AND EXISTS")
}
