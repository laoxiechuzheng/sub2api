package dto

import (
	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestAdminUpstreamReasoningEffort(t *testing.T) {
	for _, tc := range []struct{ requested, forwarded, want string }{
		{"none", "disabled", "disabled"}, {"minimal", "low", "low"}, {"none", " NONE ", ""}, {"x-high", "xhigh", ""}, {"max", "medium", "medium"},
	} {
		log := &service.UsageLog{RequestedReasoningEffort: &tc.requested, ReasoningEffort: &tc.forwarded}
		admin := UsageLogFromServiceAdmin(log)
		require.Equal(t, tc.requested, *admin.ReasoningEffort)
		if tc.want == "" {
			require.Nil(t, admin.UpstreamReasoningEffort)
		} else {
			require.NotNil(t, admin.UpstreamReasoningEffort)
			require.Equal(t, tc.want, *admin.UpstreamReasoningEffort)
		}
	}
}
