package gitlab

import (
	"crypto/tls"
	"errors"
	"fmt"
	"gitlab-mr-conformity-bot/internal/conformity/helper/common"
	"net/http"
	"strings"
	"time"

	gitlab "gitlab.com/gitlab-org/api/client-go"
)

type Client struct {
	client *gitlab.Client
}

func NewClient(token, baseURL string, insecure bool) (*Client, error) {
	var client *gitlab.Client
	var err error

	if insecure {
		// Create a custom HTTP client that skips TLS verification
		httpClient := &http.Client{
			Transport: &http.Transport{
				TLSClientConfig: &tls.Config{
					InsecureSkipVerify: true, // ⚠️ Use with caution!
				},
			},
		}

		client, err = gitlab.NewClient(token,
			gitlab.WithBaseURL(baseURL),
			gitlab.WithHTTPClient(httpClient),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create GitLab client (insecure): %w", err)
		}
	} else {
		client, err = gitlab.NewClient(token, gitlab.WithBaseURL(baseURL))
		if err != nil {
			return nil, fmt.Errorf("failed to create GitLab client: %w", err)
		}
	}

	return &Client{client: client}, nil
}

func (c *Client) GetMergeRequest(projectID interface{}, mrID int64) (*gitlab.MergeRequest, error) {
	mr, _, err := c.client.MergeRequests.GetMergeRequest(projectID, mrID, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get merge request: %w", err)
	}
	return mr, nil
}

func (c *Client) ListMergeRequestApprovals(projectID interface{}, mrID int64, creatorID int64, excludeCreator bool) (*common.Approvals, error) {
	// List notes
	notes, err := c.getAllNotes(projectID, mrID)
	if err != nil {
		return nil, fmt.Errorf("failed to list notes: %w", err)
	}
	// Map to store latest approval status for each user
	userApprovals := make(map[int64]common.ApprovalInfo)

	for _, note := range notes {
		// Check if note is system-generated and contains approval information
		if !note.System {
			continue
		}

		var status string
		noteBody := strings.ToLower(note.Body)

		// Check for approval patterns in system notes
		if strings.EqualFold(noteBody, "approved this merge request") {
			status = "approved"
		} else if strings.EqualFold(noteBody, "unapproved this merge request") {
			status = "unapproved"
		} else {
			// Skip notes that aren't approval-related
			continue
		}

		// Get existing approval info for this user
		existing, exists := userApprovals[note.Author.ID]

		// Update if this is the first entry for user or if this note is newer
		if !exists || (note.UpdatedAt != nil && (existing.UpdatedAt == nil || note.UpdatedAt.After(*existing.UpdatedAt))) {
			userApprovals[note.Author.ID] = common.ApprovalInfo{
				UserID:    note.Author.ID,
				Username:  note.Author.Username,
				Status:    status,
				UpdatedAt: note.UpdatedAt,
			}
		}
	}
	count := 0
	for _, approval := range userApprovals {
		if approval.Status == "approved" {
			// Exclude creator from count if option is enabled
			if excludeCreator && approval.UserID == creatorID {
				continue
			}
			count++
		}
	}

	approvals := common.Approvals{
		ApprovalsCount: count,
		ApprovalsInfo:  userApprovals,
	}

	return &approvals, nil
}

func (c *Client) ListMergeRequestCommits(projectID interface{}, mrID int64) ([]*gitlab.Commit, error) {
	commits, _, err := c.client.MergeRequests.GetMergeRequestCommits(projectID, mrID, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get merge request commits: %w", err)
	}
	return commits, nil
}

