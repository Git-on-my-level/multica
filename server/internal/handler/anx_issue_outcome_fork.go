package handler

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
)

const anxWebhookReplayWindow = 5 * time.Minute

var anxBlockedIssueKey = regexp.MustCompile(`^issue:[A-Z][A-Z0-9]{1,15}-[1-9][0-9]{0,11}$`)

type anxWaitWebhook struct {
	workspace pgtype.UUID
	secret    []byte
	desk      anxDesk
}

func (h *Handler) ConfigureANXWaitWebhook(workspaceID, secret string) error {
	if workspaceID == "" && secret == "" {
		return nil
	}
	workspace, err := util.ParseUUID(workspaceID)
	if err != nil || !workspace.Valid || len(secret) < 32 {
		return errors.New("ANX wait webhook requires a workspace UUID and secret of at least 32 bytes")
	}
	h.anxWaitWebhook.workspace, h.anxWaitWebhook.secret = workspace, []byte(secret)
	return nil
}

func verifyANXWaitWebhook(now time.Time, stamp, signature string, body, secret []byte) bool {
	unix, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || unix < now.Add(-anxWebhookReplayWindow).Unix() || unix > now.Add(anxWebhookReplayWindow).Unix() {
		return false
	}
	encoded, ok := strings.CutPrefix(signature, "sha256=")
	if !ok || len(encoded) != 2*sha256.Size {
		return false
	}
	supplied, err := hex.DecodeString(encoded)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(stamp + "."))
	_, _ = mac.Write(body)
	return hmac.Equal(mac.Sum(nil), supplied)
}

func (h *Handler) HandleANXWaitWebhook(w http.ResponseWriter, r *http.Request) {
	binding := h.anxWaitWebhook
	if !binding.workspace.Valid {
		http.NotFound(w, r)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid ANX webhook body")
		return
	}
	if !verifyANXWaitWebhook(time.Now(), r.Header.Get("X-ANX-Timestamp"), r.Header.Get("X-ANX-Signature"), body, binding.signingSecret(body)) {
		writeError(w, http.StatusUnauthorized, "invalid ANX webhook signature")
		return
	}
	if isDeskWake(body) {
		h.handleDeskWake(w, r, body)
		return
	}
	var event struct {
		AskID        string   `json:"ask_id"`
		ResponseID   string   `json:"response_event_id"`
		Status       string   `json:"status"`
		Outcome      string   `json:"outcome"`
		BlockedIssue []string `json:"blocked_issues"`
	}
	if err = json.Unmarshal(body, &event); err != nil || !service.ValidANXEventAskID(event.AskID) || len(event.BlockedIssue) > 20 {
		writeError(w, http.StatusBadRequest, "invalid ANX outcome")
		return
	}
	switch event.Status {
	case "open", "needs_context":
		w.WriteHeader(http.StatusNoContent)
		return
	case "answered", "expired", "withdrawn", "withdrawn_as_stale":
	default:
		writeError(w, http.StatusBadRequest, "invalid ANX outcome status")
		return
	}
	if !service.ValidANXResponseID(event.ResponseID) || r.Header.Get("Idempotency-Key") == "" {
		writeError(w, http.StatusBadRequest, "ANX terminal outcome requires response and delivery IDs")
		return
	}
	for _, ref := range event.BlockedIssue {
		if !anxBlockedIssueKey.MatchString(ref) {
			writeError(w, http.StatusBadRequest, "invalid ANX blocked-work reference")
			return
		}
	}
	// Store only the protocol's resolution codes. Expiry or withdrawal
	// never carries approval, even if a sender attached an outcome value.
	switch event.Outcome {
	case "answered", "resolved", "skipped", "approved", "rejected":
	default:
		event.Outcome = ""
	}
	if event.Status != "answered" {
		event.Outcome = ""
	}
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "ANX outcome temporarily unavailable")
		return
	}
	defer tx.Rollback(ctx)
	if err := service.RecordANXIssueOutcome(ctx, tx, binding.workspace, event.AskID, event.ResponseID, event.Status, event.Outcome); err != nil {
		writeError(w, http.StatusServiceUnavailable, "ANX outcome temporarily unavailable")
		return
	}
	if err := tx.Commit(ctx); err != nil {
		writeError(w, http.StatusServiceUnavailable, "ANX outcome temporarily unavailable")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
