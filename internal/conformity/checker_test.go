package conformity

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitlab-mr-conformity-bot/internal/config"
	"gitlab-mr-conformity-bot/internal/gitlab"
	"gitlab-mr-conformity-bot/pkg/logger"
)

func TestCheckMergeRequestApprovalExemptions(t *testing.T) {
	tests := []struct {
		name        string
		configIDs   string
		author      string
		branch      string
		noConfig    bool
		noDefaults  bool
		wantFailure []string
	}{
		{name: "matching author", configIDs: "[42, 43]", author: `{"id":42}`, branch: "feature/update"},
		{name: "different author", configIDs: "[42]", author: `{"id":43}`, branch: "feature/update", wantFailure: []string{"Approvals Required"}},
		{name: "absent IDs override defaults", author: `{"id":42}`, branch: "feature/update", wantFailure: []string{"Approvals Required"}},
		{name: "empty IDs override defaults", configIDs: "[]", author: `{"id":42}`, branch: "feature/update", wantFailure: []string{"Approvals Required"}},
		{name: "missing author", configIDs: "[0, 42]", author: "null", branch: "feature/update", wantFailure: []string{"Approvals Required"}},
		{name: "missing author ID", configIDs: "[0, 42]", author: `{}`, branch: "feature/update", wantFailure: []string{"Approvals Required"}},
		{name: "other rule still fails", configIDs: "[42]", author: `{"id":42}`, branch: "invalid", wantFailure: []string{"Branch Naming"}},
		{name: "non-exempt author fails both rules", configIDs: "[42]", author: `{"id":43}`, branch: "invalid", wantFailure: []string{"Branch Naming", "Approvals Required"}},
		{name: "default config still applies", noConfig: true, author: `{"id":42}`, branch: "feature/update"},
		{name: "no configured IDs", noConfig: true, noDefaults: true, author: `{"id":42}`, branch: "feature/update", wantFailure: []string{"Approvals Required"}},
	}

	for _, codeowners := range []bool{false, true} {
		mode := "count"
		if codeowners {
			mode = "codeowners"
		}
		for _, tt := range tests {
			t.Run(mode+"/"+tt.name, func(t *testing.T) {
				repoConfig := fmt.Sprintf("rules:\n  approvals:\n    enabled: true\n    min_count: 1\n    exclude_creator_from_count: true\n    use_codeowners: %t\n", codeowners)
				if tt.configIDs != "" {
					repoConfig += "    exempt_author_ids: " + tt.configIDs + "\n"
				}
				repoConfig += "  branch:\n    enabled: true\n    allowed_prefixes: [feature/]\n"

				mux := http.NewServeMux()
				mux.HandleFunc("/api/v4/projects/1", func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `{"id":1,"default_branch":"main"}`)
				})
				mux.HandleFunc("/api/v4/projects/1/repository/files/.mr-conform.yaml", func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("ref") != "main" {
						t.Errorf("config ref = %q, want default branch main", r.URL.Query().Get("ref"))
					}
					if tt.noConfig {
						http.NotFound(w, r)
						return
					}
					json.NewEncoder(w).Encode(map[string]string{"content": base64.StdEncoding.EncodeToString([]byte(repoConfig))})
				})
				mux.HandleFunc("/api/v4/projects/1/merge_requests/2", func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprintf(w, `{"iid":2,"author":%s,"source_branch":%q}`, tt.author, tt.branch)
				})
				mux.HandleFunc("/api/v4/projects/1/merge_requests/2/notes", func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `[]`)
				})
				mux.HandleFunc("/api/v4/projects/1/merge_requests/2/commits", func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `[]`)
				})
				mux.HandleFunc("/api/v4/projects/1/members/all", func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `[]`)
				})
				mux.HandleFunc("/api/v4/projects/1/repository/files/.gitlab/CODEOWNERS", func(w http.ResponseWriter, r *http.Request) {
					http.NotFound(w, r)
				})

				server := httptest.NewServer(mux)
				defer server.Close()
				client, err := gitlab.NewClient("test-token", server.URL, false)
				if err != nil {
					t.Fatal(err)
				}
				defaultConfig := config.RulesConfig{
					Approvals: config.ApprovalsConfig{Enabled: true, MinCount: 1, UseCodeowners: codeowners, ExcludeCreatorFromCount: true, ExemptAuthorIDs: []int64{42}},
					Branch:    config.BranchConfig{Enabled: true, AllowedPrefixes: []string{"feature/"}},
				}
				if tt.noDefaults {
					defaultConfig.Approvals.ExemptAuthorIDs = nil
				}
				checker := NewChecker(defaultConfig, client, logger.New(), config.IntegrationsConfig{})
				result, err := checker.CheckMergeRequest(1, 2)
				if err != nil {
					t.Fatalf("CheckMergeRequest: %v", err)
				}
				// CODEOWNERS is 404 in codeowners mode, so the approvals rule is skipped.
				wantFailure := tt.wantFailure
				if codeowners {
					wantFailure = filterRuleFailures(wantFailure, "Approvals Required")
				}
				if result.Passed != (len(wantFailure) == 0) || len(result.Failures) != len(wantFailure) {
					t.Fatalf("unexpected result: %+v", result)
				}
				for i, name := range wantFailure {
					if result.Failures[i].RuleName != name || !strings.Contains(result.Summary, name) {
						t.Errorf("expected failure %q in result and summary: %+v", name, result)
					}
				}
				if result.Passed && !strings.Contains(result.Summary, "All conformity checks passed") {
					t.Errorf("expected success summary: %s", result.Summary)
				}
			})
		}
	}
}