func (c *Client) CreateUpdateMergeRequestDiscussion(projectID interface{}, mrID int64, note string, passed bool) error {
	identifier := "Merge Request Compliance Report"

	// List discussions
	discussions, err := c.getAllDiscussions(projectID, mrID)
	if err != nil {
		return fmt.Errorf("failed to list discussions: %w", err)
	}

	for _, d := range discussions {
		for _, n := range d.Notes {
			if n.System || n.Body == "" {
				continue
			}
			if strings.Contains(n.Body, identifier) {
				// Update the existing note
				_, _, err := c.client.Notes.UpdateMergeRequestNote(projectID, mrID, n.ID, &gitlab.UpdateMergeRequestNoteOptions{
					Body: &note,
				})
				if err != nil {
					return fmt.Errorf("failed to update discussion: %w", err)
				}
				if n.Resolved != passed {
					_, _, err = c.client.Discussions.ResolveMergeRequestDiscussion(projectID, mrID, d.ID, &gitlab.ResolveMergeRequestDiscussionOptions{
						Resolved: &passed,
					})
					if err != nil {
						return fmt.Errorf("failed to resolve discussion: %w", err)
					}
				}

				return nil
			}
		}
	}

	cdOpts := &gitlab.CreateMergeRequestDiscussionOptions{
		Body: &note,
	}

	// Create discussion
	cD, _, err := c.client.Discussions.CreateMergeRequestDiscussion(projectID, mrID, cdOpts)
	if err != nil {
		return fmt.Errorf("failed to create merge request discussion: %w", err)
	}
	fmt.Printf("Created discussion, id: %s\n", cD.ID)

	// Set resolve status
	_, _, err = c.client.Discussions.ResolveMergeRequestDiscussion(projectID, mrID, cD.ID, &gitlab.ResolveMergeRequestDiscussionOptions{
		Resolved: &passed,
	})
	if err != nil {
		return fmt.Errorf("failed to set resolve status: %w", err)
	}

	return nil
}

func (c *Client) CreateMergeRequestNote(projectID interface{}, mrID int64, note string) error {
	opts := &gitlab.CreateMergeRequestNoteOptions{
		Body: &note,
	}
	_, _, err := c.client.Notes.CreateMergeRequestNote(projectID, mrID, opts)
	if err != nil {
		return fmt.Errorf("failed to create merge request note: %w", err)
	}
	return nil
}

const commitStatusName = "MR Conform"

// SetCommitStatus posts the conformity result as a commit status. GitLab
// attaches a status posted without a pipeline ID to the newest pipeline for
// the sha, so if another tool creates a pipeline between our "failed" and
// "success" posts, the two land on different pipelines and the MR pipeline
// stays red with no way to retry. To prevent that, any pipeline that already
// carries one of our statuses gets the update; only the first post for a sha
// lets GitLab pick the pipeline.
func (c *Client) SetCommitStatus(projectID interface{}, sha, state, description string) error {
	pipelineIDs, err := c.findCommitStatusPipelines(projectID, sha)
	if err != nil {
		return fmt.Errorf("failed to list commit statuses: %w", err)
	}

	opts := &gitlab.SetCommitStatusOptions{
		State:       gitlab.BuildStateValue(state),
		Description: &description,
		Name:        gitlab.Ptr(commitStatusName),
	}

	if len(pipelineIDs) == 0 {
		if _, _, err := c.client.Commits.SetCommitStatus(projectID, sha, opts); err != nil {
			return fmt.Errorf("failed to set commit status: %w", err)
		}
		return nil
	}

	for _, pipelineID := range pipelineIDs {
		opts.PipelineID = gitlab.Ptr(pipelineID)
		if _, _, err := c.client.Commits.SetCommitStatus(projectID, sha, opts); err != nil {
			return fmt.Errorf("failed to set commit status on pipeline %d: %w", pipelineID, err)
		}
	}
	return nil
}

func (c *Client) findCommitStatusPipelines(projectID interface{}, sha string) ([]int64, error) {
	opt := &gitlab.GetCommitStatusesOptions{
		Name:        gitlab.Ptr(commitStatusName),
		All:         gitlab.Ptr(true),
		ListOptions: gitlab.ListOptions{PerPage: 100},
	}

	var pipelineIDs []int64
	seen := make(map[int64]bool)
	for {
		statuses, resp, err := c.client.Commits.GetCommitStatuses(projectID, sha, opt)
		if err != nil {
			return nil, err
		}
		for _, status := range statuses {
			if status.PipelineID != 0 && !seen[status.PipelineID] {
				seen[status.PipelineID] = true
				pipelineIDs = append(pipelineIDs, status.PipelineID)
			}
		}
		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}
	return pipelineIDs, nil
}

