package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/service"
)

const deskWakeSchema = "anx.desk.wake.v2"

type anxDesk struct {
	baseURL, token string
	secret         []byte
	// workspace is the Desk workspace to read asks from when no wake names it.
	workspace string
}

// ConfigureANXDesk enables pulling Desk v2 threads. Desk derives its signing
// secret from the agent token, so it differs from the v1 subscription's. An
// empty secret means both senders use the v1 setting.
//
// MULTICA_ANX_DESK_WORKSPACE, the Desk workspace ID that holds the asks, also
// turns on the slow check that recovers an answer whose webhook was lost.
func (h *Handler) ConfigureANXDesk(baseURL, token, secret string) error {
	if baseURL == "" && token == "" && secret == "" {
		return nil
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || token == "" {
		return errors.New("ANX Desk requires a base URL and an agent token")
	}
	if ip := net.ParseIP(u.Hostname()); u.Scheme != "https" && (u.Scheme != "http" || ip == nil || !ip.IsLoopback()) {
		return errors.New("ANX Desk URL must use HTTPS")
	}
	if secret != "" && len(secret) < 32 {
		return errors.New("ANX Desk webhook secret must be at least 32 bytes")
	}
	workspace := os.Getenv("MULTICA_ANX_DESK_WORKSPACE")
	if workspace != "" && !service.ValidDeskAskID(workspace) {
		return errors.New("MULTICA_ANX_DESK_WORKSPACE is not a Desk workspace ID")
	}
	h.anxWaitWebhook.desk = anxDesk{baseURL: strings.TrimRight(baseURL, "/"), token: token, secret: []byte(secret), workspace: workspace}
	if workspace == "" {
		slog.Warn("ANX Desk waits depend on webhooks alone: set MULTICA_ANX_DESK_WORKSPACE to recover lost ones")
		return nil
	}
	service.SetANXAskPuller(h.pullDeskAsk)
	return nil
}

// signingSecret reads the unverified body only to pick which key must match.
func (b anxWaitWebhook) signingSecret(body []byte) []byte {
	if len(b.desk.secret) > 0 && isDeskWake(body) {
		return b.desk.secret
	}
	return b.secret
}

func isDeskWake(body []byte) bool {
	var envelope struct {
		Schema string `json:"schema"`
	}
	return json.Unmarshal(body, &envelope) == nil && envelope.Schema == deskWakeSchema
}

type deskWake struct {
	DeliveryID  string    `json:"delivery_id"`
	WorkspaceID string    `json:"workspace_id"`
	ThreadID    string    `json:"thread_id"`
	AskID       string    `json:"ask_id"`
	Kind        string    `json:"kind"`
	Version     int64     `json:"version"`
	OccurredAt  time.Time `json:"occurred_at"`
	// Legacy senders embed the result instead of only hinting at it.
	Answer *deskAnswer `json:"answer"`
	Entry  *deskEntry  `json:"entry"`
}

type deskAssurance int

// The agent routes use the numeric level; the thread journal uses its name.
func (a *deskAssurance) UnmarshalJSON(raw []byte) error {
	switch string(raw) {
	case `"relayed"`:
		*a = 1
	case `"witnessed"`:
		*a = 2
	case `"direct"`:
		*a = 3
	default:
		return json.Unmarshal(raw, (*int)(a))
	}
	return nil
}

type deskAnswer struct {
	service.DeskAnswer
	Assurance deskAssurance `json:"assurance"`
}

func (a deskAnswer) typed() *service.DeskAnswer {
	out := a.DeskAnswer
	out.Assurance = int(a.Assurance)
	return &out
}

type deskEntry struct {
	Kind             string        `json:"kind"`
	Subtype          string        `json:"subtype"`
	Body             string        `json:"body"`
	ChosenText       string        `json:"chosen_text"`
	OptionID         string        `json:"option_id"`
	Comment          string        `json:"comment"`
	ProposalRevision int64         `json:"proposal_revision"`
	Assurance        deskAssurance `json:"assurance"`
	CreatedAt        time.Time     `json:"created_at"`
	Actor            struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	} `json:"actor"`
}

