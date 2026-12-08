package repository

import (
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	dbuser "github.com/Wei-Shaw/sub2api/ent/user"
	"github.com/Wei-Shaw/sub2api/internal/pkg/pagination"
	"github.com/stretchr/testify/require"
)

func TestUserListKiroUsageSort(t *testing.T) {
	for _, tt := range []struct {
		key          string
		direction    string
		timeArgCount int
	}{
		{key: "usage_kiro_today", direction: "ASC", timeArgCount: 1},
		{key: "usage_kiro_total", direction: "DESC", timeArgCount: 2},
	} {
		t.Run(tt.key, func(t *testing.T) {
			users := entsql.Table(dbuser.Table)
			query := entsql.Dialect(dialect.Postgres).Select(users.C(dbuser.FieldID)).From(users)
			for _, order := range userListOrder(pagination.PaginationParams{
				SortBy: tt.key, SortOrder: tt.direction,
			}) {
				order(query)
			}

			sql, args := query.Limit(2).Offset(2).Query()
			require.Contains(t, sql, `SUM(ul.actual_cost) AS cost`)
			require.Contains(t, sql, usageLogSuccessFilterUL)
			require.Contains(t, sql, `LEFT JOIN "groups" AS "g"`)
			require.Contains(t, sql, `LEFT JOIN "accounts" AS "a"`)
			require.Contains(t, sql, usageLogEffectivePlatformExpr+" = ")
			require.Contains(t, sql, `"ul"."created_at" >=`)
			if tt.timeArgCount == 2 {
				require.Contains(t, sql, `"ul"."created_at" <`)
			} else {
				require.NotContains(t, sql, `"ul"."created_at" <`)
			}
			require.Len(t, args, tt.timeArgCount+1)
			for _, arg := range args[:tt.timeArgCount] {
				require.IsType(t, time.Time{}, arg)
			}
			require.Equal(t, "kiro", args[tt.timeArgCount])
			require.Contains(t, sql, `ORDER BY COALESCE("user_usage_sort"."cost", 0) `+tt.direction+
				`, "users"."id" `+tt.direction+` LIMIT 2 OFFSET 2`)
		})
	}
}
