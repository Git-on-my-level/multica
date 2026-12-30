package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/multica-ai/multica/server/internal/handler"
)

// Each child parses the production command tree with fresh Cobra flag state.
func TestIssueMetadataArgvProcess(t *testing.T) {
	if os.Getenv("MULTICA_TEST_METADATA_ARGV") != "1" {
		return
	}
	separator := slices.Index(os.Args, "--")
	if separator < 0 {
		t.Fatal("missing CLI argv")
	}
	t.Setenv("MULTICA_SERVER_URL", os.Getenv("MULTICA_TEST_METADATA_SERVER"))
	t.Setenv("MULTICA_TOKEN", "mat_SYNTHETIC_ONLY")
	t.Setenv("MULTICA_WORKSPACE_ID", "11111111-1111-4111-8111-111111111111")
	rootCmd.SetArgs(os.Args[separator+1:])
	if err := rootCmd.Execute(); err != nil {
		t.Fatal(err)
	}
}

func TestIssueMetadataMutationKeyArgv(t *testing.T) {
	const issueID = "11111111-1111-4111-8111-111111111111"
	const metadataPath = "/api/issues/" + issueID + "/metadata"
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name           string
		key            string
		wantError      string
		wantLocalError bool
	}{
		{name: "prefix", key: "pipeline_status"},
		{name: "punctuation", key: "_a.B-c9"},
		{name: "maximum length", key: strings.Repeat("a", 64)},
		{name: "fragment", key: "pipeline_status#draft", wantError: "key must match"},
		{name: "query", key: "pipeline_status?draft", wantError: "key must match"},
		{name: "slash", key: "pipeline_status/draft", wantError: "key must match"},
		{name: "percent", key: "pipeline_status%draft", wantError: "key must match"},
		{name: "encoded fragment", key: "pipeline_status%23draft", wantError: "key must match"},
		{name: "empty", key: "", wantError: "--key is required", wantLocalError: true},
		{name: "dot segment", key: ".", wantError: "key must match", wantLocalError: true},
		{name: "parent segment", key: "..", wantError: "key must match", wantLocalError: true},
		{name: "too long", key: strings.Repeat("a", 65), wantError: "key must match"},
		{name: "leading digit", key: "9start", wantError: "key must match"},
		{name: "leading dot", key: ".start", wantError: "key must match"},
		{name: "leading hyphen", key: "-start", wantError: "key must match"},
		{name: "space", key: "has space", wantError: "key must match"},
		{name: "newline", key: "a\nb", wantError: "key must match"},
		{name: "non ASCII", key: "中文", wantError: "key must match"},
	}
	for _, operation := range []string{"set", "delete"} {
		t.Run(operation, func(t *testing.T) {
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					t.Parallel()
					initial := map[string]any{"pipeline_status": "original", "untouched": true}
					stored := map[string]any{"pipeline_status": "original", "untouched": true}
					var mu sync.Mutex
					var requests []string
					var deleteBodies [][]byte
					var rejectionStatus int
					router := chi.NewRouter()
					// Invalid keys are rejected before the production handlers access a DB.
					h := &handler.Handler{}
					router.Put(metadataPath+"/{key}", h.SetIssueMetadataKey)
					router.Delete(metadataPath+"/{key}", h.DeleteIssueMetadataKey)
					router.Post(metadataPath+"/{key}/conditional-delete", h.DeleteIssueMetadataKeyConditional)
					server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						mu.Lock()
						defer mu.Unlock()
						requests = append(requests, r.Method+" "+r.URL.RequestURI())
						// Keep the prefix writable so a truncated URL would mutate stored data.
						if tc.wantError != "" && r.URL.Path != metadataPath+"/pipeline_status" &&
							(r.Method == http.MethodPut || r.Method == http.MethodDelete) {
							recorder := httptest.NewRecorder()
							router.ServeHTTP(recorder, r)
							rejectionStatus = recorder.Code
							w.WriteHeader(recorder.Code)
							_, _ = w.Write(recorder.Body.Bytes())
							return
						}
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/issues/"+issueID:
							_ = json.NewEncoder(w).Encode(map[string]any{"id": issueID})
						case r.Method == http.MethodGet && r.URL.Path == metadataPath:
							_ = json.NewEncoder(w).Encode(map[string]any{"metadata": stored})
						case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, metadataPath+"/"):
							var body struct {
								Value any `json:"value"`
							}
							if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
								http.Error(w, err.Error(), http.StatusBadRequest)
								return
							}
							stored[strings.TrimPrefix(r.URL.Path, metadataPath+"/")] = body.Value
							_ = json.NewEncoder(w).Encode(map[string]any{"metadata": stored})
						case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, metadataPath+"/"):
							body, err := io.ReadAll(r.Body)
							if err != nil {
								http.Error(w, err.Error(), http.StatusBadRequest)
								return
							}
							deleteBodies = append(deleteBodies, body)
							delete(stored, strings.TrimPrefix(r.URL.Path, metadataPath+"/"))
							_ = json.NewEncoder(w).Encode(map[string]any{"metadata": stored})
						default:
							http.NotFound(w, r)
						}
					}))
					defer server.Close()
					argv := []string{"issue", "metadata", operation, issueID, "--key=" + tc.key, "--output=json"}
					if operation == "set" {
						argv = append(argv, "--value=waiting")
					}
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					child := exec.CommandContext(ctx, executable, append([]string{"-test.run=^TestIssueMetadataArgvProcess$", "--"}, argv...)...)
					child.Env = append(os.Environ(), "MULTICA_TEST_METADATA_ARGV=1", "MULTICA_TEST_METADATA_SERVER="+server.URL)
					output, runErr := child.CombinedOutput()
					if ctx.Err() != nil {
						t.Fatal(ctx.Err())
					}
					mu.Lock()
					defer mu.Unlock()
					method := http.MethodDelete
					if operation == "set" {
						method = http.MethodPut
					}
					wantRequests := []string{method + " " + metadataPath + "/" + url.PathEscape(tc.key)}
					if tc.wantError != "" {
						if runErr == nil || !strings.Contains(string(output), tc.wantError) {
							t.Errorf("argv %q: error=%v output=%s, want %q", argv, runErr, output, tc.wantError)
						}
						if tc.wantLocalError {
							wantRequests = nil
						} else if rejectionStatus != http.StatusBadRequest {
							t.Errorf("invalid key response status = %d, want 400", rejectionStatus)
						}
						if !reflect.DeepEqual(requests, wantRequests) {
							t.Errorf("requests=%v, want %v", requests, wantRequests)
						}
						if !reflect.DeepEqual(stored, initial) {
							t.Errorf("invalid key mutated metadata: %#v", stored)
						}
						return
					}
					if runErr != nil {
						t.Fatalf("argv %q: %v\n%s", argv, runErr, output)
					}
					expected := initial
					if operation == "set" {
						expected[tc.key] = "waiting"
					} else {
						delete(expected, tc.key)
					}
					if !reflect.DeepEqual(stored, expected) {
						t.Errorf("metadata=%#v, want %#v", stored, expected)
					}
					if operation == "delete" {
						wantRequests = append(wantRequests, "GET "+metadataPath)
						if len(deleteBodies) != 1 || len(deleteBodies[0]) != 0 {
							t.Errorf("default DELETE request bodies = %q, want no body", deleteBodies)
						}
					}
					if !reflect.DeepEqual(requests, wantRequests) {
						t.Errorf("requests=%v, want %v", requests, wantRequests)
					}
				})
			}
		})
	}
}