func (c *Client) GetConfigFile(projectID interface{}) (*gitlab.File, error) {
	// Check default branch
	cP, _, err := c.client.Projects.GetProject(projectID, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get repository info: %w", err)
	}
	cfg, _, err := c.client.RepositoryFiles.GetFile(projectID, ".mr-conform.yaml", &gitlab.GetFileOptions{
		Ref: &cP.DefaultBranch,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to config file: %w", err)
	}
	return cfg, nil
}

func (c *Client) getAllDiscussions(projectID interface{}, mrID int64) ([]*gitlab.Discussion, error) {
	var allDiscussions []*gitlab.Discussion
	opt := &gitlab.ListMergeRequestDiscussionsOptions{
		ListOptions: gitlab.ListOptions{
			PerPage: 100,
		},
	}
	for {
		discussions, resp, err := c.client.Discussions.ListMergeRequestDiscussions(projectID, mrID, opt)
		if err != nil {
			return nil, fmt.Errorf("failed to list discussions: %w", err)
		}

		allDiscussions = append(allDiscussions, discussions...)

		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}

	return allDiscussions, nil
}

func (c *Client) getAllNotes(projectID interface{}, mrID int64) ([]*gitlab.Note, error) {
	var allNotes []*gitlab.Note
	opt := &gitlab.ListMergeRequestNotesOptions{ListOptions: gitlab.ListOptions{PerPage: 100}}

	for {
		notes, resp, err := c.client.Notes.ListMergeRequestNotes(projectID, mrID, opt)
		if err != nil {
			return nil, fmt.Errorf("failed to list notes: %w", err)
		}

		allNotes = append(allNotes, notes...)

		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}

	return allNotes, nil
}

func (c *Client) GetAllDiffsPaths(projectID interface{}, mrID int64) ([]string, error) {
	var allDiffs []*gitlab.MergeRequestDiff
	opt := &gitlab.ListMergeRequestDiffsOptions{ListOptions: gitlab.ListOptions{PerPage: 20}}

	for {
		diffs, resp, err := c.client.MergeRequests.ListMergeRequestDiffs(projectID, mrID, opt)
		if err != nil {
			return nil, fmt.Errorf("failed to list diffs: %w", err)
		}

		allDiffs = append(allDiffs, diffs...)

		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}

	var allPaths []string

	for _, diff := range allDiffs {
		if diff.DeletedFile {
			allPaths = append(allPaths, diff.OldPath)
		} else {
			allPaths = append(allPaths, diff.NewPath)
		}
	}

	return allPaths, nil
}

var codeownersFileLocations = []string{
	"CODEOWNERS",
	"docs/CODEOWNERS",
	".gitlab/CODEOWNERS",
}

func (c *Client) GetCodeownersFile(projectID interface{}) (*gitlab.File, error) {
	// Check default branch
	cP, _, err := c.client.Projects.GetProject(projectID, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to get repository info: %w", err)
	}

	for _, path := range codeownersFileLocations {
		co, _, err := c.client.RepositoryFiles.GetFile(projectID, path, &gitlab.GetFileOptions{
			Ref: &cP.DefaultBranch,
		})
		if err == nil {
			return co, nil
		}
		if !errors.Is(err, gitlab.ErrNotFound) {
			return nil, fmt.Errorf("failed to get CODEOWNERS file %q: %w", path, err)
		}
	}

	return nil, fmt.Errorf("CODEOWNERS file not found in any standard location: %s", strings.Join(codeownersFileLocations, ", "))
}
func (c *Client) ListProjectMembers(projectID interface{}) ([]*gitlab.ProjectMember, error) {
	var allMembers []*gitlab.ProjectMember
	opt := &gitlab.ListProjectMembersOptions{ListOptions: gitlab.ListOptions{PerPage: 20}}

	for {
		members, resp, err := c.client.ProjectMembers.ListAllProjectMembers(projectID, opt)
		if err != nil {
			return nil, fmt.Errorf("failed to list project members: %w", err)
		}

		allMembers = append(allMembers, members...)

		if resp.NextPage == 0 {
			break
		}
		opt.Page = resp.NextPage
	}

	var activeMembers []*gitlab.ProjectMember
	now := time.Now()

	for _, member := range allMembers {
		if member.State == "active" && (member.ExpiresAt == nil || time.Time(*member.ExpiresAt).After(now)) {
			activeMembers = append(activeMembers, member)
		}
	}

	return activeMembers, nil
}
