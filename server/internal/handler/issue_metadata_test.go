package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// Round-trip: set primitives of each type, list, get them back, delete, confirm gone.
func TestIssueMetadataSetGetDelete(t *testing.T) {
	issueID := createMetadataTestIssue(t, "Metadata round-trip")

	cases := []struct {
		key   string
		value string // raw JSON value
	}{
		{"pipeline_status", `"waiting"`},
		{"pr_number", `482`},
		{"is_blocked", `true`},
		{"is_done", `false`},
	}

	for _, c := range cases {
		w := httptest.NewRecorder()
		req := newRequest("PUT", "/api/issues/"+issueID+"/metadata/"+c.key, json.RawMessage(`{"value":`+c.value+`}`))
		req = withURLParams(req, "id", issueID, "key", c.key)
		testHandler.SetIssueMetadataKey(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("Set %s=%s: expected 200, got %d: %s", c.key, c.value, w.Code, w.Body.String())
		}
	}

	// List returns every key with the right value type.
	w := httptest.NewRecorder()
	req := newRequest("GET", "/api/issues/"+issueID+"/metadata", nil)
	req = withURLParam(req, "id", issueID)
	testHandler.ListIssueMetadata(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("List metadata: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var resp struct {
		Metadata map[string]any `json:"metadata"`
	}
	if err := json.NewDecoder(w.Body).Decode(&resp); err != nil {
		t.Fatalf("decode list response: %v", err)
	}
	if got := resp.Metadata["pipeline_status"]; got != "waiting" {
		t.Errorf("pipeline_status: expected \"waiting\", got %T %v", got, got)
	}
	if got := resp.Metadata["pr_number"]; got != float64(482) {
		t.Errorf("pr_number: expected number 482, got %T %v", got, got)
	}
	if got := resp.Metadata["is_blocked"]; got != true {
		t.Errorf("is_blocked: expected true, got %T %v", got, got)
	}
	if got := resp.Metadata["is_done"]; got != false {
		t.Errorf("is_done: expected false, got %T %v", got, got)
	}

	// Delete a key — refresh confirms it is gone, others remain.
	w = httptest.NewRecorder()
	req = newRequest("DELETE", "/api/issues/"+issueID+"/metadata/pipeline_status", json.RawMessage(`null`))
	req = withURLParams(req, "id", issueID, "key", "pipeline_status")
	testHandler.DeleteIssueMetadataKey(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("Delete pipeline_status: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	req = newRequest("GET", "/api/issues/"+issueID+"/metadata", nil)
	req = withURLParam(req, "id", issueID)
	testHandler.ListIssueMetadata(w, req)
	// Decode into a fresh struct — json.Decode into a non-nil map merges,
	// it does not replace, so reusing `resp` would keep deleted keys around.
	var afterDelete struct {
		Metadata map[string]any `json:"metadata"`
	}
	json.NewDecoder(w.Body).Decode(&afterDelete)
	if _, present := afterDelete.Metadata["pipeline_status"]; present {
		t.Errorf("after delete, pipeline_status should be gone; got %+v", afterDelete.Metadata)
	}
	if _, present := afterDelete.Metadata["pr_number"]; !present {
		t.Errorf("delete removed unrelated key; got %+v", afterDelete.Metadata)
	}
}

func TestIssueMetadataSetRejectsNumbersThatCannotRoundTrip(t *testing.T) {
	issueID := createMetadataTestIssue(t, "Reject unrepresentable metadata numbers")
	before := readMetadataRowState(t, issueID)
	for _, value := range []string{`1e400`, `9007199254740993`, `1e-400`} {
		w := httptest.NewRecorder()
		req := newRequest("PUT", "/api/issues/"+issueID+"/metadata/count", json.RawMessage(`{"value":`+value+`}`))
		req = withURLParams(req, "id", issueID, "key", "count")
		testHandler.SetIssueMetadataKey(w, req)
		if w.Code != http.StatusBadRequest {
			t.Errorf("set %s status = %d, want 400: %s", value, w.Code, w.Body.String())
		}
		if after := readMetadataRowState(t, issueID); after != before {
			t.Fatalf("set %s mutated the row:\n before=%+v\n after=%+v", value, before, after)
		}
	}
}

func TestIssueMetadataConditionalDeleteHandler(t *testing.T) {
	issueID := createMetadataTestIssue(t, "Metadata conditional delete")
	seed := newRequest("PUT", "/api/issues/"+issueID+"/metadata/state", json.RawMessage(`{"value":"current"}`))
	seed = withURLParams(seed, "id", issueID, "key", "state")
	testHandler.SetIssueMetadataKey(httptest.NewRecorder(), seed)
	before := readMetadataRowState(t, issueID)

	missingExpectedWriter := httptest.NewRecorder()
	missingExpectedRequest := newRequest("POST", "/api/issues/"+issueID+"/metadata/state/conditional-delete", nil)
	missingExpectedRequest = withURLParams(missingExpectedRequest, "id", issueID, "key", "state")
	testHandler.DeleteIssueMetadataKeyConditional(missingExpectedWriter, missingExpectedRequest)
	if missingExpectedWriter.Code != http.StatusBadRequest {
		t.Fatalf("conditional delete without expected_value status = %d, want 400: %s", missingExpectedWriter.Code, missingExpectedWriter.Body.String())
	}
	if after := readMetadataRowState(t, issueID); after != before {
		t.Fatalf("conditional delete without expected_value mutated the row:\n before=%+v\n after=%+v", before, after)
	}

	conflictWriter := httptest.NewRecorder()
	conflictRequest := newRequest("POST", "/api/issues/"+issueID+"/metadata/state/conditional-delete", json.RawMessage(`{"expected_value":"archived"}`))
	conflictRequest = withURLParams(conflictRequest, "id", issueID, "key", "state")
	testHandler.DeleteIssueMetadataKeyConditional(conflictWriter, conflictRequest)
	if conflictWriter.Code != http.StatusConflict {
		t.Fatalf("mismatching delete status = %d, want 409: %s", conflictWriter.Code, conflictWriter.Body.String())
	}
	var conflict struct {
		Error         string          `json:"error"`
		CurrentValue  json.RawMessage `json:"current_value"`
		Metadata      map[string]any  `json:"metadata"`
		IssueRevision int64           `json:"issue_revision"`
	}
	if err := json.NewDecoder(conflictWriter.Body).Decode(&conflict); err != nil {
		t.Fatalf("decode conflict response: %v", err)
	}
	if conflict.Error != "metadata conflict" || string(conflict.CurrentValue) != `"current"` ||
		conflict.Metadata["state"] != "current" || conflict.IssueRevision != before.revision {
		t.Fatalf("conflict response = %+v, want current value, metadata, and revision %d", conflict, before.revision)
	}
	if after := readMetadataRowState(t, issueID); after != before {
		t.Fatalf("mismatching delete mutated the row:\n before=%+v\n after=%+v", before, after)
	}

	largeNumberRequest := newRequest("POST", "/api/issues/"+issueID+"/metadata/state/conditional-delete", json.RawMessage(`{"expected_value":1e400}`))
	largeNumberRequest = withURLParams(largeNumberRequest, "id", issueID, "key", "state")
	largeNumberWriter := httptest.NewRecorder()
	testHandler.DeleteIssueMetadataKeyConditional(largeNumberWriter, largeNumberRequest)
	if largeNumberWriter.Code != http.StatusBadRequest {
		t.Fatalf("unrepresentable expected value status = %d, want 400: %s", largeNumberWriter.Code, largeNumberWriter.Body.String())
	}
	if after := readMetadataRowState(t, issueID); after != before {
		t.Fatalf("unrepresentable expected value mutated the row:\n before=%+v\n after=%+v", before, after)
	}

	deleteWriter := httptest.NewRecorder()
	deleteRequest := newRequest("POST", "/api/issues/"+issueID+"/metadata/state/conditional-delete", json.RawMessage(`{"expected_value":"current"}`))
	deleteRequest = withURLParams(deleteRequest, "id", issueID, "key", "state")
	testHandler.DeleteIssueMetadataKeyConditional(deleteWriter, deleteRequest)
	if deleteWriter.Code != http.StatusOK {
		t.Fatalf("matching delete status = %d, want 200: %s", deleteWriter.Code, deleteWriter.Body.String())
	}
	var deleted struct {
		Metadata          map[string]any `json:"metadata"`
		IssueRevision     int64          `json:"issue_revision"`
		ConditionalDelete *bool          `json:"conditional_delete"`
	}
	if err := json.NewDecoder(deleteWriter.Body).Decode(&deleted); err != nil {
		t.Fatalf("decode delete response: %v", err)
	}
	if deleted.ConditionalDelete == nil || !*deleted.ConditionalDelete {
		t.Fatalf("matching delete acknowledgement = %v, want true", deleted.ConditionalDelete)
	}
	if _, exists := deleted.Metadata["state"]; exists || deleted.IssueRevision != before.revision+1 {
		t.Fatalf("matching delete response = %+v, want key removed at revision %d", deleted, before.revision+1)
	}

	noOpWriter := httptest.NewRecorder()
	noOpRequest := newRequest("POST", "/api/issues/"+issueID+"/metadata/state/conditional-delete", json.RawMessage(`{"expected_value":"current"}`))
	noOpRequest = withURLParams(noOpRequest, "id", issueID, "key", "state")
	testHandler.DeleteIssueMetadataKeyConditional(noOpWriter, noOpRequest)
	var noOp struct {
		ConditionalDelete *bool `json:"conditional_delete"`
	}
	if noOpWriter.Code != http.StatusOK || json.NewDecoder(noOpWriter.Body).Decode(&noOp) != nil ||
		noOp.ConditionalDelete == nil || !*noOp.ConditionalDelete {
		t.Fatalf("conditional delete no-op response = %d, want acknowledged 200", noOpWriter.Code)
	}
}

func TestIssueMetadataConditionalDeletePreservesLargeNumberInResponse(t *testing.T) {
	issueID := createMetadataTestIssue(t, "Metadata large number conflict")
	seed := newRequest("PUT", "/api/issues/"+issueID+"/metadata/count", json.RawMessage(`{"value":9007199254740992}`))
	seed = withURLParams(seed, "id", issueID, "key", "count")
	testHandler.SetIssueMetadataKey(httptest.NewRecorder(), seed)

	request := newRequest("POST", "/api/issues/"+issueID+"/metadata/count/conditional-delete", json.RawMessage(`{"expected_value":3}`))
	request = withURLParams(request, "id", issueID, "key", "count")
	writer := httptest.NewRecorder()
	testHandler.DeleteIssueMetadataKeyConditional(writer, request)
	if writer.Code != http.StatusConflict {
		t.Fatalf("large-number mismatch status = %d, want 409: %s", writer.Code, writer.Body.String())
	}
	var response struct {
		CurrentValue json.RawMessage            `json:"current_value"`
		Metadata     map[string]json.RawMessage `json:"metadata"`
	}
	if err := json.Unmarshal(writer.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode conflict response: %v", err)
	}
	const want = "9007199254740992"
	if string(response.CurrentValue) != want || string(response.Metadata["count"]) != want {
		t.Fatalf("large-number response current_value=%s metadata.count=%s, want %s in both", response.CurrentValue, response.Metadata["count"], want)
	}
}

func TestIssueMetadataConditionalDeleteRejectsTrailingJSON(t *testing.T) {
	w := httptest.NewRecorder()
	const issueID = "11111111-1111-4111-8111-111111111111"
	req := httptest.NewRequest("POST", "/api/issues/"+issueID+"/metadata/state/conditional-delete",
		strings.NewReader(`{"expected_value":"archived"} {}`))
	req = withURLParams(req, "id", issueID, "key", "state")
	testHandler.DeleteIssueMetadataKeyConditional(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("trailing JSON status = %d, want 400: %s", w.Code, w.Body.String())
	}
}

func TestIssueMetadataLegacyDeleteIgnoresMalformedBody(t *testing.T) {
	issueID := createMetadataTestIssue(t, "Legacy metadata delete ignores body")
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET metadata = '{"state":"archived"}'::jsonb WHERE id = $1::uuid`, issueID); err != nil {
		t.Fatalf("seed metadata: %v", err)
	}
	const body = `{"expected_value":"archived"} {}`
	req := httptest.NewRequest("DELETE", "/api/issues/"+issueID+"/metadata/state", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-User-ID", testUserID)
	req.Header.Set("X-Workspace-ID", testWorkspaceID)
	req.ContentLength = int64(len(body))
	req = withURLParams(req, "id", issueID, "key", "state")
	w := httptest.NewRecorder()
	testHandler.DeleteIssueMetadataKey(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("legacy delete with ignored body status = %d, want 200: %s", w.Code, w.Body.String())
	}
	var metadata map[string]json.RawMessage
	if err := json.Unmarshal([]byte(readMetadataRowState(t, issueID).metadata), &metadata); err != nil {
		t.Fatalf("decode metadata after legacy delete: %v", err)
	}
	if _, exists := metadata["state"]; exists {
		t.Fatalf("legacy delete did not remove existing key: %s", readMetadataRowState(t, issueID).metadata)
	}
}

func TestDeleteIssueMetadataKeyQueryConditions(t *testing.T) {
	cases := []struct {
		name          string
		key           string
		expectedValue []byte
		wantDeleted   bool
		wantConflict  bool
		wantKeyExists bool
		seedKey       string
		seedValue     json.RawMessage
	}{
		{name: "matching value deletes", key: "state", expectedValue: []byte(`"current"`), wantDeleted: true, wantKeyExists: true},
		{name: "numeric value keeps JSON number type", key: "count", expectedValue: []byte(`3`), wantDeleted: true, wantKeyExists: true, seedKey: "count", seedValue: json.RawMessage(`3`)},
		{name: "mismatching value does not delete", key: "state", expectedValue: []byte(`"archived"`), wantConflict: true, wantKeyExists: true},
		{name: "no expected value preserves default delete", key: "state", wantDeleted: true, wantKeyExists: true},
		{name: "missing key is a no-op", key: "missing", expectedValue: []byte(`"archived"`)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			issueID := createMetadataTestIssue(t, "Metadata delete query: "+tc.name)
			seedKey := tc.seedKey
			seedValue := tc.seedValue
			if seedKey == "" {
				seedKey = "state"
			}
			if len(seedValue) == 0 {
				seedValue = json.RawMessage(`"current"`)
			}
			seed := newRequest("PUT", "/api/issues/"+issueID+"/metadata/"+seedKey, json.RawMessage(`{"value":`+string(seedValue)+`}`))
			seed = withURLParams(seed, "id", issueID, "key", seedKey)
			testHandler.SetIssueMetadataKey(httptest.NewRecorder(), seed)
			before := readMetadataRowState(t, issueID)

			row, err := testHandler.Queries.DeleteIssueMetadataKey(context.Background(), db.DeleteIssueMetadataKeyParams{
				ID: parseUUID(issueID), WorkspaceID: parseUUID(testWorkspaceID), Key: tc.key, ExpectedValue: tc.expectedValue,
			})
			if err != nil {
				t.Fatalf("DeleteIssueMetadataKey: %v", err)
			}
			if row.Deleted != tc.wantDeleted || row.Conflict != tc.wantConflict || row.KeyExists != tc.wantKeyExists {
				t.Fatalf("query status deleted=%v conflict=%v key_exists=%v, want %v/%v/%v", row.Deleted, row.Conflict, row.KeyExists, tc.wantDeleted, tc.wantConflict, tc.wantKeyExists)
			}
			if tc.wantConflict && string(row.CurrentValue) != `"current"` {
				t.Fatalf("current value = %s, want current JSON string", row.CurrentValue)
			}
			after := readMetadataRowState(t, issueID)
			if tc.wantDeleted {
				if after.revision != before.revision+1 || strings.Contains(after.metadata, fmt.Sprintf("%q", tc.key)) {
					t.Fatalf("delete state = %+v, want revision %d and removed state key", after, before.revision+1)
				}
			} else if after != before {
				t.Fatalf("no-op query changed row state:\n before=%+v\n after=%+v", before, after)
			}
		})
	}
}

// Invalid keys / values / shapes are rejected with 400 — the regex, primitive,
// and "no null" rules must all hold.
func TestIssueMetadataValidation(t *testing.T) {
	issueID := createMetadataTestIssue(t, "Metadata validation")

	bad := []struct {
		name    string
		key     string
		rawBody string
	}{
		{"key starts with digit", "1attempts", `{"value":"x"}`},
		{"key has space", "foo bar", `{"value":"x"}`},
		{"value is null", "k", `{"value":null}`},
		{"value is array", "k", `{"value":[1,2]}`},
		{"value is object", "k", `{"value":{"a":1}}`},
		{"empty body", "k", ``},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			// chi pulls the key from URL params (injected via withURLParams);
			// the raw URL needs to be a valid request line, so PathEscape any
			// chars (spaces, etc.) that would otherwise break httptest.NewRequest.
			req := newRequest("PUT", "/api/issues/"+issueID+"/metadata/"+url.PathEscape(c.key), json.RawMessage(c.rawBody))
			req = withURLParams(req, "id", issueID, "key", c.key)
			testHandler.SetIssueMetadataKey(w, req)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("expected 400, got %d: %s", w.Code, w.Body.String())
			}
		})
	}
}

func TestValidateIssueMetadataValueRejectsTrailingJSON(t *testing.T) {
	if err := validateIssueMetadataValue(json.RawMessage(`true false`)); err == nil {
		t.Fatal("expected trailing JSON value to be rejected")
	}
}

func TestValidateIssueMetadataValueFloat64RoundTrip(t *testing.T) {
	for _, value := range []string{`0.1`, `9007199254740992`, `1e300`} {
		if err := validateIssueMetadataValue(json.RawMessage(value)); err != nil {
			t.Errorf("validateIssueMetadataValue(%s): %v, want valid", value, err)
		}
	}
	for _, value := range []string{`1e400`, `9007199254740993`, `1e-400`} {
		if err := validateIssueMetadataValue(json.RawMessage(value)); err == nil {
			t.Errorf("validateIssueMetadataValue(%s) succeeded, want float64 round-trip rejection", value)
		}
	}
}

func TestIssueMetadataDeleteProtectsStructuredCurrentStateWithLargeNumber(t *testing.T) {
	issueID := createMetadataTestIssue(t, "Structured current state with large metadata number")
	const metadata = `{"current_state":{"state":"ready"},"large_number":1e300}`
	if _, err := testPool.Exec(context.Background(), `UPDATE issue SET metadata = $2::jsonb WHERE id = $1::uuid`, issueID, metadata); err != nil {
		t.Fatalf("seed metadata: %v", err)
	}

	w := httptest.NewRecorder()
	req := newRequest("DELETE", "/api/issues/"+issueID+"/metadata/current_state", nil)
	req = withURLParams(req, "id", issueID, "key", issueCurrentStateMetadataKey)
	testHandler.DeleteIssueMetadataKey(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("delete structured current_state returned %d: %s, want 400", w.Code, w.Body.String())
	}
}

// The 8KB DB CHECK kicks in past a few hundred KV pairs of large strings; we
// blow it deliberately with one giant value to confirm the handler surfaces
// a 400 (not a generic 500).
func TestIssueMetadataSizeLimit(t *testing.T) {
	issueID := createMetadataTestIssue(t, "Metadata size limit")

	huge := strings.Repeat("a", 9000)
	body, _ := json.Marshal(map[string]any{"value": huge})
	w := httptest.NewRecorder()
	req := newRequest("PUT", "/api/issues/"+issueID+"/metadata/blob", body)
	req = withURLParams(req, "id", issueID, "key", "blob")
	testHandler.SetIssueMetadataKey(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 from size CHECK, got %d: %s", w.Code, w.Body.String())
	}
}

// The 50-key cap is enforced in the handler with a clear 400.
func TestIssueMetadataKeyCountCap(t *testing.T) {
	issueID := createMetadataTestIssue(t, "Metadata key count cap")

	for i := 0; i < maxIssueMetadataKeys; i++ {
		key := fmt.Sprintf("k_%d", i)
		w := httptest.NewRecorder()
		req := newRequest("PUT", "/api/issues/"+issueID+"/metadata/"+key, json.RawMessage(`{"value":"v"}`))
		req = withURLParams(req, "id", issueID, "key", key)
		testHandler.SetIssueMetadataKey(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("key #%d: expected 200, got %d: %s", i, w.Code, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	req := newRequest("PUT", "/api/issues/"+issueID+"/metadata/overflow", json.RawMessage(`{"value":"v"}`))
	req = withURLParams(req, "id", issueID, "key", "overflow")
	testHandler.SetIssueMetadataKey(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("overflow key: expected 400, got %d: %s", w.Code, w.Body.String())
	}

	// Updating an existing key past the cap is still allowed — only new keys
	// are blocked.
	w = httptest.NewRecorder()
	req = newRequest("PUT", "/api/issues/"+issueID+"/metadata/k_0", json.RawMessage(`{"value":"v2"}`))
	req = withURLParams(req, "id", issueID, "key", "k_0")
	testHandler.SetIssueMetadataKey(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("update existing at cap: expected 200, got %d: %s", w.Code, w.Body.String())
	}
}

// ListIssues with `metadata` query param does JSONB containment filtering and
// returns only matching issues — the killer use case for autopilot.
func TestListIssuesMetadataFilter(t *testing.T) {
	waitingID := createMetadataTestIssue(t, "Waiting issue")
	doneID := createMetadataTestIssue(t, "Done issue")

	for issueID, status := range map[string]string{waitingID: "waiting_review", doneID: "deployed"} {
		w := httptest.NewRecorder()
		req := newRequest("PUT", "/api/issues/"+issueID+"/metadata/pipeline_status",
			json.RawMessage(`{"value":"`+status+`"}`))
		req = withURLParams(req, "id", issueID, "key", "pipeline_status")
		testHandler.SetIssueMetadataKey(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("seed %s: %d %s", issueID, w.Code, w.Body.String())
		}
	}

	w := httptest.NewRecorder()
	req := newRequest("GET", `/api/issues?metadata={"pipeline_status":"waiting_review"}`, nil)
	testHandler.ListIssues(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("List with filter: expected 200, got %d: %s", w.Code, w.Body.String())
	}
	var listResp struct {
		Issues []IssueResponse `json:"issues"`
	}
	json.NewDecoder(w.Body).Decode(&listResp)

	foundWaiting := false
	for _, iss := range listResp.Issues {
		if iss.ID == doneID {
			t.Errorf("filter leaked: deployed issue %s appeared in waiting_review result set", doneID)
		}
		if iss.ID == waitingID {
			foundWaiting = true
			if got, _ := iss.Metadata["pipeline_status"].(string); got != "waiting_review" {
				t.Errorf("waiting issue: pipeline_status not surfaced; got %v", iss.Metadata)
			}
		}
	}
	if !foundWaiting {
		t.Errorf("waiting issue %s missing from filter result; got %d issues", waitingID, len(listResp.Issues))
	}

	// Malformed filter → 400.
	w = httptest.NewRecorder()
	req = newRequest("GET", `/api/issues?metadata={not-json}`, nil)
	testHandler.ListIssues(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("malformed metadata: expected 400, got %d", w.Code)
	}
}

// New issues default to an empty metadata object — never null — so frontend
// reads like `issue.metadata[key]` never NPE.
func TestNewIssueDefaultsToEmptyMetadata(t *testing.T) {
	issueID := createMetadataTestIssue(t, "Default empty metadata")

	w := httptest.NewRecorder()
	req := newRequest("GET", "/api/issues/"+issueID, nil)
	req = withURLParam(req, "id", issueID)
	testHandler.GetIssue(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("GetIssue: %d %s", w.Code, w.Body.String())
	}
	var got IssueResponse
	json.NewDecoder(w.Body).Decode(&got)
	if got.Metadata == nil {
		t.Fatalf("Metadata is nil on a fresh issue; expected empty object")
	}
	if len(got.Metadata) != 0 {
		t.Fatalf("Metadata: expected empty, got %v", got.Metadata)
	}
}

func createMetadataTestIssue(t *testing.T, title string) string {
	t.Helper()
	w := httptest.NewRecorder()
	req := newRequest("POST", "/api/issues?workspace_id="+testWorkspaceID, map[string]any{
		"title":    title,
		"status":   "todo",
		"priority": "medium",
	})
	testHandler.CreateIssue(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("createMetadataTestIssue: %d %s", w.Code, w.Body.String())
	}
	var issue IssueResponse
	if err := json.NewDecoder(w.Body).Decode(&issue); err != nil {
		t.Fatalf("decode issue: %v", err)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), `DELETE FROM issue WHERE id = $1::uuid`, issue.ID)
	})
	return issue.ID
}