type deskThreadFields struct {
	ThreadID    string       `json:"thread_id"`
	Version     int64        `json:"version"`
	ClosedAt    *time.Time   `json:"closed_at"`
	ResolvedAt  *time.Time   `json:"resolved_at"`
	CloseReason string       `json:"close_reason"`
	Answer      *deskAnswer  `json:"answer"`
	Answers     []deskAnswer `json:"answers"`
	Entries     []deskEntry  `json:"entries"`
}

// deskThread reads either a bare thread or the detail view, which nests the
// summary under "thread" beside its entries and resolution time.
type deskThread struct {
	deskThreadFields
	Nested *deskThreadFields `json:"thread"`
}

func (t deskThread) flatten() deskThreadFields {
	out := t.deskThreadFields
	if n := t.Nested; n != nil {
		out.ThreadID, out.Version = n.ThreadID, n.Version
		if out.ClosedAt == nil {
			out.ClosedAt = n.ClosedAt
		}
		if out.CloseReason == "" {
			out.CloseReason = n.CloseReason
		}
		if out.Answer == nil {
			out.Answer = n.Answer
		}
		if len(out.Answers) == 0 {
			out.Answers = n.Answers
		}
		if len(out.Entries) == 0 {
			out.Entries = n.Entries
		}
	}
	if out.ClosedAt == nil {
		out.ClosedAt = out.ResolvedAt
	}
	return out
}

func (t deskThreadFields) currentAnswer() *service.DeskAnswer {
	if t.Answer != nil && t.Answer.ResponseText != "" {
		return t.Answer.typed()
	}
	// The strongest assurance wins; among equals the latest is a correction.
	var best *deskAnswer
	for i := range t.Answers {
		if a := &t.Answers[i]; best == nil || a.Assurance > best.Assurance ||
			a.Assurance == best.Assurance && !a.CreatedAt.Before(best.CreatedAt) {
			best = a
		}
	}
	if best != nil {
		return best.typed()
	}
	// The journal keeps answers from before a reopen, so a decision counts
	// only when it is the entry that closed the thread.
	for i := len(t.Entries) - 1; i >= 0; i-- {
		e := t.Entries[i]
		if e.Kind == "note" || e.Subtype == "note" {
			continue
		}
		if e.Kind != "decision" && e.Kind != "decide" {
			return nil
		}
		text := e.ChosenText
		if text == "" {
			text = e.Body
		}
		answer := &service.DeskAnswer{OptionID: e.OptionID, ResponseText: text, Comment: e.Comment,
			ProposalRevision: e.ProposalRevision, Assurance: int(e.Assurance), CreatedAt: e.CreatedAt}
		if e.Actor.Kind == "human" {
			answer.Human = e.Actor.ID
		}
		return answer
	}
	return nil
}

func (t deskThreadFields) state(kind string) (service.DeskThreadState, error) {
	state := service.DeskThreadState{Version: t.Version, Closed: t.ClosedAt != nil, CloseReason: t.CloseReason}
	if !state.Closed {
		return state, nil
	}
	if t.CloseReason == "" || t.CloseReason == "answered" {
		state.Answer = t.currentAnswer()
	}
	if state.Answer == nil && (t.CloseReason == "answered" || t.CloseReason == "" && kind != "resolve") {
		return state, errors.New("Desk thread is answered but its answer is unreadable")
	}
	return state, nil
}

func (t deskThreadFields) reply(at time.Time) (service.DeskReply, error) {
	var found *deskEntry
	for i := range t.Entries {
		e := &t.Entries[i]
		if e.Actor.Kind != "human" || e.Kind != "reply" && e.Kind != "message" {
			continue
		}
		found = e
		if e.CreatedAt.Equal(at) {
			break
		}
	}
	if found == nil || strings.TrimSpace(found.Body) == "" {
		return service.DeskReply{}, errors.New("Desk thread has no human reply")
	}
	return service.DeskReply{Body: found.Body, Human: found.Actor.ID, CreatedAt: found.CreatedAt}, nil
}

