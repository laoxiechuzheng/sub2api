package migrations

import (
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// ollamaCloudMonitorProviderMigrationFile extends both monitor provider checks.
// The two platform checks dropped by 242 remain enforced in the application.
const ollamaCloudMonitorProviderMigrationFile = "243_ollama_cloud_channel_monitor_provider.sql"

// dmlStatementPattern matches DML keywords. Migration 243 only changes constraints.
var dmlStatementPattern = regexp.MustCompile(`(?i)\b(insert|update|delete|merge|truncate|copy|upsert)\b`)

// stripSQLLineComments removes "--" line comments for structural checks.
func stripSQLLineComments(content string) string {
	var b strings.Builder
	for _, line := range strings.Split(content, "\n") {
		if idx := strings.Index(line, "--"); idx >= 0 {
			line = line[:idx]
		}
		_, _ = b.WriteString(line)
		_, _ = b.WriteString("\n")
	}
	return b.String()
}

// executableSQL returns normalized SQL with line comments removed.
func executableSQL(content []byte) string {
	return strings.Join(strings.Fields(stripSQLLineComments(string(content))), " ")
}

func TestOllamaCloudMonitorProviderMigration(t *testing.T) {
	content, err := FS.ReadFile(ollamaCloudMonitorProviderMigrationFile)
	require.NoError(t, err)
	sql := executableSQL(content)

	require.NotContains(t, sql, "user_platform_quotas")
	require.NotContains(t, sql, "composite_model_routes")
	require.Equal(t, 2, strings.Count(sql, "ADD CONSTRAINT"))
	require.NotContains(t, strings.ToUpper(sql), "NOT VALID")
	require.NotRegexp(t, dmlStatementPattern, sql, "243 must contain no DML")

	for i, constraint := range channelMonitorProviderConstraints {
		t.Run(constraint, func(t *testing.T) {
			table := strings.TrimSuffix(constraint, "_provider_check")
			prefix := []string{"monitor", "template"}[i]
			definition := prefix + "_constraint_def"
			validated := prefix + "_constraint_validated"

			// The catalog lookup and the DDL must resolve the same search-path table.
			// Both provider literals and a validated CHECK are necessary to skip DDL.
			require.Contains(t, sql, "SELECT pg_get_constraintdef(c.oid), c.convalidated"+
				" INTO "+definition+", "+validated+" FROM pg_constraint c"+
				" WHERE c.conrelid = to_regclass('"+table+"') AND c.conname = '"+constraint+
				"' AND c.contype = 'c'; IF "+validated+" IS DISTINCT FROM TRUE"+
				" OR position('''kiro''' IN "+definition+") = 0"+
				" OR position('''ollama_cloud''' IN "+definition+") = 0 THEN"+
				" ALTER TABLE "+table+" DROP CONSTRAINT IF EXISTS "+constraint+";"+
				" ALTER TABLE "+table+" ADD CONSTRAINT "+constraint)
			require.ElementsMatch(t, expectedChannelMonitorProviders, channelMonitorProviderCheck(t, sql, constraint))
		})
	}
}
