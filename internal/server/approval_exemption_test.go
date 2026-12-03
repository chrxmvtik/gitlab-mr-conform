package server

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"gitlab-mr-conformity-bot/internal/config"
	"gitlab-mr-conformity-bot/internal/conformity"
	"gitlab-mr-conformity-bot/internal/gitlab"
	"gitlab-mr-conformity-bot/pkg/logger"
)

func TestWebhookApprovalExemptionUsesMRAuthor(t *testing.T) {
	tests := []struct {
		name       string
		author     int
		actor      int
		branch     string
		wantStatus string
	}{
		{name: "trusted author and different actor", author: 42, actor: 99, branch: "feature/update", wantStatus: "success"},
		{name: "trusted actor and different author", author: 99, actor: 42, branch: "feature/update", wantStatus: "failed"},
		{name: "trusted author with invalid branch", author: 42, actor: 99, branch: "invalid", wantStatus: "failed"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoConfig := `rules:
  approvals:
    enabled: true
    min_count: 1
    exempt_author_ids: [42]
  branch:
    enabled: true
    allowed_prefixes: [feature/]
`
			var status, discussion string
			var resolved *bool
			mux := http.NewServeMux()
			mux.HandleFunc("/api/v4/projects/1", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"id":1,"default_branch":"main"}`)
			})
			mux.HandleFunc("/api/v4/projects/1/repository/files/.mr-conform.yaml", func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]string{"content": base64.StdEncoding.EncodeToString([]byte(repoConfig))})
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `{"iid":2,"author":{"id":%d},"source_branch":%q}`, tt.author, tt.branch)
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2/notes", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `[]`)
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2/commits", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `[]`)
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2/discussions", func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					fmt.Fprint(w, `[]`)
					return
				}
				var body struct {
					Body string `json:"body"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode discussion: %v", err)
				}
				discussion = body.Body
				fmt.Fprint(w, `{"id":"discussion"}`)
			})
			mux.HandleFunc("/api/v4/projects/1/merge_requests/2/discussions/discussion", func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					Resolved *bool `json:"resolved"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode resolution: %v", err)
				}
				resolved = body.Resolved
				fmt.Fprint(w, `{}`)
			})
			mux.HandleFunc("/api/v4/projects/1/repository/commits/abc/statuses", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `[]`)
			})
			mux.HandleFunc("/api/v4/projects/1/statuses/abc", func(w http.ResponseWriter, r *http.Request) {
				var body struct {
					State string `json:"state"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Errorf("decode status: %v", err)
				}
				status = body.State
				fmt.Fprint(w, `{"id":1}`)
			})
			api := httptest.NewServer(mux)
			defer api.Close()
			client, err := gitlab.NewClient("test-token", api.URL, false)
			if err != nil {
				t.Fatal(err)
			}
			log := logger.New()
			cfg := &config.Config{}
			checker := conformity.NewChecker(cfg.Rules, client, log, cfg.Integrations)
			server := NewServer(cfg, client, checker, nil, log, nil)
			payload := fmt.Sprintf(`{"object_kind":"merge_request","user":{"id":%d},"project":{"id":1},"object_attributes":{"iid":2,"action":"update","last_commit":{"id":"abc"}}}`, tt.actor)
			req := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(payload))
			req.Header.Set("X-Gitlab-Event", "Merge Request Hook")
			recorder := httptest.NewRecorder()
			server.Router().ServeHTTP(recorder, req)
			if recorder.Code != http.StatusOK {
				t.Fatalf("webhook returned %d: %s", recorder.Code, recorder.Body.String())
			}
			var response struct {
				Passed bool `json:"passed"`
			}
			if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			wantPassed := tt.wantStatus == "success"
			if response.Passed != wantPassed || status != tt.wantStatus || resolved == nil || *resolved != wantPassed {
				t.Errorf("passed=%t, status=%q, resolved=%v; want passed=%t, status=%q", response.Passed, status, resolved, wantPassed, tt.wantStatus)
			}
			wantSummary := "All conformity checks passed"
			if !wantPassed {
				if tt.author == 42 {
					wantSummary = "Branch Naming"
				} else {
					wantSummary = "Approvals Required"
				}
			}
			if !strings.Contains(discussion, wantSummary) {
				t.Errorf("discussion missing %q: %s", wantSummary, discussion)
			}
		})
	}
}