// filterRuleFailures returns names with the given rule name removed.
func filterRuleFailures(names []string, exclude string) []string {
	var out []string
	for _, n := range names {
		if n != exclude {
			out = append(out, n)
		}
	}
	return out
}

// buildDiffs renders a JSON array of merge request diffs with the given new paths.
func buildDiffs(paths []string) string {
	if len(paths) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.WriteString("[")
	for i, p := range paths {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"new_path":%q}`, p)
	}
	b.WriteString("]")
	return b.String()
}

// buildMembers renders a JSON array of active project members with the given usernames.
func buildMembers(usernames []string) string {
	if len(usernames) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.WriteString("[")
	for i, u := range usernames {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"id":%d,"username":%q,"state":"active","access_level":40}`, 100+i, u)
	}
	b.WriteString("]")
	return b.String()
}

// buildNotes renders a JSON array of system approval notes from the given usernames.
func buildNotes(approvals []string) string {
	if len(approvals) == 0 {
		return "[]"
	}
	var b strings.Builder
	b.WriteString("[")
	for i, u := range approvals {
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"id":%d,"system":true,"body":"approved this merge request","author":{"id":%d,"username":%q}}`, 1000+i, 100+i, u)
	}
	b.WriteString("]")
	return b.String()
}

// TestCheckMergeRequestCodeowners covers the CODEOWNERS rule's fail-open
// (file missing) and fail-closed (no matching pattern) behavior.
func TestCheckMergeRequestCodeowners(t *testing.T) {
	tests := []struct {
		name        string
		codeowners  string // empty means the file is not found (404)
		diffs       []string
		members     []string
		approvals   []string
		wantFailure []string
	}{
		{
			name:       "codeowners missing skips check",
			codeowners: "",
			diffs:      []string{"main.go"},
			members:    []string{"alice"},
		},
		{
			name:        "no matching pattern fails",
			codeowners:  "*.md @alice\n",
			diffs:       []string{"main.go"},
			members:     []string{"alice"},
			wantFailure: []string{"Approvals Required"},
		},
		{
			name:       "matching pattern owner approved passes",
			codeowners: "*.go @alice\n",
			diffs:      []string{"main.go"},
			members:    []string{"alice"},
			approvals:  []string{"alice"},
		},
		{
			name:        "matching pattern owner not approved fails",
			codeowners:  "*.go @alice\n",
			diffs:       []string{"main.go"},
			members:     []string{"alice"},
			wantFailure: []string{"Approvals Required"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoConfig := "rules:\n  approvals:\n    enabled: true\n    min_count: 1\n    use_codeowners: true\n"

			mux := http.NewServeMux()
			mux.HandleFunc("/api/v4/projects/1", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"id":1,"default_branch":"main"}`)
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"iid":2,"author":{"id":42,"username":"bob"},"source_branch":"feature/update"}`)
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2/notes", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, buildNotes(tt.approvals))
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2/commits", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `[]`)
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2/diffs", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, buildDiffs(tt.diffs))
			})
			mux.HandleFunc("/api/v4/projects/1/members/all", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, buildMembers(tt.members))
			})
			// Prefix handler: the gitlab client URL-escapes the file name, so
			// dispatch on the decoded r.URL.Path.
			mux.HandleFunc("/api/v4/projects/1/repository/files/", func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v4/projects/1/repository/files/.mr-conform.yaml":
					json.NewEncoder(w).Encode(map[string]string{"content": base64.StdEncoding.EncodeToString([]byte(repoConfig))})
				case "/api/v4/projects/1/repository/files/.gitlab/CODEOWNERS":
					if tt.codeowners == "" {
						http.NotFound(w, r)
						return
					}
					json.NewEncoder(w).Encode(map[string]string{"content": base64.StdEncoding.EncodeToString([]byte(tt.codeowners))})
				default:
					http.NotFound(w, r)
				}
			})

			server := httptest.NewServer(mux)
			defer server.Close()
			client, err := gitlab.NewClient("test-token", server.URL, false)
			if err != nil {
				t.Fatal(err)
			}
			defaultConfig := config.RulesConfig{
				Approvals: config.ApprovalsConfig{Enabled: true, MinCount: 1, UseCodeowners: true, ExcludeCreatorFromCount: true},
			}
			checker := NewChecker(defaultConfig, client, logger.New(), config.IntegrationsConfig{})
			result, err := checker.CheckMergeRequest(1, 2)
			if err != nil {
				t.Fatalf("CheckMergeRequest: %v", err)
			}
			if result.Passed != (len(tt.wantFailure) == 0) || len(result.Failures) != len(tt.wantFailure) {
				t.Fatalf("unexpected result: %+v", result)
			}
			for i, name := range tt.wantFailure {
				if result.Failures[i].RuleName != name {
					t.Errorf("expected failure %q, got %q: %+v", name, result.Failures[i].RuleName, result)
				}
			}
		})
	}
}