func TestIssueMetadataConditionalDeleteArgv(t *testing.T) {
	const issueID = "11111111-1111-4111-8111-111111111111"
	const metadataPath = "/api/issues/" + issueID + "/metadata"
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var deleteBody []byte
	var bodyMu sync.Mutex
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/"+issueID:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": issueID})
		case r.Method == http.MethodPost && r.URL.Path == metadataPath+"/attempts/conditional-delete":
			body, readErr := io.ReadAll(r.Body)
			if readErr != nil {
				http.Error(w, readErr.Error(), http.StatusBadRequest)
				return
			}
			bodyMu.Lock()
			deleteBody = body
			bodyMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"conditional_delete": true,
				"metadata":           map[string]any{"attempts": 3},
				"current_state":      map[string]any{"state": "ready"},
				"issue_revision":     8,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	argv := []string{"issue", "metadata", "delete", issueID, "--key=attempts", "--expect-value=3", "--output=json"}
	child := exec.CommandContext(ctx, executable, append([]string{"-test.run=^TestIssueMetadataArgvProcess$", "--"}, argv...)...)
	child.Env = append(os.Environ(), "MULTICA_TEST_METADATA_ARGV=1", "MULTICA_TEST_METADATA_SERVER="+server.URL)
	output, runErr := child.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	if runErr != nil {
		t.Fatalf("argv %q: %v\n%s", argv, runErr, output)
	}
	bodyMu.Lock()
	gotBody := strings.TrimSpace(string(deleteBody))
	bodyMu.Unlock()
	if gotBody != `{"expected_value":3}` {
		t.Fatalf("conditional POST body = %q, want raw numeric JSON", gotBody)
	}
	jsonOutput := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(string(output)), "PASS"))
	var response map[string]any
	if err := json.Unmarshal([]byte(jsonOutput), &response); err != nil {
		t.Fatalf("decode CLI JSON response: %v\n%s", err, output)
	}
	if response["issue_revision"] != float64(8) || response["current_state"] == nil {
		t.Fatalf("CLI JSON response = %#v, want metadata, current_state, and issue_revision", response)
	}
}

