CREATE TABLE anx_issue_outcome (
    workspace_id uuid NOT NULL REFERENCES workspace(id) ON DELETE CASCADE,
    ask_id text NOT NULL,
    response_event_id text NOT NULL,
    status text NOT NULL CHECK (status IN ('answered', 'expired', 'withdrawn', 'withdrawn_as_stale')),
    outcome text NOT NULL DEFAULT '',
    received_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workspace_id, ask_id)
);
