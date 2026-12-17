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
				// No CODEOWNERS file is served, so in codeowners mode the
				// approvals rule fails open and only other rules can fail.
				wantFailure := tt.wantFailure
				if codeowners {
					wantFailure = nil
					for _, name := range tt.wantFailure {
						if name != "Approvals Required" {
							wantFailure = append(wantFailure, name)
						}
					}
				}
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
				mux.HandleFunc("/api/v4/projects/1/repository/files/", func(w http.ResponseWriter, r *http.Request) {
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
				if result.Passed != (len(wantFailure) == 0) || len(result.Failures) != len(wantFailure) {
					t.Fatalf("unexpected result: %+v", result)
				}
				for i, name := range wantFailure {
					if result.Failures[i].RuleName != name || !strings.Contains(result.Summary, name) {
						t.Errorf("expected failure %q in result and summary: %+v", name, result)
					}
				}
				wantWarnings := 0
				if codeowners {
					wantWarnings = 1
				}
				if len(result.Warnings) != wantWarnings {
					t.Errorf("warnings = %q, want %d", result.Warnings, wantWarnings)
				}
				if codeowners && !strings.Contains(result.Summary, "CODEOWNERS could not be processed") {
					t.Errorf("expected CODEOWNERS warning in summary: %s", result.Summary)
				}
				if result.Passed && !strings.Contains(result.Summary, "All conformity checks passed") {
					t.Errorf("expected success summary: %s", result.Summary)
				}
			})
		}
	}
}

func TestCheckMergeRequestCodeownersWarnings(t *testing.T) {
	tests := []struct {
		name        string
		codeowners  string
		diffsStatus int
		wantWarning string
		wantFailure bool
	}{
		{name: "invalid entry", codeowners: "*.md @@notarole\n", diffsStatus: http.StatusOK, wantWarning: "Invalid CODEOWNERS entry: line 1"},
		{name: "diff paths unavailable", codeowners: "* @alice\n", diffsStatus: http.StatusNotFound, wantWarning: "CODEOWNERS could not be processed"},
		// Owners resolve, so approvals are still required; the invalid line
		// is only a warning and must not produce an empty error header.
		{name: "invalid entry with pending approvals", codeowners: "*.md @@notarole\n* @alice\n", diffsStatus: http.StatusOK, wantWarning: "Invalid CODEOWNERS entry: line 1", wantFailure: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoConfig := "rules:\n  approvals:\n    enabled: true\n    min_count: 1\n    use_codeowners: true\n"

			mux := http.NewServeMux()
			mux.HandleFunc("/api/v4/projects/1", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"id":1,"default_branch":"main"}`)
			})
			mux.HandleFunc("/api/v4/projects/1/repository/files/.mr-conform.yaml", func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]string{"content": base64.StdEncoding.EncodeToString([]byte(repoConfig))})
			})
			mux.HandleFunc("/api/v4/projects/1/repository/files/CODEOWNERS", func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]string{"content": base64.StdEncoding.EncodeToString([]byte(tt.codeowners))})
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"iid":2,"author":{"id":43},"source_branch":"feature/update"}`)
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2/diffs", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.diffsStatus)
				fmt.Fprint(w, `[{"new_path":"src/main.go"}]`)
			})
			for _, path := range []string{"notes", "commits"} {
				mux.HandleFunc("/api/v4/projects/1/merge_requests/2/"+path, func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `[]`)
				})
			}
			mux.HandleFunc("/api/v4/projects/1/members/all", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `[{"id":1,"username":"alice","access_level":30,"state":"active"}]`)
			})

			server := httptest.NewServer(mux)
			defer server.Close()
			client, err := gitlab.NewClient("test-token", server.URL, false)
			if err != nil {
				t.Fatal(err)
			}
			checker := NewChecker(config.RulesConfig{}, client, logger.New(), config.IntegrationsConfig{})
			result, err := checker.CheckMergeRequest(1, 2)
			if err != nil {
				t.Fatalf("CheckMergeRequest: %v", err)
			}

			if result.Passed == tt.wantFailure {
				t.Fatalf("passed = %v, want %v: %+v", result.Passed, !tt.wantFailure, result)
			}
			if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], tt.wantWarning) {
				t.Fatalf("warnings = %q, want one containing %q", result.Warnings, tt.wantWarning)
			}
			if !strings.Contains(result.Summary, tt.wantWarning) {
				t.Errorf("summary missing warning: %s", result.Summary)
			}
			if !tt.wantFailure && !strings.Contains(result.Summary, "All conformity checks passed") {
				t.Errorf("summary missing pass: %s", result.Summary)
			}
			if strings.Contains(result.Summary, "🚨") {
				t.Errorf("unexpected error header for parse errors already reported as warnings: %s", result.Summary)
			}
		})
	}
}

