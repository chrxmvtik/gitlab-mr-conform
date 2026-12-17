package conformity

import (
	"encoding/base64"
	"fmt"
	"sort"
	"strings"

	"gitlab-mr-conformity-bot/internal/config"
	"gitlab-mr-conformity-bot/internal/conformity/helper/codeowners"
	"gitlab-mr-conformity-bot/internal/conformity/helper/common"
	"gitlab-mr-conformity-bot/internal/conformity/rules"
	"gitlab-mr-conformity-bot/internal/gitlab"
	"gitlab-mr-conformity-bot/pkg/logger"

	gitlabapi "gitlab.com/gitlab-org/api/client-go"
)

type Checker struct {
	configLoader     *config.ConfigLoader
	ruleBuilder      *RuleBuilder
	summaryGenerator *SummaryGenerator
	gitlabClient     *gitlab.Client
	logger           *logger.Logger
}

type CheckResult struct {
	Passed   bool
	Failures []RuleFailure
	// Warnings are non-blocking problems (e.g. an unprocessable CODEOWNERS
	// file). They are reported in the summary but do not affect Passed.
	Warnings []string
	Summary  string
}

type RuleFailure struct {
	RuleName   string
	Severity   rules.Severity
	Error      []string
	Suggestion []string
}

func NewChecker(defaultConfig config.RulesConfig, client *gitlab.Client, log *logger.Logger, integrations config.IntegrationsConfig) *Checker {
	return &Checker{
		configLoader:     config.NewConfigLoader(defaultConfig, client, log),
		ruleBuilder:      NewRuleBuilder(integrations),
		summaryGenerator: NewSummaryGenerator(),
		gitlabClient:     client,
		logger:           log,
	}
}

func (c *Checker) CheckMergeRequest(projectID interface{}, mrID int64) (*CheckResult, error) {
	// Load configuration (repository or default)
	finalConfig, err := c.configLoader.LoadConfig(projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to load configuration: %w", err)
	}

	// Build rules based on configuration
	rulesList := c.ruleBuilder.BuildRules(finalConfig)

	// Get merge request and commits
	mr, commits, approvals, err := c.fetchMergeRequestData(projectID, mrID, finalConfig)
	if err != nil {
		return nil, err
	}

	var co []*codeowners.PatternGroup

	var members []*gitlabapi.ProjectMember

	var warnings []string

	if finalConfig.Approvals.UseCodeowners {
		// Get project members
		var membersErr error
		members, membersErr = c.gitlabClient.ListProjectMembers(projectID)
		if membersErr != nil {
			c.logger.Warn("Failed to list project members", "error", membersErr)
		}
		// Get CODEOWNERS file from repository
		var file *codeowners.CODEOWNERSFile
		co, file, err = c.getCodeowners(projectID, mrID, members)
		if err != nil {
			c.logger.Warn("Could not process CODEOWNERS, approvals check will pass", "error", err)
		}
		if finalConfig.Approvals.Enabled {
			warnings = codeownersWarnings(file, err, len(members) > 0, membersErr)
		}

	}

	// Execute rule checks
	failures := c.executeRuleChecks(rulesList, mr, commits, approvals, co, members)

	// Generate results
	passed := len(failures) == 0
	summary := c.summaryGenerator.GenerateSummary(failures, warnings)

	return &CheckResult{
		Passed:   passed,
		Failures: failures,
		Warnings: warnings,
		Summary:  summary,
	}, nil
}

// fetchMergeRequestData retrieves merge request and commit data
func (c *Checker) fetchMergeRequestData(projectID interface{}, mrID int64, finalConfig config.RulesConfig) (*gitlabapi.MergeRequest, []*gitlabapi.Commit, *common.Approvals, error) {
	// Get merge request details
	mr, err := c.gitlabClient.GetMergeRequest(projectID, mrID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get merge request: %w", err)
	}
	// Get mr approvers
	var authorID int64
	if mr.Author != nil {
		authorID = mr.Author.ID
	}
	approvals, err := c.gitlabClient.ListMergeRequestApprovals(projectID, mrID, authorID, finalConfig.Approvals.ExcludeCreatorFromCount)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get merge request: %w", err)
	}

	// Get commits for commit-related rules
	commits, err := c.gitlabClient.ListMergeRequestCommits(projectID, mrID)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("failed to get commits: %w", err)
	}

	return mr, commits, approvals, nil
}

