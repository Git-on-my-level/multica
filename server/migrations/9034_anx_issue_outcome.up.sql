CREATE TABLE anx_issue_outcome (
    issue_id uuid NOT NULL REFERENCES issue(id) ON DELETE CASCADE,
    ask_id text NOT NULL,
    response_event_id text NOT NULL,
    status text NOT NULL CHECK (status IN ('answered', 'expired', 'withdrawn', 'withdrawn_as_stale')),
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (issue_id, ask_id)
);