func TestIssueMetadataConditionalDeleteRequiresAcknowledgement(t *testing.T) {
	const issueID = "11111111-1111-4111-8111-111111111111"
	const metadataPath = "/api/issues/" + issueID + "/metadata"
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name           string
		status         int
		body           string
		redirect       bool
		gatewayRewrite bool
	}{
		{name: "empty object", status: http.StatusOK, body: `{}`},
		{name: "null", status: http.StatusOK, body: `null`},
		{name: "error object", status: http.StatusOK, body: `{"error":"unsupported"}`},
		{name: "legacy success body", status: http.StatusOK, body: `{"metadata":{},"current_state":null,"issue_revision":1}`},
		{name: "false acknowledgement", status: http.StatusOK, body: `{"conditional_delete":false}`},
		{name: "non-200 acknowledgement", status: http.StatusCreated, body: `{"conditional_delete":true}`},
		{name: "redirect", status: http.StatusTemporaryRedirect, redirect: true},
		{name: "gateway path rewrite", status: http.StatusOK, gatewayRewrite: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var conditionalRequests, legacyRequests int
			var mu sync.Mutex
			stored := true
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/issues/"+issueID:
					_ = json.NewEncoder(w).Encode(map[string]any{"id": issueID})
				case r.Method == http.MethodPost && r.URL.Path == metadataPath+"/state/conditional-delete":
					conditionalRequests++
					switch {
					case tc.redirect:
						w.Header().Set("Location", metadataPath+"/state")
						w.WriteHeader(http.StatusTemporaryRedirect)
					case tc.gatewayRewrite:
						// Simulate path rewriting to the old route. It still cannot
						// match because the method remains POST, not DELETE.
						rewrittenMethod, rewrittenPath := r.Method, metadataPath+"/state"
						if rewrittenMethod == http.MethodDelete && rewrittenPath == metadataPath+"/state" {
							legacyRequests++
							stored = false
							w.WriteHeader(http.StatusOK)
							return
						}
						http.NotFound(w, r)
					default:
						w.WriteHeader(tc.status)
						_, _ = io.WriteString(w, tc.body)
					}
				case r.Method == http.MethodPost && r.URL.Path == metadataPath+"/state":
					// A followed redirect would issue a second request to the legacy
					// path. Treat it as a legacy success body to expose that case.
					legacyRequests++
					stored = false
					_, _ = io.WriteString(w, `{"metadata":{},"current_state":null,"issue_revision":2}`)
				case r.Method == http.MethodDelete && r.URL.Path == metadataPath+"/state":
					legacyRequests++
					stored = false
					w.WriteHeader(http.StatusOK)
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			argv := []string{"issue", "metadata", "delete", issueID, "--key=state", "--expect-value=\"archived\""}
			child := exec.CommandContext(ctx, executable, append([]string{"-test.run=^TestIssueMetadataArgvProcess$", "--"}, argv...)...)
			child.Env = append(os.Environ(), "MULTICA_TEST_METADATA_ARGV=1", "MULTICA_TEST_METADATA_SERVER="+server.URL)
			output, runErr := child.CombinedOutput()
			if ctx.Err() != nil {
				t.Fatal(ctx.Err())
			}
			if runErr == nil {
				t.Fatalf("argv %q unexpectedly accepted response: %s", argv, output)
			}
			mu.Lock()
			gotConditionalRequests, gotLegacyRequests, gotStored := conditionalRequests, legacyRequests, stored
			mu.Unlock()
			if gotConditionalRequests != 1 {
				t.Fatalf("conditional requests = %d, want exactly one", gotConditionalRequests)
			}
			if gotLegacyRequests != 0 || !gotStored {
				t.Fatalf("CLI reached legacy route: requests=%d stored=%t", gotLegacyRequests, gotStored)
			}
		})
	}
}

func TestIssueMetadataConditionalDeleteFailsClosedAgainstOlderServer(t *testing.T) {
	const issueID = "11111111-1111-4111-8111-111111111111"
	const metadataPath = "/api/issues/" + issueID + "/metadata"
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stored := map[string]any{"state": "corrected"}
	var legacyDeleteCalled bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/issues/"+issueID:
			_ = json.NewEncoder(w).Encode(map[string]any{"id": issueID})
		case r.Method == http.MethodDelete && r.URL.Path == metadataPath+"/state":
			// Simulate the old API: it ignores the request body and deletes by key.
			legacyDeleteCalled = true
			delete(stored, "state")
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	argv := []string{"issue", "metadata", "delete", issueID, "--key=state", "--expect-value=\"archived\""}
	child := exec.CommandContext(ctx, executable, append([]string{"-test.run=^TestIssueMetadataArgvProcess$", "--"}, argv...)...)
	child.Env = append(os.Environ(), "MULTICA_TEST_METADATA_ARGV=1", "MULTICA_TEST_METADATA_SERVER="+server.URL)
	output, runErr := child.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatal(ctx.Err())
	}
	if runErr == nil {
		t.Fatalf("argv %q unexpectedly succeeded against old server: %s", argv, output)
	}
	if legacyDeleteCalled || stored["state"] != "corrected" {
		t.Fatalf("conditional delete reached old unconditional route: called=%t metadata=%#v", legacyDeleteCalled, stored)
	}
}
