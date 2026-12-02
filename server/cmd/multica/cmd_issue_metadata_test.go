package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"

	"github.com/multica-ai/multica/server/internal/cli"
)

// Tests for `multica issue metadata list` 404-degradation behavior, plus
// regression coverage that get / set / delete keep real error semantics so
// we don't lose signal when the user actually depends on the metadata
// endpoint working.
//
// Background: GitHub issue multica-ai/multica#3711 — on self-hosted
// backends that pre-date the per-issue metadata route, agent runtime
// bootstrap calls `multica issue metadata list <issue> --output json`
// best-effort and any non-zero exit was being escalated by the Hermes
// provider into a failed agent run. The fix is to treat a 404 from
// /api/issues/{id}/metadata as "this server has no metadata yet" and
// emit `{}` with exit 0 — but only for `list`, since get/set/delete on
// a missing endpoint really are operational failures the caller asked
// for.

const testIssueUUID = "11111111-1111-1111-1111-111111111111"

func newIssueMetadataListTestCmd() *cobra.Command {
	c := &cobra.Command{Use: "list"}
	c.Flags().String("output", "json", "")
	return c
}

func newIssueMetadataGetTestCmd() *cobra.Command {
	c := &cobra.Command{Use: "get"}
	c.Flags().String("output", "json", "")
	c.Flags().String("key", "", "")
	return c
}

func newIssueMetadataSetTestCmd() *cobra.Command {
	c := &cobra.Command{Use: "set"}
	c.Flags().String("output", "json", "")
	c.Flags().String("key", "", "")
	c.Flags().String("value", "", "")
	c.Flags().String("type", "", "")
	return c
}

func newIssueMetadataDeleteTestCmd() *cobra.Command {
	c := &cobra.Command{Use: "delete"}
	c.Flags().String("output", "json", "")
	c.Flags().String("key", "", "")
	c.Flags().String("expect-value", "", "")
	return c
}

// captureStdout used in this file is the (string, error) helper defined
// in cmd_skill_test.go.

// metadataTestServer wires a minimal fake backend that answers the
// resolveIssueRef GET on /api/issues/<id> and forwards every metadata
// request to the supplied handler. It returns the captured request paths
// in order so callers can assert routing.
func metadataTestServer(t *testing.T, metadataHandler http.HandlerFunc) (*httptest.Server, *[]string) {
	t.Helper()
	var paths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/"+testIssueUUID:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         testIssueUUID,
				"identifier": "MUL-1",
				"title":      "test issue",
			})
		case strings.HasPrefix(r.URL.Path, "/api/issues/"+testIssueUUID+"/metadata"):
			metadataHandler(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	t.Setenv("MULTICA_SERVER_URL", srv.URL)
	t.Setenv("MULTICA_WORKSPACE_ID", "ws-1")
	t.Setenv("MULTICA_TOKEN", "test-token")
	return srv, &paths
}

func TestRunIssueMetadataListDegradesOn404JSON(t *testing.T) {
	var hits int32
	_, paths := metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
	})

	cmd := newIssueMetadataListTestCmd()
	_ = cmd.Flags().Set("output", "json")

	out, runErr := captureStdout(t, func() error {
		return runIssueMetadataList(cmd, []string{testIssueUUID})
	})
	if runErr != nil {
		t.Fatalf("runIssueMetadataList returned error on 404, want nil: %v", runErr)
	}
	if got := strings.TrimSpace(out); got != "{}" {
		t.Fatalf("stdout = %q, want %q (empty JSON object on 404 degradation)", got, "{}")
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("metadata endpoint hits = %d, want 1; routing: %v", got, *paths)
	}
}

