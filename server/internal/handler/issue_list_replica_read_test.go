package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/dbreader"
	"github.com/multica-ai/multica/server/internal/testutil"
)

// statementRecordingReplica stands in for a replica on the test database and
// records every statement run on it, directly or in a transaction begun on it.
type statementRecordingReplica struct {
	*pgxpool.Pool
	mu         sync.Mutex
	statements []string
}

func (p *statementRecordingReplica) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	p.record(sql)
	return p.Pool.Query(ctx, sql, args...)
}

func (p *statementRecordingReplica) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	p.record(sql)
	return p.Pool.QueryRow(ctx, sql, args...)
}

func (p *statementRecordingReplica) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := p.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return &statementRecordingTx{Tx: tx, replica: p}, nil
}

func (p *statementRecordingReplica) record(sql string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.statements = append(p.statements, sql)
}

func (p *statementRecordingReplica) ran() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.statements)
}

type statementRecordingTx struct {
	pgx.Tx
	replica *statementRecordingReplica
}

func (tx *statementRecordingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	tx.replica.record(sql)
	return tx.Tx.Query(ctx, sql, args...)
}

func (tx *statementRecordingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	tx.replica.record(sql)
	return tx.Tx.QueryRow(ctx, sql, args...)
}

type readRouteRecorder struct {
	mu     sync.Mutex
	routes []string
}

func (r *readRouteRecorder) RecordReadRoute(business, role, _ string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routes = append(r.routes, business+"/"+role)
}

// The issue list page and count, the table facets, and issue search read the
// replica when one is configured, and still answer from primary when it is
// unreachable. The list and search blocker projections follow them to the
// replica. Access reads stay on primary either way.
func TestIssueListFacetsAndSearchReadFromReplica(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	token := fmt.Sprintf("replicaissueread%d", time.Now().UnixNano())
	projectID := dbfx.Project(t, "Replica issue reads "+token)
	labelID := dbfx.Insert(t, "issue_label", testutil.Cols{
		"workspace_id":  testWorkspaceID,
		"name":          "replica-" + token,
		"color":         "#000000",
		"resource_type": "issue",
	})
	issueIDs := make([]string, 0, 3)
	for i, status := range []string{"todo", "todo", "in_progress"} {
		issueID := dbfx.Issue(t, fmt.Sprintf("%s issue %d", token, i), testutil.Cols{
			"project_id": projectID,
			"status":     status,
		})
		issueIDs = append(issueIDs, issueID)
	}
	dbfx.Exec(t, `INSERT INTO issue_to_label (issue_id, label_id) VALUES ($1, $2)`, issueIDs[0], labelID)

	unreachable, err := pgxpool.New(context.Background(), "postgres://multica:multica@127.0.0.1:1/multica?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatalf("create unreachable pool: %v", err)
	}
	t.Cleanup(unreachable.Close)

	reads := []struct {
		name     string
		business string
		// statement identifies the read's own SQL among those run on the replica.
		statement string
		// blockers marks a read whose response carries blocked_by, read
		// after the page.
		blockers bool
		call     func(t *testing.T, h *Handler)
	}{
		{
			name:      "issue list",
			business:  "issue_list",
			statement: "SELECT COUNT(*) FROM issue i WHERE",
			blockers:  true,
			call: func(t *testing.T, h *Handler) {
				path := "/api/issues?workspace_id=" + testWorkspaceID + "&project_id=" + projectID + "&limit=2"
				var page struct {
					Issues []IssueResponse `json:"issues"`
					Total  int             `json:"total"`
				}
				testutil.Call(t, h.ListIssues, newRequest(http.MethodGet, path, nil)).Want(http.StatusOK).JSON(&page)
				if page.Total != 3 || len(page.Issues) != 2 {
					t.Fatalf("page = %d issues of total %d, want 2 of 3", len(page.Issues), page.Total)
				}
			},
		},
		{
			name:      "table facets",
			business:  "issue_table_facets",
			statement: "GROUP BY GROUPING SETS",
			call: func(t *testing.T, h *Handler) {
				var response issueTableFacetsResponse
				testutil.Call(t, h.ListIssueTableFacets, newRequest(http.MethodPost, "/api/issues/table/facets", issueTableFacetsRequest{
					Query:  issueTableQuerySpec{Scope: issueTableScope{Kind: "project", ProjectID: projectID}},
					Facets: []issueTableFacetSpec{{Kind: "status"}, {Kind: "label"}},
				})).Want(http.StatusOK).JSON(&response)
				counts := map[string]map[string]int64{}
				for _, facet := range response.Facets {
					counts[facet.Kind] = map[string]int64{}
					for _, value := range facet.Values {
						counts[facet.Kind][value.Key] = value.Count
					}
				}
				if response.Total != 3 || counts["status"]["todo"] != 2 || counts["status"]["in_progress"] != 1 || counts["label"][labelID] != 1 {
					t.Fatalf("facets = total %d, counts %v; want 3 issues, 2 todo, 1 in progress, 1 labeled", response.Total, counts)
				}
			},
		},
		{
			name:      "search",
			business:  "issue_search",
			statement: "WITH issue_matches AS",
			blockers:  true,
			call: func(t *testing.T, h *Handler) {
				params := url.Values{"q": {token}, "project_id": {projectID}}
				var response struct {
					Issues []SearchIssueResponse `json:"issues"`
				}
				testutil.Call(t, h.SearchIssues, newRequest(http.MethodGet, "/api/issues/search?"+params.Encode(), nil)).Want(http.StatusOK).JSON(&response)
				if len(response.Issues) != 3 {
					t.Fatalf("search returned %d issues, want 3", len(response.Issues))
				}
			},
		},
	}

	for _, read := range reads {
		t.Run(read.name, func(t *testing.T) {
			t.Run("replica", func(t *testing.T) {
				replica := &statementRecordingReplica{Pool: testPool}
				recorder := &readRouteRecorder{}
				h := *testHandler
				h.ReadSelector = dbreader.New(h.Queries, replica, recorder)
				read.call(t, &h)

				ran := replica.ran()
				if !slices.ContainsFunc(ran, func(sql string) bool { return strings.Contains(sql, read.statement) }) {
					t.Errorf("%q did not run on the replica; replica ran %q", read.statement, ran)
				}
				for _, sql := range ran {
					if read.blockers && strings.HasPrefix(sql, "-- name: ListIssueBlockers ") {
						continue
					}
					if strings.HasPrefix(sql, "-- name: ") {
						t.Errorf("generated query ran on the replica: %.80s", sql)
					}
				}
				want := []string{read.business + "/replica"}
				if read.blockers {
					want = append(want, "issue_blockers/replica")
				}
				if !slices.Equal(recorder.routes, want) {
					t.Errorf("routes = %v, want %v", recorder.routes, want)
				}
			})
			t.Run("unreachable replica", func(t *testing.T) {
				recorder := &readRouteRecorder{}
				h := *testHandler
				h.ReadSelector = dbreader.New(h.Queries, unreachable, recorder)
				read.call(t, &h)

				// The page's connection failure opens the circuit, so the
				// blocker read goes straight to primary.
				want := []string{read.business + "/replica", read.business + "/primary"}
				if read.blockers {
					want = append(want, "issue_blockers/primary")
				}
				if !slices.Equal(recorder.routes, want) {
					t.Errorf("routes = %v, want %v", recorder.routes, want)
				}
			})
		})
	}
}