// executeRuleChecks runs all rules and collects failures
func (c *Checker) executeRuleChecks(rulesList []rules.Rule, mr *gitlabapi.MergeRequest, commits []*gitlabapi.Commit, approvals *common.Approvals, codeowners []*codeowners.PatternGroup, members []*gitlabapi.ProjectMember) []RuleFailure {
	var failures []RuleFailure

	for _, rule := range rulesList {
		c.logger.Debug("Checking rule", "rule", rule.Name())

		result, err := rule.Check(mr, commits, approvals, codeowners, members)
		if err != nil {
			c.logger.Error("Rule check failed", "rule", rule.Name(), "error", err)
			continue
		}

		if !result.Passed {
			failures = append(failures, RuleFailure{
				RuleName:   rule.Name(),
				Severity:   rule.Severity(),
				Error:      result.Error,
				Suggestion: result.Suggestion,
			})
		}
	}

	return failures
}

// codeownersWarnings builds the non-blocking warnings about CODEOWNERS:
// processing failures, invalid entries and owners that are ignored because
// they cannot approve. Owner checks are skipped when the project members are
// unknown, since every owner would then look inaccessible.
func codeownersWarnings(file *codeowners.CODEOWNERSFile, processErr error, haveMembers bool, membersErr error) []string {
	var warnings []string

	if processErr != nil {
		warnings = append(warnings, fmt.Sprintf("CODEOWNERS approvals are enabled, but CODEOWNERS could not be processed (%v). The approvals check was skipped. Check the CODEOWNERS file (CODEOWNERS, docs/CODEOWNERS or .gitlab/CODEOWNERS).", processErr))
	}
	if file == nil {
		return warnings
	}

	for _, p := range file.Problems() {
		warnings = append(warnings, fmt.Sprintf("Invalid CODEOWNERS entry: %s", p))
	}

	if !haveMembers {
		reason := "no active members returned"
		if membersErr != nil {
			reason = membersErr.Error()
		}
		warnings = append(warnings, fmt.Sprintf("Could not load project members (%s), so CODEOWNERS owners could not be verified.", reason))
		return warnings
	}

	for _, p := range file.IgnoredOwners() {
		warnings = append(warnings, fmt.Sprintf("CODEOWNERS owners ignored on %s", p))
	}

	return warnings
}

// getCodeowners returns the active pattern groups for the MR's changed paths,
// along with the parsed file (for reporting problems in it).
func (c *Checker) getCodeowners(projectID interface{}, mrID int64, members []*gitlabapi.ProjectMember) ([]*codeowners.PatternGroup, *codeowners.CODEOWNERSFile, error) {
	// Try to get CODEOWNERS file from repository
	co, err := c.gitlabClient.GetCodeownersFile(projectID)
	if err != nil {
		c.logger.Debug("No CODEOWNERS file found in repository, skipping", "error", err)
		return nil, nil, err
	}

	// Decode the base64 content
	decoded, err := base64.StdEncoding.DecodeString(co.Content)
	if err != nil {
		c.logger.Warn("Failed to decode config file from repository, using default config", "error", err)
		return nil, nil, fmt.Errorf("failed to decode config: %w", err)
	}

	parser := codeowners.NewCodeownersParser(c.logger)
	for _, member := range members {
		parser.AddAccessibleUser(member.Username)
		parser.AddAccessibleRole(int(member.AccessLevel))
		parser.AddAccessibleEmail(member.Email)
	}

	cos, err := parser.Parse(strings.NewReader(string(decoded)))
	if err != nil {
		c.logger.Debug("Failed to parse CODEOWNERS", "error", err)
		return nil, nil, fmt.Errorf("failed to parse CODEOWNERS: %w", err)
	}

	paths, err := c.gitlabClient.GetAllDiffsPaths(projectID, mrID)
	if err != nil {
		c.logger.Debug("Failed to obtain diff paths", "error", err)
		return nil, cos, fmt.Errorf("failed to obtain diff paths: %w", err)
	}

	// Get only active patterns (final effective patterns)
	coGrp := codeowners.GetActivePatternAggregation(cos, paths)
	var sortedGroups []*codeowners.PatternGroup
	for _, pg := range coGrp.PatternGroups {
		sortedGroups = append(sortedGroups, pg)
	}

	sort.Slice(sortedGroups, func(i, j int) bool {
		return sortedGroups[i].Pattern < sortedGroups[j].Pattern
	})

	return sortedGroups, cos, nil
}
