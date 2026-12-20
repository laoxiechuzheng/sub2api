package service

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExtractGeminiReasoningEffortFromBody(t *testing.T) {
	for _, format := range []string{`{"generationConfig":{"thinkingConfig":{"thinkingLevel":"%s"}}}`, `{"generation_config":{"thinking_config":{"thinking_level":"%s"}}}`} {
		for _, level := range strings.Fields("minimal low medium high xhigh max") {
			body := []byte(fmt.Sprintf(format, strings.ToUpper(level)))
			require.Equal(t, level, optionalStringValue(extractGeminiReasoningEffortFromBody(body)))
		}
	}
}

func TestGeminiEffortBeforePolicy(t *testing.T) {
	ctx := WithRequestedReasoningEffort(context.Background(), "max")
	require.Equal(t, "max", optionalStringValue(geminiRequestedEffort(ctx, []byte(`{"reasoning_effort":"low"}`))))
}
