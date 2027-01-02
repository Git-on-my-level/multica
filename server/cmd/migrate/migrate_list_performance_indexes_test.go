package main

import (
	"math/rand/v2"
	"os"
	"regexp"
	"strings"
	"testing"
)

// Migrations 9047-9049 run through the runner on copies of the real tables:
// each index is built, valid, chosen for the read it was added for, and gone
// again after the rollback.
func TestListPerformanceIndexesServeTheirReads(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	schema := createScratchSchema(t, ctx, openTestPool(t), "migrate_list_performance_")
	pool := openTestPoolWithSearchPath(t, schema+", public")
	for _, stmt := range []string{
		"CREATE TABLE workspace (LIKE public.workspace INCLUDING ALL)",
		"CREATE TABLE issue (LIKE public.issue INCLUDING DEFAULTS)",
		"ALTER TABLE issue ADD PRIMARY KEY (id)",
		"CREATE INDEX ON issue (workspace_id, parent_issue_id)",
		"CREATE INDEX idx_issue_properties_gin ON issue USING gin (properties jsonb_path_ops)",
		"CREATE TABLE issue_wakeup (LIKE public.issue_wakeup INCLUDING ALL)",
		"CREATE TABLE agent_task_queue (LIKE public.agent_task_queue INCLUDING DEFAULTS)",
		"ALTER TABLE agent_task_queue ADD PRIMARY KEY (id)",
		"CREATE INDEX idx_agent_task_queue_issue_id_keyset ON agent_task_queue (issue_id, id)",
		`INSERT INTO workspace (id, name, slug, issue_prefix) VALUES (md5('workspace')::uuid, 'w', 'w', 'W')`,
		// 20,000 issues; 1 in 100 is an open staged sub-issue, 1 in 200 carries
		// the property looked up below. Ten issues own 2,000 runs each.
		`INSERT INTO issue (id, workspace_id, number, title, status, priority, creator_type, creator_id, position, parent_issue_id, stage, properties)
		 SELECT md5('issue-' || n)::uuid, md5('workspace')::uuid, n, 'issue', CASE WHEN n % 50 = 0 THEN 'done' ELSE 'todo' END,
		        'none', 'member', md5('user')::uuid, n,
		        CASE WHEN n % 50 < 2 AND n >= 50 THEN md5('issue-' || n / 1000)::uuid END, CASE WHEN n % 50 < 2 AND n >= 50 THEN 1 END,
		        CASE WHEN n % 200 = 0 THEN '{"wanted": 1}' ELSE '{"other": 1}' END::jsonb
		 FROM generate_series(0, 19999) n`,
		`INSERT INTO agent_task_queue (id, agent_id, issue_id, status, created_at)
		 SELECT md5('task-' || n)::uuid, md5('agent')::uuid, md5('issue-' || n % 10)::uuid, 'completed', now() - n * interval '1 second'
		 FROM generate_series(1, 20000) n`,
		"ANALYZE workspace, issue, issue_wakeup, agent_task_queue",
	} {
		if _, err := pool.Exec(ctx, stmt); err != nil {
			t.Fatalf("fixture: %v\n%s", err, stmt)
		}
	}

	versions := []string{"9047_agent_task_queue_issue_created_idx", "9048_issue_properties_ops_idx", "9049_issue_staged_open_idx"}
	indexes := []string{"idx_agent_task_queue_issue_created", "idx_issue_properties_ops", "idx_issue_staged_open"}
	migrate := func(direction string, files []string) {
		t.Helper()
		if err := runMigrations(ctx, pool, runOptions{
			Direction:             direction,
			Files:                 files,
			SchemaMigrationsTable: schema + ".schema_migrations",
			AdvisoryLockKey:       int64(rand.Uint64()&0x7fffffffffffffff) | 1,
			Hooks:                 hooksForDirection(direction),
			Conditions:            conditionsForDirection(direction),
		}); err != nil {
			t.Fatalf("%s: %v", direction, err)
		}
	}
	migrate("up", realMigrationFiles(t, versions, "up"))
	for _, index := range indexes {
		assertIndexValidity(t, pool, schema, index, true)
	}

	source, err := os.ReadFile("../../internal/service/issue_blocker.go")
	if err != nil {
		t.Fatal(err)
	}
	backfill := regexp.MustCompile("(?s)`(SELECT i.workspace_id,i.id FROM issue i.*?LIMIT 100)`").FindSubmatch(source)
	if backfill == nil {
		t.Fatal("the backfill query moved; point this test at it")
	}
	page := strings.NewReplacer(
		"sqlc.arg(root_issue_id)", "md5('issue-1')::uuid", "sqlc.arg(workspace_id)", "md5('workspace')::uuid",
		"@include_descendants", "false", "sqlc.arg(active_only)", "false", "sqlc.arg(page_limit)", "51",
		"sqlc.arg(before_created_at)", "'infinity'", "sqlc.arg(before_id)", "md5('any')", "sqlc.embed(atq)", "atq.*",
	)
	for name, tc := range map[string]struct{ query, index string }{
		"run page":          {page.Replace(readNamedQuery(t, "agent.sql", "ListIssueTaskPage :many")), indexes[0]},
		"timeline run page": {page.Replace(readNamedQuery(t, "agent.sql", "ListIssueTimelineTaskPage :many")), indexes[0]},
		"property key":      {"SELECT id FROM issue WHERE properties ? 'wanted'", indexes[1]},
		"blocker backfill":  {string(backfill[1]), indexes[2]},
	} {
		if plan := explainPlan(t, ctx, pool, tc.query); !strings.Contains(plan, tc.index) {
			t.Errorf("%s does not use %s:\n%s", name, tc.index, plan)
		}
	}

	migrate("down", realMigrationFiles(t, reversed(versions), "down"))
	for _, index := range indexes {
		assertIndexExists(t, pool, schema, index, false)
	}
	assertIndexExists(t, pool, schema, "idx_issue_properties_gin", true)
}
