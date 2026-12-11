package handler

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net/http"
	"regexp"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/logger"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// Per-issue metadata is a small JSONB map agents use to record pipeline
// details (PR number, pipeline_status, waiting_on, ...). The structured
// current_state exception is managed by issue_current_state.go and projected
// as a sibling in API responses. Primitive values written under that key by
// older clients remain readable and editable. The generic KV surface enforces
// these rules:
//
//   - keys match `^[a-zA-Z_][a-zA-Z0-9_.-]{0,63}$` (handler)
//   - at most 50 keys per issue (handler)
//   - generic values are primitive: string / number / bool (handler)
//   - JSONB column is an object and ≤ 8KB (DB CHECK; defense in depth)
//
// All mutations are single-key atomic. UpdateIssue does NOT touch metadata —
// any whole-blob overwrite would race with concurrent agent writes (see the
// design discussion on MUL-2017).
const (
	maxIssueMetadataKeys = 50
)

var issueMetadataKeyRE = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_.-]{0,63}$`)

var issueMetadataMutationLogSequence atomic.Uint64

// SetIssueMetadataKeyRequest carries the JSON value to write under the key
// named in the URL. Value is a RawMessage so we can preserve numeric vs.
// string typing through to PostgreSQL — once decoded into `any`, JSON
// numbers all collapse to float64 and we'd lose integer fidelity.
type SetIssueMetadataKeyRequest struct {
	Value json.RawMessage `json:"value"`
}

// DeleteIssueMetadataKeyRequest optionally guards a delete with the exact
// JSON value the caller previously read and archived.
type DeleteIssueMetadataKeyRequest struct {
	ExpectedValue json.RawMessage `json:"expected_value"`
}

func validateIssueMetadataKey(key string) error {
	if key == "" {
		return errors.New("key is required")
	}
	if !issueMetadataKeyRE.MatchString(key) {
		return errors.New("key must match ^[a-zA-Z_][a-zA-Z0-9_.-]{0,63}$")
	}
	return nil
}

func validateIssueMetadataNumber(number json.Number) error {
	value, err := number.Float64()
	if err != nil {
		return errors.New("number cannot round-trip through float64")
	}
	original, ok := new(big.Rat).SetString(number.String())
	if !ok {
		return errors.New("number is invalid")
	}
	roundTrip, ok := new(big.Rat).SetString(strconv.FormatFloat(value, 'g', -1, 64))
	if !ok || original.Cmp(roundTrip) != 0 {
		return errors.New("number cannot round-trip through float64")
	}
	return nil
}

// validateIssueMetadataValue rejects anything other than a primitive JSON
// scalar. Null, arrays, and objects are not allowed — the V1 surface is
// flat KV. Removing a key uses DELETE, not a null value.
func validateIssueMetadataValue(raw json.RawMessage) error {
	if len(raw) == 0 {
		return errors.New("value is required")
	}
	var v any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&v); err != nil {
		return fmt.Errorf("value must be valid JSON: %w", err)
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("value must be valid JSON")
		}
		return fmt.Errorf("value must be valid JSON: %w", err)
	}
	switch value := v.(type) {
	case string, bool:
		return nil
	case json.Number:
		return validateIssueMetadataNumber(value)
	case nil:
		return errors.New("value cannot be null (use DELETE to remove a key)")
	default:
		return errors.New("value must be a primitive: string, number, or bool")
	}
}

// parseIssueMetadata decodes the JSONB bytes from db.Issue.Metadata into a
// Go map suitable for response serialization. Empty or unparseable blobs
// degrade to an empty map — the DB CHECK guarantees object shape, so this
// path is only hit on rows somehow predating the migration. Shared with the
// service-layer broadcast rendering (service.IssueToMap) so both ways of
// describing an issue agree on what an unset bag looks like on the wire.
func parseIssueMetadata(raw []byte) map[string]any {
	metadata := map[string]any{}
	if len(raw) == 0 {
		return metadata
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&metadata); err != nil || metadata == nil {
		return map[string]any{}
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return map[string]any{}
	}
	return metadata
}

func (h *Handler) recordIssueMetadataMutation(r *http.Request, op, result, issueID, key string, duration time.Duration) {
	h.Metrics.RecordIssueMetadataMutation(op, result, duration)
	// Keep issue IDs and metadata keys out of metric labels. A one-percent
	// process-local sample retains request-level correlation without turning a
	// hot metadata endpoint into an equally hot high-cardinality log stream.
	if !slog.Default().Enabled(r.Context(), slog.LevelDebug) || issueMetadataMutationLogSequence.Add(1)%100 != 1 {
		return
	}
	slog.Debug("issue metadata mutation", append(logger.RequestAttrs(r),
		"source", "api",
		"operation", op,
		"result", result,
		"issue_id", issueID,
		"key", key,
		"db_duration_ms", duration.Milliseconds(),
	)...)
}

// parseMetadataFilterParam reads the `metadata` query parameter (a JSON
// object) and returns it as the JSONB filter blob passed to ListIssues /
// CountIssues / ListOpenIssues. Empty input means "no filter" and returns
// a nil []byte, which the SQL layer interprets as "skip the @> check".
//
// Validates that the filter is itself a flat object of primitives, mirroring
// the constraints we apply at write time — querying for `{key: {nested}}`
// would never match since written values are primitive by construction.
func parseMetadataFilterParam(w http.ResponseWriter, raw string) ([]byte, bool) {
	if raw == "" {
		return nil, true
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		writeError(w, http.StatusBadRequest, "metadata filter must be a JSON object")
		return nil, false
	}
	for k, v := range parsed {
		if err := validateIssueMetadataKey(k); err != nil {
			writeError(w, http.StatusBadRequest, "metadata filter "+err.Error())
			return nil, false
		}
		switch v.(type) {
		case string, bool, float64:
			// ok
		default:
			writeError(w, http.StatusBadRequest, "metadata filter values must be primitives (string, number, bool)")
			return nil, false
		}
	}
	// Re-marshal so we send canonical JSON to PG (and not the raw, possibly
	// whitespace-padded user input).
	buf, err := json.Marshal(parsed)
	if err != nil {
		writeError(w, http.StatusBadRequest, "metadata filter is invalid")
		return nil, false
	}
	return buf, true
}

func (h *Handler) ListIssueMetadata(w http.ResponseWriter, r *http.Request) {
	issueID := chi.URLParam(r, "id")
	issue, ok := h.loadIssueForUser(w, r, issueID)
	if !ok {
		return
	}
	metadata, currentState := issueMetadataForResponse(issue.Metadata)
	writeJSON(w, http.StatusOK, map[string]any{"metadata": metadata, "current_state": currentState})
}

func (h *Handler) SetIssueMetadataKey(w http.ResponseWriter, r *http.Request) {
	r = h.withWakeupActor(r)
	issueID := chi.URLParam(r, "id")
	key := chi.URLParam(r, "key")
	if key == "typed_wait_condition" || key == "typed_wait_wakeup_id" {
		writeError(w, http.StatusBadRequest, "typed wait metadata is written by the status transition")
		return
	}
	if err := validateIssueMetadataKey(key); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var req SetIssueMetadataKeyRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if err := validateIssueMetadataValue(req.Value); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	issue, ok := h.loadIssueForUser(w, r, issueID)
	if !ok {
		return
	}
	existing := parseIssueMetadata(issue.Metadata)
	if key == issueCurrentStateMetadataKey {
		legacyValue, present := existing[key]
		if present && !isLegacyIssueMetadataPrimitive(legacyValue) {
			writeError(w, http.StatusBadRequest, "current_state contains a structured record; use the issue current-state endpoint")
			return
		}
	}
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}

	// Enforce the key-count cap in the handler. The DB only guards size,
	// and a clear 4xx for "too many keys" beats a CHECK violation that
	// happens to fire on the size cap once enough keys accumulate.
	if _, present := existing[key]; !present && len(existing) >= maxIssueMetadataKeys {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("metadata cannot exceed %d keys", maxIssueMetadataKeys))
		return
	}

	queryStarted := time.Now()
	updated, err := wakeupWrite(h, r, func(q *db.Queries) (db.SetIssueMetadataKeyRow, error) {
		return q.SetIssueMetadataKey(r.Context(), db.SetIssueMetadataKeyParams{
			ID:          issue.ID,
			WorkspaceID: issue.WorkspaceID,
			Key:         key,
			Value:       []byte(req.Value),
		})
	})
	queryDuration := time.Since(queryStarted)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			fallbackStarted := time.Now()
			current, getErr := h.Queries.GetIssueMetadataInWorkspace(r.Context(), db.GetIssueMetadataInWorkspaceParams{
				ID:          issue.ID,
				WorkspaceID: issue.WorkspaceID,
			})
			queryDuration += time.Since(fallbackStarted)
			if errors.Is(getErr, pgx.ErrNoRows) {
				h.recordIssueMetadataMutation(r, "set", "not_found", issueID, key, queryDuration)
				writeError(w, http.StatusNotFound, "issue not found")
				return
			}
			if getErr != nil {
				h.recordIssueMetadataMutation(r, "set", "error", issueID, key, queryDuration)
				slog.Warn("GetIssueMetadataInWorkspace after metadata set no-op failed", append(logger.RequestAttrs(r), "error", getErr, "issue_id", issueID, "key", key)...)
				writeError(w, http.StatusInternalServerError, "failed to load issue metadata")
				return
			}
			h.recordIssueMetadataMutation(r, "set", "noop", issueID, key, queryDuration)
			metadata, currentState := issueMetadataForResponse(current.Metadata)
			writeJSON(w, http.StatusOK, map[string]any{
				"metadata": metadata, "current_state": currentState,
				"issue_revision": current.Revision,
			})
			return
		}
		h.recordIssueMetadataMutation(r, "set", "error", issueID, key, queryDuration)
		if isCheckViolation(err) {
			writeError(w, http.StatusBadRequest, "metadata exceeds the 8KB size limit")
			return
		}
		slog.Warn("SetIssueMetadataKey failed", append(logger.RequestAttrs(r), "error", err, "issue_id", issueID, "key", key)...)
		writeError(w, http.StatusInternalServerError, "failed to set metadata key")
		return
	}
	h.recordIssueMetadataMutation(r, "set", "changed", issueID, key, queryDuration)

	workspaceID := uuidToString(updated.WorkspaceID)
	actorType, actorID := h.resolveActor(r, userID, workspaceID)
	metadata, currentState := issueMetadataForResponse(updated.Metadata)
	h.publish(protocol.EventIssueMetadataChanged, workspaceID, actorType, actorID, map[string]any{
		"issue_id":       uuidToString(updated.ID),
		"metadata":       metadata,
		"current_state":  currentState,
		"issue_revision": updated.Revision,
	})
	writeJSON(w, http.StatusOK, map[string]any{"metadata": metadata, "current_state": currentState, "issue_revision": updated.Revision})
}

func (h *Handler) DeleteIssueMetadataKey(w http.ResponseWriter, r *http.Request) {
	h.deleteIssueMetadataKey(w, r, false)
}

// DeleteIssueMetadataKeyConditional serves the opt-in route used by updated
// clients. Requiring the guard here keeps a malformed conditional request from
// falling back to the legacy unconditional behavior.
func (h *Handler) DeleteIssueMetadataKeyConditional(w http.ResponseWriter, r *http.Request) {
	h.deleteIssueMetadataKey(w, r, true)
}

func (h *Handler) deleteIssueMetadataKey(w http.ResponseWriter, r *http.Request, requireExpectedValue bool) {
	r = h.withWakeupActor(r)
	issueID := chi.URLParam(r, "id")
	key := chi.URLParam(r, "key")
	if key == "typed_wait_condition" || key == "typed_wait_wakeup_id" {
		writeError(w, http.StatusBadRequest, "typed wait metadata is cleared by the status transition")
		return
	}
	if err := validateIssueMetadataKey(key); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var req DeleteIssueMetadataKeyRequest
	var expectedValue json.RawMessage
	if requireExpectedValue {
		if r.Body == nil {
			writeError(w, http.StatusBadRequest, "expected_value is required")
			return
		}
		var requestBody json.RawMessage
		bodyDecoder := json.NewDecoder(r.Body)
		if err := bodyDecoder.Decode(&requestBody); err != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		var trailing json.RawMessage
		if err := bodyDecoder.Decode(&trailing); !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if json.Unmarshal(requestBody, &req) != nil {
			writeError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		expectedValue = req.ExpectedValue
	}
	if requireExpectedValue && len(expectedValue) == 0 {
		writeError(w, http.StatusBadRequest, "expected_value is required")
		return
	}
	if len(expectedValue) > 0 {
		if err := validateIssueMetadataValue(expectedValue); err != nil {
			writeError(w, http.StatusBadRequest, "expected_value: "+err.Error())
			return
		}
	}
	issue, ok := h.loadIssueForUser(w, r, issueID)
	if !ok {
		return
	}
	existing := parseIssueMetadata(issue.Metadata)
	if key == issueCurrentStateMetadataKey && len(expectedValue) == 0 {
		legacyValue, present := existing[key]
		if present && !isLegacyIssueMetadataPrimitive(legacyValue) {
			writeError(w, http.StatusBadRequest, "current_state contains a structured record; use the issue current-state endpoint")
			return
		}
	}
	userID, ok := requireUserID(w, r)
	if !ok {
		return
	}

	queryStarted := time.Now()
	updated, err := wakeupWrite(h, r, func(q *db.Queries) (db.DeleteIssueMetadataKeyRow, error) {
		return q.DeleteIssueMetadataKey(r.Context(), db.DeleteIssueMetadataKeyParams{
			ID:            issue.ID,
			WorkspaceID:   issue.WorkspaceID,
			Key:           key,
			ExpectedValue: expectedValue,
		})
	})
	queryDuration := time.Since(queryStarted)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			h.recordIssueMetadataMutation(r, "delete", "not_found", issueID, key, queryDuration)
			writeError(w, http.StatusNotFound, "issue not found")
			return
		}
		h.recordIssueMetadataMutation(r, "delete", "error", issueID, key, queryDuration)
		slog.Warn("DeleteIssueMetadataKey failed", append(logger.RequestAttrs(r), "error", err, "issue_id", issueID, "key", key)...)
		writeError(w, http.StatusInternalServerError, "failed to delete metadata key")
		return
	}
	metadata, currentState := issueMetadataForResponse(updated.Metadata)
	if updated.Conflict {
		h.recordIssueMetadataMutation(r, "delete", "conflict", issueID, key, queryDuration)
		writeJSON(w, http.StatusConflict, map[string]any{
			"error":          "metadata conflict",
			"current_value":  json.RawMessage(updated.CurrentValue),
			"metadata":       metadata,
			"current_state":  currentState,
			"issue_revision": updated.Revision,
		})
		return
	}
	if !updated.Deleted {
		h.recordIssueMetadataMutation(r, "delete", "noop", issueID, key, queryDuration)
		response := map[string]any{
			"metadata": metadata, "current_state": currentState,
			"issue_revision": updated.Revision,
		}
		if requireExpectedValue {
			response["conditional_delete"] = true
		}
		writeJSON(w, http.StatusOK, response)
		return
	}
	h.recordIssueMetadataMutation(r, "delete", "changed", issueID, key, queryDuration)

	workspaceID := uuidToString(updated.WorkspaceID)
	actorType, actorID := h.resolveActor(r, userID, workspaceID)
	h.publish(protocol.EventIssueMetadataChanged, workspaceID, actorType, actorID, map[string]any{
		"issue_id":       uuidToString(updated.ID),
		"metadata":       metadata,
		"current_state":  currentState,
		"issue_revision": updated.Revision,
	})
	response := map[string]any{"metadata": metadata, "current_state": currentState, "issue_revision": updated.Revision}
	if requireExpectedValue {
		response["conditional_delete"] = true
	}
	writeJSON(w, http.StatusOK, response)
}

func isLegacyIssueMetadataPrimitive(value any) bool {
	switch value.(type) {
	case string, bool, float64, json.Number:
		return true
	default:
		return false
	}
}