func TestRunIssueMetadataListDegradesOn404Table(t *testing.T) {
	_, _ = metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no such route", http.StatusNotFound)
	})

	cmd := newIssueMetadataListTestCmd()
	_ = cmd.Flags().Set("output", "table")

	out, runErr := captureStdout(t, func() error {
		return runIssueMetadataList(cmd, []string{testIssueUUID})
	})
	if runErr != nil {
		t.Fatalf("runIssueMetadataList returned error on 404 table mode: %v", runErr)
	}
	// Table mode prints headers even with zero rows; the important
	// invariant is just that exit is clean and the row table doesn't
	// surface a stack trace or error blob.
	if !strings.Contains(out, "KEY") {
		t.Fatalf("table output missing KEY header, got %q", out)
	}
	if strings.Contains(strings.ToLower(out), "error") || strings.Contains(out, "404") {
		t.Fatalf("table output unexpectedly leaked error text: %q", out)
	}
}

func TestRunIssueMetadataListSuccessReturnsServerMetadata(t *testing.T) {
	_, _ = metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"metadata": map[string]any{
				"pr_url":          "https://example.com/pr/1",
				"pipeline_status": "waiting_review",
			},
		})
	})

	cmd := newIssueMetadataListTestCmd()
	_ = cmd.Flags().Set("output", "json")

	out, runErr := captureStdout(t, func() error {
		return runIssueMetadataList(cmd, []string{testIssueUUID})
	})
	if runErr != nil {
		t.Fatalf("runIssueMetadataList: %v", runErr)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode stdout JSON: %v\n%s", err, out)
	}
	if got["pr_url"] != "https://example.com/pr/1" || got["pipeline_status"] != "waiting_review" {
		t.Fatalf("stdout = %#v, missing expected keys", got)
	}
}

// 5xx and other non-404 errors must keep real error semantics — we only
// want to mask "this server has no metadata endpoint", not "the server
// is broken".
func TestRunIssueMetadataListPropagatesNon404Error(t *testing.T) {
	_, _ = metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	})

	cmd := newIssueMetadataListTestCmd()
	_ = cmd.Flags().Set("output", "json")

	// Drop stdout to keep test output clean even if the implementation
	// regresses and prints something.
	_, err := captureStdout(t, func() error {
		return runIssueMetadataList(cmd, []string{testIssueUUID})
	})
	if err == nil {
		t.Fatal("runIssueMetadataList returned nil on 500, want error")
	}
	if !strings.Contains(err.Error(), "500") {
		t.Fatalf("error = %v, want it to mention status 500", err)
	}
	var httpErr *cli.HTTPError
	if !errors.As(err, &httpErr) {
		t.Fatalf("error chain missing *cli.HTTPError: %v", err)
	}
	if httpErr.StatusCode != http.StatusInternalServerError {
		t.Fatalf("HTTPError.StatusCode = %d, want 500", httpErr.StatusCode)
	}
}

func TestRunIssueMetadataListPropagates401Error(t *testing.T) {
	_, _ = metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})

	cmd := newIssueMetadataListTestCmd()
	_ = cmd.Flags().Set("output", "json")

	_, err := captureStdout(t, func() error {
		return runIssueMetadataList(cmd, []string{testIssueUUID})
	})
	if err == nil {
		t.Fatal("runIssueMetadataList returned nil on 401, want error")
	}
	var httpErr *cli.HTTPError
	if !errors.As(err, &httpErr) || httpErr.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 *cli.HTTPError, got %v", err)
	}
}

// get/set/delete must NOT degrade on 404 — those calls represent real
// caller intent and the user needs to see the failure.
func TestRunIssueMetadataGetReturnsErrorOn404(t *testing.T) {
	_, _ = metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})

	cmd := newIssueMetadataGetTestCmd()
	_ = cmd.Flags().Set("key", "pr_url")
	_ = cmd.Flags().Set("output", "json")

	_, err := captureStdout(t, func() error {
		return runIssueMetadataGet(cmd, []string{testIssueUUID})
	})
	if err == nil {
		t.Fatal("runIssueMetadataGet returned nil on 404, want error")
	}
}

