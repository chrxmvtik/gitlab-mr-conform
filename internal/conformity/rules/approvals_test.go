package rules

import (
	"testing"

	"gitlab-mr-conformity-bot/internal/config"
	"gitlab-mr-conformity-bot/internal/conformity/helper/common"

	gitlabapi "gitlab.com/gitlab-org/api/client-go"
)

// When CODEOWNERS is enabled but no owners could be resolved, the rule must
// fail open instead of blocking every MR (including the one that would fix a
// broken CODEOWNERS file), regardless of min_count.
func TestApprovalsRuleCodeownersUnprocessablePasses(t *testing.T) {
	rule := NewApprovalsRule(config.ApprovalsConfig{MinCount: 1, UseCodeowners: true})

	res, err := rule.Check(&gitlabapi.MergeRequest{}, nil, &common.Approvals{ApprovalsCount: 0}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Passed {
		t.Fatalf("expected pass when CODEOWNERS cannot be processed, got %+v", res)
	}
}