func TestCheckMergeRequestCodeownersOwnerWarnings(t *testing.T) {
	const codeownersFile = "* @srv-mr-bot @sru312 @@@uewqww @org/team @@maintainers\n"

	tests := []struct {
		name         string
		members      string
		wantWarnings []string
		wantPassed   bool
	}{
		{
			name:    "ignored owners reported per line",
			members: `[{"id":1,"username":"srv-mr-bot","access_level":30,"state":"active"}]`,
			wantWarnings: []string{
				"Invalid CODEOWNERS entry: line 1 (*): error parsing owners: invalid owners ignored: [@@@uewqww]",
				"CODEOWNERS owners ignored on line 1 (*): @sru312 (not an active project member), @org/team (groups are not supported), @@maintainers (no project member has this role)",
			},
		},
		{
			name:    "members unavailable",
			members: `[]`,
			wantWarnings: []string{
				"Invalid CODEOWNERS entry: line 1 (*): error parsing owners: invalid owners ignored: [@@@uewqww]",
				"Could not load project members (no active members returned), so CODEOWNERS owners could not be verified.",
			},
			// Nobody can approve, so the pattern must not block the MR.
			wantPassed: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoConfig := "rules:\n  approvals:\n    enabled: true\n    min_count: 1\n    use_codeowners: true\n"

			mux := http.NewServeMux()
			mux.HandleFunc("/api/v4/projects/1", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"id":1,"default_branch":"main"}`)
			})
			mux.HandleFunc("/api/v4/projects/1/repository/files/.mr-conform.yaml", func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]string{"content": base64.StdEncoding.EncodeToString([]byte(repoConfig))})
			})
			mux.HandleFunc("/api/v4/projects/1/repository/files/CODEOWNERS", func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]string{"content": base64.StdEncoding.EncodeToString([]byte(codeownersFile))})
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"iid":2,"author":{"id":43},"source_branch":"feature/update"}`)
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2/diffs", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `[{"new_path":"src/main.go"}]`)
			})
			for _, path := range []string{"notes", "commits"} {
				mux.HandleFunc("/api/v4/projects/1/merge_requests/2/"+path, func(w http.ResponseWriter, r *http.Request) {
					fmt.Fprint(w, `[]`)
				})
			}
			mux.HandleFunc("/api/v4/projects/1/members/all", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, tt.members)
			})

			server := httptest.NewServer(mux)
			defer server.Close()
			client, err := gitlab.NewClient("test-token", server.URL, false)
			if err != nil {
				t.Fatal(err)
			}
			checker := NewChecker(config.RulesConfig{}, client, logger.New(), config.IntegrationsConfig{})
			result, err := checker.CheckMergeRequest(1, 2)
			if err != nil {
				t.Fatalf("CheckMergeRequest: %v", err)
			}

			if fmt.Sprint(result.Warnings) != fmt.Sprint(tt.wantWarnings) {
				t.Errorf("warnings =\n%q\nwant\n%q", result.Warnings, tt.wantWarnings)
			}
			if strings.Contains(result.Summary, "🚨") {
				t.Errorf("CODEOWNERS problems must only appear as warnings: %s", result.Summary)
			}
			if result.Passed != tt.wantPassed {
				t.Errorf("passed = %v, want %v", result.Passed, tt.wantPassed)
			}
		})
	}
}