func TestRunIssueMetadataSetReturnsErrorOn404(t *testing.T) {
	_, _ = metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		// PUT /metadata/<key> on an old server — must surface the failure.
		http.Error(w, "not found", http.StatusNotFound)
	})

	cmd := newIssueMetadataSetTestCmd()
	_ = cmd.Flags().Set("key", "pr_url")
	_ = cmd.Flags().Set("value", "https://example.com/pr/1")
	_ = cmd.Flags().Set("output", "json")

	_, err := captureStdout(t, func() error {
		return runIssueMetadataSet(cmd, []string{testIssueUUID})
	})
	if err == nil {
		t.Fatal("runIssueMetadataSet returned nil on 404, want error")
	}
	if !strings.Contains(err.Error(), "set metadata") {
		t.Fatalf("error = %v, want it wrapped with 'set metadata' prefix", err)
	}
}

func TestRunIssueMetadataDeleteReturnsErrorOn404(t *testing.T) {
	_, _ = metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "not found", http.StatusNotFound)
	})

	cmd := newIssueMetadataDeleteTestCmd()
	_ = cmd.Flags().Set("key", "pr_url")
	_ = cmd.Flags().Set("output", "json")

	_, err := captureStdout(t, func() error {
		return runIssueMetadataDelete(cmd, []string{testIssueUUID})
	})
	if err == nil {
		t.Fatal("runIssueMetadataDelete returned nil on 404, want error")
	}
	if !strings.Contains(err.Error(), "delete metadata") {
		t.Fatalf("error = %v, want it wrapped with 'delete metadata' prefix", err)
	}
}

func TestRunIssueMetadataDeleteWithExpectedValueReturnsServerSnapshot(t *testing.T) {
	var expectedValue json.RawMessage
	_, paths := metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Fatalf("metadata request method = %s, want POST", r.Method)
		}
		var body struct {
			ExpectedValue json.RawMessage `json:"expected_value"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Fatalf("decode delete request body: %v", err)
		}
		expectedValue = body.ExpectedValue
		_, _ = w.Write([]byte(`{"conditional_delete":true,"metadata":{"state":9007199254740993},"current_state":{"state":"ready","owner":"agent"},"issue_revision":9}`))
	})

	cmd := newIssueMetadataDeleteTestCmd()
	_ = cmd.Flags().Set("key", "state")
	_ = cmd.Flags().Set("expect-value", "3")
	_ = cmd.Flags().Set("output", "json")

	out, err := captureStdout(t, func() error {
		return runIssueMetadataDelete(cmd, []string{testIssueUUID})
	})
	if err != nil {
		t.Fatalf("runIssueMetadataDelete: %v", err)
	}
	if string(expectedValue) != "3" {
		t.Fatalf("expected_value request JSON = %s, want raw number 3", expectedValue)
	}
	var got struct {
		Metadata      map[string]json.RawMessage `json:"metadata"`
		CurrentState  json.RawMessage            `json:"current_state"`
		IssueRevision int64                      `json:"issue_revision"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("decode stdout JSON: %v\n%s", err, out)
	}
	if string(got.Metadata["state"]) != "9007199254740993" || got.IssueRevision != 9 || len(got.CurrentState) == 0 {
		t.Fatalf("stdout = %#v, want metadata, current_state, and issue_revision", got)
	}
	if len(*paths) != 1 || (*paths)[0] != "POST /api/issues/"+testIssueUUID+"/metadata/state/conditional-delete" {
		t.Fatalf("requests = %v, want one conditional POST", *paths)
	}
}