func (d anxDesk) thread(ctx context.Context, wake deskWake) (deskThreadFields, error) {
	if d.baseURL == "" {
		// The signature covers an embedded result, so it can stand in.
		thread := deskThreadFields{ThreadID: wake.ThreadID, Version: wake.Version}
		switch {
		case wake.Kind == "reply" && wake.Entry != nil:
			thread.Entries = []deskEntry{*wake.Entry}
		case (wake.Kind == "decide" || wake.Kind == "answer.corrected") && wake.Answer != nil:
			thread.Answer, thread.ClosedAt, thread.CloseReason = wake.Answer, &wake.OccurredAt, "answered"
		case wake.Kind == "resolve":
			thread.ClosedAt, thread.CloseReason = &wake.OccurredAt, "resolve"
		case wake.Kind == "reopen":
		default:
			return thread, errors.New("ANX Desk pull is not configured")
		}
		return thread, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		d.baseURL+"/v2/"+url.PathEscape(wake.WorkspaceID)+"/asks/"+url.PathEscape(wake.ThreadID), nil)
	if err != nil {
		return deskThreadFields{}, err
	}
	req.Header.Set("Authorization", "Bearer "+d.token)
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return deskThreadFields{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return deskThreadFields{}, fmt.Errorf("Desk returned status %d", res.StatusCode)
	}
	var detail deskThread
	if err := json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(&detail); err != nil {
		return deskThreadFields{}, fmt.Errorf("decode Desk thread: %w", err)
	}
	thread := detail.flatten()
	if thread.ThreadID != wake.ThreadID || thread.Version < wake.Version {
		return deskThreadFields{}, errors.New("Desk returned another or an older thread")
	}
	return thread, nil
}

// handleDeskWake treats the verified body as a hint and acts on the thread it
// names. Any failure returns 503 so that Desk retries the delivery.
func (h *Handler) handleDeskWake(w http.ResponseWriter, r *http.Request, body []byte) {
	var wake deskWake
	err := json.Unmarshal(body, &wake)
	if wake.ThreadID == "" {
		wake.ThreadID = wake.AskID
	}
	// The signature covers the body but not this header.
	if err != nil || !service.ValidDeskAskID(wake.ThreadID) || !service.ValidDeskAskID(wake.WorkspaceID) ||
		wake.AskID != "" && wake.AskID != wake.ThreadID ||
		!service.ValidDeskDeliveryID(wake.DeliveryID) || r.Header.Get("X-ANX-Delivery") != wake.DeliveryID {
		writeError(w, http.StatusBadRequest, "invalid ANX Desk wake")
		return
	}
	switch wake.Kind {
	case "decide", "answer.corrected", "reply", "resolve", "reopen":
	default:
		writeError(w, http.StatusBadRequest, "unsupported ANX Desk wake kind")
		return
	}
	if err := h.applyDeskWake(r.Context(), wake); err != nil {
		slog.WarnContext(r.Context(), "ANX Desk wake failed", "delivery_id", wake.DeliveryID,
			"thread_id", wake.ThreadID, "kind", wake.Kind, "error", err)
		writeError(w, http.StatusServiceUnavailable, "ANX Desk wake temporarily unavailable")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *Handler) applyDeskWake(ctx context.Context, wake deskWake) error {
	thread, err := h.anxWaitWebhook.desk.thread(ctx, wake)
	if err != nil {
		return err
	}
	var apply func(pgx.Tx) error
	if wake.Kind == "reply" {
		reply, err := thread.reply(wake.OccurredAt)
		if err != nil {
			return err
		}
		apply = func(tx pgx.Tx) error {
			return service.QueueDeskReply(ctx, tx, h.anxWaitWebhook.workspace, wake.ThreadID, wake.DeliveryID, reply)
		}
	} else {
		state, err := thread.state(wake.Kind)
		if err != nil {
			return err
		}
		apply = func(tx pgx.Tx) error {
			return service.RecordDeskThreadState(ctx, tx, h.anxWaitWebhook.workspace, wake.ThreadID, wake.DeliveryID, state)
		}
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := apply(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// pullDeskAsk records the ask's state as a delivery would, without one. The
// version in the delivery ID makes a repeated check of the same state a no-op.
func (h *Handler) pullDeskAsk(ctx context.Context, workspace pgtype.UUID, askID string) error {
	if workspace != h.anxWaitWebhook.workspace {
		return nil
	}
	desk := h.anxWaitWebhook.desk
	thread, err := desk.thread(ctx, deskWake{WorkspaceID: desk.workspace, ThreadID: askID})
	if err != nil {
		return err
	}
	state, err := thread.state("")
	if err != nil {
		return err
	}
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := service.RecordDeskThreadState(ctx, tx, workspace, askID, fmt.Sprintf("poll:%s:%d", askID, thread.Version), state); err != nil {
		return err
	}
	return tx.Commit(ctx)
}
