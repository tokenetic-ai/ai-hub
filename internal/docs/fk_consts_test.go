package docs

import (
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
)

// The fake servers can't import this package, so they carry their own copies
// of what they must send exactly as the manager expects it.
func TestFakesMatchTheManager(t *testing.T) {
	if fakes.OverflowTypeFake != llm.OverflowType || fakes.PlanPromptLeadFake != PlanPromptLead {
		t.Error("internal/fakes' constants differ from the manager's")
	}
}