func TestRunIssueMetadataDeleteConflictHasDistinctExitCode(t *testing.T) {
	_, _ = metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"error":          "metadata conflict",
			"current_value":  "corrected",
			"metadata":       map[string]any{"state": "corrected"},
			"issue_revision": 10,
		})
	})

	cmd := newIssueMetadataDeleteTestCmd()
	_ = cmd.Flags().Set("key", "state")
	_ = cmd.Flags().Set("expect-value", `"archived"`)

	_, err := captureStdout(t, func() error {
		return runIssueMetadataDelete(cmd, []string{testIssueUUID})
	})
	if err == nil {
		t.Fatal("runIssueMetadataDelete returned nil for a metadata conflict")
	}
	if got := cli.ExitCodeFor(err); got != cli.ExitConflict || got == cli.ExitValidation {
		t.Fatalf("exit code = %d, want distinct conflict code %d", got, cli.ExitConflict)
	}
	if got := cli.FormatError(err, false); got != `metadata conflict: key "state" currently stores "corrected"` {
		t.Fatalf("formatted error = %q, want fixed conflict message including stored value", got)
	}
}

func TestRunIssueMetadataDeleteConflictIncludesLargeStoredValue(t *testing.T) {
	largeValue := strings.Repeat("<", 30000)
	_, _ = metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		payload, err := json.Marshal(map[string]any{
			"error":          "metadata conflict",
			"current_value":  largeValue,
			"metadata":       map[string]any{"state": largeValue},
			"issue_revision": 10,
		})
		if err != nil {
			t.Fatalf("marshal conflict snapshot: %v", err)
		}
		if len(payload) <= 256<<10 {
			t.Fatalf("conflict snapshot is %d bytes, want more than the former 256 KiB limit", len(payload))
		}
		_, _ = w.Write(payload)
	})

	cmd := newIssueMetadataDeleteTestCmd()
	_ = cmd.Flags().Set("key", "state")
	_ = cmd.Flags().Set("expect-value", `"archived"`)

	_, err := captureStdout(t, func() error {
		return runIssueMetadataDelete(cmd, []string{testIssueUUID})
	})
	if err == nil {
		t.Fatal("runIssueMetadataDelete returned nil for a metadata conflict")
	}
	wantValue, _ := json.Marshal(largeValue)
	want := `metadata conflict: key "state" currently stores ` + string(wantValue)
	if got := cli.FormatError(err, false); got != want {
		t.Fatalf("formatted error length=%d, want complete stored value length=%d", len(got), len(want))
	}
	if got := cli.ExitCodeFor(err); got != cli.ExitConflict {
		t.Fatalf("exit code = %d, want metadata conflict code %d", got, cli.ExitConflict)
	}
}

func TestRunIssueMetadataDeleteConflictReadsValueBeforeHugeSnapshotTail(t *testing.T) {
	largeNumber := "1" + strings.Repeat("0", 131000)
	var payload strings.Builder
	payload.WriteString(`{"current_value":`)
	payload.WriteString(largeNumber)
	payload.WriteString(`,"metadata":{`)
	for i := 0; i < 64; i++ {
		if i > 0 {
			payload.WriteByte(',')
		}
		payload.WriteString(`"key`)
		payload.WriteString(strconv.Itoa(i))
		payload.WriteString(`":`)
		payload.WriteString(largeNumber)
	}
	payload.WriteString(`},"issue_revision":10}`)
	if payload.Len() <= 8<<20 {
		t.Fatalf("conflict snapshot is %d bytes, want more than 8 MiB", payload.Len())
	}

	_, _ = metadataTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(payload.String()))
	})
	cmd := newIssueMetadataDeleteTestCmd()
	_ = cmd.Flags().Set("key", "state")
	_ = cmd.Flags().Set("expect-value", "3")

	_, err := captureStdout(t, func() error {
		return runIssueMetadataDelete(cmd, []string{testIssueUUID})
	})
	if err == nil {
		t.Fatal("runIssueMetadataDelete returned nil for a metadata conflict")
	}
	got := cli.FormatError(err, false)
	if !strings.HasSuffix(got, largeNumber) {
		t.Fatalf("formatted conflict did not preserve current_value (length=%d)", len(got))
	}
	if code := cli.ExitCodeFor(err); code != cli.ExitConflict {
		t.Fatalf("exit code = %d, want metadata conflict code %d", code, cli.ExitConflict)
	}
}