// include_total=false and omit_body=1 each drop one part of the list read and
// nothing else: filters still apply to the real columns.
func TestIssueListOptionalReads(t *testing.T) {
	if testHandler == nil || testPool == nil {
		t.Skip("database not available")
	}
	projectID := dbfx.Project(t, fmt.Sprintf("Optional list reads %d", time.Now().UnixNano()))
	const propertyID = "7f0f4a52-5c2f-4f0a-9a53-0a4f6f0f8a11"
	matching := dbfx.Issue(t, "matching", testutil.Cols{
		"project_id": projectID, "metadata": `{"lane":"fast"}`, "properties": `{"` + propertyID + `":"yes"}`,
	})
	dbfx.Issue(t, "other", testutil.Cols{"project_id": projectID})
	metadata := "&metadata=" + url.QueryEscape(`{"lane":"fast"}`)
	properties := "&properties=" + url.QueryEscape(`{"`+propertyID+`":["yes"]}`)

	for _, tc := range []struct {
		name, query      string
		issues, total    int
		counted, hasBody bool
	}{
		{"default", "", 2, 2, true, true},
		{"include_total=true", "&include_total=true", 2, 2, true, true},
		{"no total", "&include_total=false", 2, 0, false, true},
		{"no body", "&omit_body=1", 2, 2, true, false},
		{"no body, filtered by metadata", "&omit_body=1" + metadata, 1, 1, true, false},
		{"no body, filtered by property", "&omit_body=1" + properties, 1, 1, true, false},
		{"neither", "&omit_body=1&include_total=false" + metadata, 1, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			replica := &statementRecordingReplica{Pool: testPool}
			h := *testHandler
			h.ReadSelector = dbreader.New(h.Queries, replica, &readRouteRecorder{})
			var page struct {
				Issues []map[string]any `json:"issues"`
				Total  *int             `json:"total"`
			}
			testutil.Call(t, h.ListIssues, newRequest(http.MethodGet, "/api/issues?workspace_id="+testWorkspaceID+"&project_id="+projectID+tc.query, nil)).Want(http.StatusOK).JSON(&page)
			if len(page.Issues) != tc.issues || page.Total == nil || *page.Total != tc.total {
				t.Fatalf("got %d issues, total %v; want %d of %d", len(page.Issues), page.Total, tc.issues, tc.total)
			}
			if counted := slices.ContainsFunc(replica.ran(), func(sql string) bool { return strings.Contains(sql, "COUNT(*)") }); counted != tc.counted {
				t.Errorf("counted = %v, want %v", counted, tc.counted)
			}
			for _, issue := range page.Issues {
				metadata, _ := issue["metadata"].(map[string]any)
				properties, _ := issue["properties"].(map[string]any)
				if metadata == nil || properties == nil || issue["title"] == "" {
					t.Errorf("issue lost a required key: %+v", issue)
				}
				wantKeys := 0
				if tc.hasBody && issue["id"] == matching {
					wantKeys = 1
				}
				if len(metadata) != wantKeys || len(properties) != wantKeys {
					t.Errorf("issue %v: metadata %v, properties %v; want %d keys in each", issue["title"], metadata, properties, wantKeys)
				}
			}
		})
	}
}
